package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func TestHTTPChatAgentIDAttachmentsAndApprovalsFlow(t *testing.T) {
	var seenSystem string
	var executed atomic.Int32

	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 {
			seenSystem = req.Messages[0].Content
		}
		last := req.Messages[len(req.Messages)-1]
		w.Header().Set("Content-Type", "application/json")
		if last.Role == "user" && strings.Contains(last.Content, "publish") {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_pub_1","type":"function","function":{"name":"publish_doc","arguments":"{\"id\":\"doc-1\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"published ok"}}]}`))
	}))
	defer modelSrv.Close()

	rt, err := beesuh.Open(context.Background(), beesuh.Options{
		DataDir:       t.TempDir(),
		BackendID:     "http-approvals",
		MaxConcurrent: 1,
		MaxWaiting:    1,
		Timeout:       5 * time.Second,
		Native: &beesuh.NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL + "/v1", Model: "test"},
			AgentProfiles: map[string]beesuh.AgentProfile{
				"editor": {AgentID: "editor", System: "EDITOR_PROFILE"},
			},
			ToolGateway: &toolgateway.Config{
				Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
					executed.Add(1)
					return json.RawMessage(`{"ok":true}`), nil
				}),
				Tools: []toolgateway.ToolSpec{
					{Name: "publish_doc", Mode: toolgateway.ModeMutation, RequireApproval: true},
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	h, err := New(rt, "secret")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()

	sha := strings.Repeat("cd", 32)
	body, _ := json.Marshal(map[string]any{
		"workspace_id": "work",
		"session_key":  "room-1",
		"request_id":   "req-pub-1",
		"agent_id":     "editor",
		"message":      "publish now",
		"attachments":  []map[string]any{{"uri": "blob://work/doc_1", "sha256": sha, "media_type": "application/pdf", "size_bytes": 1024}},
	})

	// 1) Initial chat pauses with 202 awaiting_approval.
	resp := chat(t, srv.URL, "secret", string(body))
	if resp.status != http.StatusAccepted {
		t.Fatalf("chat status = %d: %s", resp.status, resp.body)
	}
	if !strings.Contains(seenSystem, "EDITOR_PROFILE") || !strings.Contains(seenSystem, "blob://work/doc_1") {
		t.Fatalf("system missing profile or attachment: %q", seenSystem)
	}
	if executed.Load() != 0 {
		t.Fatalf("executed before approval: %d", executed.Load())
	}

	// 2) GET /v1/approvals lists the pending approval.
	listResp := api(t, http.MethodGet, srv.URL+"/v1/approvals?workspace_id=work", "secret", "")
	if listResp.status != http.StatusOK {
		t.Fatalf("list approvals = %d: %s", listResp.status, listResp.body)
	}
	var approvals []beesuh.ToolApproval
	if err := json.Unmarshal(listResp.body, &approvals); err != nil || len(approvals) != 1 || approvals[0].CallID != "call_pub_1" {
		t.Fatalf("approvals = %+v err=%v", approvals, err)
	}

	// 3) POST /v1/approvals/call_pub_1/decide approves with exact args_sha256.
	decideBody, _ := json.Marshal(map[string]any{
		"workspace_id": "work",
		"request_id":   "req-pub-1",
		"args_sha256":  approvals[0].ArgsSHA256,
		"approver":     "lead-1",
		"approve":      true,
	})
	decResp := api(t, http.MethodPost, srv.URL+"/v1/approvals/call_pub_1/decide", "secret", string(decideBody))
	if decResp.status != http.StatusOK || !strings.Contains(string(decResp.body), `"status":"approved"`) {
		t.Fatalf("decide = %d: %s", decResp.status, decResp.body)
	}

	// 4) Re-sending the same request_id executes the mutation and returns 200 OK.
	resumed := chat(t, srv.URL, "secret", string(body))
	if resumed.status != http.StatusOK || !strings.Contains(string(resumed.body), "published ok") {
		t.Fatalf("resumed = %d: %s", resumed.status, resumed.body)
	}
	if executed.Load() != 1 {
		t.Fatalf("executed = %d, want 1", executed.Load())
	}
}
