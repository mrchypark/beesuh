package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/mrchypark/rhiza/pkg/managedsql"
)

type probeHost struct {
	readyErr, queryErr error
	query              managedsql.QueryRequest
}

func (h *probeHost) Ready(context.Context) error { return h.readyErr }
func (h *probeHost) Query(_ context.Context, q managedsql.QueryRequest) (managedsql.QueryResponse, error) {
	h.query = q
	return managedsql.QueryResponse{}, h.queryErr
}
func TestPassiveProbesFailClosedAndBusinessUnavailable(t *testing.T) {
	h := &probeHost{}
	handler := passiveHandler(h)
	check := func(method, path string, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(method, path, nil))
		if w.Code != want {
			t.Fatalf("%s %s: got %d want %d", method, path, w.Code, want)
		}
	}
	check("GET", "/readyz", http.StatusNoContent)
	if h.query.Consistency != "linearizable" || h.query.SQL != "SELECT 1 FROM sessions LIMIT 1" {
		t.Fatalf("unexpected readiness query: %+v", h.query)
	}
	h.queryErr = errors.New("quorum unavailable")
	check("GET", "/readyz", http.StatusServiceUnavailable)
	h.readyErr = errors.New("not ready")
	check("GET", "/readyz", http.StatusServiceUnavailable)
	check("GET", "/livez", http.StatusNoContent)
	check("POST", "/readyz", http.StatusMethodNotAllowed)
	check("POST", "/", http.StatusNotFound)
	check("POST", "/v1/chat", http.StatusNotFound)
}

func TestManagedStartup(t *testing.T) {
	identity := "RHIZA_CLUSTER_NAME=test RHIZA_CLUSTER_UID=cluster POD_NAME=test-0 POD_NAMESPACE=test POD_UID=pod"
	listen := "-listen=:0"
	for _, tc := range []struct {
		name string
		args []string
		env  string
		want string
	}{
		{"automatic inbox", []string{listen, "-managed-token-file=" + t.TempDir() + "/missing"}, "RHIZA_APP_MODE=managed " + identity, "cannot open operator token"},
		{"worker requires peer affinity dns", []string{listen, "-managed-worker", "-managed-token-file=missing", "-model=mock", "-model-url=http://localhost/v1"}, "RHIZA_APP_MODE=managed " + identity, "requires -peer-affinity-dns"},
		{"worker requires peer affinity secret", []string{listen, "-managed-worker", "-peer-affinity-dns=beesuh-peers.ns.svc.cluster.local", "-managed-token-file=missing", "-model=mock", "-model-url=http://localhost/v1"}, "RHIZA_APP_MODE=managed " + identity, "requires -peer-affinity-secret-file"},
		{"worker model and browser", []string{listen, "-managed-worker", "-peer-affinity-dns=beesuh-peers.ns.svc.cluster.local", "-peer-affinity-secret-file=secret", "-managed-token-file=" + t.TempDir() + "/missing", "-model=mock", "-model-url=http://localhost/v1", "-browser-cdp=ws://localhost", "-data-dir=" + t.TempDir()}, "RHIZA_APP_MODE=managed " + identity, "cannot open operator token"},
		{"worker service needs registry", []string{listen, "-managed-worker", "-peer-affinity-dns=beesuh-peers.ns.svc.cluster.local", "-peer-affinity-secret-file=secret", "-managed-token-file=missing", "-service=service.json"}, "RHIZA_APP_MODE=managed " + identity, "requires -listen and -providers"},
		{"worker service forbids browser", []string{listen, "-managed-worker", "-peer-affinity-dns=beesuh-peers.ns.svc.cluster.local", "-peer-affinity-secret-file=secret", "-managed-token-file=missing", "-service-config=service.json", "-providers=providers.json", "-browser-image=test"}, "RHIZA_APP_MODE=managed " + identity, "browser options require operator native mode"},
		{"worker no direct storage", []string{listen, "-managed-worker", "-peer-affinity-dns=beesuh-peers.ns.svc.cluster.local", "-peer-affinity-secret-file=secret", "-managed-token-file=missing", "-rhiza-env"}, "RHIZA_APP_MODE=managed " + identity, "cannot be combined"},
		{"direct PVC conflict", []string{listen, "-managed-token-file=missing"}, "RHIZA_APP_MODE=managed RHIZA_PVC_CONFIG=/pvc/config " + identity, "RHIZA_PVC_CONFIG conflicts"},
		{"identity without mode", []string{listen}, identity, "requires -managed-token-file"},
		{"no local fallback", []string{listen, "-storage-init"}, identity, "cannot be combined"},
		{"direct conflict", []string{listen}, "RHIZA_APP_MODE=direct " + identity, "conflicting RHIZA_APP_MODE"},
		{"disabled inbox", []string{listen, "-managed-inbox=false"}, identity, "cannot disable inbox"},
		{"requires listener", []string{"-managed-passive"}, "RHIZA_APP_MODE=managed", "requires -listen"},
		{"rejects business options", []string{"-managed-passive", "-listen=:0", "-message=hello"}, "RHIZA_APP_MODE=managed", "cannot be combined"},
		{"rejects direct", []string{"-managed-passive", "-listen=:0"}, "RHIZA_APP_MODE=direct", "valid managed Rhiza environment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], append([]string{"-test.run=^TestStorageInitProcess$", "--"}, tc.args...)...)
			for _, e := range os.Environ() {
				if !strings.HasPrefix(e, "RHIZA_") && !strings.HasPrefix(e, "POD_") && !strings.HasPrefix(e, "BEESUH_TEST_STORAGE_INIT=") {
					cmd.Env = append(cmd.Env, e)
				}
			}
			cmd.Env = append(cmd.Env, "BEESUH_TEST_STORAGE_INIT=1")
			cmd.Env = append(cmd.Env, strings.Fields(tc.env)...)
			out, err := cmd.CombinedOutput()
			if err == nil || !strings.Contains(string(out), tc.want) {
				t.Fatalf("got %v: %s", err, out)
			}
		})
	}
}

