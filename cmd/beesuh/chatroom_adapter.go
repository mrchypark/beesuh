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
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/auth"
	"github.com/mrchypark/beesuh/chatroom"
)

type chatroomAdapterConfig struct {
	Bridge           chatroom.Config `json:"bridge"`
	SinkURL          string          `json:"sink_url,omitempty"`
	BodyLoaderURL    string          `json:"body_loader_url,omitempty"`
	BearerTokenFile  string          `json:"bearer_token_file,omitempty"`
	InboundTokenFile string          `json:"inbound_token_file"`
	CompressOutbound bool            `json:"compress_outbound,omitempty"`
	inboundTokenHash [32]byte
}

func loadChatroomAdapterConfig(filename string) (*chatroomAdapterConfig, error) {
	f, err := os.Open(filename)
	if err != nil {
		return nil, errors.New("cannot open chatroom adapter configuration")
	}
	defer f.Close()
	var cfg chatroomAdapterConfig
	if decodeServiceJSON(f, 1<<20, &cfg) != nil {
		return nil, errors.New("invalid chatroom adapter configuration")
	}
	if cfg.SinkURL != "" && !secureEndpoint(cfg.SinkURL) {
		return nil, errors.New("chatroom adapter: invalid sink_url")
	}
	if cfg.BodyLoaderURL != "" && !secureEndpoint(cfg.BodyLoaderURL) {
		return nil, errors.New("chatroom adapter: invalid body_loader_url")
	}
	if strings.TrimSpace(cfg.InboundTokenFile) == "" {
		return nil, errors.New("chatroom adapter: inbound_token_file is required")
	}
	tok, err := readManagedToken(cfg.InboundTokenFile)
	if err != nil {
		return nil, fmt.Errorf("chatroom adapter: %w", err)
	}
	cfg.inboundTokenHash = sha256.Sum256(tok)
	return &cfg, nil
}

func (c *chatroomAdapterConfig) readOutboundBearer() (string, error) {
	if strings.TrimSpace(c.BearerTokenFile) == "" {
		return "", nil
	}
	f, err := os.Open(c.BearerTokenFile)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, (16<<10)+1))
	v := strings.TrimSpace(string(b))
	if err != nil || len(b) > 16<<10 || !validBearer(v) {
		return "", errors.New("chatroom adapter: invalid outbound bearer token")
	}
	return v, nil
}

type httpRoomSink struct {
	endpoint string
	compress bool
	tokenFn  func() (string, error)
	client   *http.Client
}

func (s *httpRoomSink) PostReply(ctx context.Context, workspaceID, roomID, agentID, parentMessageID string, reply chatroom.TurnReply) error {
	payload := struct {
		WorkspaceID     string             `json:"workspace_id"`
		RoomID          string             `json:"room_id"`
		AgentID         string             `json:"agent_id,omitempty"`
		ParentMessageID string             `json:"parent_message_id,omitempty"`
		Reply           chatroom.TurnReply `json:"reply"`
	}{
		WorkspaceID:     workspaceID,
		RoomID:          roomID,
		AgentID:         agentID,
		ParentMessageID: parentMessageID,
		Reply:           reply,
	}
	var req *http.Request
	var err error
	if s.compress {
		req, err = chatroom.NewZstdPostRequest(ctx, s.endpoint, payload)
	} else {
		raw, mErr := json.Marshal(payload)
		if mErr != nil {
			return mErr
		}
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint, bytes.NewReader(raw))
		if err == nil {
			req.Header.Set("Content-Type", "application/json")
		}
	}
	if err != nil {
		return err
	}
	if tok, err := s.tokenFn(); err != nil {
		return err
	} else if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("chatroom sink returned HTTP %d", resp.StatusCode)
	}
	return nil
}

type httpBodyLoader struct {
	endpoint string
	tokenFn  func() (string, error)
	client   *http.Client
}

