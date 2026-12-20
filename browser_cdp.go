package beesuh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/websocket"
)

// A Lightpanda endpoint is dedicated to one operator conversation for the
// lifetime of this runtime; contexts are not a cross-user security boundary.
type statefulBrowser struct {
	mu                   sync.Mutex
	endpoint, owner      string
	markerPath           string
	markerOwned          bool
	ws                   *websocket.Conn
	contextID, sessionID string
	sequence             int
	loads                map[string]bool
	creationPending      bool
	poisoned             bool
}

var errCDPCleanup = fmt.Errorf("%w: stop the dedicated Lightpanda server and clear the browser-cdp-active marker before reuse", ErrBrowserCleanup)

func syncBrowserDir(path string) error {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func (b *statefulBrowser) reserve() error {
	if b.markerPath == "" {
		return errCDPCleanup
	}
	f, err := os.OpenFile(b.markerPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.Join(errCDPCleanup, err)
	}
	b.markerOwned = true
	err = errors.Join(f.Sync(), f.Close(), syncBrowserDir(b.markerPath))
	if err != nil {
		b.poisoned = true
		return errors.Join(errCDPCleanup, err)
	}
	return nil
}

func (b *statefulBrowser) release() error {
	if !b.markerOwned {
		return nil
	}
	if err := os.Remove(b.markerPath); err != nil {
		b.poisoned = true
		return errors.Join(errCDPCleanup, err)
	}
	b.markerOwned = false
	if err := syncBrowserDir(b.markerPath); err != nil {
		b.poisoned = true
		return errors.Join(errCDPCleanup, err)
	}
	return nil
}

func newStatefulBrowser(endpoint string) (*statefulBrowser, error) {
	u, err := url.Parse(endpoint)
	if err != nil || len(endpoint) > 2048 || u.Scheme != "ws" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Hostname() != "127.0.0.1" && u.Hostname() != "::1") || u.Port() == "" {
		return nil, errors.New("beesuh: browser CDP endpoint must be a loopback WebSocket URL without credentials")
	}
	if _, err := net.LookupPort("tcp", u.Port()); err != nil {
		return nil, errors.New("beesuh: invalid browser CDP port")
	}
	return &statefulBrowser{endpoint: endpoint}, nil
}

// x/net/websocket always emits Origin; remove it before the initial handshake
// so Lightpanda can retain its default rejection of browser-origin requests.
type cdpHandshakeConn struct {
	net.Conn
	handshake bool
}

func (c *cdpHandshakeConn) Write(p []byte) (int, error) {
	if c.handshake {
		return c.Conn.Write(p)
	}
	origin := []byte("\r\nOrigin: http://127.0.0.1\r\n")
	if !bytes.Contains(p, origin) || !bytes.HasSuffix(p, []byte("\r\n\r\n")) {
		return 0, errors.New("beesuh: invalid CDP handshake")
	}
	filtered := bytes.Replace(p, origin, []byte("\r\n"), 1)
	n, err := c.Conn.Write(filtered)
	if err != nil {
		return 0, err
	}
	if n != len(filtered) {
		return 0, io.ErrShortWrite
	}
	c.handshake = true
	return len(p), nil
}

