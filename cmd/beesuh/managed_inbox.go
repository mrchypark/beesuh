package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

type inboxAPI interface {
	VerifyRestoredIntent(context.Context, string, beesuh.ManagedIntent) (string, error)
	RequestID(beesuh.ManagedIntent) (string, error)
	Submit(context.Context, beesuh.ManagedIntent) (managedsql.ExecuteResponse, error)
	Recover(context.Context, beesuh.ManagedIntent) (managedsql.ExecuteResponse, error)
	Lookup(context.Context, string, string) (managedsql.QueryResponse, error)
	Owner(context.Context) (managedsql.QueryResponse, error)
}

func readManagedToken(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("managed inbox: cannot open operator token")
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil || len(b) > 4096 {
		return nil, errors.New("managed inbox: invalid operator token")
	}
	s := strings.TrimSpace(string(b))
	if len(s) < 32 || !utf8.ValidString(s) || strings.IndexFunc(s, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return nil, errors.New("managed inbox: operator token must contain at least 32 bytes without whitespace or control characters")
	}
	return []byte(s), nil
}

// The token is an operator-wide credential, not a tenant identity. Only trusted
// operators may use this interface; it does not expose the ordinary chat API.
func managedInboxHandler(probes http.Handler, inbox inboxAPI, podUID string, token []byte) http.Handler {
	return managedHandler(probes, inbox, podUID, token, nil)
}
func managedHandler(probes http.Handler, inbox inboxAPI, podUID string, token []byte, worker *workerGate) http.Handler {
	expected := sha256.Sum256(token)
	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			parts := strings.Fields(r.Header.Get("Authorization"))
			if len(r.Header.Values("Authorization")) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			got := sha256.Sum256([]byte(parts[1]))
			if subtle.ConstantTimeCompare(expected[:], got[:]) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	mutation := func(recover bool) http.HandlerFunc {
		return auth(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
			defer r.Body.Close()
			dec := json.NewDecoder(r.Body)
			dec.DisallowUnknownFields()
			var intent beesuh.ManagedIntent
			if dec.Decode(&intent) != nil || dec.Decode(new(any)) != io.EOF {
				http.Error(w, "invalid intent", http.StatusBadRequest)
				return
			}
			id, err := inbox.RequestID(intent)
			if err != nil {
				http.Error(w, "invalid intent", http.StatusBadRequest)
				return
			}
			if !recover && ((intent.Operation == "enqueue" && intent.Owner != podUID) || (intent.Operation == "handoff" && intent.NextOwner != podUID)) {
				http.Error(w, "wrong pod", http.StatusForbidden)
				return
			}
			var result managedsql.ExecuteResponse
			// SQL ownership cannot fence an already-issued external call. The
			// operator must verify termination/drain and reconcile outstanding
			// effects before submitting a new handoff. Recovery never submits.
			if worker != nil && !recover && intent.Operation == "handoff" && (intent.Owner != "" || intent.Epoch != 0) {
				ack := r.Header.Values("X-Beesuh-Handoff")
				if len(ack) != 1 || ack[0] != "drained-and-reconciled" {
					http.Error(w, "confirm prior worker drain or termination and inflight reconciliation", http.StatusPreconditionRequired)
					return
				}
			}
			if recover {
				result, err = inbox.Recover(r.Context(), intent)
			} else {
				result, err = inbox.Submit(r.Context(), intent)
			}
			status := http.StatusOK
			state := "committed"
			if errors.Is(err, beesuh.ErrManagedRejected) {
				status = http.StatusConflict
				state = "rejected"
			} else if err != nil {
				status = http.StatusServiceUnavailable
				state = "unresolved"
			}
			if err != nil {
				result = managedsql.ExecuteResponse{}
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(struct {
				RequestID string                     `json:"request_id"`
				State     string                     `json:"state"`
				Receipt   managedsql.ExecuteResponse `json:"receipt"`
			}{id, state, result})
		})
	}
	if worker != nil {
		mux.HandleFunc("/managed/activate", auth(worker.control))
		mux.HandleFunc("/managed/drain", auth(worker.control))
		mux.HandleFunc("/managed/worker/recover", auth(worker.business))
		// Dedicated active-worker readiness probe: returns 503 on standby
		// replicas (or immediately on drain / ownership loss) and delegates
		// to Rhiza /readyz only when this pod is the verified active owner.
		mux.HandleFunc("/readyz/active", func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet && r.Method != http.MethodHead {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if !worker.readyActive(r.Context()) {
				http.Error(w, "worker inactive", http.StatusServiceUnavailable)
				return
			}
			clone := r.Clone(r.Context())
			u := *r.URL
			u.Path = "/readyz"
			clone.URL = &u
			probes.ServeHTTP(w, clone)
		})
		if worker.readyRequiresActive {
			mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
					return
				}
				if !worker.readyActive(r.Context()) {
					http.Error(w, "worker inactive", http.StatusServiceUnavailable)
					return
				}
				probes.ServeHTTP(w, r)
			})
		}
		if worker.identity {
			// Only the authenticated service may construct a user principal.
			mux.HandleFunc("/v1/", worker.business)
		} else {
			mux.HandleFunc("/managed/dispatch", auth(worker.business))
			if worker.hasChatroom {
				// Chatroom adapter enforces its own inbound_token_file Bearer auth
				// so chatroom callers never need the operator-wide managed token.
				mux.HandleFunc("/v1/chatroom/", worker.business)
			}
			mux.HandleFunc("/v1/", auth(worker.business))
		}
	}
	mux.HandleFunc("/managed/submit", mutation(false))
	mux.HandleFunc("/managed/recover", mutation(true))
	mux.HandleFunc("/managed/verify-restored", auth(verifyRestored(inbox)))
	mux.HandleFunc("/managed/job", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		result, err := inbox.Lookup(r.Context(), r.URL.Query().Get("workspace"), r.URL.Query().Get("job_id"))
		if err != nil {
			http.Error(w, "read unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	mux.HandleFunc("/managed/owner", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		result, err := inbox.Owner(r.Context())
		if err != nil {
			http.Error(w, "read unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(result)
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			if worker != nil {
				_ = json.NewEncoder(w).Encode(map[string]any{"mode": "managed-worker", "active": worker.active()})
				return
			}
			_, _ = io.WriteString(w, `{"mode":"managed-inbox","job_execution":"disabled"}`)
			return
		}
		probes.ServeHTTP(w, r)
	})
	return mux
}

// Restored evidence is not a mutation receipt. Never submit, recover or
// activate work on this route, even when the original intent is absent.
func verifyRestored(inbox inboxAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var body struct {
			SourceClusterUID string                `json:"source_cluster_uid"`
			Intent           *beesuh.ManagedIntent `json:"intent"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		defer r.Body.Close()
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || body.Intent == nil || body.SourceClusterUID == "" || strings.TrimSpace(body.SourceClusterUID) != body.SourceClusterUID {
			http.Error(w, "invalid restoration request", http.StatusBadRequest)
			return
		}
		id, err := inbox.VerifyRestoredIntent(r.Context(), body.SourceClusterUID, *body.Intent)
		if err != nil || strings.TrimSpace(id) == "" {
			http.Error(w, "restoration unresolved", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"request_id": id, "state": "restored"})
	}
}
