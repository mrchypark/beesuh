package beesuh

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"golang.org/x/net/websocket"
)

func TestStatefulBrowserEndpointValidation(t *testing.T) {
	for _, endpoint := range []string{"ws://example.com:9222/", "http://127.0.0.1:9222/", "ws://user:pass@127.0.0.1:9222/"} {
		if _, err := newStatefulBrowser(endpoint); err == nil {
			t.Fatalf("accepted %s", endpoint)
		}
	}
	if _, err := newStatefulBrowser("ws://127.0.0.1:9222/"); err != nil {
		t.Fatal(err)
	}
	_, err := Open(context.Background(), Options{RequireIdentity: true, Native: &NativeOptions{BrowserCDP: "ws://127.0.0.1:9222/"}})
	if err == nil || !strings.Contains(err.Error(), "browser is unavailable in service mode") {
		t.Fatalf("service mode: %v", err)
	}
}

func TestStatefulBrowserCleanupMarkerSurvivesRuntimeRestart(t *testing.T) {
	var connections atomic.Int32
	server := httptest.NewServer(websocket.Server{Handshake: func(_ *websocket.Config, r *http.Request) error {
		if r.Header.Get("Origin") != "" {
			t.Error("CDP handshake sent Origin")
		}
		return nil
	}, Handler: websocket.Handler(func(ws *websocket.Conn) {
		connections.Add(1)
		defer ws.Close()
		for {
			var cmd struct {
				ID     int    `json:"id"`
				Method string `json:"method"`
			}
			if websocket.JSON.Receive(ws, &cmd) != nil {
				return
			}
			response := map[string]any{"id": cmd.ID, "result": map[string]string{"browserContextId": "context"}}
			if cmd.Method != "Target.createBrowserContext" {
				response = map[string]any{"id": cmd.ID, "error": map[string]string{"message": "failed"}}
			}
			if websocket.JSON.Send(ws, response) != nil {
				return
			}
		}
	})})
	defer server.Close()
	opts := nativeOptions(t.TempDir(), t.TempDir(), "http://provider.invalid", nil)
	opts.Native.BrowserCDP = "ws://" + strings.TrimPrefix(server.URL, "http://") + "/"
	r := nativeOpen(t, opts)
	call := model.ToolCall{ID: "call", Function: model.FunctionCall{Name: "browser_snapshot", Arguments: `{}`}}
	req := Request{WorkspaceID: "w", SessionKey: "s", RequestID: "r"}
	if _, err := r.nativeTool(context.Background(), req, call); !errors.Is(err, ErrBrowserCleanup) {
		t.Fatalf("cleanup failure: %v", err)
	}
	if err := r.Close(); !errors.Is(err, ErrBrowserCleanup) {
		t.Fatalf("close failure: %v", err)
	}
	r = nativeOpen(t, opts)
	defer r.Close()
	if _, err := r.nativeTool(context.Background(), req, call); !errors.Is(err, ErrBrowserCleanup) {
		t.Fatalf("restart permitted endpoint: %v", err)
	}
	if connections.Load() != 1 {
		t.Fatalf("unexpected connections after restart: %d", connections.Load())
	}
}

