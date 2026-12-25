package chatroom

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/model"
)

type stubBodyLoader struct {
	fullBody  string
	seenMsgID string
}

func (l *stubBodyLoader) LoadFullBody(_ context.Context, _, _, messageID string) (string, error) {
	l.seenMsgID = messageID
	return l.fullBody, nil
}

func TestBridgeTruncatedBodyHydration(t *testing.T) {
	var seenUserPrompt string
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) > 0 {
			seenUserPrompt = req.Messages[len(req.Messages)-1].Content
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hydrated ok"}}]}`))
	}))
	defer modelSrv.Close()

	rt, err := beesuh.Open(context.Background(), beesuh.Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-trunc",
		MaxConcurrent: 1,
		Native: &beesuh.NativeOptions{
			Provider: model.Config{BaseURL: modelSrv.URL, APIKey: "k", Model: "m"},
			AgentProfiles: map[string]beesuh.AgentProfile{
				"analyst": {AgentID: "analyst", System: "ANALYST"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	bridge, err := NewBridge(rt, Config{MentionRouting: true}, nil)
	if err != nil {
		t.Fatal(err)
	}

	turn := RoomTurn{
		WorkspaceID:   "ws1",
		RoomID:        "r1",
		Scope:         ScopeInternalOpen,
		TurnID:        "t-trunc-1",
		MessageID:     "msg-999",
		SenderUserID:  "alice",
		Text:          "@analyst preview...",
		BodyTruncated: true,
	}

	// Fail-closed when BodyLoader is unset.
	if _, err := bridge.HandleTurn(context.Background(), turn); !errors.Is(err, beesuh.ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput without BodyLoader, got %v", err)
	}

	loader := &stubBodyLoader{fullBody: "@analyst full untruncated report body"}
	bridge.SetBodyLoader(loader)

	reply, err := bridge.HandleTurn(context.Background(), turn)
	if err != nil || reply.State != "succeeded" || reply.AgentID != "analyst" {
		t.Fatalf("HandleTurn hydrated = (%+v, %v)", reply, err)
	}
	if loader.seenMsgID != "msg-999" {
		t.Fatalf("BodyLoader messageID = %q, want msg-999", loader.seenMsgID)
	}
	if seenUserPrompt != "full untruncated report body" {
		t.Fatalf("model received %q, want full untruncated report body", seenUserPrompt)
	}
}

func TestNegotiatedTransportZstdGzipAndConditionalGET(t *testing.T) {
	const weakETag = `W/"v42"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/zstd":
			if !strings.Contains(r.Header.Get("Accept-Encoding"), "zstd") {
				t.Errorf("missing zstd in Accept-Encoding: %q", r.Header.Get("Accept-Encoding"))
			}
			if r.Header.Get("If-None-Match") == weakETag {
				w.Header().Set("ETag", weakETag)
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", weakETag)
			w.Header().Set("Content-Encoding", "zstd")
			enc, _ := zstd.NewWriter(w)
			_, _ = enc.Write([]byte(`{"events":["a","b"]}`))
			_ = enc.Close()
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			gw := gzip.NewWriter(w)
			_, _ = gw.Write([]byte(`{"ok":true}`))
			_ = gw.Close()
		case "/gzip304":
			w.Header().Set("ETag", weakETag)
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusNotModified)
		case "/stacked":
			w.Header().Add("Content-Encoding", "zstd")
			w.Header().Add("Content-Encoding", "gzip")
			_, _ = w.Write([]byte("bad"))
		case "/post":
			if r.Header.Get("Content-Encoding") != "zstd" {
				http.Error(w, "missing zstd", http.StatusUnsupportedMediaType)
				return
			}
			dec, err := zstd.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			defer dec.Close()
			raw, _ := io.ReadAll(dec)
			if !bytes.Contains(raw, []byte(`"hello zstd"`)) {
				http.Error(w, "unexpected body", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()

	client := &http.Client{Transport: NewNegotiatedTransport(srv.Client().Transport)}

	// First GET returns decompressed zstd body + weak ETag.
	body, etag, notMod, err := ConditionalGET(context.Background(), client, srv.URL+"/zstd", "")
	if err != nil || notMod || etag != weakETag || string(body) != `{"events":["a","b"]}` {
		t.Fatalf("first ConditionalGET = (%q, %q, %v, %v)", string(body), etag, notMod, err)
	}

	// Second GET with matching weak ETag returns 304 Not Modified (0 bytes).
	body, etag, notMod, err = ConditionalGET(context.Background(), client, srv.URL+"/zstd", etag)
	if err != nil || !notMod || len(body) != 0 || etag != weakETag {
		t.Fatalf("second ConditionalGET = (%q, %q, %v, %v)", string(body), etag, notMod, err)
	}

	// Gzip fallback works transparently.
	body, _, _, err = ConditionalGET(context.Background(), client, srv.URL+"/gzip", "")
	if err != nil || string(body) != `{"ok":true}` {
		t.Fatalf("gzip GET = (%q, %v)", string(body), err)
	}

	// RFC-compliant 304 Not Modified with Content-Encoding: gzip (empty body) succeeds.
	body, etag, notMod, err = ConditionalGET(context.Background(), client, srv.URL+"/gzip304", weakETag)
	if err != nil || !notMod || len(body) != 0 || etag != weakETag {
		t.Fatalf("gzip 304 ConditionalGET = (%q, %q, %v, %v)", string(body), etag, notMod, err)
	}

	// Stacked encoding across separate headers rejected fail-closed.
	if _, _, _, err := ConditionalGET(context.Background(), client, srv.URL+"/stacked", ""); err == nil {
		t.Fatal("expected error on stacked Content-Encoding")
	}

	// Single-encoding zstd POST works.
	req, err := NewZstdPostRequest(context.Background(), srv.URL+"/post", map[string]string{"text": "hello zstd"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil || resp.StatusCode != http.StatusCreated {
		t.Fatalf("zstd POST = (%v, %v), want 201", resp, err)
	}
	_ = resp.Body.Close()
}
