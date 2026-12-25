package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func nativeOptions(dataDir, directory, baseURL string, gw *toolgateway.Config) Options {
	return Options{
		DataDir: dataDir, BackendID: "local", MaxConcurrent: 2, MaxWaiting: 2,
		Native: &NativeOptions{Provider: model.Config{BaseURL: baseURL + "/v1", Model: "test"}, ToolGateway: gw},
	}
}

func nativeOpen(t *testing.T, opts Options) *Runtime {
	t.Helper()
	r, err := Open(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func completion(w http.ResponseWriter, content, finish string, calls ...model.ToolCall) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": model.Message{Role: "assistant", Content: content, ToolCalls: calls}, "finish_reason": finish}}, "usage": map[string]int{"prompt_tokens": 1, "completion_tokens": 1, "total_tokens": 2}})
}

func TestNativePersistsHistoryToolJournalAndReplay(t *testing.T) {
	var models, mutations, queries atomic.Int32
	var effectKey string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Messages []model.Message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Fatal(err)
		}
		n := models.Add(1)
		switch n {
		case 1:
			completion(w, "", "tool_calls", model.ToolCall{ID: "emit", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{"version":"1"}`}})
		case 2:
			completion(w, "", "tool_calls", model.ToolCall{ID: "status", Type: "function", Function: model.FunctionCall{Name: "get_status", Arguments: `{"run_id":"run-1"}`}})
		case 3:
			completion(w, "done", "stop")
		case 4:
			found := false
			for _, message := range in.Messages {
				found = found || message.Content == "done"
			}
			if !found {
				t.Fatal("persisted history was not sent")
			}
			completion(w, "again", "stop")
		default:
			t.Fatalf("unexpected model call %d", n)
		}
	}))
	defer server.Close()
	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{
			{Name: "deploy", Mode: toolgateway.ModeMutation},
			{Name: "get_status", Mode: toolgateway.ModeQuery},
		},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			switch call.ToolName {
			case "deploy":
				mutations.Add(1)
				effectKey = call.IdempotencyKey
				return json.RawMessage(`{"execution_id":"run-1"}`), nil
			case "get_status":
				queries.Add(1)
				return json.RawMessage(`{"state":"running"}`), nil
			default:
				return nil, errors.New("unexpected tool")
			}
		}),
	}
	dir, data := t.TempDir(), t.TempDir()
	opts := nativeOptions(data, dir, server.URL, gw)
	r := nativeOpen(t, opts)
	req := Request{WorkspaceID: "workspace", SessionKey: "conversation", RequestID: "one", Prompt: Prompt{Text: "deploy version 1"}}
	first, err := r.Run(context.Background(), req)
	if err != nil || string(first.Output) != `{"text":"done"}` {
		t.Fatalf("first = %+v, %v", first, err)
	}
	if effectKey != "beesuh_"+digest([]string{"workspace", "conversation", "one", "emit"}) {
		t.Fatalf("unexpected effect key %q", effectKey)
	}
	replayed, err := r.Run(context.Background(), req)
	if err != nil || replayed.SessionID != first.SessionID || replayed.State != first.State || string(replayed.Output) != string(first.Output) || models.Load() != 3 {
		t.Fatalf("replay = %+v, %v, calls=%d", replayed, err, models.Load())
	}
	journal, err := r.History(context.Background(), "workspace", "conversation")
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, entry := range journal {
		kinds = append(kinds, entry.Kind)
	}
	want := []string{"message", "model", "message", "tool_intent", "tool_result", "message", "model", "message", "tool_intent", "tool_result", "message", "model", "message"}
	if !equalStrings(kinds, want) {
		t.Fatalf("journal order = %v", kinds)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r = nativeOpen(t, opts)
	defer r.Close()
	second, err := r.Run(context.Background(), Request{WorkspaceID: "workspace", SessionKey: "conversation", RequestID: "two", Prompt: Prompt{Text: "what happened?"}})
	if err != nil || second.SessionID != first.SessionID || string(second.Output) != `{"text":"again"}` {
		t.Fatalf("second = %+v, %v", second, err)
	}
	if models.Load() != 4 || mutations.Load() != 1 || queries.Load() != 1 {
		t.Fatalf("unexpected calls: model=%d mutation=%d query=%d", models.Load(), mutations.Load(), queries.Load())
	}
}

func TestNativeAnthropicPreservesLongDecimalThroughJournalAndGateway(t *testing.T) {
	const decimal = "0.1234567890123456789012345678901234567890"
	const arguments = `{"amount":` + decimal + `}`
	var toolData json.RawMessage
	models := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Fatalf("unexpected endpoint %s", r.URL.Path)
		}
		models++
		if models == 1 {
			_, _ = w.Write([]byte(`{"role":"assistant","stop_reason":"tool_use","content":[{"type":"tool_use","id":"emit","name":"deploy","input":` + arguments + `}],"usage":{"input_tokens":1,"output_tokens":1}}`))
			return
		}
		_, _ = w.Write([]byte(`{"role":"assistant","stop_reason":"end_turn","content":[{"type":"text","text":"done"}],"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer server.Close()
	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			toolData = call.Arguments
			return json.RawMessage(`{"execution_id":"run-1"}`), nil
		}),
	}
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, gw)
	opts.Native.Provider.API = "anthropic"
	r := nativeOpen(t, opts)
	defer r.Close()
	result, err := r.Run(context.Background(), Request{WorkspaceID: "workspace", SessionKey: "session", RequestID: "request", Prompt: Prompt{Text: "deploy"}})
	if err != nil || string(result.Output) != `{"text":"done"}` {
		t.Fatalf("run: %+v, %v", result, err)
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(toolData, &payload); err != nil || string(payload["amount"]) != decimal {
		t.Fatalf("gateway payload lost decimal: %s", toolData)
	}
	journal, err := r.History(context.Background(), "workspace", "session")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range journal {
		if entry.Kind != "tool_intent" {
			continue
		}
		var intent struct {
			Call model.ToolCall `json:"call"`
		}
		if err := json.Unmarshal(entry.Payload, &intent); err != nil {
			t.Fatal(err)
		}
		if intent.Call.Function.Arguments != arguments {
			t.Fatalf("journal arguments = %s", intent.Call.Function.Arguments)
		}
		return
	}
	t.Fatal("tool intent was not recorded")
}

func TestNativeRejectsSchemaAndUnconfiguredTool(t *testing.T) {
	var models, toolCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch models.Add(1) {
		case 1:
			completion(w, `{"wrong":true}`, "stop")
		case 2:
			completion(w, "", "tool_calls", model.ToolCall{ID: "bad", Type: "function", Function: model.FunctionCall{Name: "not_enabled", Arguments: `{}`}})
		case 3:
			completion(w, "safe", "stop")
		default:
			t.Fatal("unexpected model call")
		}
	}))
	defer server.Close()
	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			toolCalls.Add(1)
			t.Fatal("unconfigured tool reached gateway")
			return nil, nil
		}),
	}
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, gw)
	r := nativeOpen(t, opts)
	defer r.Close()
	_, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "schema", Prompt: Prompt{Text: "json", Schema: json.RawMessage(`{"type":"object","required":["ok"]}`)}})
	if err == nil || !strings.Contains(err.Error(), "output does not match") {
		t.Fatalf("schema err = %v", err)
	}
	out, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "other", RequestID: "tool", Prompt: Prompt{Text: "bad tool"}})
	if err != nil || string(out.Output) != `{"text":"safe"}` || toolCalls.Load() != 0 {
		t.Fatalf("tool run = %+v, %v, calls=%d", out, err, toolCalls.Load())
	}
}

