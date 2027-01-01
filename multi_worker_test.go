package beesuh

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/rhiza"
)

// sharedPeerDB wraps a single underlying *rhiza.DB so multiple Runtime
// instances in-process simulate independent Pods talking to the same Rhiza
// cluster without closing the shared DB when one peer shuts down.
type sharedPeerDB struct {
	db     *rhiza.DB
	closed atomic.Bool
}

func (d *sharedPeerDB) Query(ctx context.Context, req rhiza.QueryRequest) (rhiza.QueryResponse, error) {
	if d.closed.Load() {
		return rhiza.QueryResponse{}, ErrClosed
	}
	return d.db.Query(ctx, req)
}

func (d *sharedPeerDB) Execute(ctx context.Context, req rhiza.ExecuteRequest) (rhiza.ExecuteResponse, error) {
	if d.closed.Load() {
		return rhiza.ExecuteResponse{}, ErrClosed
	}
	return d.db.Execute(ctx, req)
}

func (d *sharedPeerDB) WatchTables(tables ...string) (<-chan uint64, func(), error) {
	return d.db.WatchTables(tables...)
}

func (d *sharedPeerDB) Close() error {
	d.closed.Store(true)
	return nil
}

func openSharedTestPeers(t *testing.T, modelURL string) (*Runtime, *Runtime, func()) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, f, err := openMigratedStorage(ctx, Options{DataDir: dir, BackendID: "multi-peer"})
	if err != nil {
		t.Fatalf("openMigratedStorage: %v", err)
	}
	makePeer := func(workerID string) *Runtime {
		opts := Options{
			BackendID:     "multi-peer",
			MaxConcurrent: 4,
			WorkerID:      workerID,
			LeaseTTL:      5 * time.Second,
			Native: &NativeOptions{
				Provider:        model.Config{BaseURL: modelURL, Model: "test-model"},
				MaxTurns:        4,
				MaxOutputTokens: 256,
			},
		}
		rt, err := openRuntime(ctx, opts, &sharedPeerDB{db: db})
		if err != nil {
			t.Fatalf("openRuntime(%s): %v", workerID, err)
		}
		return rt
	}
	p1 := makePeer("pod-a")
	p2 := makePeer("pod-b")
	cleanup := func() {
		_ = p1.Close()
		_ = p2.Close()
		_ = db.Close()
		_ = f.Close()
	}
	return p1, p2, cleanup
}

func TestMultiWorkerConcurrentDifferentSessionsAndSerializedSameSession(t *testing.T) {
	var bothEntered atomic.Int32
	barrier := make(chan struct{})
	var sameInFlight atomic.Int32
	var sameMaxConcurrent atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		last := ""
		if len(body.Messages) > 0 {
			last = body.Messages[len(body.Messages)-1].Content
		}
		switch last {
		case "diff-1", "diff-2":
			if bothEntered.Add(1) == 2 {
				close(barrier)
			}
			select {
			case <-barrier:
			case <-time.After(3 * time.Second):
				http.Error(w, "barrier timeout: different sessions did not run concurrently", 500)
				return
			}
		case "same-1", "same-2":
			cur := sameInFlight.Add(1)
			for {
				prev := sameMaxConcurrent.Load()
				if cur <= prev || sameMaxConcurrent.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(120 * time.Millisecond)
			sameInFlight.Add(-1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "reply:" + last},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p1, p2, cleanup := openSharedTestPeers(t, srv.URL)
	defer cleanup()
	ctx := context.Background()

	// 1. Different sessions on pod-a and pod-b execute truly concurrently.
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := p1.Run(ctx, Request{WorkspaceID: "ws1", SessionKey: "sess-a", RequestID: "r-diff-1", Prompt: Prompt{Text: "diff-1"}})
		errs <- err
	}()
	go func() {
		defer wg.Done()
		_, err := p2.Run(ctx, Request{WorkspaceID: "ws1", SessionKey: "sess-b", RequestID: "r-diff-2", Prompt: Prompt{Text: "diff-2"}})
		errs <- err
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("different sessions concurrent Run failed: %v", err)
		}
	}

	// 2. Same session on pod-a and pod-b is strictly serialized via session_leases.
	errs2 := make(chan error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, err := p1.Run(ctx, Request{WorkspaceID: "ws1", SessionKey: "sess-shared", RequestID: "r-same-1", Prompt: Prompt{Text: "same-1"}})
		errs2 <- err
	}()
	go func() {
		defer wg.Done()
		_, err := p2.Run(ctx, Request{WorkspaceID: "ws1", SessionKey: "sess-shared", RequestID: "r-same-2", Prompt: Prompt{Text: "same-2"}})
		errs2 <- err
	}()
	wg.Wait()
	close(errs2)
	for err := range errs2 {
		if err != nil {
			t.Fatalf("same session serialized Run failed: %v", err)
		}
	}
	if sameMaxConcurrent.Load() != 1 {
		t.Fatalf("expected max concurrency 1 on shared session, got %d", sameMaxConcurrent.Load())
	}
}

