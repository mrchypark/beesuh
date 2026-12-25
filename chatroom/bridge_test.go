package chatroom

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

type captureSink struct {
	replies []TurnReply
}

func (s *captureSink) PostReply(_ context.Context, _, _, _, _ string, reply TurnReply) error {
	s.replies = append(s.replies, reply)
	return nil
}

func TestBridgeScopePolicyMentionRoutingEpochAndAttachments(t *testing.T) {
	var seenSystem string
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
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"한글 응답 테스트입니다"}}]}`))
	}))
	defer modelSrv.Close()

	rt, err := beesuh.Open(context.Background(), beesuh.Options{
		DataDir:       t.TempDir(),
		BackendID:     "test",
		MaxConcurrent: 2,
		Native: &beesuh.NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
			AgentProfiles: map[string]beesuh.AgentProfile{
				"assistant": {AgentID: "assistant", System: "DEFAULT_ASSISTANT"},
				"analyst":   {AgentID: "analyst", System: "ANALYST_PROFILE"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rt.Close()

	sink := &captureSink{}
	bridge, err := NewBridge(rt, Config{
		DefaultAgentID: "assistant",
		MentionRouting: true,
		ReplyMaxBytes:  16,
	}, sink)
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	// External scope blocked by default (fail-closed).
	_, err = bridge.HandleTurn(context.Background(), RoomTurn{
		WorkspaceID:  "ws1",
		RoomID:       "r1",
		Scope:        ScopeExternal,
		TurnID:       "t-ext",
		SenderUserID: "guest-1",
		Text:         "hello",
	})
	if !errors.Is(err, beesuh.ErrForbidden) {
		t.Fatalf("expected ErrForbidden for external room, got %v", err)
	}

	// Internal room with @analyst mention routing + ArtifactRef attachment + UTF-8 truncation.
	ref := beesuh.ArtifactRef{
		URI:       "blob://ws1/asset_123",
		SHA256:    strings.Repeat("ab", 32),
		MediaType: "application/pdf",
		SizeBytes: 2048,
	}
	reply, err := bridge.HandleTurn(context.Background(), RoomTurn{
		WorkspaceID:  "ws1",
		RoomID:       "r1",
		SessionEpoch: 2,
		Scope:        ScopeInternalOpen,
		TurnID:       "t-1",
		SenderUserID: "alice",
		SenderName:   "Alice",
		Text:         "@analyst summarize this",
		Attachments:  []beesuh.ArtifactRef{ref},
	})
	if err != nil || reply.State != "succeeded" || reply.AgentID != "analyst" {
		t.Fatalf("HandleTurn: reply=%+v err=%v", reply, err)
	}
	if !strings.Contains(seenSystem, "ANALYST_PROFILE") || !strings.Contains(seenSystem, "blob://ws1/asset_123") {
		t.Fatalf("system prompt missing profile or attachment: %q", seenSystem)
	}
	if len(reply.ReplyText) > 16 || len(reply.ReplyText) == 0 {
		t.Fatalf("reply truncation failed: len=%d text=%q", len(reply.ReplyText), reply.ReplyText)
	}
	if len(sink.replies) != 1 {
		t.Fatalf("sink replies = %d, want 1", len(sink.replies))
	}
}

func TestBridgeSharedRoomMemoryAndHITLApproval(t *testing.T) {
	var executed atomic.Int32
	exec := toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
		executed.Add(1)
		return json.RawMessage(`{"ok":true}`), nil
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
		if last.Role == "user" && strings.Contains(last.Content, "publish") {
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_pub","type":"function","function":{"name":"room_publish","arguments":"{\"title\":\"Q4\"}"}}]}}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"published"}}]}`))
	}))
	defer modelSrv.Close()

	rt, err := beesuh.Open(context.Background(), beesuh.Options{
		DataDir:       t.TempDir(),
		BackendID:     "test",
		MaxConcurrent: 1,
		Native: &beesuh.NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
			ToolGateway: &toolgateway.Config{
				Executor: exec,
				Tools: []toolgateway.ToolSpec{
					{Name: "room_publish", Mode: toolgateway.ModeMutation, RequireApproval: true},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer rt.Close()

	sink := &captureSink{}
	bridge, err := NewBridge(rt, Config{SharedRoomMemory: true}, sink)
	if err != nil {
		t.Fatalf("NewBridge: %v", err)
	}

	turn := RoomTurn{
		WorkspaceID:  "ws1",
		RoomID:       "r-team",
		Scope:        ScopeInternalPrivate,
		TurnID:       "turn-pub-1",
		SenderUserID: "alice",
		Text:         "publish report",
	}
	reply, err := bridge.HandleTurn(context.Background(), turn)
	if err != nil || reply.State != "awaiting_approval" || reply.Approval == nil {
		t.Fatalf("expected awaiting_approval reply, got %+v err=%v", reply, err)
	}
	if executed.Load() != 0 {
		t.Fatalf("tool executed before approval: %d", executed.Load())
	}

	if _, err := rt.DecideToolApproval(context.Background(), "ws1", turn.TurnID, reply.Approval.CallID, reply.Approval.ArgsSHA256, "lead-bob", true); err != nil {
		t.Fatalf("DecideToolApproval: %v", err)
	}

	reply, err = bridge.HandleTurn(context.Background(), turn)
	if err != nil || reply.State != "succeeded" || reply.ReplyText != "published" {
		t.Fatalf("resumed turn failed: %+v err=%v", reply, err)
	}
	if executed.Load() != 1 {
		t.Fatalf("executed = %d, want 1", executed.Load())
	}
}
