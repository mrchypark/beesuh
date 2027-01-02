package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mrchypark/galpi/pkg/peercache"
)

const (
	peerAffinityHopHeader      = "X-Beesuh-Peer-Hop"
	peerAffinityMaxPeekBytes   = 256 << 10
	defaultPeerAffinityRefresh = 10 * time.Second
)

type peerAffinityConfig struct {
	DNSHost    string
	Port       int
	SelfAddr   string
	SecretFile string
	Interval   time.Duration
}

func (c *peerAffinityConfig) enabled() bool {
	return c != nil && strings.TrimSpace(c.DNSHost) != ""
}

func resolvePeerAffinitySelf(cfg peerAffinityConfig, listenAddr string) (string, int, error) {
	port := cfg.Port
	if port < 0 || port > 65535 {
		return "", 0, fmt.Errorf("peer affinity: invalid port %d", port)
	}
	if port == 0 {
		_, pStr, err := net.SplitHostPort(listenAddr)
		if err != nil {
			return "", 0, fmt.Errorf("peer affinity: cannot derive port from -listen %q: %w", listenAddr, err)
		}
		p, err := strconv.Atoi(pStr)
		if err != nil || p <= 0 || p > 65535 {
			return "", 0, fmt.Errorf("peer affinity: invalid port %q", pStr)
		}
		port = p
	}
	self := strings.TrimSpace(cfg.SelfAddr)
	if self == "" {
		podIP := strings.TrimSpace(os.Getenv("POD_IP"))
		if podIP == "" {
			return "", 0, errors.New("peer affinity: -peer-affinity-self or POD_IP environment variable is required")
		}
		if net.ParseIP(podIP) == nil {
			return "", 0, fmt.Errorf("peer affinity: invalid POD_IP %q", podIP)
		}
		self = "http://" + net.JoinHostPort(podIP, strconv.Itoa(port))
	}
	u, err := url.Parse(self)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", 0, fmt.Errorf("peer affinity: invalid self address %q", self)
	}
	return self, port, nil
}

// buildPeerAffinityRelay creates a peercache.Relay configured for Beesuh
// session affinity, preserving session_leases underneath as the correctness
// guardrail during scaling, rolling restarts, and fallback events.
func buildPeerAffinityRelay(ctx context.Context, ring *peercache.HashRing, selfAddr string, secret []byte, responseTimeout time.Duration) *peercache.Relay {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 32
	transport.DisableCompression = true
	if responseTimeout > 0 {
		transport.ResponseHeaderTimeout = responseTimeout
	}

	var expectedHash [32]byte
	hasSecret := len(secret) > 0
	if hasSecret {
		expectedHash = sha256.Sum256(secret)
	}

	cfg := peercache.RelayConfig{
		SelfAddr:  selfAddr,
		Ring:      ring,
		KeyFunc:   beesuhAffinityKey,
		HopHeader: peerAffinityHopHeader,
		// Probe /livez rather than /readyz: kubelet already removes unready
		// pods from the headless DNS Service, and /readyz uses a non-blocking
		// concurrency-1 readyGate that would return false 503s under peer probes.
		HealthPath:    "/livez",
		HealthTTL:     3 * time.Second,
		HealthTimeout: 2 * time.Second,
		Transport:     transport,
		// Leave ShouldFallback nil so GET/HEAD fall back locally on mid-flight
		// transport error while POST/PUT/DELETE return 502 Bad Gateway.
		OnForward: func(r *http.Request, targetPeer string) {
			slog.Debug("beesuh: relaying session-affine request", "method", r.Method, "path", r.URL.Path, "target", targetPeer)
		},
		OnFallback: func(r *http.Request, targetPeer string, err error) {
			slog.Warn("beesuh: session affinity fallback to local peer", "method", r.Method, "path", r.URL.Path, "target", targetPeer, "error", err)
		},
	}

	if hasSecret {
		secretStr := string(secret)
		cfg.IsFromPeer = func(r *http.Request) bool {
			vals := r.Header.Values(peerAffinityHopHeader)
			if len(vals) != 1 || vals[0] == "" {
				return false
			}
			gotHash := sha256.Sum256([]byte(vals[0]))
			return subtle.ConstantTimeCompare(gotHash[:], expectedHash[:]) == 1
		}
		cfg.Rewrite = func(pr *httputil.ProxyRequest, _ string) {
			pr.Out.Header.Set(peerAffinityHopHeader, secretStr)
		}
	}

	return peercache.NewRelay(cfg)
}

// stripPeerHopHeader unconditionally removes X-Beesuh-Peer-Hop before
// downstream handlers execute so the shared hop secret never leaks into
// application/auth handlers or logs.
func stripPeerHopHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del(peerAffinityHopHeader)
		next.ServeHTTP(w, r)
	})
}