func TestStatefulBrowserCleanupAndNavigationEvents(t *testing.T) {
	for _, mode := range []string{"create-fails", "setup-fails", "action-fails", "cleanup-fails", "navigation", "fragment", "managed-snapshot-cancel"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			disposed := make(chan struct{}, 1)
			server := httptest.NewServer(websocket.Server{Handshake: func(_ *websocket.Config, r *http.Request) error {
				if r.Header.Get("Origin") != "" {
					t.Error("CDP handshake sent Origin")
				}
				return nil
			}, Handler: websocket.Handler(func(ws *websocket.Conn) {
				defer ws.Close()
				for {
					var cmd struct {
						ID      int    `json:"id"`
						Method  string `json:"method"`
						Session string `json:"sessionId"`
					}
					if websocket.JSON.Receive(ws, &cmd) != nil {
						return
					}
					result := map[string]any{}
					failed := false
					switch cmd.Method {
					case "Target.createBrowserContext":
						result["browserContextId"] = "context"
						failed = mode == "create-fails"
					case "Target.createTarget":
						result["targetId"] = "target"
						failed = mode == "setup-fails"
					case "Target.attachToTarget":
						result["sessionId"] = "session"
					case "Page.navigate":
						_ = websocket.JSON.Send(ws, map[string]any{"method": "Page.lifecycleEvent", "sessionId": "session", "params": map[string]string{"name": "load", "frameId": "frame", "loaderId": "stale"}})
						result["frameId"] = "frame"
						if mode != "fragment" {
							result["loaderId"] = "new"
						}
					case "Runtime.evaluate":
						if mode == "managed-snapshot-cancel" {
							cancel()
							return
						}
						failed = mode == "action-fails" || mode == "cleanup-fails"
					case "Target.disposeBrowserContext":
						disposed <- struct{}{}
						failed = mode == "cleanup-fails"
					}
					response := map[string]any{"id": cmd.ID, "result": result}
					if failed {
						response = map[string]any{"id": cmd.ID, "error": map[string]any{"message": "failed"}}
					}
					if websocket.JSON.Send(ws, response) != nil {
						return
					}
					if cmd.Method == "Page.navigate" && mode != "fragment" {
						_ = websocket.JSON.Send(ws, map[string]any{"method": "Page.lifecycleEvent", "sessionId": "session", "params": map[string]string{"name": "load", "frameId": "frame", "loaderId": "new"}})
					}
				}
			})})
			defer server.Close()
			b, err := newStatefulBrowser("ws://" + strings.TrimPrefix(server.URL, "http://") + "/")
			if err != nil {
				t.Fatal(err)
			}
			b.markerPath = filepath.Join(t.TempDir(), "browser-cdp-active")
			if mode == "managed-snapshot-cancel" {
				_, err := b.callChecked(ctx, "w", "s", "browser_snapshot", "", "", "", directBrowserFixture, func(error) error { return ErrUncertain })
				if !errors.Is(err, ErrUncertain) || !errors.Is(err, ErrBrowserCleanup) {
					t.Fatalf("dispatched snapshot lost: %v", err)
				}
				if _, err := os.Stat(b.markerPath); err != nil {
					t.Fatalf("lost cleanup marker: %v", err)
				}
				return
			}
			action := "browser_snapshot"
			if mode == "navigation" || mode == "fragment" {
				action = "browser_navigate"
			}
			_, err = b.call(context.Background(), "w", "s", action, "https://example.com/", "", "")
			if mode == "navigation" || mode == "fragment" {
				if err != nil || (mode == "navigation" && !b.loads["frame\x00new"]) {
					t.Fatalf("navigation completed before matching load: %v", err)
				}
				restarted, _ := newStatefulBrowser(b.endpoint)
				restarted.markerPath = b.markerPath
				if _, err := restarted.call(context.Background(), "w", "other", "browser_snapshot", "", "", ""); !errors.Is(err, ErrBrowserCleanup) {
					t.Fatalf("live context marker bypassed: %v", err)
				}
				if err := b.close(); err != nil {
					t.Fatal(err)
				}
			} else {
				if err == nil {
					t.Fatal("failure was ignored")
				}
				if mode == "cleanup-fails" || mode == "create-fails" {
					if !errors.Is(err, ErrBrowserCleanup) {
						t.Fatalf("missing cleanup failure: %v", err)
					}
					if _, err := b.call(context.Background(), "w", "s", "browser_snapshot", "", "", ""); !errors.Is(err, ErrBrowserCleanup) {
						t.Fatalf("endpoint reused: %v", err)
					}
					restarted, err := newStatefulBrowser(b.endpoint)
					if err != nil {
						t.Fatal(err)
					}
					restarted.markerPath = b.markerPath
					if _, err := restarted.call(context.Background(), "w", "other", "browser_snapshot", "", "", ""); !errors.Is(err, ErrBrowserCleanup) {
						t.Fatalf("restart bypassed marker: %v", err)
					}
					if _, err := os.Stat(b.markerPath); err != nil {
						t.Fatalf("marker missing: %v", err)
					}
				}
			}
			if mode == "create-fails" {
				return
			}
			if mode != "cleanup-fails" {
				if _, err := os.Stat(b.markerPath); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("marker not removed: %v", err)
				}
			}
			select {
			case <-disposed:
			default:
				t.Fatal("context disposal not attempted")
			}
		})
	}
}