func (l *httpBodyLoader) LoadFullBody(ctx context.Context, workspaceID, roomID, messageID string) (string, error) {
	u, err := url.Parse(l.endpoint)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("workspace_id", workspaceID)
	q.Set("room_id", roomID)
	q.Set("message_id", messageID)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/json")
	if tok, err := l.tokenFn(); err != nil {
		return "", err
	} else if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := l.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return "", fmt.Errorf("chatroom body loader returned HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(b) > 1<<20 {
		return "", errors.New("chatroom body loader response exceeds 1 MiB")
	}
	var out struct {
		Body string `json:"body"`
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	if dec.Decode(&out) != nil || dec.Decode(new(any)) != io.EOF {
		return "", errors.New("chatroom body loader returned invalid JSON")
	}
	return out.Body, nil
}

func (c *chatroomAdapterConfig) handler(rt *beesuh.Runtime, svc *serviceConfig) (http.Handler, error) {
	if svc != nil && c.Bridge.SharedRoomMemory {
		return nil, errors.New("chatroom adapter: bridge.shared_room_memory is not supported with standalone OIDC personal-principal service mode")
	}
	outboundClient := &http.Client{
		Timeout:       30 * time.Second,
		Transport:     chatroom.NewNegotiatedTransport(nil),
		CheckRedirect: noServiceRedirect,
	}
	var sink chatroom.RoomSink
	if c.SinkURL != "" {
		sink = &httpRoomSink{
			endpoint: c.SinkURL,
			compress: c.CompressOutbound,
			tokenFn:  c.readOutboundBearer,
			client:   outboundClient,
		}
	}
	bridge, err := chatroom.NewBridge(rt, c.Bridge, sink)
	if err != nil {
		return nil, err
	}
	if c.BodyLoaderURL != "" {
		bridge.SetBodyLoader(&httpBodyLoader{
			endpoint: c.BodyLoaderURL,
			tokenFn:  c.readOutboundBearer,
			client:   outboundClient,
		})
	}
	authInbound := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if len(r.Header.Values("Authorization")) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			parts := strings.Fields(r.Header.Get("Authorization"))
			if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			got := sha256.Sum256([]byte(parts[1]))
			if subtle.ConstantTimeCompare(c.inboundTokenHash[:], got[:]) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, r)
		}
	}
	authUser := func(w http.ResponseWriter, r *http.Request) (context.Context, beesuh.Principal, bool) {
		if svc == nil {
			return r.Context(), beesuh.Principal{}, true
		}
		vals := r.Header.Values("X-Beesuh-User-Authorization")
		if len(vals) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return nil, beesuh.Principal{}, false
		}
		parts := strings.Fields(vals[0])
		if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") || !validBearer(parts[1]) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return nil, beesuh.Principal{}, false
		}
		p, err := svc.verify(r.Context(), parts[1])
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrUnavailable):
				http.Error(w, "service unavailable", http.StatusServiceUnavailable)
			case errors.Is(err, auth.ErrRateLimited):
				http.Error(w, "rate limited", http.StatusTooManyRequests)
			default:
				http.Error(w, "unauthorized", http.StatusUnauthorized)
			}
			return nil, beesuh.Principal{}, false
		}
		ctx := context.WithValue(beesuh.WithPrincipal(r.Context(), p), serviceAccessKey{}, parts[1])
		return ctx, p, true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chatroom/turns", authInbound(func(w http.ResponseWriter, r *http.Request) {
		ctx, principal, ok := authUser(w, r)
		if !ok {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		defer r.Body.Close()
		var turn chatroom.RoomTurn
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if dec.Decode(&turn) != nil || dec.Decode(new(any)) != io.EOF {
			http.Error(w, "invalid chatroom turn", http.StatusBadRequest)
			return
		}
		if svc != nil && turn.WorkspaceID != principal.WorkspaceID {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		reply, err := bridge.HandleTurn(ctx, turn)
		if err != nil {
			status := http.StatusBadGateway
			switch {
			case errors.Is(err, beesuh.ErrInvalidInput):
				status = http.StatusBadRequest
			case errors.Is(err, beesuh.ErrForbidden):
				status = http.StatusForbidden
			case errors.Is(err, beesuh.ErrUnauthenticated):
				status = http.StatusUnauthorized
			case errors.Is(err, beesuh.ErrConflict), errors.Is(err, beesuh.ErrUncertain):
				status = http.StatusConflict
			case errors.Is(err, beesuh.ErrOverloaded), errors.Is(err, beesuh.ErrCapacity):
				status = http.StatusServiceUnavailable
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error":            beesuh.PublicFailureMessage(beesuh.FailureCategory(err)),
				"failure_category": beesuh.FailureCategory(err),
				"reply":            reply,
			})
			return
		}
		status := http.StatusOK
		if reply.State == "queued" || reply.State == "running" || reply.State == "awaiting_approval" {
			status = http.StatusAccepted
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(reply)
	}))
	mux.HandleFunc("POST /v1/chatroom/closed", authInbound(func(w http.ResponseWriter, r *http.Request) {
		ctx, principal, ok := authUser(w, r)
		if !ok {
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 32<<10)
		defer r.Body.Close()
		var body struct {
			WorkspaceID      string   `json:"workspace_id"`
			ActiveRequestIDs []string `json:"active_request_ids"`
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if dec.Decode(&body) != nil || dec.Decode(new(any)) != io.EOF || strings.TrimSpace(body.WorkspaceID) == "" {
			http.Error(w, "invalid room closed request", http.StatusBadRequest)
			return
		}
		if svc != nil && body.WorkspaceID != principal.WorkspaceID {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if err := bridge.OnRoomClosed(ctx, body.WorkspaceID, body.ActiveRequestIDs); err != nil {
			status := http.StatusServiceUnavailable
			switch {
			case errors.Is(err, beesuh.ErrInvalidInput):
				status = http.StatusBadRequest
			case errors.Is(err, beesuh.ErrUnauthenticated):
				status = http.StatusUnauthorized
			case errors.Is(err, beesuh.ErrForbidden):
				status = http.StatusForbidden
			}
			http.Error(w, "cancellation unresolved", status)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	return mux, nil
}
