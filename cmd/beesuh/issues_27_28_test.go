package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/chatroom"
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
