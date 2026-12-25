package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/rhiza"
)

type fakeModelServer struct {
	server    *httptest.Server
	mu        sync.Mutex
	prompts   int
	active    int
	maxActive int

	promptGate  chan struct{}
	prompted    chan struct{}
	promptCode  int
	promptReply string
}

func newFakeModelServer(t *testing.T) *fakeModelServer {
	t.Helper()
	f := &fakeModelServer{prompted: make(chan struct{}, 32)}
	f.server = httptest.NewServer(http.HandlerFunc(f.serveHTTP))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeModelServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.prompts++
	f.active++
	if f.active > f.maxActive {
		f.maxActive = f.active
	}
	gate := f.promptGate
	code := f.promptCode
	reply := f.promptReply
	f.mu.Unlock()

	defer func() {
		f.mu.Lock()
		f.active--
		f.mu.Unlock()
	}()

	select {
	case f.prompted <- struct{}{}:
	default:
	}
	if gate != nil {
		select {
		case <-gate:
		case <-r.Context().Done():
			return
		}
	}
	if code != 0 {
		http.Error(w, "upstream error", code)
		return
	}
	if reply == "" {
		reply = "ok"
	}
	completion(w, reply, "stop")
}

func (f *fakeModelServer) counts() (prompts, maxActive int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.prompts, f.maxActive
}

func openTestRuntime(t *testing.T, f *fakeModelServer, dataDir string, max int) *Runtime {
	t.Helper()
	r, err := Open(context.Background(), Options{
		DataDir: dataDir, BackendID: "test", MaxConcurrent: max, MaxWaiting: 4,
		Timeout: 2 * time.Second,
		Native:  &NativeOptions{Provider: model.Config{BaseURL: f.server.URL + "/v1", Model: "test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testRequest(session, request, text string) Request {
	return Request{WorkspaceID: "workspace", SessionKey: session, RequestID: request, Prompt: Prompt{Text: text}}
}

func runFencedNow(r *Runtime) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.runFenced) != 0
}

func receive(t *testing.T, ch <-chan struct{}, name string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for %s", name)
	}
}

func eventually(t *testing.T, name string, predicate func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !predicate() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", name)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
}

func lockRefs(r *Runtime, key string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	if lock := r.locks[key]; lock != nil {
		return lock.refs
	}
	return 0
}

func lockCount(r *Runtime) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.locks)
}

func TestRuntimeReusesDurableSessionAndReplay(t *testing.T) {
	f := newFakeModelServer(t)
	data := t.TempDir()
	r := openTestRuntime(t, f, data, 2)

	first, err := r.Run(context.Background(), testRequest("agent", "req-1", "hello"))
	if err != nil {
		t.Fatal(err)
	}
	second, err := r.Run(context.Background(), testRequest("agent", "req-2", "follow-up"))
	if err != nil {
		t.Fatal(err)
	}
	if first.SessionID != second.SessionID {
		t.Fatalf("session not reused: %q != %q", first.SessionID, second.SessionID)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	r = openTestRuntime(t, f, data, 2)
	defer r.Close()
	replay, err := r.Run(context.Background(), testRequest("agent", "req-1", "hello"))
	if err != nil {
		t.Fatal(err)
	}
	if replay.SessionID != first.SessionID || string(replay.Output) != string(first.Output) {
		t.Fatalf("replay mismatch: %+v vs %+v", replay, first)
	}
	if _, err := r.Run(context.Background(), testRequest("agent", "req-1", "different")); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for mismatched replay, got %v", err)
	}
	prompts, _ := f.counts()
	if prompts != 2 {
		t.Fatalf("prompts = %d, want 2", prompts)
	}
}

