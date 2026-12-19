package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrchypark/beesuh/model"
)

func TestBrowserDestinationPolicy(t *testing.T) {
	for _, tc := range []struct {
		ip      string
		allowed bool
	}{
		{"8.8.8.8", true}, {"127.0.0.1", false}, {"10.0.0.1", false},
		{"169.254.169.254", false}, {"100.64.0.1", false}, {"192.0.2.1", false},
		{"::1", false}, {"::ffff:127.0.0.1", false},
	} {
		if got := browserPublicIP(netip.MustParseAddr(tc.ip)); got != tc.allowed {
			t.Errorf("%s: got %v", tc.ip, got)
		}
	}
	for _, raw := range []string{"file:///etc/passwd", "http://user:pass@example.com/", "https://example.com:444/", "http://example.com/#x"} {
		if _, err := browserURL(raw); err == nil {
			t.Errorf("accepted %s", raw)
		}
	}
	if _, err := browserURL("https://example.com/path?token=x"); err != nil {
		t.Fatal(err)
	}
	image := "lightpanda/browser@sha256:" + strings.Repeat("a", 64)
	if _, err := browserRead(context.Background(), image, "http://127.0.0.1/"); err == nil {
		t.Fatal("loopback fetch was accepted")
	}
}

func TestBrowserToolThroughNativeLoop(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []model.Message `json:"messages"`
			Tools    []model.Tool    `json:"tools"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role == "tool" {
			if !strings.Contains(last.Content, "upstream_failure") {
				t.Errorf("tool result: %s", last.Content)
			}
			completion(w, "blocked", "stop")
			return
		}
		if len(req.Tools) == 0 || req.Tools[0].Function.Name != "browser_read" {
			t.Error("browser tool not advertised")
		}
		completion(w, "", "tool_calls", model.ToolCall{ID: "browser", Type: "function", Function: model.FunctionCall{Name: "browser_read", Arguments: `{"url":"http://127.0.0.1/?token=secret-canary"}`}})
	}))
	defer server.Close()
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, nil)
	opts.Native.BrowserImage = "lightpanda/browser@sha256:" + strings.Repeat("a", 64)
	r := nativeOpen(t, opts)
	defer r.Close()
	if _, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "r", Prompt: Prompt{Text: "read a page"}}); err != nil {
		t.Fatal(err)
	}
	entries, err := r.History(context.Background(), "w", "s")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(entries)
	if strings.Contains(string(b), "secret-canary") || !strings.Contains(string(b), "[redacted]") {
		t.Fatalf("journal redaction: %s", b)
	}
}

func TestBrowserLiveProviderStateAndRedactedHistory(t *testing.T) {
	const secret = "query-secret-canary"
	const state = "opaque-state-canary"
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var body struct {
			Input json.RawMessage `json:"input"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
			return
		}
		switch calls {
		case 1:
			fmt.Fprint(w, `{"status":"completed","output":[{"type":"reasoning","id":"rs_1","encrypted_content":"opaque-state-canary"},{"type":"function_call","id":"fc_1","call_id":"browser","name":"browser_read","arguments":"{\"url\":\"http://127.0.0.1/?token=query-secret-canary\"}","status":"completed"}]}`)
		case 2:
			if !strings.Contains(string(body.Input), state) || !strings.Contains(string(body.Input), secret) {
				t.Errorf("live continuation lost state or arguments: %s", body.Input)
			}
			fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"blocked"}]}]}`)
		case 3:
			if strings.Contains(string(body.Input), state) || strings.Contains(string(body.Input), secret) || !strings.Contains(string(body.Input), "[redacted]") {
				t.Errorf("unsafe restored history: %s", body.Input)
			}
			fmt.Fprint(w, `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"continued"}]}]}`)
		default:
			t.Errorf("unexpected model call %d", calls)
		}
	}))
	defer server.Close()
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, nil)
	opts.Native.Provider.API = "responses"
	opts.Native.BrowserImage = "lightpanda/browser@sha256:" + strings.Repeat("a", 64)
	r := nativeOpen(t, opts)
	defer r.Close()
	for _, id := range []string{"first", "second"} {
		if _, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: id, Prompt: Prompt{Text: "read a page"}}); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 3 {
		t.Fatalf("model calls: %d", calls)
	}
	entries, err := r.History(context.Background(), "w", "s")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(entries)
	if strings.Contains(string(b), state) || strings.Contains(string(b), secret) || !strings.Contains(string(b), "[redacted]") {
		t.Fatalf("journal redaction: %s", b)
	}
}

type browserRoundTrip func(*http.Request) (*http.Response, error)

func (f browserRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBrowserRedirectPolicy(t *testing.T) {
	for _, tc := range []struct {
		name, location string
		fail           bool
	}{
		{"query", "/next?q=ok", false}, {"port", "https://example.com:444/", true},
		{"credentials", "https://user:pass@example.com/", true}, {"downgrade", "http://example.com/", true},
		{"loop", "/start", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := browserClient(browserRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.Header.Get("Referer") != "" {
					t.Error("redirect leaked Referer")
				}
				if tc.name == "query" && calls == 2 {
					if r.URL.RawQuery != "q=ok" {
						t.Errorf("query lost: %s", r.URL)
					}
					return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("ok")), Request: r}, nil
				}
				return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{tc.location}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
			}))
			resp, err := client.Get("https://example.com/start?secret=canary")
			if resp != nil {
				resp.Body.Close()
			}
			if (err != nil) != tc.fail {
				t.Fatalf("err=%v calls=%d", err, calls)
			}
			if calls > 6 {
				t.Fatalf("too many redirects: %d", calls)
			}
		})
	}
	transport := browserTransport()
	defer transport.CloseIdleConnections()
	client := browserClient(browserRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() == "example.com" {
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"http://127.0.0.1/"}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}
		return transport.RoundTrip(r)
	}))
	if _, err := client.Get("http://example.com/"); err == nil {
		t.Fatal("redirect to loopback accepted")
	}
}

func init() {
	mode := os.Getenv("BEESUH_TEST_DOCKER_HELPER")
	if mode == "" {
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "run" {
		args := strings.Join(os.Args[2:], " ")
		if !strings.Contains(args, "--rm") || !strings.Contains(args, "--network=none") || !strings.Contains(args, "/usr/bin/timeout") || !strings.Contains(args, "30s") {
			os.Exit(43)
		}
		if mode == "launch-fails" {
			os.Exit(42)
		}
		fmt.Print("rendered")
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == "rm" {
		os.Exit(1)
	}
	if mode == "cleanup-fails" {
		fmt.Print("still-present")
	}
	os.Exit(0)
}

func TestBrowserRenderCleanup(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(dir, "docker")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	for _, mode := range []string{"success", "launch-fails", "cleanup-fails"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("BEESUH_TEST_DOCKER_HELPER", mode)
			out, err := browserRender(context.Background(), "trusted", []byte("<p>test</p>"))
			switch mode {
			case "success":
				if err != nil || !strings.Contains(string(out), "rendered") {
					t.Fatalf("out=%s err=%v", out, err)
				}
			case "launch-fails":
				if err == nil || errors.Is(err, ErrBrowserCleanup) {
					t.Fatalf("err=%v", err)
				}
			case "cleanup-fails":
				if !errors.Is(err, ErrBrowserCleanup) {
					t.Fatalf("err=%v", err)
				}
			}
		})
	}
}

func TestBrowserOptInAndServiceDenied(t *testing.T) {
	cfg := model.Config{BaseURL: "http://provider.invalid", Model: "test"}
	n, err := newNative(NativeOptions{Provider: cfg})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := n.schemas["browser_read"]; ok {
		t.Fatal("browser enabled by default")
	}
	image := "lightpanda/browser@sha256:" + strings.Repeat("a", 64)
	n, err = newNative(NativeOptions{Provider: cfg, BrowserImage: image})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := n.schemas["browser_read"]; !ok {
		t.Fatal("browser missing")
	}
	r := &Runtime{native: n, opts: Options{RequireIdentity: true, Authorize: func(context.Context, Principal) error { return nil }}}
	ctx := WithPrincipal(context.Background(), Principal{UserID: "user", WorkspaceID: "workspace"})
	_, err = r.nativeTool(ctx, Request{}, model.ToolCall{Function: model.FunctionCall{Name: "browser_read", Arguments: `{"url":"https://example.com/"}`}})
	if err != ErrForbidden {
		t.Fatalf("service execution: %v", err)
	}
	_, err = Open(context.Background(), Options{RequireIdentity: true, Native: &NativeOptions{Provider: cfg, BrowserImage: image}})
	if err == nil || !strings.Contains(err.Error(), "browser is unavailable in service mode") {
		t.Fatalf("service error: %v", err)
	}
}

func TestBrowserResultFitsMinimumContext(t *testing.T) {
	n, err := newNative(NativeOptions{Provider: model.Config{BaseURL: "http://provider.invalid", Model: "test"}, BrowserImage: "lightpanda/browser@sha256:" + strings.Repeat("a", 64), MaxContextBytes: 4096})
	if err != nil {
		t.Fatal(err)
	}
	current := []model.Message{{Role: "user", Content: "read"}, {Role: "assistant", ToolCalls: []model.ToolCall{{ID: "id", Type: "function", Function: model.FunctionCall{Name: "browser_read", Arguments: `{"url":"[redacted]"}`}}}}}
	tm, err := n.fitBrowserResult(n.systemPrompt(""), current, nil, model.Message{Role: "tool", ToolCallID: "id", Content: strings.Repeat("x", 12000)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tm.Content, "output_omitted") {
		t.Fatalf("result not bounded: %d bytes", len(tm.Content))
	}
	if _, err := n.context(n.systemPrompt(""), nil, append(current, tm), nil); err != nil {
		t.Fatal(err)
	}
	current[0].Content = strings.Repeat("x", 4096)
	if _, err := n.fitBrowserResult(n.systemPrompt(""), current, nil, tm); err == nil {
		t.Fatal("accepted omission that exceeds context")
	}
}

func TestToolBudgetStopsLaterMutation(t *testing.T) {
	var filler string
	calls := []model.ToolCall{
		{ID: "first", Type: "function", Function: model.FunctionCall{Name: "memory_recall", Arguments: `{"query":""}`}},
		{ID: "second", Type: "function", Function: model.FunctionCall{Name: "memory_save", Arguments: `{"name":"unsafe","content":"saved"}`}},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		completion(w, filler, "tool_calls", calls...)
	}))
	defer server.Close()
	opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, nil)
	opts.Native.Memory = true
	opts.Native.MaxContextBytes = 4096
	r := nativeOpen(t, opts)
	defer r.Close()
	n := r.native
	system := MemorySystemPrompt(n.systemPrompt(""), json.RawMessage(`[]`), func(string) bool { return true })
	for size := 0; size < 4096; size++ {
		msg := model.Message{Role: "assistant", Content: strings.Repeat("x", size), ToolCalls: calls, ProviderID: n.stateBindings["default"]}
		current := []model.Message{{Role: "user", Content: "read"}, msg}
		first := model.Message{Role: "tool", ToolCallID: "first", Content: browserOutputOmitted}
		second := model.Message{Role: "tool", ToolCallID: "second", Content: browserOutputOmitted}
		_, firstErr := n.context(system, nil, append(append([]model.Message(nil), current...), first), nil)
		current = append(current, model.Message{Role: "tool", ToolCallID: "first", Content: `[]`})
		_, secondErr := n.context(system, nil, append(current, second), nil)
		if firstErr == nil && secondErr != nil {
			filler = strings.Repeat("x", size)
			break
		}
	}
	if filler == "" {
		t.Fatal("could not construct bounded context")
	}
	_, err := r.Run(context.Background(), Request{WorkspaceID: "w", SessionKey: "s", RequestID: "r", Prompt: Prompt{Text: "read"}})
	if err == nil || !strings.Contains(err.Error(), "context budget") {
		t.Fatalf("run error: %v", err)
	}
	rows, err := r.query(context.Background(), `SELECT name FROM memories`)
	if err != nil || len(rows) != 0 {
		t.Fatalf("later mutation ran: %v %v", rows, err)
	}
	entries, err := r.History(context.Background(), "w", "s")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(entries)
	if !strings.Contains(string(b), `first`) || !strings.Contains(string(b), `tool_result`) {
		t.Fatalf("first tool did not complete: %s", b)
	}
}

func TestBrowserLive(t *testing.T) {
	image := os.Getenv("BEESUH_BROWSER_TEST_IMAGE")
	if image == "" {
		t.Skip("set BEESUH_BROWSER_TEST_IMAGE to run the isolated browser smoke test")
	}
	out, err := browserRead(context.Background(), image, "https://example.com/")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), "documentation examples") {
		t.Fatalf("output: %s", out)
	}
}
