package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/httpapi"
	"github.com/mrchypark/beesuh/model"
)

func TestTrustedGatewayAuthAndExternalConnections(t *testing.T) {
	var resolverHits atomic.Int32
	var seenOrg, seenWS, seenUser, seenConnID string
	var revokeNext atomic.Bool

	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/credentials/resolve":
			resolverHits.Add(1)
			var req struct {
				OrganizationID string `json:"organization_id"`
				WorkspaceID    string `json:"workspace_id"`
				UserID         string `json:"user_id"`
				ConnectionID   string `json:"connection_id"`
				Kind           string `json:"kind"`
				TargetID       string `json:"target_id"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			seenOrg, seenWS, seenUser, seenConnID = req.OrganizationID, req.WorkspaceID, req.UserID, req.ConnectionID
			if revokeNext.Load() {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "external-provider-secret",
				"account_id":   "ext-acct-1",
			})
		case "/v1/chat/completions":
			if r.Header.Get("Authorization") != "Bearer external-provider-secret" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message":       map[string]any{"role": "assistant", "content": "gateway-ok"},
					"finish_reason": "stop",
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	dir := t.TempDir()
	svcTok := "trusted-gateway-service-token-1234567890123456"
	svcTokFile := filepath.Join(dir, "gateway-token")
	_ = os.WriteFile(svcTokFile, []byte(svcTok+"\n"), 0o600)

	cfgPath := filepath.Join(dir, "service.json")
	rawCfg, _ := json.Marshal(map[string]any{
		"auth_mode":               "trusted_gateway",
		"external_connections":    true,
		"credential_resolver_url": backend.URL + "/credentials/resolve",
		"gateway_auth": map[string]any{
			"service_token_file":   svcTokFile,
			"token_header":         "X-Service-Token",
			"require_organization": true,
		},
	})
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)

	svc, err := loadService(cfgPath)
	if err != nil {
		t.Fatalf("loadService(trusted_gateway): %v", err)
	}

	opts := beesuh.Options{
		DataDir:       filepath.Join(dir, "data"),
		BackendID:     "gw-test",
		MaxConcurrent: 4,
		Native: &beesuh.NativeOptions{
			Providers:       map[string]model.Config{"default": {BaseURL: backend.URL + "/v1", Model: "m"}},
			DefaultProvider: "default",
		},
	}
	if err := svc.configure(&opts); err != nil {
		t.Fatalf("svc.configure: %v", err)
	}
	ctx := context.Background()
	rt, err := beesuh.Open(ctx, opts)
	if err != nil {
		t.Fatalf("beesuh.Open: %v", err)
	}
	defer rt.Close()
	if err := rt.StartAgentWorker(ctx); err != nil {
		t.Fatalf("StartAgentWorker: %v", err)
	}

	h, err := httpapi.NewAuthenticated(rt, svc.authenticate)
	if err != nil {
		t.Fatalf("httpapi.NewAuthenticated: %v", err)
	}

	// 1. Fail-closed checks: bad service token or missing required org/ws/user headers -> 401.
	badTokReq := httptest.NewRequest(http.MethodGet, "/v1/connections", nil)
	badTokReq.Header.Set("X-Service-Token", "wrong-token-123456789012345678901234567890")
	badTokReq.Header.Set("X-Organization-ID", "org-acme")
	badTokReq.Header.Set("X-Workspace-ID", "ws-shared")
	badTokReq.Header.Set("X-User-ID", "user-alice")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, badTokReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad service token = %d, want 401", rec.Code)
	}

	missingOrgReq := httptest.NewRequest(http.MethodGet, "/v1/connections", nil)
	missingOrgReq.Header.Set("X-Service-Token", svcTok)
	missingOrgReq.Header.Set("X-Workspace-ID", "ws-shared")
	missingOrgReq.Header.Set("X-User-ID", "user-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, missingOrgReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing required org header = %d, want 401", rec.Code)
	}

	// 2. Sync POST /v1/chat with opaque external connection_id (ZERO local RegisterConnection!).
	chatBody := `{"workspace_id":"ws-shared","session_key":"room-1","request_id":"req-sync-1","connection_id":"ext_conn_999","message":"hello"}`
	req := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(chatBody))
	req.Header.Set("X-Service-Token", svcTok)
	req.Header.Set("X-Organization-ID", "org-acme")
	req.Header.Set("X-Workspace-ID", "ws-shared")
	req.Header.Set("X-User-ID", "user-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "gateway-ok") {
		t.Fatalf("sync chat with external connection = %d (%s), want 200 gateway-ok", rec.Code, rec.Body.String())
	}
	if seenOrg != "org-acme" || seenWS != "ws-shared" || seenUser != "user-alice" || seenConnID != "ext_conn_999" {
		t.Fatalf("resolver saw wrong identity: org=%q ws=%q user=%q conn=%q", seenOrg, seenWS, seenUser, seenConnID)
	}

	// 3. Async POST /v1/chat (Prefer: respond-async) works with shared org/workspace via prepareAsync.
	asyncBody := `{"workspace_id":"ws-shared","session_key":"room-1","request_id":"req-async-1","connection_id":"ext_conn_999","message":"hello async"}`
	areq := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(asyncBody))
	areq.Header.Set("X-Service-Token", svcTok)
	areq.Header.Set("X-Organization-ID", "org-acme")
	areq.Header.Set("X-Workspace-ID", "ws-shared")
	areq.Header.Set("X-User-ID", "user-alice")
	areq.Header.Set("Prefer", "respond-async")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, areq)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("async chat = %d (%s), want 202", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		greq := httptest.NewRequest(http.MethodGet, "/v1/runs/req-async-1?workspace_id=ws-shared", nil)
		greq.Header.Set("X-Service-Token", svcTok)
		greq.Header.Set("X-Organization-ID", "org-acme")
		greq.Header.Set("X-Workspace-ID", "ws-shared")
		greq.Header.Set("X-User-ID", "user-alice")
		grec := httptest.NewRecorder()
		h.ServeHTTP(grec, greq)
		if grec.Code == http.StatusOK && strings.Contains(grec.Body.String(), `"state":"succeeded"`) {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}

	// 4. Revoked external grant fails cleanly with 409 connection_unavailable (no shadow table mutation).
	revokeNext.Store(true)
	revBody := `{"workspace_id":"ws-shared","session_key":"room-1","request_id":"req-rev-1","connection_id":"ext_conn_999","message":"after revoke"}`
	rreq := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(revBody))
	rreq.Header.Set("X-Service-Token", svcTok)
	rreq.Header.Set("X-Organization-ID", "org-acme")
	rreq.Header.Set("X-Workspace-ID", "ws-shared")
	rreq.Header.Set("X-User-ID", "user-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, rreq)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "connection_unavailable") {
		t.Fatalf("revoked external connection = %d (%s), want 409 connection_unavailable", rec.Code, rec.Body.String())
	}

	// 5. Local DELETE /v1/connections/{id} is rejected as externally managed (403).
	dreq := httptest.NewRequest(http.MethodDelete, "/v1/connections/ext_conn_999", nil)
	dreq.Header.Set("X-Service-Token", svcTok)
	dreq.Header.Set("X-Organization-ID", "org-acme")
	dreq.Header.Set("X-Workspace-ID", "ws-shared")
	dreq.Header.Set("X-User-ID", "user-alice")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, dreq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("DELETE /v1/connections in external mode = %d, want 403", rec.Code)
	}
	if resolverHits.Load() < 3 {
		t.Fatalf("expected >=3 resolver hits, got %d", resolverHits.Load())
	}
}
