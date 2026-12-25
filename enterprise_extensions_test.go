package beesuh

import (
	"context"
	"encoding/json"
	"errors"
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

func TestArtifactRefValidationAndCacheKey(t *testing.T) {
	validSHA := strings.Repeat("a1", 32)
	ref := ArtifactRef{
		URI:       "artifact://org1/bundles/ingestor/v1",
		SHA256:    validSHA,
		MediaType: "application/tar+gzip",
		SizeBytes: 4096,
	}
	if err := ref.Validate(); err != nil {
		t.Fatalf("valid ArtifactRef failed: %v", err)
	}
	if got, want := ref.CacheKey(), ref.URI+"#"+validSHA; got != want {
		t.Fatalf("CacheKey() = %q, want %q", got, want)
	}

	cases := []ArtifactRef{
		{URI: "not-a-uri", SHA256: validSHA},
		{URI: "BAD://org1/ok", SHA256: validSHA},
		{URI: "artifact://org1/../escape", SHA256: validSHA},
		{URI: "artifact://org1/ok", SHA256: "short"},
		{URI: "artifact://org1/ok", SHA256: strings.Repeat("G", 64)},
		{URI: "artifact://org1/ok", SHA256: validSHA, SizeBytes: -1},
	}
	for i, tc := range cases {
		if err := tc.Validate(); err == nil {
			t.Fatalf("case %d (%+v): expected validation error", i, tc)
		}
	}
}

func TestToolGatewayQueryVsMutationFencing(t *testing.T) {
	var queryHits, mutationHits atomic.Int32
	var failQuery atomic.Bool

	exec := toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
		switch call.ToolName {
		case "records_get_schema":
			queryHits.Add(1)
			if failQuery.Load() {
				return nil, errors.New("temporary query failure")
			}
			return json.RawMessage(`{"schema":"v1"}`), nil
		case "records_upsert":
			mutationHits.Add(1)
			if call.IdempotencyKey == "" {
				return nil, errors.New("missing idempotency key")
			}
			return json.RawMessage(`{"execution_id":"exec_1"}`), nil
		default:
			return nil, errors.New("unknown tool")
		}
	})

	var modelTurn atomic.Int32
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		turn := modelTurn.Add(1)
		switch turn {
		case 1:
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_q1","type":"function","function":{"name":"records_get_schema","arguments":"{\"table\":\"deals\"}"}}]}}]}`))
		case 2:
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"query ok"}}]}`))
		case 3:
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_q2","type":"function","function":{"name":"records_get_schema","arguments":"{\"table\":\"deals\"}"}}]}}]}`))
		case 4:
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"handled query failure"}}]}`))
		case 5:
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_m1","type":"function","function":{"name":"records_upsert","arguments":"{\"id\":\"d1\"}"}}]}}]}`))
		default:
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"mutation ok"}}]}`))
		}
	}))
	defer modelSrv.Close()

	r, err := Open(context.Background(), Options{
		DataDir:       t.TempDir(),
		BackendID:     "test",
		MaxConcurrent: 2,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
			ToolGateway: &toolgateway.Config{
				Executor: exec,
				Tools: []toolgateway.ToolSpec{
					{
						Name:        "records_get_schema",
						Mode:        toolgateway.ModeQuery,
						Description: "Fetch schema",
						InputSchema: json.RawMessage(`{"type":"object","properties":{"table":{"type":"string"}},"required":["table"]}`),
					},
					{
						Name:        "records_upsert",
						Mode:        toolgateway.ModeMutation,
						Description: "Upsert record",
						InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"}},"required":["id"]}`),
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()

	res, err := r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "s1", RequestID: "r1", Prompt: Prompt{Text: "check schema"}})
	if err != nil || res.State != "succeeded" {
		t.Fatalf("run 1: res=%+v err=%v", res, err)
	}
	if queryHits.Load() != 1 || mutationHits.Load() != 0 {
		t.Fatalf("hits after query: query=%d mutation=%d", queryHits.Load(), mutationHits.Load())
	}

	failQuery.Store(true)
	res, err = r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "s1", RequestID: "r2", Prompt: Prompt{Text: "check schema again"}})
	if err != nil || res.State != "succeeded" {
		t.Fatalf("run 2: res=%+v err=%v", res, err)
	}
	rows, err := r.query(context.Background(), `SELECT effect_key FROM uncertain_effects WHERE workspace=? AND disposition='pending'`, "ws1")
	if err != nil || len(rows) != 0 {
		t.Fatalf("query failure must not fence workspace: rows=%+v err=%v", rows, err)
	}

	res, err = r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "s1", RequestID: "r3", Prompt: Prompt{Text: "upsert"}})
	if err != nil || res.State != "succeeded" {
		t.Fatalf("run 3: res=%+v err=%v", res, err)
	}
	if mutationHits.Load() != 1 {
		t.Fatalf("mutationHits = %d, want 1", mutationHits.Load())
	}
}