func TestMultiWorkerCompetitiveAsyncTasksAndExpiredLeaseReclaim(t *testing.T) {
	var totalCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		totalCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message":       map[string]any{"role": "assistant", "content": "done"},
				"finish_reason": "stop",
			}},
		})
	}))
	defer srv.Close()

	p1, p2, cleanup := openSharedTestPeers(t, srv.URL)
	defer cleanup()
	ctx := context.Background()

	// Seed an expired session lease and an expired running agent_task from a crashed pod.
	pastMs := time.Now().UTC().Add(-2 * time.Second).UnixMilli()
	if err := p1.mutate(ctx, []rhiza.SQLStatement{{
		SQL:  `INSERT INTO session_leases(lease_key, owner, epoch, lease_until) VALUES(?, 'dead-pod', 1, ?)`,
		Args: []any{"session\x00ws1\x00s-expired", pastMs},
	}}); err != nil {
		t.Fatalf("seed expired lease: %v", err)
	}
	if _, err := p1.Enqueue(ctx, Request{WorkspaceID: "ws1", SessionKey: "s-expired", RequestID: "req-reclaim", Prompt: Prompt{Text: "recover me"}}); err != nil {
		t.Fatalf("Enqueue req-reclaim: %v", err)
	}
	if err := p1.mutate(ctx, []rhiza.SQLStatement{{
		SQL:  `UPDATE agent_tasks SET state='running', lease_owner='dead-pod', lease_until=?, lease_epoch=1 WHERE workspace='ws1' AND request_id='req-reclaim'`,
		Args: []any{pastMs},
	}}); err != nil {
		t.Fatalf("mark task dead-pod running: %v", err)
	}

	// Enqueue 3 additional tasks across distinct sessions.
	for _, id := range []string{"req-1", "req-2", "req-3"} {
		if _, err := p1.Enqueue(ctx, Request{WorkspaceID: "ws1", SessionKey: "sess-" + id, RequestID: id, Prompt: Prompt{Text: "work " + id}}); err != nil {
			t.Fatalf("Enqueue %s: %v", id, err)
		}
	}

	wCtx, wCancel := context.WithCancel(ctx)
	defer wCancel()
	if err := p1.StartAgentWorker(wCtx); err != nil {
		t.Fatalf("p1.StartAgentWorker: %v", err)
	}
	if err := p2.StartAgentWorker(wCtx); err != nil {
		t.Fatalf("p2.StartAgentWorker: %v", err)
	}

	deadline := time.Now().Add(8 * time.Second)
	wantIDs := []string{"req-reclaim", "req-1", "req-2", "req-3"}
	for time.Now().Before(deadline) {
		allDone := true
		for _, id := range wantIDs {
			res, err := p2.GetRun(ctx, "ws1", id)
			if err != nil || res.State != "succeeded" {
				allDone = false
				break
			}
		}
		if allDone {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	for _, id := range wantIDs {
		res, err := p2.GetRun(ctx, "ws1", id)
		if err != nil || res.State != "succeeded" {
			t.Fatalf("task %s not succeeded: (%+v, %v)", id, res, err)
		}
	}
	if got := totalCalls.Load(); got != 4 {
		t.Fatalf("expected exactly 4 LLM executions (no duplicates), got %d", got)
	}
}
