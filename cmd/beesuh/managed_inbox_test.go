package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

type inboxStub struct {
	verify            func(context.Context, string, beesuh.ManagedIntent) (string, error)
	submits, recovers int
	err               error
}

func TestReadManagedTokenRejectsUnusableWhitespace(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		wantError   bool
	}{
		{"valid with trailing newline", strings.Repeat("a", 32) + "\n", false},
		{"space", strings.Repeat("a", 32) + " b", true},
		{"tab", strings.Repeat("a", 32) + "\tb", true},
		{"unicode space", strings.Repeat("a", 32) + "\u00a0b", true},
		{"control", strings.Repeat("a", 32) + "\x01b", true},
		{"invalid UTF-8", strings.Repeat("a", 32) + "\xff", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "token")
			if err := os.WriteFile(path, []byte(tc.token), 0600); err != nil {
				t.Fatal(err)
			}
			got, err := readManagedToken(path)
			if (err != nil) != tc.wantError {
				t.Fatalf("readManagedToken error = %v", err)
			}
			if !tc.wantError && string(got) != strings.TrimSpace(tc.token) {
				t.Fatal("valid token was not trimmed")
			}
		})
	}
}

func (*inboxStub) RequestID(beesuh.ManagedIntent) (string, error) { return "original", nil }
func (s *inboxStub) Submit(context.Context, beesuh.ManagedIntent) (managedsql.ExecuteResponse, error) {
	s.submits++
	return managedsql.ExecuteResponse{MutationReceipt: rhiza.MutationReceipt{Slot: 42}}, s.err
}
func (s *inboxStub) Recover(context.Context, beesuh.ManagedIntent) (managedsql.ExecuteResponse, error) {
	s.recovers++
	return managedsql.ExecuteResponse{}, s.err
}
func (*inboxStub) Lookup(context.Context, string, string) (managedsql.QueryResponse, error) {
	return managedsql.QueryResponse{}, nil
}
func (*inboxStub) Owner(context.Context) (managedsql.QueryResponse, error) {
	return managedsql.QueryResponse{}, nil
}
func TestManagedInboxHTTPAuthorizationOwnerAndRecovery(t *testing.T) {
	stub := &inboxStub{}
	token := "01234567890123456789012345678901"
	h := managedInboxHandler(http.NotFoundHandler(), stub, "pod-a", []byte(token))
	request := func(path, body, bearer string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", path, strings.NewReader(body))
		if bearer != "" {
			r.Header.Set("Authorization", "Bearer "+bearer)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	body := `{"operation":"enqueue","owner":"pod-a"}`
	if w := request("/managed/submit", body, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized: %d", w.Code)
	}
	if w := request("/managed/submit", `{"operation":"enqueue","owner":"pod-b"}`, token); w.Code != http.StatusForbidden || stub.submits != 0 {
		t.Fatalf("stale/wrong pod admitted: %d", w.Code)
	}
	stub.err = beesuh.ErrManagedOutcomeUnresolved
	if w := request("/managed/submit", body, token); w.Code != http.StatusServiceUnavailable || strings.Contains(w.Body.String(), "42") || !strings.Contains(w.Body.String(), "unresolved") {
		t.Fatalf("ambiguous receipt leaked as success: %d %s", w.Code, w.Body.String())
	}
	stub.err = errors.New("recovery unavailable")
	if w := request("/managed/recover", body, token); w.Code != http.StatusServiceUnavailable || stub.submits != 1 || stub.recovers != 1 {
		t.Fatalf("recovery resubmitted: %d", w.Code)
	}
	if w := request("/managed/submit", `{"operation":"enqueue","owner":"pod-a","unknown":true}`, token); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown field: %d", w.Code)
	}
}

func (s *inboxStub) VerifyRestoredIntent(ctx context.Context, uid string, intent beesuh.ManagedIntent) (string, error) {
	return s.verify(ctx, uid, intent)
}

func TestManagedVerifyRestored(t *testing.T) {
	const body = `{"source_cluster_uid":"source","intent":{"operation":"enqueue","token":"original","owner":"old-pod","epoch":4}}`
	const operator = "Bearer operator"
	for _, mode := range []string{"inbox", "worker", "service"} {
		t.Run(mode, func(t *testing.T) {
			var worker *workerGate
			if mode != "inbox" {
				worker = &workerGate{identity: mode == "service"}
			}
			stub := &inboxStub{}
			calls := 0
			id := "source-request"
			var failure error
			stub.verify = func(ctx context.Context, uid string, intent beesuh.ManagedIntent) (string, error) {
				calls++
				if uid != "source" || intent != (beesuh.ManagedIntent{Operation: "enqueue", Token: "original", Owner: "old-pod", Epoch: 4}) {
					t.Fatalf("unexpected source or intent: %q %+v", uid, intent)
				}
				return id, failure
			}
			h := managedHandler(http.NotFoundHandler(), stub, "new-pod", []byte("operator"), worker)
			check := func(method, payload string, status int, auth ...string) {
				t.Helper()
				r := httptest.NewRequest(method, "/managed/verify-restored", strings.NewReader(payload))
				for _, v := range auth {
					r.Header.Add("Authorization", v)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				if w.Code != status {
					t.Fatalf("got %d want %d: %s", w.Code, status, w.Body.String())
				}
				if status == 200 {
					if strings.TrimSpace(w.Body.String()) != `{"request_id":"source-request","state":"restored"}` {
						t.Fatalf("unexpected evidence: %s", w.Body.String())
					}
				} else if strings.Contains(w.Body.String(), "source-request") || strings.Contains(w.Body.String(), "private") || strings.Contains(w.Body.String(), "restored") {
					t.Fatal("exposed unverified evidence")
				}
			}
			check("POST", body, 401)
			check("POST", body, 401, "Bearer service")
			check("POST", body, 401, operator, "Bearer service")
			check("GET", body, 405, operator)
			for _, bad := range []string{"{}", body + "{}", strings.Replace(body, "source\"", " \"", 1), `{"source_cluster_uid":"source"}`, strings.Replace(body, "epoch", "unknown", 1), body + strings.Repeat(" ", 32768)} {
				check("POST", bad, 400, operator)
			}
			if calls != 0 {
				t.Fatal("invalid request reached storage")
			}
			check("POST", body, 200, operator)
			failure = errors.New("private")
			check("POST", body, 503, operator)
			failure = nil
			id = ""
			check("POST", body, 503, operator)
			if calls != 3 || stub.submits != 0 || stub.recovers != 0 || (worker != nil && worker.active()) {
				t.Fatal("unexpected verification side effects")
			}
		})
	}
}
