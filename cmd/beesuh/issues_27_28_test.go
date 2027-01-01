package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/chatroom"
	"github.com/mrchypark/beesuh/httpapi"
	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func TestManagedWorkerActiveReadinessSeparation(t *testing.T) {
	token := []byte(strings.Repeat("t", 40))
	probes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/readyz" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		http.NotFound(w, r)
	})

	newGate := func(readyRequiresActive bool) *workerGate {
		return &workerGate{
			ctx:                 context.Background(),
			pod:                 "pod-a",
			readyRequiresActive: readyRequiresActive,
			matches:             func(context.Context, int64) bool { return true },
			open: func(context.Context, int64) (http.Handler, func() error, error) {
				return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusOK)
				}), func() error { return nil }, nil
			},
		}
	}

	// Default mode (readyRequiresActive=false): /readyz is 204, /readyz/active is 503 while standby.
	gDefault := newGate(false)
	defer gDefault.close()
	hDefault := managedHandler(probes, nil, "pod-a", token, gDefault)

	rec := httptest.NewRecorder()
	hDefault.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz", nil))
	if rec.Code != http.StatusNoContent {
		t.Fatalf("standby /readyz (default) = %d, want 204", rec.Code)
	}
	rec = httptest.NewRecorder()
	hDefault.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/readyz/active", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("standby /readyz/active = %d, want 503", rec.Code)
	}

	// Active-required mode (readyRequiresActive=true): both /readyz and /readyz/active are 503 while standby.
	gActive := newGate(true)
	defer gActive.close()
	hActive := managedHandler(probes, nil, "pod-a", token, gActive)

	for _, path := range []string{"/readyz", "/readyz/active"} {
		rec = httptest.NewRecorder()
		hActive.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("standby %s (readyRequiresActive=true) = %d, want 503", path, rec.Code)
		}
	}

	// Activate worker -> both /readyz and /readyz/active return 204.
	actReq := httptest.NewRequest(http.MethodPost, "/managed/activate", strings.NewReader(`{"owner":"pod-a","epoch":1}`))
	actReq.Header.Set("Authorization", "Bearer "+string(token))
	rec = httptest.NewRecorder()
	hActive.ServeHTTP(rec, actReq)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("activate = %d (%s), want 204", rec.Code, rec.Body.String())
	}

	for _, path := range []string{"/readyz", "/readyz/active"} {
		rec = httptest.NewRecorder()
		hActive.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("active %s = %d, want 204", path, rec.Code)
		}
	}

	// Drain worker -> both /readyz and /readyz/active return 503 again.
	drainReq := httptest.NewRequest(http.MethodPost, "/managed/drain", strings.NewReader(`{"owner":"pod-a","epoch":1}`))
	drainReq.Header.Set("Authorization", "Bearer "+string(token))
	rec = httptest.NewRecorder()
	hActive.ServeHTTP(rec, drainReq)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("drain = %d, want 204", rec.Code)
	}
	for _, path := range []string{"/readyz", "/readyz/active"} {
		rec = httptest.NewRecorder()
		hActive.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("drained %s = %d, want 503", path, rec.Code)
		}
	}
}