func TestAgentProfileRegistryAllowedToolsAndRollForward(t *testing.T) {
	var seenSystem string
	var seenTools []string
	var callForbidden atomic.Bool

	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
			Tools []struct {
				Function struct {
					Name string `json:"name"`
				} `json:"function"`
			} `json:"tools"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 {
			seenSystem = req.Messages[0].Content
		}
		seenTools = nil
		for _, tool := range req.Tools {
			seenTools = append(seenTools, tool.Function.Name)
		}
		w.Header().Set("Content-Type", "application/json")
		if callForbidden.Load() {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_mem","type":"function","function":{"name":"memory_save","arguments":"{\"name\":\"k\",\"content\":\"v\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"done"}}]}`))
	}))
	defer modelSrv.Close()

	v1Ref := &ArtifactRef{URI: "artifact://org1/bundles/ingestor/v1", SHA256: strings.Repeat("11", 32)}
	v2Ref := &ArtifactRef{URI: "artifact://org1/bundles/ingestor/v2", SHA256: strings.Repeat("22", 32)}

	r, err := Open(context.Background(), Options{
		DataDir:       t.TempDir(),
		BackendID:     "test",
		MaxConcurrent: 2,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
			Memory:   true,
			AgentProfiles: map[string]AgentProfile{
				"ingestor": {
					AgentID:      "ingestor",
					Version:      "v1",
					BundleRef:    v1Ref,
					System:       "INGESTOR_V1_SYSTEM",
					Memory:       false,
					AllowedTools: []string{"memory_recall"},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()

	res, err := r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "sess1", RequestID: "req1", AgentID: "ingestor", Prompt: Prompt{Text: "hi"}})
	if err != nil || res.State != "succeeded" {
		t.Fatalf("run v1: res=%+v err=%v", res, err)
	}
	if !strings.Contains(seenSystem, "INGESTOR_V1_SYSTEM") {
		t.Fatalf("system prompt missing v1 text: %q", seenSystem)
	}
	if len(seenTools) != 1 || seenTools[0] != "memory_recall" {
		t.Fatalf("seenTools = %v, want [memory_recall]", seenTools)
	}

	callForbidden.Store(true)
	_, err = r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "sess1", RequestID: "req_forbid", AgentID: "ingestor", Prompt: Prompt{Text: "save"}})
	if !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden for disallowed tool, got %v", err)
	}
	callForbidden.Store(false)

	v1Digest, err := r.native.profileDigestFor("ingestor")
	if err != nil {
		t.Fatalf("profileDigestFor: %v", err)
	}

	if _, err := r.RegisterAgentProfile(AgentProfile{
		AgentID:      "ingestor",
		Version:      "v2-breaking",
		BundleRef:    v2Ref,
		System:       "INGESTOR_V2_SYSTEM",
		AllowedTools: []string{"memory_recall"},
	}); err != nil {
		t.Fatalf("RegisterAgentProfile breaking: %v", err)
	}
	if _, err := r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "sess1", RequestID: "req_conflict", AgentID: "ingestor", Prompt: Prompt{Text: "hi"}}); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict without CompatibleFrom, got %v", err)
	}

	if _, err := r.RegisterAgentProfile(AgentProfile{
		AgentID:        "ingestor",
		Version:        "v2",
		BundleRef:      v2Ref,
		System:         "INGESTOR_V2_SYSTEM",
		AllowedTools:   []string{"memory_recall"},
		CompatibleFrom: []string{v1Digest},
	}); err != nil {
		t.Fatalf("RegisterAgentProfile compatible: %v", err)
	}
	res, err = r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "sess1", RequestID: "req2", AgentID: "ingestor", Prompt: Prompt{Text: "continue"}})
	if err != nil || res.State != "succeeded" {
		t.Fatalf("run v2 roll-forward: res=%+v err=%v", res, err)
	}
	if !strings.Contains(seenSystem, "INGESTOR_V2_SYSTEM") {
		t.Fatalf("system prompt missing v2 text after roll-forward: %q", seenSystem)
	}
}

