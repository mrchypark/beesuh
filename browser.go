package beesuh

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mrchypark/beesuh/model"
)

var browserImagePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:\-]*@sha256:[a-f0-9]{64}$`)

var ErrBrowserCleanup = errors.New("beesuh: browser cleanup could not be verified")

func validBrowserImage(s string) bool { return browserImagePattern.MatchString(s) }

// Only public IPv4 is admitted; the checked address is also the address dialed.
func browserPublicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.Is4() || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
		return false
	}
	for _, prefix := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4"} {
		if netip.MustParsePrefix(prefix).Contains(ip) {
			return false
		}
	}
	return true
}

func browserURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Fragment != "" || (u.Port() != "" && !(u.Scheme == "http" && u.Port() == "80") && !(u.Scheme == "https" && u.Port() == "443")) {
		return nil, errors.New("beesuh: browser requires an HTTP(S) URL without credentials or fragment on a standard port")
	}
	return u, nil
}

func browserClient(transport http.RoundTripper) *http.Client {
	return &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 5 {
			return errors.New("beesuh: browser redirect limit exceeded")
		}
		if _, err := browserURL(req.URL.String()); err != nil {
			return err
		}
		if via[len(via)-1].URL.Scheme == "https" && req.URL.Scheme != "https" {
			return errors.New("beesuh: browser refuses HTTPS downgrade")
		}
		req.Header.Del("Referer")
		return nil
	}}
}

// browserJournalCall keeps URLs and malformed arguments out of tool-call records.
func browserJournalCall(call model.ToolCall) model.ToolCall {
	if strings.HasPrefix(call.Function.Name, "browser_") {
		call.Function.Arguments = `{"url":"[redacted]"}`
	}
	return call
}

func browserTransport() *http.Transport {
	return &http.Transport{Proxy: nil, DisableKeepAlives: true, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		if err != nil || len(ips) == 0 {
			return nil, errors.New("beesuh: browser DNS lookup failed")
		}
		for _, ip := range ips {
			if !browserPublicIP(ip) {
				return nil, errors.New("beesuh: browser destination is not public")
			}
		}
		return (&net.Dialer{}).DialContext(ctx, "tcp4", net.JoinHostPort(ips[0].String(), port))
	}}
}

func browserReadChecked(ctx context.Context, image, raw string, check func(context.Context) error, interrupted func(error) error) (json.RawMessage, error) {
	if !validBrowserImage(image) {
		return nil, errors.New("beesuh: invalid browser image")
	}
	u, err := browserURL(raw)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var sent atomic.Bool
	if interrupted != nil {
		ctx = traceDispatch(ctx, &sent)
	}
	transport := browserTransport()
	defer transport.CloseIdleConnections()
	client := browserClient(transport)
	redirect := client.CheckRedirect
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if err := redirect(req, via); err != nil {
			return err
		}
		return check(req.Context())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	if err := check(ctx); err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, ErrUncertain) {
			return nil, ErrUncertain
		}
		if sent.Load() && dispatchInterrupted(ctx, err) {
			return nil, interrupted(errors.New("beesuh: browser fetch interrupted"))
		}
		return nil, errors.New("beesuh: browser fetch failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(strings.ToLower(resp.Header.Get("Content-Type")), "text/html") {
		return nil, errors.New("beesuh: browser requires a successful HTML response")
	}
	page, err := io.ReadAll(io.LimitReader(resp.Body, 32769))
	if err != nil && sent.Load() && dispatchInterrupted(ctx, err) {
		return nil, interrupted(errors.New("beesuh: browser response interrupted"))
	}
	if err != nil || len(page) > 32768 {
		return nil, errors.New("beesuh: browser page exceeds limit or could not be read")
	}
	if err := check(ctx); err != nil {
		return nil, err
	}
	return browserRender(ctx, image, page)
}

func browserRender(ctx context.Context, image string, page []byte) (result json.RawMessage, resultErr error) {
	name := "beesuh-browser-" + strings.ToLower(rand.Text())
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := exec.CommandContext(cleanup, "docker", "rm", "-f", name).Run(); err != nil {
			out, listErr := exec.CommandContext(cleanup, "docker", "container", "ls", "-a", "--filter", "name=^/"+name+"$", "--format", "{{.Names}}").Output()
			if listErr == nil && strings.TrimSpace(string(out)) == "" {
				return
			}
			slog.Error("beesuh: browser container cleanup could not be verified", "container", name, "error", err)
			result = nil
			resultErr = errors.Join(resultErr, fmt.Errorf("%w: %s: %v", ErrBrowserCleanup, name, err))
		}
	}()
	data := "data:text/html;base64," + base64.StdEncoding.EncodeToString(page)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--pull=never", "--name", name, "--network=none", "--read-only", "--cap-drop=ALL", "--security-opt=no-new-privileges", "--memory=256m", "--pids-limit=64", "--user=65534:65534", "--tmpfs=/tmp:rw,noexec,nosuid,size=16m", "-e", "LIGHTPANDA_DISABLE_TELEMETRY=true", "--entrypoint", "/usr/bin/timeout", image, "-s", "KILL", "30s", "/bin/lightpanda", "fetch", "--dump", "markdown", data)
	var output limitedBrowserOutput
	cmd.Stdout = &output
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("beesuh: isolated browser failed: %w", err)
	}
	if output.overflow {
		return nil, errors.New("beesuh: browser output exceeds limit")
	}
	return json.Marshal(map[string]string{"content": output.text.String()})
}

type limitedBrowserOutput struct {
	text     strings.Builder
	overflow bool
}

func (o *limitedBrowserOutput) Write(p []byte) (int, error) {
	if o.text.Len()+len(p) > 12000 {
		o.overflow = true
		return len(p), nil
	}
	return o.text.Write(p)
}