func TestPluggableCredentialResolverAndScopedToolGateway(t *testing.T) {
	var seenToolAuth, seenIdemp, seenScopeUser string
	toolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenToolAuth = r.Header.Get("Authorization")
		seenIdemp = r.Header.Get("Idempotency-Key")
		var body struct {
			Scope toolgateway.ExecutionScope `json:"scope"`
			Call  toolgateway.Call           `json:"call"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		seenScopeUser = body.Scope.UserID
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":"tool-ok"}`))
	}))
	defer toolSrv.Close()

	credSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "beesuh-client" || p != "secret-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		var req struct {
			Kind string `json:"kind"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		if req.Kind == "provider" {
			_ = json.NewEncoder(w).Encode(map[string]string{
				"bearer_token": "provider-key-xyz",
				"account_id":   "acct-1",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"bearer_token":  "tool-tok-999",
			"account_id":    "tool-acct-1",
			"tool_endpoint": toolSrv.URL,
		})
	}))
	defer credSrv.Close()

	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret")
	_ = os.WriteFile(secretPath, []byte("secret-123\n"), 0o600)
	cfgPath := filepath.Join(dir, "service.json")
	rawCfg, _ := json.Marshal(map[string]any{
		"issuer":                  credSrv.URL,
		"introspection_url":       credSrv.URL + "/introspect",
		"userinfo_url":            credSrv.URL + "/userinfo",
		"credential_resolver_url": credSrv.URL + "/resolve",
		"tool_gateways": map[string]any{
			"ext": map[string]any{
				"tools": []map[string]any{
					{"name": "lookup_record", "mode": "query"},
				},
			},
		},
		"client_id":          "beesuh-client",
		"client_secret_file": secretPath,
		"audience":           "beesuh-api",
		"required_scopes":    []string{"openid"},
	})
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)

	svc, err := loadService(cfgPath)
	if err != nil {
		t.Fatalf("loadService: %v", err)
	}
	opts := beesuh.Options{
		Native: &beesuh.NativeOptions{
			Providers:       map[string]model.Config{"default": {BaseURL: "https://api.example.invalid/v1", Model: "m"}},
			DefaultProvider: "default",
		},
	}
	if err := svc.configure(&opts); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if gw, ok := opts.Native.ToolGateways["ext"]; !ok || !gw.RequireScope || gw.Executor != nil || len(gw.Tools) != 1 {
		t.Fatalf("unexpected ToolGateways config: %+v", opts.Native.ToolGateways)
	}

	// Resolve provider credential.
	provCred, err := opts.ResolveCredential(context.Background(), beesuh.Connection{
		ID: "c-prov", UserID: "u1", WorkspaceID: "w1", Kind: "provider", TargetID: "default", CredentialRef: "ref-1", Generation: 1,
	})
	if err != nil || provCred.HTTPClient == nil || provCred.AccountID != "acct-1" {
		t.Fatalf("provider ResolveCredential = (%+v, %v)", provCred, err)
	}

	// Resolve tool_gateway credential and execute scoped call.
	toolCred, err := opts.ResolveCredential(context.Background(), beesuh.Connection{
		ID: "c-tool", UserID: "u1", WorkspaceID: "w1", Kind: "tool_gateway", TargetID: "ext", CredentialRef: "ref-2", Generation: 1,
	})
	if err != nil || toolCred.ToolExecutor == nil {
		t.Fatalf("tool_gateway ResolveCredential = (%+v, %v)", toolCred, err)
	}
	// Without ExecutionScope, executor must fail closed.
	if _, err := toolCred.ToolExecutor.Execute(context.Background(), toolgateway.Call{WorkspaceID: "w1", ToolName: "lookup_record", Arguments: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("expected fail-closed error when ExecutionScope is missing")
	}
	scopedCtx := toolgateway.WithExecutionScope(context.Background(), toolgateway.ExecutionScope{
		UserID: "u1", WorkspaceID: "w1", ConnectionID: "c-tool",
	})
	out, err := toolCred.ToolExecutor.Execute(scopedCtx, toolgateway.Call{
		WorkspaceID: "w1", ToolName: "lookup_record", Arguments: json.RawMessage(`{"id":"42"}`), IdempotencyKey: "idemp-1",
	})
	if err != nil || string(out) != `{"result":"tool-ok"}` {
		t.Fatalf("tool Execute = (%s, %v)", string(out), err)
	}
	if seenToolAuth != "Bearer tool-tok-999" || seenIdemp != "idemp-1" || seenScopeUser != "u1" {
		t.Fatalf("unexpected downstream tool headers/scope: auth=%q idemp=%q user=%q", seenToolAuth, seenIdemp, seenScopeUser)
	}
}

func TestOutcomeWebhookDelivery(t *testing.T) {
	var seenIdemp, seenUser string
	var received beesuh.Outcome
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != "beesuh-client" || p != "secret-123" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		seenUser = u
		seenIdemp = r.Header.Get("Idempotency-Key")
		_ = json.NewDecoder(r.Body).Decode(&received)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer hookSrv.Close()

	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret")
	_ = os.WriteFile(secretPath, []byte("secret-123\n"), 0o600)
	cfgPath := filepath.Join(dir, "service.json")
	rawCfg, _ := json.Marshal(map[string]any{
		"issuer":              hookSrv.URL,
		"introspection_url":   hookSrv.URL + "/introspect",
		"userinfo_url":        hookSrv.URL + "/userinfo",
		"outcome_webhook_url": hookSrv.URL + "/outcomes",
		"client_id":           "beesuh-client",
		"client_secret_file":  secretPath,
		"audience":            "beesuh-api",
		"required_scopes":     []string{"openid"},
	})
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)

	svc, err := loadService(cfgPath)
	if err != nil {
		t.Fatalf("loadService: %v", err)
	}
	opts := beesuh.Options{
		Native: &beesuh.NativeOptions{
			Providers:       map[string]model.Config{"default": {BaseURL: "https://api.example.invalid/v1", Model: "m"}},
			DefaultProvider: "default",
		},
	}
	if err := svc.configure(&opts); err != nil {
		t.Fatalf("configure: %v", err)
	}
	if opts.OnOutcome == nil {
		t.Fatal("expected OnOutcome to be wired when outcome_webhook_url is set")
	}
	opts.OnOutcome(context.Background(), beesuh.Outcome{
		WorkspaceID:     "ws-1",
		AgentID:         "watcher",
		TargetKey:       "doc:1",
		RequestID:       "evt_1",
		State:           "awaiting_approval",
		PendingApproval: &beesuh.ToolApproval{CallID: "call-1"},
	})
	if seenUser != "beesuh-client" || seenIdemp != "ws-1:evt_1:awaiting_approval:call-1" || received.TargetKey != "doc:1" {
		t.Fatalf("unexpected awaiting_approval webhook delivery: user=%q idemp=%q out=%+v", seenUser, seenIdemp, received)
	}
	opts.OnOutcome(context.Background(), beesuh.Outcome{
		WorkspaceID: "ws-1",
		AgentID:     "watcher",
		TargetKey:   "doc:1",
		RequestID:   "evt_1",
		State:       "succeeded",
	})
	if seenUser != "beesuh-client" || seenIdemp != "ws-1:evt_1:succeeded" || received.TargetKey != "doc:1" {
		t.Fatalf("unexpected terminal webhook delivery: user=%q idemp=%q out=%+v", seenUser, seenIdemp, received)
	}
}

func TestChatroomHTTPAdapterTurnsSinkAndBodyLoader(t *testing.T) {
	var sinkReceived []byte
	var sinkAuth, sinkEncoding string
	chatBackend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sink":
			sinkAuth = r.Header.Get("Authorization")
			sinkEncoding = r.Header.Get("Content-Encoding")
			var reader io.Reader = r.Body
			if sinkEncoding == "zstd" {
				dec, err := zstd.NewReader(r.Body)
				if err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				defer dec.Close()
				reader = dec
			}
			sinkReceived, _ = io.ReadAll(reader)
			w.WriteHeader(http.StatusCreated)
		case "/body":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"body": "full hydrated prompt text"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer chatBackend.Close()

	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"adapter reply ok"}}]}`))
	}))
	defer modelSrv.Close()

	rt, err := beesuh.Open(context.Background(), beesuh.Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-chatroom-adapter",
		MaxConcurrent: 1,
		Native: &beesuh.NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	dir := t.TempDir()
	inboundTok := strings.Repeat("i", 40)
	outboundTok := "outbound-tok-abc"
	inFile := filepath.Join(dir, "in.tok")
	outFile := filepath.Join(dir, "out.tok")
	_ = os.WriteFile(inFile, []byte(inboundTok+"\n"), 0o600)
	_ = os.WriteFile(outFile, []byte(outboundTok+"\n"), 0o600)

	cfgPath := filepath.Join(dir, "chatroom.json")
	cfgRaw, _ := json.Marshal(map[string]any{
		"bridge":             map[string]any{"reply_max_bytes": 4000},
		"sink_url":           chatBackend.URL + "/sink",
		"body_loader_url":    chatBackend.URL + "/body",
		"bearer_token_file":  outFile,
		"inbound_token_file": inFile,
		"compress_outbound":  true,
	})
	_ = os.WriteFile(cfgPath, cfgRaw, 0o600)

	cfg, err := loadChatroomAdapterConfig(cfgPath)
	if err != nil {
		t.Fatalf("loadChatroomAdapterConfig: %v", err)
	}
	h, err := cfg.handler(rt, nil)
	if err != nil {
		t.Fatalf("handler: %v", err)
	}

	turnBody, _ := json.Marshal(chatroom.RoomTurn{
		WorkspaceID:   "ws1",
		RoomID:        "room-1",
		Scope:         chatroom.ScopeInternalOpen,
		TurnID:        "turn-1",
		MessageID:     "msg-1",
		SenderUserID:  "alice",
		Text:          "preview...",
		BodyTruncated: true,
	})

	// Unauthenticated request rejected.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/chatroom/turns", bytes.NewReader(turnBody)))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth turn = %d, want 401", rec.Code)
	}

	// Authenticated truncated turn hydrates, runs, and posts zstd-compressed reply to sink.
	req := httptest.NewRequest(http.MethodPost, "/v1/chatroom/turns", bytes.NewReader(turnBody))
	req.Header.Set("Authorization", "Bearer "+inboundTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("auth turn = %d (%s), want 200", rec.Code, rec.Body.String())
	}
	if sinkAuth != "Bearer "+outboundTok || sinkEncoding != "zstd" || !bytes.Contains(sinkReceived, []byte("adapter reply ok")) {
		t.Fatalf("unexpected sink delivery: auth=%q enc=%q body=%s", sinkAuth, sinkEncoding, string(sinkReceived))
	}

	// Room closed endpoint returns 204.
	closeReq := httptest.NewRequest(http.MethodPost, "/v1/chatroom/closed", strings.NewReader(`{"workspace_id":"ws1","active_request_ids":["nonexistent"]}`))
	closeReq.Header.Set("Authorization", "Bearer "+inboundTok)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, closeReq)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("room closed = %d, want 204", rec.Code)
	}
}

