package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/galpi/pkg/peercache"
)

func TestPeerAffinityRelayBodyPeekAntiSpoofAndNoMutationFallback(t *testing.T) {
	secret := []byte("super-secret-peer-hop-token-1234567890")
	bearer := []byte("valid-client-bearer-token-123456789012")
	var peerBHits atomic.Int32
	var peerAHits atomic.Int32
	var peerBBody, peerBAuth, peerBHopSeen string
	var peerAHopSeen string

	// Peer B serves /livez and runs stripPeerHopHeader in front of its app handler.
	peerBMux := http.NewServeMux()
	peerBMux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	peerBMux.Handle("/v1/", stripPeerHopHeader(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerBHits.Add(1)
		b, _ := io.ReadAll(r.Body)
		peerBBody = string(b)
		peerBAuth = r.Header.Get("Authorization")
		peerBHopSeen = r.Header.Get(peerAffinityHopHeader)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"handled_by": "peer-b"})
	})))
	peerB := httptest.NewServer(peerBMux)
	defer peerB.Close()

	// Find a session_key that hashes to peerB when ring contains peerA + peerB.
	ring := peercache.NewHashRing(64)
	peerAAddr := "http://127.0.0.1:19999"
	ring.SetNodes([]string{peerAAddr, peerB.URL})

	var keyForB string
	for i := 0; i < 200; i++ {
		cand := "sess-" + string(rune('a'+i%26)) + "-" + string(rune('0'+i%10))
		if target, ok := ring.GetPeer("ws1\x00" + cand); ok && target == peerB.URL {
			keyForB = cand
			break
		}
	}
	if keyForB == "" {
		t.Fatal("failed to find session key hashing to peerB")
	}

	relay := buildPeerAffinityRelay(context.Background(), ring, peerAAddr, secret, 5*time.Second)
	localHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		peerAHits.Add(1)
		peerAHopSeen = r.Header.Get(peerAffinityHopHeader)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"handled_by": "peer-a"})
	})
	wrapped := gatePeerAffinityAuth(relay.Wrap(stripPeerHopHeader(localHandler)), func() ([]byte, error) { return bearer, nil })

	// 0. Unauthenticated request is rejected before body peek or peer relay.
	bodyJSON := `{"workspace_id":"ws1","session_key":"` + keyForB + `","request_id":"r1","message":"hello"}`
	unauthReq := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(bodyJSON))
	unauthRec := httptest.NewRecorder()
	wrapped.ServeHTTP(unauthRec, unauthReq)
	if unauthRec.Code != http.StatusUnauthorized || peerBHits.Load() != 0 || peerAHits.Load() != 0 {
		t.Fatalf("expected 401 before relay: code=%d peerB=%d peerA=%d", unauthRec.Code, peerBHits.Load(), peerAHits.Load())
	}

	// 1. Authenticated POST /v1/chat for keyForB is relayed to peerB with intact body,
	//    preserved Authorization, spoofed hop rejected, and secret hop stripped downstream.
	req := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(bodyJSON))
	req.Header.Set("Authorization", "Bearer "+string(bearer))
	req.Header.Set(peerAffinityHopHeader, "spoofed-by-client")
	rec := httptest.NewRecorder()
	wrapped.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || peerBHits.Load() != 1 || peerAHits.Load() != 0 {
		t.Fatalf("expected relay to peerB: code=%d peerB=%d peerA=%d body=%s", rec.Code, peerBHits.Load(), peerAHits.Load(), rec.Body.String())
	}
	if peerBBody != bodyJSON {
		t.Fatalf("relayed body corrupted: got %q, want %q", peerBBody, bodyJSON)
	}
	if peerBAuth != "Bearer "+string(bearer) {
		t.Fatalf("Authorization header not preserved across relay: got %q", peerBAuth)
	}
	if peerBHopSeen != "" {
		t.Fatalf("hop secret leaked to downstream handler on peerB: %q", peerBHopSeen)
	}

	// 2. Request with authentic peer hop secret is handled locally and stripped downstream.
	loopReq := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(bodyJSON))
	loopReq.Header.Set("Authorization", "Bearer "+string(bearer))
	loopReq.Header.Set(peerAffinityHopHeader, string(secret))
	loopRec := httptest.NewRecorder()
	wrapped.ServeHTTP(loopRec, loopReq)
	if loopRec.Code != http.StatusOK || peerAHits.Load() != 1 || peerAHopSeen != "" {
		t.Fatalf("expected authentic hop handled locally & stripped: code=%d peerA=%d hop=%q", loopRec.Code, peerAHits.Load(), peerAHopSeen)
	}

	// 3. Non-session route (/v1/status) is ALWAYS handled locally even if X-Beesuh-Session-Key is set.
	statusReq := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	statusReq.Header.Set("Authorization", "Bearer "+string(bearer))
	statusReq.Header.Set("X-Beesuh-Session-Key", keyForB)
	statusReq.Header.Set("X-Workspace-ID", "ws1")
	statusRec := httptest.NewRecorder()
	wrapped.ServeHTTP(statusRec, statusReq)
	if statusRec.Code != http.StatusOK || peerAHits.Load() != 2 || peerBHits.Load() != 1 {
		t.Fatalf("expected /v1/status handled locally despite header: code=%d peerA=%d peerB=%d", statusRec.Code, peerAHits.Load(), peerBHits.Load())
	}

	// 4. Mid-flight failure on POST mutation returns 502 Bad Gateway (no local fallback).
	peerB.Close()
	failReq := httptest.NewRequest(http.MethodPost, "/v1/chat", strings.NewReader(bodyJSON))
	failReq.Header.Set("Authorization", "Bearer "+string(bearer))
	failRec := httptest.NewRecorder()
	wrapped.ServeHTTP(failRec, failReq)
	if failRec.Code != http.StatusBadGateway || peerAHits.Load() != 2 {
		t.Fatalf("expected 502 on mid-flight POST failure (no duplicate local fallback): code=%d peerA=%d", failRec.Code, peerAHits.Load())
	}
}