func TestNativeTurnLimitAndOutputBudget(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			MaxTokens int `json:"max_tokens"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.MaxTokens != 7 {
			t.Fatalf("max_tokens=%d", body.MaxTokens)
		}
		calls.Add(1)
		completion(w, "", "tool_calls", model.ToolCall{ID: "call", Type: "function", Function: model.FunctionCall{Name: "load_skill", Arguments: `{"name":"only"}`}})
	}))
	defer server.Close()
	skills := t.TempDir()
	if err := os.WriteFile(filepath.Join(skills, "only.md"), []byte("procedure"), 0600); err != nil {
		t.Fatal(err)
	}
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, nil)
	opts.Native.MaxTurns, opts.Native.MaxOutputTokens, opts.Native.SkillsDir = 1, 7, skills
	r := nativeOpen(t, opts)
	defer r.Close()
	_, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "limit", Prompt: Prompt{Text: "do it"}})
	if err == nil || !strings.Contains(err.Error(), "maximum model turns") || calls.Load() != 1 {
		t.Fatalf("limit err=%v calls=%d", err, calls.Load())
	}
}

func TestNativeUncertainEffectRequiresRecoveryWithoutRetry(t *testing.T) {
	var models, effects atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if models.Add(1) == 1 {
			completion(w, "", "tool_calls", model.ToolCall{ID: "emit", Type: "function", Function: model.FunctionCall{Name: "deploy", Arguments: `{}`}})
		} else {
			completion(w, "recovered", "stop")
		}
	}))
	defer server.Close()
	gw := &toolgateway.Config{
		Tools: []toolgateway.ToolSpec{{Name: "deploy", Mode: toolgateway.ModeMutation}},
		Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
			effects.Add(1)
			return nil, errors.New("lost acknowledgement")
		}),
	}
	data, dir := t.TempDir(), t.TempDir()
	opts := nativeOptions(data, dir, server.URL, gw)
	r := nativeOpen(t, opts)
	_, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "effect", Prompt: Prompt{Text: "deploy"}})
	if !errors.Is(err, ErrUncertain) || effects.Load() != 1 {
		t.Fatalf("effect err=%v effects=%d", err, effects.Load())
	}
	if _, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "blocked", Prompt: Prompt{Text: "anything"}}); !errors.Is(err, ErrUncertain) {
		t.Fatalf("blocked err=%v", err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	r = nativeOpen(t, opts)
	if err := r.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if effects.Load() != 1 {
		t.Fatalf("Recover reissued effect: %d", effects.Load())
	}
	defer r.Close()
	out, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "after", Prompt: Prompt{Text: "continue"}})
	if err != nil || string(out.Output) != `{"text":"recovered"}` || effects.Load() != 1 {
		t.Fatalf("after = %+v, %v", out, err)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
