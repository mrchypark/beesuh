package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mrchypark/rhiza/pkg/managedsql"
	"github.com/mrchypark/rhiza/pkg/network"
)

func TestManagedGuardProbe(t *testing.T) {
	const admin = "Bearer private-admin"
	const token = "business-token"
	nonce := strings.Repeat("a", 64)
	const endpoint = "/recovery/probe"
	target := endpoint + "?nonce=" + nonce
	for _, mode := range []string{"passive", "inbox", "worker"} {
		t.Run(mode, func(t *testing.T) {
			app := passiveHandler(&probeHost{})
			var worker *workerGate
			if mode == "worker" {
				worker = &workerGate{}
			}
			if mode != "passive" {
				app = managedHandler(app, &inboxStub{}, "pod", []byte(token), worker)
			}
			calls := 0
			handler := managedGuardHandler(app, func(ctx context.Context, auth, challenge string) (network.RecoveryProbe, error) {
				calls++
				if auth != admin || challenge != nonce {
					return network.RecoveryProbe{}, managedsql.ErrGuardProbeForbidden
				}
				return network.RecoveryProbe{Nonce: challenge, MAC: "signed"}, nil
			})
			request := func(method, url string, auth ...string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, url, nil)
				for _, value := range auth {
					r.Header.Add("Authorization", value)
				}
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, r)
				return w
			}
			for _, tc := range []struct{ method, path string }{
				{"POST", target}, {"HEAD", target}, {"GET", endpoint}, {"GET", "/recovery%2fprobe?nonce=" + nonce}, {"GET", "//recovery/probe?nonce=" + nonce}, {"GET", "/recovery/../managed/owner"}, {"GET", "/recovery/probe/"},
			} {
				w := request(tc.method, tc.path, admin)
				if w.Code != 403 || calls != 0 || w.Header().Get("Location") != "" {
					t.Fatalf("%s %s: status %d calls %d", tc.method, tc.path, w.Code, calls)
				}
			}
			if request("GET", target).Code != 403 || request("GET", target, admin, admin).Code != 403 || calls != 0 {
				t.Fatal("missing or duplicate credentials accepted")
			}
			if request("GET", target, "Bearer "+token).Code != 403 {
				t.Fatal("business token authorized a challenge")
			}
			before := calls
			w := request("GET", target, admin)
			if w.Code != 200 || !strings.Contains(w.Body.String(), nonce) || !strings.Contains(w.Body.String(), "signed") || calls != before+1 {
				t.Fatalf("challenge failed: %d %s", w.Code, w.Body.String())
			}
			if request("GET", "/readyz").Code != 204 {
				t.Fatal("readiness unavailable")
			}
			if mode != "passive" {
				if request("GET", "/managed/owner", admin).Code != 401 || request("GET", "/managed/owner", "Bearer "+token).Code != 200 {
					t.Fatal("business authentication changed")
				}
			}
			if worker != nil {
				if request("POST", "/v1/chat", "Bearer "+token).Code != 503 || worker.active() {
					t.Fatal("challenge activated worker")
				}
				worker.matches = func(context.Context, int64) bool { return true }
				worker.current = &workerSession{ctx: context.Background(), handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(202) })}
				if request("POST", "/v1/chat", "Bearer "+token).Code != 202 {
					t.Fatal("active worker blocked")
				}
			}
			if calls != before+1 {
				t.Fatal("business traffic reached operator probe")
			}
		})
	}
}