func TestHITLToolApprovalFlow(t *testing.T) {
	var emitCount atomic.Int32
	exec := toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
		emitCount.Add(1)
		return json.RawMessage(`{"execution_id":"exec_paid_1"}`), nil
	})

	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "user" && strings.Contains(last.Content, "pay") {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_pay_1","type":"function","function":{"name":"approve_payment","arguments":"{\"amount\":5000}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"completed"}}]}`))
	}))
	defer modelSrv.Close()

	r, err := Open(context.Background(), Options{
		DataDir:       t.TempDir(),
		BackendID:     "test",
		MaxConcurrent: 1,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
			ToolGateway: &toolgateway.Config{
				Executor: exec,
				Tools: []toolgateway.ToolSpec{
					{
						Name:            "approve_payment",
						Mode:            toolgateway.ModeMutation,
						InputSchema:     json.RawMessage(`{"type":"object","properties":{"amount":{"type":"number"}},"required":["amount"]}`),
						RequireApproval: true,
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()

	payReq := Request{WorkspaceID: "ws1", SessionKey: "s1", RequestID: "pay-1", Prompt: Prompt{Text: "pay invoice"}}
	res, err := r.Run(context.Background(), payReq)
	if !errors.Is(err, ErrAwaitingApproval) || res.State != "awaiting_approval" {
		t.Fatalf("expected awaiting_approval, got res=%+v err=%v", res, err)
	}
	if emitCount.Load() != 0 {
		t.Fatalf("executor ran before approval: %d", emitCount.Load())
	}

	otherRes, err := r.Run(context.Background(), Request{WorkspaceID: "ws1", SessionKey: "s2", RequestID: "other-1", Prompt: Prompt{Text: "hello"}})
	if err != nil || otherRes.State != "succeeded" {
		t.Fatalf("other run blocked while awaiting_approval: res=%+v err=%v", otherRes, err)
	}

	pending, err := r.ListPendingApprovals(context.Background(), "ws1")
	if err != nil || len(pending) != 1 || pending[0].CallID != "call_pay_1" || pending[0].ToolName != "approve_payment" {
		t.Fatalf("ListPendingApprovals = %+v err=%v", pending, err)
	}

	if _, err := r.DecideToolApproval(context.Background(), "ws1", "pay-1", "call_pay_1", strings.Repeat("00", 32), "mgr-1", true); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict for wrong args_sha256, got %v", err)
	}

	decided, err := r.DecideToolApproval(context.Background(), "ws1", "pay-1", "call_pay_1", pending[0].ArgsSHA256, "mgr-1", true)
	if err != nil || decided.Status != "approved" {
		t.Fatalf("DecideToolApproval approve: %+v err=%v", decided, err)
	}
	res, err = r.Run(context.Background(), payReq)
	if err != nil || res.State != "succeeded" {
		t.Fatalf("resumed run failed: res=%+v err=%v", res, err)
	}
	if emitCount.Load() != 1 {
		t.Fatalf("emitCount = %d, want 1", emitCount.Load())
	}

	rejectReq := Request{WorkspaceID: "ws1", SessionKey: "s1", RequestID: "pay-2", Prompt: Prompt{Text: "pay again"}}
	res, err = r.Run(context.Background(), rejectReq)
	if !errors.Is(err, ErrAwaitingApproval) {
		t.Fatalf("expected awaiting_approval for pay-2, got res=%+v err=%v", res, err)
	}
	pending, err = r.ListPendingApprovals(context.Background(), "ws1")
	if err != nil || len(pending) != 1 {
		t.Fatalf("pending for pay-2: %+v err=%v", pending, err)
	}
	if _, err := r.DecideToolApproval(context.Background(), "ws1", "pay-2", "call_pay_1", pending[0].ArgsSHA256, "mgr-1", false); err != nil {
		t.Fatalf("DecideToolApproval reject: %v", err)
	}
	replay, err := r.Run(context.Background(), rejectReq)
	if err != nil || replay.State != "cancelled" {
		t.Fatalf("rejected run replay: res=%+v err=%v", replay, err)
	}
	if emitCount.Load() != 1 {
		t.Fatalf("rejected run should not emit: emitCount=%d", emitCount.Load())
	}
}

func TestRoleAgentNamespaceSharedAcrossUsers(t *testing.T) {
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer modelSrv.Close()

	r, err := Open(context.Background(), Options{
		DataDir:         t.TempDir(),
		BackendID:       "test",
		MaxConcurrent:   2,
		RequireIdentity: true,
		Authorize:       func(context.Context, Principal) error { return nil },
		ResolveCredential: func(context.Context, Connection) (Credential, error) {
			return Credential{APIKey: "k"}, nil
		},
		Native: &NativeOptions{
			Providers: map[string]model.Config{
				"p1": {BaseURL: modelSrv.URL, Model: "m"},
			},
			DefaultProvider: "p1",
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()

	aliceRole := WithPrincipal(context.Background(), Principal{OrganizationID: "org1", UserID: "alice", WorkspaceID: "ws1", AgentInstanceID: "cs-lead-01"})
	bobRole := WithPrincipal(context.Background(), Principal{OrganizationID: "org1", UserID: "bob", WorkspaceID: "ws1", AgentInstanceID: "cs-lead-01"})
	alicePersonal := WithPrincipal(context.Background(), Principal{OrganizationID: "org1", UserID: "alice", WorkspaceID: "ws1"})

	nsAliceRole, err := r.scopedWorkspace(aliceRole, "ws1")
	if err != nil {
		t.Fatalf("scopedWorkspace aliceRole: %v", err)
	}
	nsBobRole, err := r.scopedWorkspace(bobRole, "ws1")
	if err != nil {
		t.Fatalf("scopedWorkspace bobRole: %v", err)
	}
	nsAlicePersonal, err := r.scopedWorkspace(alicePersonal, "ws1")
	if err != nil {
		t.Fatalf("scopedWorkspace alicePersonal: %v", err)
	}

	if !strings.HasPrefix(nsAliceRole, "role_") {
		t.Fatalf("expected role_ prefix, got %q", nsAliceRole)
	}
	if nsAliceRole != nsBobRole {
		t.Fatalf("expected shared role namespace for alice and bob: %q != %q", nsAliceRole, nsBobRole)
	}
	if nsAliceRole == nsAlicePersonal || !strings.HasPrefix(nsAlicePersonal, "user_") {
		t.Fatalf("personal namespace collided or lost user_ prefix: role=%q personal=%q", nsAliceRole, nsAlicePersonal)
	}
}

func TestParallelAgentLoopConcurrentDifferentSessionsSerialSameSession(t *testing.T) {
	started := make(chan string, 4)
	release := make(chan struct{})
	var mu sync.Mutex
	activeBySession := map[string]int{}
	maxConcurrentSeen := 0
	currentTotal := 0

	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		label := req.Messages[len(req.Messages)-1].Content

		mu.Lock()
		currentTotal++
		if currentTotal > maxConcurrentSeen {
			maxConcurrentSeen = currentTotal
		}
		sess := strings.SplitN(label, ":", 2)[0]
		activeBySession[sess]++
		if activeBySession[sess] > 1 {
			mu.Unlock()
			t.Errorf("same session %q ran concurrently!", sess)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		mu.Unlock()

		started <- label
		<-release

		mu.Lock()
		activeBySession[sess]--
		currentTotal--
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer modelSrv.Close()

	r, err := Open(context.Background(), Options{
		DataDir:       t.TempDir(),
		BackendID:     "test",
		MaxConcurrent: 2,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()

	if err := r.StartAgentWorker(context.Background()); err != nil {
		t.Fatalf("StartAgentWorker: %v", err)
	}

	for _, tc := range []struct{ sess, id, text string }{
		{"s1", "req-s1-1", "s1:first"},
		{"s1", "req-s1-2", "s1:second"},
		{"s2", "req-s2-1", "s2:first"},
	} {
		if _, err := r.Enqueue(context.Background(), Request{
			WorkspaceID: "ws1", SessionKey: tc.sess, RequestID: tc.id,
			Prompt: Prompt{Text: tc.text},
		}); err != nil {
			t.Fatalf("Enqueue %s: %v", tc.id, err)
		}
	}

	got := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case label := <-started:
			got[label] = true
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for parallel session dispatch; got=%v", got)
		}
	}
	if !got["s1:first"] || !got["s2:first"] {
		t.Fatalf("expected s1:first and s2:first in parallel, got %v", got)
	}

	close(release)
	select {
	case label := <-started:
		if label != "s1:second" {
			t.Fatalf("expected s1:second third, got %q", label)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for s1:second")
	}

	mu.Lock()
	peak := maxConcurrentSeen
	mu.Unlock()
	if peak < 2 {
		t.Fatalf("expected peak concurrency >= 2, got %d", peak)
	}
}