func TestServiceCredentialResolverCodexOAuth(t *testing.T) {
	calls := 0
	var seenRefreshReason string
	resolver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			RefreshReason string `json:"refresh_reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		seenRefreshReason = body.RefreshReason
		w.Header().Set("Content-Type", "application/json")
		tok := "access-v1"
		if calls > 1 {
			tok = "access-v2"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"auth_kind":          "codex_oauth",
			"codex_access_token": tok,
			"account_id":         "acct-42",
			"plan_type":          "pro",
		})
	}))
	defer resolver.Close()

	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret")
	_ = os.WriteFile(secretPath, []byte("secret-xyz\n"), 0o600)
	cfgPath := filepath.Join(dir, "service.json")
	rawCfg, _ := json.Marshal(map[string]any{
		"issuer":                  resolver.URL,
		"introspection_url":       resolver.URL + "/introspect",
		"userinfo_url":            resolver.URL + "/userinfo",
		"credential_resolver_url": resolver.URL + "/resolve",
		"client_id":               "beesuh-client",
		"client_secret_file":      secretPath,
		"audience":                "beesuh-api",
		"required_scopes":         []string{"openid"},
	})
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)

	svc, err := loadService(cfgPath)
	if err != nil {
		t.Fatalf("loadService: %v", err)
	}
	cred, err := svc.resolveCredential(context.Background(), beesuh.Connection{
		ID: "conn-1", UserID: "u1", WorkspaceID: "ws1", Kind: "provider", TargetID: "codex", CredentialRef: "ref-1",
	})
	if err != nil || cred.CodexAuth == nil || cred.HTTPClient != nil || cred.AccountID != "acct-42" {
		t.Fatalf("resolveCredential = (%+v, %v)", cred, err)
	}
	t1, err := cred.CodexAuth(context.Background(), model.CodexAuthRequest{Reason: "initial", PreviousAccountID: "acct-42"})
	if err != nil || t1.AccessToken != "access-v1" || t1.PlanType != "pro" || calls != 1 {
		t.Fatalf("initial CodexAuth = (%+v, %v, calls=%d)", t1, err, calls)
	}
	t2, err := cred.CodexAuth(context.Background(), model.CodexAuthRequest{Reason: "unauthorized", PreviousAccountID: "acct-42"})
	if err != nil || t2.AccessToken != "access-v2" || seenRefreshReason != "unauthorized" || calls != 2 {
		t.Fatalf("refresh CodexAuth = (%+v, %v, reason=%q, calls=%d)", t2, err, seenRefreshReason, calls)
	}
}

func TestServiceMultipleAudiencesAndM2MEventIngest(t *testing.T) {
	var userInfoHits int
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/introspect":
			_ = r.ParseForm()
			tok := r.FormValue("token")
			exp := time.Now().Add(time.Hour).Unix()
			switch tok {
			case "web-token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"active": true, "sub": "alice", "aud": "https://gw.example",
					"scope": "openid profile", "exp": exp, "token_type": "Bearer",
				})
			case "mcp-token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"active": true, "sub": "alice", "aud": []string{"https://gw.example/mcp"},
					"scope": "openid profile", "exp": exp, "token_type": "Bearer",
				})
			case "bad-aud-token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"active": true, "sub": "alice", "aud": "https://other.example",
					"scope": "openid profile", "exp": exp, "token_type": "Bearer",
				})
			case "m2m-router-token", "m2m-delegated-token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"active": true, "client_id": "event-router", "aud": "https://gw.example",
					"scope": "beesuh.events.ingest", "exp": exp, "token_type": "Bearer",
				})
			case "m2m-unlisted-token":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"active": true, "client_id": "rogue-client", "aud": "https://gw.example",
					"scope": "beesuh.events.ingest", "exp": exp, "token_type": "Bearer",
				})
			default:
				_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
			}
		case "/userinfo":
			userInfoHits++
			_ = json.NewEncoder(w).Encode(map[string]any{"sub": "alice"})
		case "/delegated":
			_ = r.ParseForm()
			if strings.HasPrefix(r.FormValue("user_id"), "m2m_") {
				_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "m2m-delegated-token", "token_type": "Bearer"})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "web-token", "token_type": "Bearer"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()

	dir := t.TempDir()
	secretPath := filepath.Join(dir, "secret")
	_ = os.WriteFile(secretPath, []byte("secret-123\n"), 0o600)
	cfgPath := filepath.Join(dir, "service.json")
	rawCfg, _ := json.Marshal(map[string]any{
		"issuer":             oauthSrv.URL,
		"introspection_url":  oauthSrv.URL + "/introspect",
		"userinfo_url":       oauthSrv.URL + "/userinfo",
		"delegated_auth_url": oauthSrv.URL + "/delegated",
		"client_id":          "beesuh-client",
		"client_secret_file": secretPath,
		"audiences":          []string{"https://gw.example", "https://gw.example/mcp"},
		"required_scopes":    []string{"openid"},
		"event_ingest": map[string]any{
			"allowed_client_ids": []string{"event-router"},
			"required_scopes":    []string{"beesuh.events.ingest"},
		},
	})
	_ = os.WriteFile(cfgPath, rawCfg, 0o600)

	svc, err := loadService(cfgPath)
	if err != nil {
		t.Fatalf("loadService: %v", err)
	}

	// #29: Both web and MCP audiences succeed; unknown audience fails.
	for _, tok := range []string{"web-token", "mcp-token"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/connections", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		p, err := svc.authenticate(req)
		if err != nil || p.UserID == "" {
			t.Fatalf("authenticate(%s) = (%+v, %v)", tok, p, err)
		}
	}
	badReq := httptest.NewRequest(http.MethodGet, "/v1/connections", nil)
	badReq.Header.Set("Authorization", "Bearer bad-aud-token")
	if _, err := svc.authenticate(badReq); !errors.Is(err, beesuh.ErrUnauthenticated) {
		t.Fatalf("bad audience err = %v, want ErrUnauthenticated", err)
	}

	// #33: M2M token is rejected on interactive endpoints, accepted on POST /v1/events.
	chatReq := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(`{}`))
	chatReq.Header.Set("Authorization", "Bearer m2m-router-token")
	if _, err := svc.authenticate(chatReq); !errors.Is(err, beesuh.ErrUnauthenticated) {
		t.Fatalf("M2M on /v1/chat err = %v, want ErrUnauthenticated", err)
	}

	unlistedReq := httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader(`{"workspace_id":"ws_123","event_id":"e1"}`))
	unlistedReq.Header.Set("Authorization", "Bearer m2m-unlisted-token")
	if _, err := svc.authenticate(unlistedReq); !errors.Is(err, beesuh.ErrUnauthenticated) {
		t.Fatalf("unlisted M2M on /v1/events err = %v, want ErrUnauthenticated", err)
	}

	// End-to-end POST /v1/events through httpapi.NewAuthenticated with M2M token + causation attempt_id/depth.
	rt, err := beesuh.Open(context.Background(), beesuh.Options{
		DataDir:       filepath.Join(dir, "data"),
		BackendID:     "m2m-test",
		MaxConcurrent: 2,
		Native: &beesuh.NativeOptions{
			Providers:       map[string]model.Config{"default": {BaseURL: oauthSrv.URL + "/v1", Model: "m"}},
			DefaultProvider: "default",
			AgentProfiles: map[string]beesuh.AgentProfile{
				"doc-watcher": {AgentID: "doc-watcher"},
			},
		},
		RequireIdentity: true,
		Authorize:       svc.authorize,
		PrepareAsync:    svc.prepareAsync,
		ResolveCredential: func(context.Context, beesuh.Connection) (beesuh.Credential, error) {
			return beesuh.Credential{HTTPClient: oauthSrv.Client(), AccountID: "acct-default"}, nil
		},
	})
	if err != nil {
		t.Fatalf("beesuh.Open: %v", err)
	}
	defer rt.Close()

	h, err := httpapi.NewAuthenticated(rt, svc.authenticate)
	if err != nil {
		t.Fatalf("httpapi.NewAuthenticated: %v", err)
	}
	m2mPrincipal := beesuh.Principal{
		UserID:          serviceM2MUserID(oauthSrv.URL, "event-router"),
		WorkspaceID:     "ws_123",
		AgentInstanceID: "doc-watcher",
	}
	m2mCtx := beesuh.WithPrincipal(context.WithValue(context.WithValue(context.Background(), serviceAccessKey{}, "m2m-router-token"), serviceAuthModeKey{}, serviceAuthModeM2MEventIngest), m2mPrincipal)
	if err := rt.RegisterConnection(m2mCtx, beesuh.Connection{
		ID:            "conn-default",
		UserID:        m2mPrincipal.UserID,
		WorkspaceID:   "ws_123",
		Kind:          "provider",
		TargetID:      "default",
		CredentialRef: "ref-default",
		State:         "ready",
	}); err != nil {
		t.Fatalf("RegisterConnection: %v", err)
	}
	beforeUI := userInfoHits
	evtBody := `{
		"workspace_id":"ws_123",
		"event_id":"evt-m2m-1",
		"event_type":"doc.updated",
		"agent_id":"doc-watcher",
		"target_key":"doc:42",
		"connection_id":"conn-default",
		"causation":{"source":"operable-events","event_id":"parent-1","attempt_id":"att-1","depth":1}
	}`
	evtReq := httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader(evtBody))
	evtReq.Header.Set("Authorization", "Bearer m2m-router-token")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, evtReq)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("M2M POST /v1/events = %d (%s), want 202", rec.Code, rec.Body.String())
	}
	if userInfoHits != beforeUI {
		t.Fatalf("expected 0 UserInfo hits for M2M event ingest, got %d", userInfoHits-beforeUI)
	}
}
