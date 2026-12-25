package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func capacityRuntime(t *testing.T, f *fakeModelServer, data string, capacity CapacityLimits) *Runtime {
	t.Helper()
	r, err := Open(t.Context(), Options{
		DataDir: data, BackendID: "capacity", MaxConcurrent: 2, MaxWaiting: 2,
		Timeout: 5 * time.Second, Capacity: capacity,
		Native: &NativeOptions{Provider: model.Config{BaseURL: f.server.URL + "/v1", Model: "test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestCapacityIntegrationRunSlotsGlobalReplayAndReopen(t *testing.T) {
	t.Run("one workspace slot admits one concurrent run", func(t *testing.T) {
		f := newFakeModelServer(t)
		f.promptGate = make(chan struct{})
		r := capacityRuntime(t, f, t.TempDir(), CapacityLimits{RunsPerWorkspace: 1, RunsGlobal: 10})
		defer r.Close()
		start := make(chan struct{})
		results := make(chan error, 2)
		var wg sync.WaitGroup
		for _, req := range []Request{testRequest("a", "one", "one"), testRequest("b", "two", "two")} {
			wg.Add(1)
			go func(req Request) {
				defer wg.Done()
				<-start
				_, err := r.Run(context.Background(), req)
				results <- err
			}(req)
		}
		close(start)
		receive(t, f.prompted, "first prompt")
		close(f.promptGate)
		wg.Wait()
		close(results)
		var ok, capacity int
		for err := range results {
			switch {
			case err == nil:
				ok++
			case errors.Is(err, ErrCapacity):
				capacity++
			default:
				t.Fatalf("run error = %v", err)
			}
		}
		if ok != 1 || capacity != 1 {
			t.Fatalf("success=%d capacity=%d, want one each", ok, capacity)
		}
		if _, err := r.Run(context.Background(), testRequest("a", "one", "one")); err != nil && !errors.Is(err, ErrCapacity) {
			t.Fatalf("replay error = %v", err)
		}
	})

	t.Run("global run cap enforces limit across workspaces", func(t *testing.T) {
		f := newFakeModelServer(t)
		r := capacityRuntime(t, f, t.TempDir(), CapacityLimits{RunsPerWorkspace: 5, RunsGlobal: 1})
		defer r.Close()
		if _, err := r.Run(context.Background(), Request{WorkspaceID: "w1", SessionKey: "s1", RequestID: "r1", Prompt: Prompt{Text: "hi"}}); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(context.Background(), Request{WorkspaceID: "w2", SessionKey: "s2", RequestID: "r2", Prompt: Prompt{Text: "hi"}}); !errors.Is(err, ErrCapacity) {
			t.Fatalf("second workspace error = %v, want ErrCapacity", err)
		}
	})

	t.Run("session cap rejects new session before model call", func(t *testing.T) {
		f := newFakeModelServer(t)
		r := capacityRuntime(t, f, t.TempDir(), CapacityLimits{SessionsPerWorkspace: 1, SessionsGlobal: 1})
		defer r.Close()
		if _, err := r.Run(context.Background(), testRequest("s1", "r1", "hi")); err != nil {
			t.Fatal(err)
		}
		if _, err := r.Run(context.Background(), testRequest("s2", "r2", "hi")); !errors.Is(err, ErrCapacity) {
			t.Fatalf("second session error = %v, want ErrCapacity", err)
		}
		prompts, _ := f.counts()
		if prompts != 1 {
			t.Fatalf("prompts = %d, want 1", prompts)
		}
	})
}

func TestCapacityIntegrationJournalRoomBeforeExternalPost(t *testing.T) {
	var extCalls atomic.Int32
	exec := toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
		extCalls.Add(1)
		return json.RawMessage(`{"execution_id":"exec_1"}`), nil
	})

	var turns atomic.Int32
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := turns.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_%d","type":"function","function":{"name":"deploy","arguments":"{}"}}]}}]}`, n)
	}))
	defer modelSrv.Close()

	r, err := Open(context.Background(), Options{
		DataDir: t.TempDir(), BackendID: "cap-journal", MaxConcurrent: 1,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL + "/v1", Model: "test"},
			ToolGateway: &toolgateway.Config{
				Executor: exec,
				Tools:    []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
			},
			MaxTurns: 64,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	_, err = r.Run(context.Background(), testRequest("s", "r", "loop"))
	if err == nil {
		t.Fatal("expected failure from turn or journal cap")
	}
	if extCalls.Load() == 0 {
		t.Fatal("expected at least one external tool call before hitting limit")
	}
	if strings.Contains(err.Error(), "uncertain") {
		t.Fatalf("should fail cleanly without uncertain state: %v", err)
	}
}