func TestStatefulBrowserLive(t *testing.T) {
	image := os.Getenv("BEESUH_BROWSER_TEST_IMAGE")
	if image == "" {
		t.Skip("set BEESUH_BROWSER_TEST_IMAGE for the real Lightpanda test")
	}
	login := make(chan struct{}, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `<html><body><div id="js">WAIT</div><script src="/app.js"></script><form action="/login" method="post"><input id="user" name="user"><input id="pass" name="pass"><button id="login" type="submit">Log in</button></form></body></html>`)
	})
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/javascript")
		fmt.Fprint(w, `document.getElementById('js').textContent='JS READY';`)
	})
	mux.HandleFunc("POST /login", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("user") != "alice" || r.FormValue("pass") != "secret" {
			http.Error(w, "bad", 400)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "login", Value: "ok", Path: "/"})
		login <- struct{}{}
		fmt.Fprint(w, "logged in")
	})
	mux.HandleFunc("GET /profile", func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("login")
		if err != nil || c.Value != "ok" {
			http.Error(w, "not logged in", 401)
			return
		}
		fmt.Fprint(w, "<html><body>PROFILE OK</body></html>")
	})
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(mux)
	server.Listener = listener
	server.Start()
	defer server.Close()
	name := "beesuh-cdp-test-" + strings.ToLower(rand.Text())
	cmd := exec.Command("docker", "run", "-d", "--name", name, "-p", "127.0.0.1::9222", "-e", "LIGHTPANDA_DISABLE_TELEMETRY=true", "--entrypoint", "/bin/lightpanda", image, "serve", "--host", "0.0.0.0", "--port", "9222")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("docker run: %s %v", out, err)
	}
	defer func() {
		if out, err := exec.Command("docker", "stop", "--timeout", "2", name).CombinedOutput(); err != nil {
			t.Errorf("docker stop: %s %v", out, err)
		}
		if out, err := exec.Command("docker", "rm", name).CombinedOutput(); err != nil {
			t.Errorf("docker remove: %s %v", out, err)
		}
		out, err := exec.Command("docker", "ps", "-a", "--filter", "name=^/"+name+"$", "--format", "{{.Names}}").Output()
		if err != nil || strings.TrimSpace(string(out)) != "" {
			t.Errorf("container cleanup unverified: %s %v", out, err)
		}
	}()
	port, err := exec.Command("docker", "port", name, "9222/tcp").Output()
	if err != nil {
		t.Fatal(err)
	}
	ready := false
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		conn, err := net.DialTimeout("tcp", strings.TrimSpace(string(port)), 100*time.Millisecond)
		if err == nil {
			conn.Close()
			ready = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !ready {
		logs, _ := exec.Command("docker", "logs", name).CombinedOutput()
		t.Fatalf("browser did not start: %s", logs)
	}
	if conn, err := websocket.Dial("ws://"+strings.TrimSpace(string(port))+"/", "", "http://127.0.0.1"); err == nil {
		conn.Close()
		t.Fatal("Lightpanda accepted browser Origin")
	}
	opts := nativeOptions(t.TempDir(), t.TempDir(), "http://provider.invalid", nil)
	opts.Native.BrowserCDP = "ws://" + strings.TrimSpace(string(port)) + "/"
	runtime := nativeOpen(t, opts)
	defer runtime.Close()
	base := fmt.Sprintf("http://host.docker.internal:%d", listener.Addr().(*net.TCPAddr).Port)
	call := func(action, raw, selector, value string) string {
		t.Helper()
		args := map[string]string{}
		if raw != "" {
			args["url"] = raw
		}
		if selector != "" {
			args["selector"] = selector
		}
		if action == "browser_fill" {
			args["value"] = value
		}
		encoded, _ := json.Marshal(args)
		out, err := runtime.nativeTool(context.Background(), Request{WorkspaceID: "workspace", SessionKey: "session", RequestID: "r"}, model.ToolCall{ID: rand.Text(), Function: model.FunctionCall{Name: action, Arguments: string(encoded)}})
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		return string(out)
	}
	call("browser_navigate", base+"/", "", "")
	if out := call("browser_snapshot", "", "", ""); !strings.Contains(out, "JS READY") {
		t.Fatalf("external JS not executed: %s", out)
	}
	call("browser_navigate", base+"/#fragment", "", "")
	call("browser_fill", "", "#user", "alice")
	call("browser_fill", "", "#pass", "secret")
	call("browser_click", "", "#login", "")
	select {
	case <-login:
	case <-time.After(5 * time.Second):
		t.Fatal("login request missing")
	}
	call("browser_navigate", base+"/profile", "", "")
	if out := call("browser_snapshot", "", "", ""); !strings.Contains(out, "PROFILE OK") {
		t.Fatalf("cookie not retained: %s", out)
	}
	entries, err := runtime.History(context.Background(), "workspace", "session")
	if err != nil {
		t.Fatal(err)
	}
	journal, _ := json.Marshal(entries)
	if strings.Contains(string(journal), "secret") || strings.Contains(string(journal), base) {
		t.Fatalf("browser arguments leaked in journal: %s", journal)
	}
	if _, err := runtime.nativeTool(context.Background(), Request{WorkspaceID: "workspace", SessionKey: "other", RequestID: "r"}, model.ToolCall{ID: "other", Function: model.FunctionCall{Name: "browser_snapshot", Arguments: `{}`}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other conversation: %v", err)
	}
	call("browser_close", "", "", "")
	if _, err := runtime.nativeTool(context.Background(), Request{WorkspaceID: "workspace", SessionKey: "other", RequestID: "r"}, model.ToolCall{ID: "other-after-close", Function: model.FunctionCall{Name: "browser_snapshot", Arguments: `{}`}}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("other conversation after close: %v", err)
	}
	call("browser_navigate", base+"/profile", "", "")
	if out := call("browser_snapshot", "", "", ""); strings.Contains(out, "PROFILE OK") {
		t.Fatalf("login survived closed context: %s", out)
	}
	call("browser_close", "", "", "")
}

func TestLightpandaCookieJarGracefulRestart(t *testing.T) {
	image := os.Getenv("BEESUH_BROWSER_TEST_IMAGE")
	if image == "" {
		t.Skip("set BEESUH_BROWSER_TEST_IMAGE for the real Lightpanda test")
	}
	listener, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/login" {
			http.SetCookie(w, &http.Cookie{Name: "fixture", Value: "ok", Path: "/", MaxAge: 3600})
			fmt.Fprint(w, "<html><body>login</body></html>")
			return
		}
		c, err := r.Cookie("fixture")
		if err == nil && c.Value == "ok" {
			fmt.Fprint(w, "<html><body>COOKIE RESTORED</body></html>")
			return
		}
		fmt.Fprint(w, "<html><body>NO COOKIE</body></html>")
	}))
	server.Listener = listener
	server.Start()
	defer server.Close()
	volume := "beesuh-cookie-test-" + strings.ToLower(rand.Text())
	if out, err := exec.Command("docker", "volume", "create", volume).CombinedOutput(); err != nil {
		t.Fatalf("volume: %s %v", out, err)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("docker", "volume", "rm", volume).CombinedOutput(); err != nil {
			t.Errorf("volume cleanup: %s %v", out, err)
		}
	})
	for _, setup := range [][]string{{"/bin/mkdir", "/cookie/session"}, {"/bin/chown", "10001:10001", "/cookie/session"}, {"/bin/chmod", "0700", "/cookie/session"}} {
		args := []string{"run", "--rm", "--network", "none", "--user", "0:0", "--mount", "type=volume,src=" + volume + ",dst=/cookie", "--entrypoint", setup[0], image}
		args = append(args, setup[1:]...)
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("fixture volume setup: %s %v", out, err)
		}
	}
	start := func(load bool) (*statefulBrowser, string) {
		t.Helper()
		name := "beesuh-cookie-test-" + strings.ToLower(rand.Text())
		args := []string{"run", "-d", "--name", name, "-p", "127.0.0.1::9222", "--user", "10001:10001", "-e", "LIGHTPANDA_DISABLE_TELEMETRY=true", "--mount", "type=volume,src=" + volume + ",dst=/cookie", "--entrypoint", "/bin/lightpanda", image, "serve", "--host", "0.0.0.0", "--port", "9222", "--cookie-jar", "/cookie/session/jar.json"}
		if load {
			args = append(args, "--cookie", "/cookie/session/jar.json")
		}
		if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
			t.Fatalf("browser start: %s %v", out, err)
		}
		t.Cleanup(func() {
			if out, err := exec.Command("docker", "stop", "--timeout", "2", name).CombinedOutput(); err != nil {
				t.Errorf("browser stop: %s %v", out, err)
			}
			if out, err := exec.Command("docker", "rm", name).CombinedOutput(); err != nil {
				t.Errorf("browser removal: %s %v", out, err)
			}
		})
		port, err := exec.Command("docker", "port", name, "9222/tcp").Output()
		if err != nil {
			t.Fatal(err)
		}
		address := strings.TrimSpace(string(port))
		ready := false
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			client := http.Client{Timeout: 100 * time.Millisecond}
			resp, err := client.Get("http://" + address + "/json/version")
			if err == nil && resp.StatusCode == http.StatusOK {
				resp.Body.Close()
				ready = true
				break
			}
			if resp != nil {
				resp.Body.Close()
			}
			time.Sleep(50 * time.Millisecond)
		}
		if !ready {
			t.Fatal("browser not ready")
		}
		b, err := newStatefulBrowser("ws://" + address + "/")
		if err != nil {
			t.Fatal(err)
		}
		b.markerPath = filepath.Join(t.TempDir(), "browser-cdp-active")
		t.Cleanup(func() {
			if err := b.close(); err != nil {
				t.Errorf("browser context cleanup: %v", err)
			}
		})
		return b, name
	}
	base := fmt.Sprintf("http://host.docker.internal:%d", listener.Addr().(*net.TCPAddr).Port)
	first, firstName := start(false)
	if _, err := first.call(context.Background(), "w", "s", "browser_navigate", base+"/login", "", ""); err != nil {
		logs, _ := exec.Command("docker", "logs", firstName).CombinedOutput()
		t.Logf("first logs: %s", logs)
		t.Fatal(err)
	}
	if err := first.close(); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("docker", "stop", "--timeout", "2", firstName).CombinedOutput(); err != nil {
		t.Fatalf("first stop: %s %v", out, err)
	}
	second, secondName := start(true)
	if _, err := second.call(context.Background(), "w", "s", "browser_navigate", base+"/profile", "", ""); err != nil {
		t.Fatal(err)
	}
	out, err := second.call(context.Background(), "w", "s", "browser_snapshot", "", "", "")
	if err != nil || !strings.Contains(string(out), "COOKIE RESTORED") {
		firstLogs, _ := exec.Command("docker", "logs", firstName).CombinedOutput()
		secondLogs, _ := exec.Command("docker", "logs", secondName).CombinedOutput()
		info, _ := exec.Command("docker", "exec", secondName, "/usr/bin/stat", "-c", "%u:%g %a %s", "/cookie/session", "/cookie/session/jar.json").CombinedOutput()
		t.Logf("first logs=%s second logs=%s jar metadata=%s", firstLogs, secondLogs, info)
		t.Fatalf("cookie after restart: %s %v", out, err)
	}
}
