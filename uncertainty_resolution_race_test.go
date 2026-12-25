package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func TestResolutionWaitsForAnInFlightDispatch(t *testing.T) {
	dispatched := make(chan struct{})
	release := make(chan struct{})
	var posts atomic.Int32
	var appliedMu sync.Mutex
	var applied []string

	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			appliedMu.Lock()
			applied = append(applied, call.IdempotencyKey)
			appliedMu.Unlock()
			if posts.Add(1) == 1 {
				close(dispatched)
				<-release
			}
			return json.RawMessage(`{"execution_id":"run-1"}`), nil
		}),
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		completion(w, "done", "stop")
	}))
	defer server.Close()

	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, gw)
	r := nativeOpen(t, opts)
	defer r.Close()

	req := Request{WorkspaceID: "workspace", SessionKey: "conversation", RequestID: "one", Prompt: Prompt{Text: "deploy"}}
	effectKey := "beesuh_" + digest([]string{"workspace", "conversation", "one", "emit"})

	emit := make(chan error, 1)
	go func() {
		_, err := r.nativeTool(context.Background(), req, model.ToolCall{ID: "emit", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{"version":"1"}`}})
		emit <- err
	}()
	<-dispatched

	resolved := make(chan error, 1)
	go func() {
		resolved <- r.resolveUncertainEffect(context.Background(), "workspace", effectKey, dispositionAbandoned)
	}()

	select {
	case err := <-resolved:
		close(release)
		t.Fatalf("resolution completed while dispatch was in flight: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := r.assertWorkspaceRecoverable(context.Background(), "workspace"); err == nil {
		close(release)
		t.Fatal("in-flight effect did not keep the workspace fenced")
	}
	if _, err := r.nativeTool(context.Background(), Request{WorkspaceID: "workspace", SessionKey: "conversation", RequestID: "two"}, model.ToolCall{ID: "other", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{}`}}); !errors.Is(err, ErrUncertain) {
		close(release)
		t.Fatalf("second effect in a fenced workspace: %v", err)
	}

	close(release)
	if err := <-emit; err != nil {
		t.Fatalf("first dispatch: %v", err)
	}
	select {
	case err := <-resolved:
		if err == nil {
			t.Fatal("resolution updated a row the acknowledged dispatch already cleared")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resolution did not complete after the dispatch finished")
	}
	appliedMu.Lock()
	defer appliedMu.Unlock()
	if len(applied) != 1 || applied[0] != effectKey {
		t.Fatalf("applied effects = %v, want exactly one %q", applied, effectKey)
	}
}

func TestIntentIsWrittenInsideTheFenceCriticalSection(t *testing.T) {
	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			return json.RawMessage(`{"execution_id":"run-1"}`), nil
		}),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		completion(w, "done", "stop")
	}))
	defer server.Close()

	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, gw)
	r := nativeOpen(t, opts)
	defer r.Close()

	req := Request{WorkspaceID: "workspace", SessionKey: "conversation", RequestID: "one"}
	r.fenceMu.Lock()
	emit := make(chan error, 1)
	go func() {
		_, err := r.nativeTool(context.Background(), req, model.ToolCall{ID: "emit", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{}`}})
		emit <- err
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		rows, err := r.query(context.Background(), `SELECT effect_key FROM uncertain_effects WHERE workspace=?`, "workspace")
		if err != nil {
			r.fenceMu.Unlock()
			t.Fatal(err)
		}
		if len(rows) != 0 {
			r.fenceMu.Unlock()
			t.Fatalf("intent row %v exists before the fence read lock is acquired", rows)
		}
		time.Sleep(5 * time.Millisecond)
	}
	r.fenceMu.Unlock()

	if err := <-emit; err != nil {
		t.Fatalf("dispatch after the lock released: %v", err)
	}
	rows, err := r.query(context.Background(), `SELECT effect_key FROM uncertain_effects WHERE workspace=?`, "workspace")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Fatalf("acknowledged dispatch left %v, want no pending row", rows)
	}
}