func TestRuntimeSessionLocksAndPool(t *testing.T) {
	f := newFakeModelServer(t)
	f.promptGate = make(chan struct{})
	r := openTestRuntime(t, f, t.TempDir(), 2)
	defer r.Close()

	var wg sync.WaitGroup
	for _, req := range []Request{
		testRequest("s1", "r1", "a"),
		testRequest("s2", "r2", "b"),
		testRequest("s3", "r3", "c"),
	} {
		wg.Add(1)
		go func(req Request) {
			defer wg.Done()
			if _, err := r.Run(context.Background(), req); err != nil {
				t.Errorf("run %s: %v", req.RequestID, err)
			}
		}(req)
	}
	receive(t, f.prompted, "slot 1")
	receive(t, f.prompted, "slot 2")
	close(f.promptGate)
	wg.Wait()

	prompts, maxActive := f.counts()
	if prompts != 3 || maxActive > 2 {
		t.Fatalf("prompts=%d maxActive=%d, want 3 and <=2", prompts, maxActive)
	}
}

func TestRuntimeOverloadAndLockCleanup(t *testing.T) {
	f := newFakeModelServer(t)
	f.promptGate = make(chan struct{})
	r, err := Open(context.Background(), Options{
		DataDir: t.TempDir(), BackendID: "test", MaxConcurrent: 1, MaxWaiting: 0,
		Timeout: 2 * time.Second,
		Native:  &NativeOptions{Provider: model.Config{BaseURL: f.server.URL + "/v1", Model: "test"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()

	done := make(chan error, 1)
	go func() {
		_, err := r.Run(context.Background(), testRequest("s1", "r1", "a"))
		done <- err
	}()
	receive(t, f.prompted, "first prompt")
	if _, err := r.Run(context.Background(), testRequest("s2", "r2", "b")); !errors.Is(err, ErrOverloaded) {
		t.Fatalf("expected ErrOverloaded, got %v", err)
	}
	close(f.promptGate)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if n := lockCount(r); n != 0 {
		t.Fatalf("leaked locks: %d", n)
	}
}

func TestRuntimeUncertainWorkspaceRequiresRecoveryAndIsolatesOthers(t *testing.T) {
	f := newFakeModelServer(t)
	data := t.TempDir()
	r := openTestRuntime(t, f, data, 2)

	// Simulate an interrupted in-flight run left behind by a crash in workspace-a.
	if err := r.mutate(context.Background(), []rhiza.SQLStatement{
		{SQL: `INSERT INTO sessions(workspace,session_key,backend,directory,profile,session_id,active_request) VALUES('workspace-a','s1','test','',?,'ses_crash','req-crash')`, Args: []any{r.profile}},
		{SQL: `INSERT INTO runs(workspace,request_id,session_key,input_hash,state) VALUES('workspace-a','req-crash','s1','h','running')`},
	}); err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}

	r = openTestRuntime(t, f, data, 2)
	defer r.Close()

	if _, err := r.Run(context.Background(), Request{WorkspaceID: "workspace-a", SessionKey: "s2", RequestID: "r2", Prompt: Prompt{Text: "hi"}}); !errors.Is(err, ErrUncertain) {
		t.Fatalf("expected ErrUncertain for fenced workspace-a, got %v", err)
	}
	if out, err := r.Run(context.Background(), Request{WorkspaceID: "workspace-b", SessionKey: "s1", RequestID: "rb", Prompt: Prompt{Text: "hi"}}); err != nil || out.State != "succeeded" {
		t.Fatalf("workspace-b must not be blocked by workspace-a: out=%+v err=%v", out, err)
	}
	if err := r.Recover(context.Background()); err != nil {
		t.Fatalf("Recover: %v", err)
	}
	if out, err := r.Run(context.Background(), Request{WorkspaceID: "workspace-a", SessionKey: "s2", RequestID: "r2", Prompt: Prompt{Text: "hi"}}); err != nil || out.State != "succeeded" {
		t.Fatalf("workspace-a after Recover: out=%+v err=%v", out, err)
	}
	var rec Result
	rows, err := r.query(context.Background(), `SELECT result FROM runs WHERE workspace='workspace-a' AND request_id='req-crash'`)
	if err != nil || len(rows) != 1 || json.Unmarshal([]byte(rows[0][0].(string)), &rec) != nil || rec.State != "interrupted" {
		t.Fatalf("recovered run state = %v, %+v", err, rec)
	}
}