type blockedReadyHost struct {
	entered chan struct{}
	release chan struct{}
}

func (h *blockedReadyHost) Ready(ctx context.Context) error {
	close(h.entered)
	select {
	case <-h.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (h *blockedReadyHost) Query(context.Context, managedsql.QueryRequest) (managedsql.QueryResponse, error) {
	return managedsql.QueryResponse{}, nil
}
func TestPassiveReadinessBoundsConcurrentQueries(t *testing.T) {
	h := &blockedReadyHost{entered: make(chan struct{}), release: make(chan struct{})}
	handler := passiveHandler(h)
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/readyz", nil))
	}()
	<-h.entered
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, httptest.NewRequest("GET", "/readyz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Errorf("concurrent readiness: %d", w.Code)
	}
	close(h.release)
	<-done
}

type failAfterAccept struct {
	net.Listener
	fail     chan struct{}
	accepted bool
}

func (l *failAfterAccept) Accept() (net.Conn, error) {
	if !l.accepted {
		l.accepted = true
		return l.Listener.Accept()
	}
	<-l.fail
	return nil, errors.New("injected accept failure")
}
func TestPassiveServeFailureDrainsHandlers(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	listener := &failAfterAccept{Listener: l, fail: make(chan struct{})}
	entered := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(http.StatusNoContent)
	})}
	go func() { finished <- servePassiveHTTP(context.Background(), server, listener) }()
	clientDone := make(chan struct{})
	go func() {
		defer close(clientDone)
		resp, e := http.Get("http://" + l.Addr().String())
		if e == nil {
			resp.Body.Close()
		}
	}()
	<-entered
	close(listener.fail)
	select {
	case err := <-finished:
		t.Errorf("returned before handler finished: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-finished:
		if err == nil || !strings.Contains(err.Error(), "injected accept failure") {
			t.Errorf("unexpected error: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("server failed to drain")
	}
	<-clientDone
}
