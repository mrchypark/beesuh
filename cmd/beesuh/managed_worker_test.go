package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

func workerPOST(h http.Handler, path, body, token, ack string) int {
	r := httptest.NewRequest("POST", path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	if ack != "" {
		r.Header.Set("X-Beesuh-Handoff", ack)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

func TestManagedWorkerLifecycle(t *testing.T) {
	const id = `{"owner":"pod","epoch":1}`
	const token = "operator"
	var owned atomic.Bool
	owned.Store(true)
	started := make(chan struct{})
	finished := make(chan struct{})
	closed := make(chan struct{})
	g := &workerGate{ctx: t.Context(), pod: "pod", matches: func(_ context.Context, e int64) bool { return owned.Load() && e == 1 }}
	g.open = func(context.Context, int64) (http.Handler, func() error, error) {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				<-r.Context().Done()
				close(finished)
				w.WriteHeader(204)
			}), func() error {
				select {
				case <-finished:
				default:
					t.Error("runtime closed before handler drained")
				}
				close(closed)
				return nil
			}, nil
	}
	defer g.close()
	stub := &inboxStub{}
	h := managedHandler(http.NotFoundHandler(), stub, "pod", []byte(token), g)
	check := func(path, body, auth string, want int) {
		t.Helper()
		if got := workerPOST(h, path, body, auth, ""); got != want {
			t.Fatalf("%s got %d want %d", path, got, want)
		}
	}
	check("/managed/activate", id, "bad", 401)
	check("/managed/activate", `{"owner":"other","epoch":1}`, token, 403)
	check("/managed/activate", `{"owner":"pod","epoch":2}`, token, 409)
	check("/v1/chat", "", "bad", 401)
	check("/v1/chat", "", token, 503)
	check("/managed/activate", id, token, 204)
	check("/managed/activate", id, token, 409)
	check("/managed/drain", id, "bad", 401)
	done := make(chan int, 1)
	go func() { done <- workerPOST(h, "/v1/chat", "", token, "") }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("chat never entered")
	}
	owned.Store(false)
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Fatal("ownership loss did not drain")
	}
	if <-done != 204 {
		t.Fatal("chat failed")
	}
	owned.Store(true)
	check("/v1/chat", "", token, 503)
}

func TestManagedWorkerServiceBoundaryAndHandoff(t *testing.T) {
	const id = `{"owner":"pod","epoch":2}`
	stub := &inboxStub{}
	g := &workerGate{identity: true, ctx: t.Context(), pod: "pod", matches: func(context.Context, int64) bool { return true }}
	g.open = func(context.Context, int64) (http.Handler, func() error, error) {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer user" {
				w.WriteHeader(401)
				return
			}
			w.WriteHeader(200)
		}), func() error { return nil }, nil
	}
	defer g.close()
	h := managedHandler(http.NotFoundHandler(), stub, "pod", []byte("admin"), g)
	handoff := `{"operation":"handoff","owner":"old","epoch":1,"next_owner":"pod"}`
	if workerPOST(h, "/managed/submit", handoff, "admin", "") != 428 || stub.submits != 0 {
		t.Fatal("unconfirmed transfer")
	}
	if workerPOST(h, "/managed/submit", handoff, "admin", "drained-and-reconciled") != 200 || stub.submits != 1 {
		t.Fatal("confirmed transfer refused")
	}
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{"/managed/activate", "user", 401}, {"/managed/activate", "admin", 204},
		{"/v1/chat", "admin", 401}, {"/v1/chat", "user", 200},
		{"/managed/dispatch", "admin", 404}, {"/managed/worker/recover", "user", 401},
		{"/managed/drain", "admin", 204}, {"/managed/activate", "admin", 409},
	} {
		if got := workerPOST(h, tc.path, id, tc.token, ""); got != tc.want {
			t.Fatalf("%s got %d want %d", tc.path, got, tc.want)
		}
	}
}

type admittedJob struct{ inboxStub }

func (*admittedJob) Lookup(context.Context, string, string) (managedsql.QueryResponse, error) {
	return managedsql.QueryResponse{Rows: [][]any{{"s", "original", "intent"}}}, nil
}
func TestManagedDispatch(t *testing.T) {
	var got beesuh.Request
	h := dispatchJob(&admittedJob{}, func(_ context.Context, r beesuh.Request) (beesuh.Result, error) { got = r; return beesuh.Result{}, nil })
	if workerPOST(h, "/", `{"workspace":"w","job_id":"id","message":"replacement"}`, "", "") != 400 || got.RequestID != "" {
		t.Fatal("replacement accepted")
	}
	if workerPOST(h, "/", `{"workspace":"w","job_id":"id"}`, "", "") != 202 || got.RequestID != "id" || got.WorkspaceID != "w" || got.SessionKey != "s" || got.Prompt.Text != "original" {
		t.Fatalf("unexpected dispatch %+v", got)
	}
}