// gatePeerAffinityAuth rejects unauthenticated requests and caps request bodies
// before peer affinity peeks bodies or relays requests across pods. When
// tokenSource is non-nil, the presented token is verified in constant time
// against tokenSource() on every request (supporting live token rotation).
func gatePeerAffinityAuth(next http.Handler, tokenSource func() ([]byte, error), authHeader ...string) http.Handler {
	hdrName := "Authorization"
	if len(authHeader) > 0 && strings.TrimSpace(authHeader[0]) != "" {
		hdrName = strings.TrimSpace(authHeader[0])
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		vals := r.Header.Values(hdrName)
		if len(vals) != 1 {
			http.Error(w, `{"state":"failed","error":"authorization required"}`, http.StatusUnauthorized)
			return
		}
		raw := strings.TrimSpace(vals[0])
		if strings.EqualFold(hdrName, "Authorization") {
			parts := strings.Fields(raw)
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				http.Error(w, `{"state":"failed","error":"authorization required"}`, http.StatusUnauthorized)
				return
			}
			raw = parts[1]
		} else if parts := strings.Fields(raw); len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			raw = parts[1]
		}
		if !validBearer(raw) {
			http.Error(w, `{"state":"failed","error":"authorization required"}`, http.StatusUnauthorized)
			return
		}
		if tokenSource != nil {
			expected, err := tokenSource()
			if err != nil || len(expected) == 0 {
				http.Error(w, `{"state":"failed","error":"authorization unavailable"}`, http.StatusServiceUnavailable)
				return
			}
			wantHash := sha256.Sum256(expected)
			gotHash := sha256.Sum256([]byte(raw))
			if subtle.ConstantTimeCompare(gotHash[:], wantHash[:]) != 1 {
				http.Error(w, `{"state":"failed","error":"authorization required"}`, http.StatusUnauthorized)
				return
			}
		}
		if r.Body != nil && (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch) {
			r.Body = http.MaxBytesReader(w, r.Body, peerAffinityMaxPeekBytes)
		}
		next.ServeHTTP(w, r)
	})
}

func startPeerAffinityRelay(ctx context.Context, cfg peerAffinityConfig, listenAddr string, responseTimeout time.Duration) (*peercache.Relay, error) {
	selfAddr, port, err := resolvePeerAffinitySelf(cfg, listenAddr)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.SecretFile) == "" {
		return nil, errors.New("peer affinity: -peer-affinity-secret-file is required when -peer-affinity-dns is set")
	}
	secret, err := readManagedToken(cfg.SecretFile)
	if err != nil {
		return nil, fmt.Errorf("peer affinity secret: %w", err)
	}
	interval := cfg.Interval
	if interval <= 0 {
		interval = defaultPeerAffinityRefresh
	}
	u, _ := url.Parse(selfAddr)
	ring := peercache.NewHashRing(64)
	dnsProvider := &peercache.DNSProvider{
		Host:   strings.TrimSpace(cfg.DNSHost),
		Port:   port,
		Scheme: u.Scheme,
	}
	peercache.StartUpdaterWithConfig(ctx, peercache.UpdaterConfig{
		Ring:      ring,
		SelfAddr:  selfAddr,
		Providers: []peercache.Provider{dnsProvider},
		Interval:  interval,
		OnError: func(err error) {
			slog.Warn("beesuh: peer affinity DNS discovery error", "host", cfg.DNSHost, "error", err)
		},
		OnChange: func(added, removed []string) {
			slog.Info("beesuh: peer affinity ring updated", "added", added, "removed", removed)
		},
	})
	return buildPeerAffinityRelay(ctx, ring, selfAddr, secret, responseTimeout), nil
}

func validAffinityHeader(v string) bool {
	return v != "" && len(v) <= 256 && !strings.ContainsAny(v, "\r\n\x00")
}

// beesuhAffinityKey extracts a consistent-hash routing key strictly for
// allowlisted session-bound Beesuh API routes. Non-session routes (probes,
// status, profiles, connections, approvals, recovery) return ("", false) and
// are always handled locally.
func beesuhAffinityKey(r *http.Request) (string, bool) {
	isSessionPost := r.Method == http.MethodPost && (r.URL.Path == "/v1/chat" || r.URL.Path == "/v1/events" || r.URL.Path == "/v1/timers")
	isSessionGet := r.Method == http.MethodGet && (r.URL.Path == "/v1/history" || r.URL.Path == "/v1/timers" || r.URL.Path == "/v1/checkpoints")
	if !isSessionPost && !isSessionGet {
		return "", false
	}

	// Fast path (only on allowlisted session routes): explicit routing header.
	if sk := strings.TrimSpace(r.Header.Get("X-Beesuh-Session-Key")); validAffinityHeader(sk) {
		ws := strings.TrimSpace(r.Header.Get("X-Workspace-ID"))
		if ws != "" && !validAffinityHeader(ws) {
			ws = ""
		}
		return ws + "\x00" + sk, true
	}

	if isSessionPost {
		return peekBodyAffinityKey(r)
	}
	q := r.URL.Query()
	ws := strings.TrimSpace(q.Get("workspace_id"))
	if sk := strings.TrimSpace(q.Get("session_key")); validAffinityHeader(sk) {
		return ws + "\x00" + sk, true
	}
	if tk := strings.TrimSpace(q.Get("target_key")); validAffinityHeader(tk) {
		return ws + "\x00target\x00" + tk, true
	}
	return "", false
}

func peekBodyAffinityKey(r *http.Request) (string, bool) {
	if r.Body == nil {
		return "", false
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, peerAffinityMaxPeekBytes+1))
	if err != nil {
		return "", false
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	if len(raw) == 0 || len(raw) > peerAffinityMaxPeekBytes {
		return "", false
	}
	var fields struct {
		WorkspaceID string `json:"workspace_id"`
		SessionKey  string `json:"session_key"`
		TargetKey   string `json:"target_key"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return "", false
	}
	ws := strings.TrimSpace(fields.WorkspaceID)
	if sk := strings.TrimSpace(fields.SessionKey); validAffinityHeader(sk) {
		return ws + "\x00" + sk, true
	}
	if tk := strings.TrimSpace(fields.TargetKey); validAffinityHeader(tk) {
		return ws + "\x00target\x00" + tk, true
	}
	return "", false
}