type cdpMessage struct {
	ID        int             `json:"id"`
	Method    string          `json:"method"`
	SessionID string          `json:"sessionId"`
	Result    json.RawMessage `json:"result"`
	Params    json.RawMessage `json:"params"`
	Error     *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (b *statefulBrowser) receive() (cdpMessage, error) {
	var msg cdpMessage
	if err := websocket.JSON.Receive(b.ws, &msg); err != nil {
		return msg, err
	}
	if msg.Method == "Page.lifecycleEvent" && msg.SessionID == b.sessionID {
		var event struct {
			Name     string `json:"name"`
			FrameID  string `json:"frameId"`
			LoaderID string `json:"loaderId"`
		}
		if json.Unmarshal(msg.Params, &event) == nil && event.Name == "load" && b.loads != nil {
			b.loads[event.FrameID+"\x00"+event.LoaderID] = true
		}
	}
	return msg, nil
}

func (b *statefulBrowser) command(method string, params any, session string, out any) error {
	b.sequence++
	id := b.sequence
	wire := map[string]any{"id": id, "method": method, "params": params}
	if session != "" {
		wire["sessionId"] = session
	}
	if err := websocket.JSON.Send(b.ws, wire); err != nil {
		return err
	}
	for {
		msg, err := b.receive()
		if err != nil {
			return err
		}
		if msg.ID != id {
			continue
		}
		if msg.Error != nil {
			return errors.New("beesuh: browser command rejected")
		}
		if out != nil {
			return json.Unmarshal(msg.Result, out)
		}
		return nil
	}
}

func (b *statefulBrowser) connect(ctx context.Context) error {
	config, err := websocket.NewConfig(b.endpoint, "http://127.0.0.1")
	if err != nil {
		return err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", config.Location.Host)
	if err != nil {
		return errors.New("beesuh: cannot connect to browser CDP")
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	stopDial := context.AfterFunc(ctx, func() { _ = conn.Close() })
	b.ws, err = websocket.NewClient(config, &cdpHandshakeConn{Conn: conn})
	stopDial()
	if err != nil {
		_ = conn.Close()
		return errors.New("beesuh: cannot connect to browser CDP")
	}
	ws := b.ws
	stop := context.AfterFunc(ctx, func() { _ = ws.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		_ = b.ws.SetDeadline(deadline)
	}
	b.ws.MaxPayloadBytes = 1 << 20
	var bc struct {
		ID string `json:"browserContextId"`
	}
	b.creationPending = true
	if err = b.command("Target.createBrowserContext", map[string]any{}, "", &bc); err != nil {
		return err
	}
	b.contextID = bc.ID
	if b.contextID == "" {
		return errors.New("beesuh: browser context ID missing")
	}
	b.creationPending = false
	var target struct {
		ID string `json:"targetId"`
	}
	if err = b.command("Target.createTarget", map[string]any{"url": "about:blank", "browserContextId": bc.ID}, "", &target); err != nil {
		return err
	}
	var session struct {
		ID string `json:"sessionId"`
	}
	if err = b.command("Target.attachToTarget", map[string]any{"targetId": target.ID, "flatten": true}, "", &session); err != nil {
		return err
	}
	b.sessionID = session.ID
	if err := b.command("Page.enable", map[string]any{}, b.sessionID, nil); err != nil {
		return err
	}
	return b.command("Page.setLifecycleEventsEnabled", map[string]any{"enabled": true}, b.sessionID, nil)
}

func (b *statefulBrowser) dispose() error {
	if b.ws == nil {
		if b.poisoned {
			return errCDPCleanup
		}
		return b.release()
	}
	_ = b.ws.SetDeadline(time.Now().Add(3 * time.Second))
	var err error
	if b.contextID != "" {
		err = b.command("Target.disposeBrowserContext", map[string]any{"browserContextId": b.contextID}, "", nil)
	}
	if b.creationPending || err != nil {
		b.poisoned = true
	}
	closeErr := b.ws.Close()
	b.ws, b.contextID, b.sessionID = nil, "", ""
	if b.poisoned {
		return errors.Join(errCDPCleanup, err, closeErr)
	}
	return errors.Join(closeErr, b.release())
}

func (b *statefulBrowser) close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.poisoned {
		return errCDPCleanup
	}
	if b.ws != nil {
		_ = b.ws.SetDeadline(time.Now().Add(3 * time.Second))
	}
	return b.dispose()
}

func (b *statefulBrowser) callChecked(ctx context.Context, workspace, session, action, raw, selector, value string, check func(context.Context) error, interrupted func(error) error) (json.RawMessage, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := check(ctx); err != nil {
		return nil, err
	}
	if b.poisoned {
		return nil, errCDPCleanup
	}
	owner := digest([]string{workspace, session})
	if b.owner != "" && b.owner != owner {
		return nil, ErrForbidden
	}
	if action == "browser_close" && b.ws == nil {
		return json.RawMessage(`{"closed":true}`), nil
	}
	if action == "browser_navigate" {
		u, err := url.Parse(raw)
		if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil {
			return nil, errors.New("beesuh: invalid browser navigation URL")
		}
		// Operator-only CDP mode may target local apps, but always reject cloud metadata endpoints.
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		if host == "metadata.google.internal" || host == "metadata.goog" {
			return nil, errors.New("beesuh: browser navigation to metadata endpoint is forbidden")
		}
		if ip, parseErr := netip.ParseAddr(host); parseErr == nil && ip.Unmap().IsLinkLocalUnicast() {
			return nil, errors.New("beesuh: browser navigation to link-local address is forbidden")
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if b.ws == nil {
		b.owner = owner
		if err := b.reserve(); err != nil {
			return nil, err
		}
		if err := b.connect(ctx); err != nil {
			return nil, errors.Join(err, b.dispose())
		}
		if err := check(ctx); err != nil {
			return nil, errors.Join(err, b.dispose())
		}
	}
	deadline, _ := ctx.Deadline()
	_ = b.ws.SetDeadline(deadline)
	ws := b.ws
	stop := context.AfterFunc(ctx, func() { _ = ws.Close() })
	defer stop()
	if action == "browser_close" {
		if err := b.dispose(); err != nil {
			if interrupted != nil && dispatchInterrupted(ctx, err) {
				return nil, errors.Join(err, interrupted(errCDPCleanup))
			}
			return nil, err
		}
		return json.RawMessage(`{"closed":true}`), nil
	}
	var err error
	var out any
	if action == "browser_navigate" {
		b.loads = make(map[string]bool)
		var result struct {
			ErrorText string `json:"errorText"`
			FrameID   string `json:"frameId"`
			LoaderID  string `json:"loaderId"`
		}
		err = b.command("Page.navigate", map[string]any{"url": raw}, b.sessionID, &result)
		if err == nil && result.ErrorText != "" {
			err = errors.New("beesuh: browser navigation failed")
		}
		for err == nil && result.LoaderID != "" && !b.loads[result.FrameID+"\x00"+result.LoaderID] {
			_, err = b.receive()
		}
		out = map[string]bool{"navigated": true}
	} else {
		q, _ := json.Marshal(selector)
		v, _ := json.Marshal(value)
		expr := "document.body ? document.body.innerText : ''"
		if action == "browser_click" {
			expr = fmt.Sprintf(`(()=>{const e=document.querySelector(%s);if(!e)throw Error('selector');e.click();return true})()`, q)
		}
		if action == "browser_fill" {
			expr = fmt.Sprintf(`(()=>{const e=document.querySelector(%s);if(!e)throw Error('selector');e.value=%s;e.dispatchEvent(new Event('input',{bubbles:true}));e.dispatchEvent(new Event('change',{bubbles:true}));return true})()`, q, v)
		}
		var result struct {
			Result struct {
				Value json.RawMessage `json:"value"`
			} `json:"result"`
			Exception json.RawMessage `json:"exceptionDetails"`
		}
		err = b.command("Runtime.evaluate", map[string]any{"expression": expr, "returnByValue": true}, b.sessionID, &result)
		if err == nil && len(result.Exception) != 0 && string(result.Exception) != "null" {
			err = errors.New("beesuh: browser action failed")
		}
		if action == "browser_snapshot" {
			var text string
			if err == nil && json.Unmarshal(result.Result.Value, &text) != nil {
				err = errors.New("beesuh: browser snapshot failed")
			}
			if len(text) > 12000 {
				text = text[:12000]
				text = strings.ToValidUTF8(text, "")
			}
			out = map[string]string{"content": text}
		} else {
			out = map[string]bool{"ok": true}
		}
	}
	if err != nil {
		cleanupErr := b.dispose()
		if action == "browser_click" || action == "browser_fill" || action == "browser_navigate" {
			return nil, errors.Join(ErrUncertain, cleanupErr, errors.New("beesuh: browser action outcome is unknown"))
		}
		if interrupted != nil && dispatchInterrupted(ctx, err) {
			return nil, errors.Join(cleanupErr, interrupted(errors.New("beesuh: browser snapshot interrupted")))
		}
		return nil, errors.Join(cleanupErr, errors.New("beesuh: browser connection failed"))
	}
	return json.Marshal(out)
}
