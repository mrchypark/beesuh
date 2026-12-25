package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mrchypark/beesuh/toolgateway"
)

func TestWorkspaceFenceReservationRejectsStaleAdmission(t *testing.T) {
	var posts atomic.Int32
	gw, err := toolgateway.New(toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			posts.Add(1)
			return nil, errors.New("connection reset after effect applied")
		}),
	})
	if err != nil {
		t.Fatal(err)
	}

	r := nativeOpen(t, nativeOptions(t.TempDir(), t.TempDir(), "http://127.0.0.1:1", nil))
	defer r.Close()
	requestA := Request{WorkspaceID: "workspace", SessionKey: "session-a", RequestID: "request-a", ToolConnectionID: "connection-a"}
	requestB := Request{WorkspaceID: "workspace", SessionKey: "session-b", RequestID: "request-b", ToolConnectionID: "connection-b"}

	if err := r.assertWorkspaceRecoverable(context.Background(), requestB.WorkspaceID); err != nil {
		t.Fatalf("B admission check: %v", err)
	}
	if err := r.recordUncertainIntent(context.Background(), requestA, "effect-a", "deploy"); err != nil {
		t.Fatalf("A reservation: %v", err)
	}
	if _, err := gw.Execute(context.Background(), toolgateway.Call{WorkspaceID: requestA.WorkspaceID, ToolName: "deploy", Arguments: json.RawMessage(`{}`), IdempotencyKey: "effect-a"}); err == nil {
		t.Fatal("A dispatch unexpectedly received an acknowledgement")
	}

	if err := r.recordUncertainIntent(context.Background(), requestB, "effect-b", "deploy"); !errors.Is(err, ErrConflict) || !errors.Is(err, ErrUncertain) {
		t.Fatalf("B reservation=%v, want uncertain conflict", err)
	}
	if posts.Load() != 1 {
		t.Fatalf("external posts=%d, want only A's post", posts.Load())
	}
}

func TestConcurrentWorkspaceReservationsAdmitOnlyOne(t *testing.T) {
	r := nativeOpen(t, nativeOptions(t.TempDir(), t.TempDir(), "http://127.0.0.1:1", nil))
	defer r.Close()

	start := make(chan struct{})
	results := make(chan error, 2)
	var group sync.WaitGroup
	for _, item := range []struct{ session, request, effect string }{
		{session: "session-a", request: "request-a", effect: "effect-a"},
		{session: "session-b", request: "request-b", effect: "effect-b"},
	} {
		group.Add(1)
		go func(item struct{ session, request, effect string }) {
			defer group.Done()
			<-start
			results <- r.recordUncertainIntent(context.Background(), Request{WorkspaceID: "workspace", SessionKey: item.session, RequestID: item.request}, item.effect, "deploy")
		}(item)
	}
	close(start)
	group.Wait()
	close(results)

	successes := 0
	for err := range results {
		if err == nil {
			successes++
			continue
		}
		if !errors.Is(err, ErrConflict) || !errors.Is(err, ErrUncertain) {
			t.Fatalf("reservation=%v, want uncertain conflict", err)
		}
	}
	if successes != 1 {
		t.Fatalf("successful reservations=%d, want 1", successes)
	}
	page, err := r.UnresolvedEffects(context.Background(), "workspace", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Effects) != 1 {
		t.Fatalf("pending effects=%d, want 1", len(page.Effects))
	}
}
