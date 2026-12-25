package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func TestAcknowledgedMutationClearsPendingIntent(t *testing.T) {
	var models atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if models.Add(1) == 1 {
			completion(w, "emitted", "tool_calls", model.ToolCall{ID: "emit", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{}`}})
			return
		}
		completion(w, "done", "stop")
	}))
	defer server.Close()

	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			if call.IdempotencyKey == "" {
				t.Error("mutation call carried no idempotency key")
			}
			return json.RawMessage(`{"execution_id":"exec-1"}`), nil
		}),
	}
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, gw)
	r := nativeOpen(t, opts)
	defer r.Close()

	if _, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "ack", Prompt: Prompt{Text: "deploy"}}); err != nil {
		t.Fatal(err)
	}
	page, err := r.UnresolvedEffects(context.Background(), "w", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Effects) != 0 {
		t.Fatalf("acknowledged effect left a pending row: %+v", page.Effects)
	}
	if _, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "second", Prompt: Prompt{Text: "deploy"}}); err != nil {
		t.Fatalf("workspace fenced after acknowledged effect: %v", err)
	}
}

func TestPendingIntentIsDurableBeforeDispatch(t *testing.T) {
	var models atomic.Int32
	entered := make(chan struct{})
	blocked := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if models.Add(1) == 1 {
			completion(w, "", "tool_calls", model.ToolCall{ID: "emit", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{}`}})
			return
		}
		completion(w, "done", "stop")
	}))
	defer server.Close()

	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			close(entered)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-blocked:
				return nil, errors.New("aborted")
			}
		}),
	}
	defer close(blocked)

	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, gw)
	opts.Timeout = 3 * time.Second
	r := nativeOpen(t, opts)
	defer r.Close()

	done := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "inflight", Prompt: Prompt{Text: "deploy"}})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("dispatch never reached the executor")
	}
	page, err := r.UnresolvedEffects(context.Background(), "w", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Effects) != 1 {
		t.Fatalf("in-flight dispatch left %d pending rows, want 1", len(page.Effects))
	}
	if err := <-done; !errors.Is(err, ErrUncertain) {
		t.Fatalf("expected uncertain after timeout, got %v", err)
	}
}

func TestEffectKeyReuseAfterResolutionIsRefused(t *testing.T) {
	var models, effects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if models.Add(1) == 1 {
			completion(w, "", "tool_calls", model.ToolCall{ID: "emit", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{}`}})
			return
		}
		completion(w, "done", "stop")
	}))
	defer server.Close()

	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			effects.Add(1)
			return nil, errors.New("lost acknowledgement")
		}),
	}
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, gw)
	r := nativeOpen(t, opts)
	defer r.Close()

	_, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "reuse", Prompt: Prompt{Text: "deploy"}})
	if !errors.Is(err, ErrUncertain) {
		t.Fatalf("expected uncertain, got %v", err)
	}
	page, err := r.UnresolvedEffects(context.Background(), "w", "", 0)
	if err != nil || len(page.Effects) != 1 {
		t.Fatalf("expected one pending effect, got %+v (%v)", page.Effects, err)
	}
	key := page.Effects[0].EffectKey
	if err := r.ResolveUncertainEffect(context.Background(), "w", key, dispositionResolved); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "reuse", Prompt: Prompt{Text: "deploy"}}); !errors.Is(err, ErrUncertain) && !errors.Is(err, ErrConflict) {
		t.Fatalf("reused effect key was admitted: %v", err)
	}
	if effects.Load() != 1 {
		t.Fatalf("effect re-dispatched %d times", effects.Load())
	}
}
