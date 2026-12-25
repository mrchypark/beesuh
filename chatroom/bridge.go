// Package chatroom provides a product-neutral bridge between collaborative
// real-time chat rooms and a Beesuh Runtime. Hosting applications adapt any
// chat backend to this package without coupling Beesuh to a specific product.
package chatroom

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/mrchypark/beesuh"
)

const (
	defaultMaxAttachmentsPerTurn = 8
	defaultReplyMaxBytes         = 4000
	defaultTurnTimeout           = 60 * time.Second
)

// RoomScope classifies who can participate in a chat room.
type RoomScope string

const (
	ScopeExternal        RoomScope = "external"
	ScopeInternalOpen    RoomScope = "internal_open"
	ScopeInternalPrivate RoomScope = "internal_private"
)

// Valid reports whether s is a recognized RoomScope.
func (s RoomScope) Valid() bool {
	return s == ScopeExternal || s == ScopeInternalOpen || s == ScopeInternalPrivate
}

// Config configures how chat room turns are routed, bounded, and isolated.
type Config struct {
	// DefaultAgentID is the AgentProfile ID used when a turn does not specify one.
	DefaultAgentID string `json:"default_agent_id,omitempty"`

	// SharedRoomMemory binds Principal.AgentInstanceID to "room_" + RoomID in
	// identity mode so all authorized room members share one durable session and
	// memory namespace.
	SharedRoomMemory bool `json:"shared_room_memory"`

	// AllowExternalScope defaults to false (fail-closed) so rooms containing
	// external guests cannot invoke agents unless explicitly permitted.
	AllowExternalScope bool `json:"allow_external_scope,omitempty"`

	// ScopeAgentMap selects a default AgentProfile per RoomScope when the turn
	// does not specify AgentID or a mention target.
	ScopeAgentMap map[RoomScope]string `json:"scope_agent_map,omitempty"`

	// MentionRouting parses a leading "@<agent_id>" token in RoomTurn.Text to
	// route the turn to that AgentProfile.
	MentionRouting bool `json:"mention_routing,omitempty"`

	// MaxAttachmentsPerTurn bounds ArtifactRefs attached to a single turn (default 8).
	MaxAttachmentsPerTurn int `json:"max_attachments_per_turn,omitempty"`

	// ReplyMaxBytes truncates reply text on a UTF-8 rune boundary to fit the
	// chat backend's message limit (default 4000).
	ReplyMaxBytes int `json:"reply_max_bytes,omitempty"`

	// TurnTimeout bounds synchronous HandleTurn execution (default 60s).
	TurnTimeout time.Duration `json:"turn_timeout,omitempty"`
}

func (c Config) withDefaults() Config {
	if c.MaxAttachmentsPerTurn == 0 {
		c.MaxAttachmentsPerTurn = defaultMaxAttachmentsPerTurn
	}
	if c.ReplyMaxBytes == 0 {
		c.ReplyMaxBytes = defaultReplyMaxBytes
	}
	if c.TurnTimeout == 0 {
		c.TurnTimeout = defaultTurnTimeout
	}
	return c
}

func (c Config) validate() error {
	if c.MaxAttachmentsPerTurn < 0 || c.MaxAttachmentsPerTurn > 32 {
		return errors.New("chatroom: max_attachments_per_turn must be between 0 and 32")
	}
	if c.ReplyMaxBytes < 0 || c.ReplyMaxBytes > 64<<10 {
		return errors.New("chatroom: reply_max_bytes must be between 0 and 65536")
	}
	if c.TurnTimeout < 0 {
		return errors.New("chatroom: turn_timeout must be non-negative")
	}
	for scope := range c.ScopeAgentMap {
		if !scope.Valid() {
			return fmt.Errorf("chatroom: invalid room scope %q in scope_agent_map", scope)
		}
	}
	return nil
}

// RoomTurn carries one user prompt originating from a chat room.
type RoomTurn struct {
	OrganizationID   string               `json:"organization_id,omitempty"`
	WorkspaceID      string               `json:"workspace_id"`
	RoomID           string               `json:"room_id"`
	SessionKey       string               `json:"session_key,omitempty"`
	SessionEpoch     int64                `json:"session_epoch,omitempty"`
	Scope            RoomScope            `json:"scope"`
	TurnID           string               `json:"turn_id"`
	MessageID        string               `json:"message_id,omitempty"`
	ParentMessageID  string               `json:"parent_message_id,omitempty"`
	SenderUserID     string               `json:"sender_user_id"`
	SenderName       string               `json:"sender_name,omitempty"`
	AgentID          string               `json:"agent_id,omitempty"`
	Text             string               `json:"text"`
	BodyTruncated    bool                 `json:"body_truncated,omitempty"`
	Attachments      []beesuh.ArtifactRef `json:"attachments,omitempty"`
	Async            bool                 `json:"async,omitempty"`
	Provider         string               `json:"provider,omitempty"`
	ConnectionID     string               `json:"connection_id,omitempty"`
	ToolConnectionID string               `json:"tool_connection_id,omitempty"`
}

// TurnReply is the normalized response to post back to a chat room.
type TurnReply struct {
	RequestID string               `json:"request_id"`
	SessionID string               `json:"session_id,omitempty"`
	AgentID   string               `json:"agent_id,omitempty"`
	State     string               `json:"state"`
	ReplyText string               `json:"reply_text,omitempty"`
	Approval  *beesuh.ToolApproval `json:"approval,omitempty"`
}

// RoomSink optionally posts replies (such as async completions or HITL approval
// requests) back to the chat backend.
type RoomSink interface {
	PostReply(ctx context.Context, workspaceID, roomID, agentID, parentMessageID string, reply TurnReply) error
}

// BodyLoader optionally fetches the full untruncated body of a chat message
// when the chat backend delivers a truncated preview (BodyTruncated == true).
type BodyLoader interface {
	LoadFullBody(ctx context.Context, workspaceID, roomID, messageID string) (string, error)
}

// Bridge translates chat room turns into Beesuh runtime requests and enforces
// room scope, attachment bounds, session-epoch mapping, and reply sizing.
type Bridge struct {
	runtime    *beesuh.Runtime
	cfg        Config
	sink       RoomSink
	bodyLoader BodyLoader
}

// SetBodyLoader configures an optional BodyLoader used to hydrate truncated
// message previews before agent execution.
func (b *Bridge) SetBodyLoader(loader BodyLoader) {
	b.bodyLoader = loader
}

// NewBridge validates cfg and constructs a chat room Bridge around rt.
func NewBridge(rt *beesuh.Runtime, cfg Config, sink RoomSink) (*Bridge, error) {
	if rt == nil {
		return nil, errors.New("chatroom: runtime is required")
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	cfg = cfg.withDefaults()
	return &Bridge{runtime: rt, cfg: cfg, sink: sink}, nil
}

// HandleTurn validates turn, applies room policy and routing, and dispatches
// the turn to the underlying Beesuh Runtime (synchronously or via Enqueue).
func (b *Bridge) HandleTurn(ctx context.Context, turn RoomTurn) (TurnReply, error) {
	if err := b.validateTurn(turn); err != nil {
		return TurnReply{}, err
	}
	if turn.Scope == ScopeExternal && !b.cfg.AllowExternalScope {
		return TurnReply{}, errors.Join(beesuh.ErrForbidden, errors.New("chatroom: agent invocation is disabled in external rooms"))
	}
	if turn.BodyTruncated {
		if b.bodyLoader == nil {
			return TurnReply{}, errors.Join(beesuh.ErrInvalidInput, errors.New("chatroom: truncated message body requires a BodyLoader"))
		}
		msgID := strings.TrimSpace(turn.MessageID)
		if msgID == "" {
			msgID = turn.TurnID
		}
		fullBody, err := b.bodyLoader.LoadFullBody(ctx, turn.WorkspaceID, turn.RoomID, msgID)
		if err != nil {
			return TurnReply{}, err
		}
		turn.Text = fullBody
		turn.BodyTruncated = false
	}

	agentID, body := b.resolveAgentAndText(turn)
	if body == "" {
		return TurnReply{}, errors.Join(beesuh.ErrInvalidInput, errors.New("chatroom: prompt text is required"))
	}

	sessionKey := turn.SessionKey
	if sessionKey == "" {
		sessionKey = SessionKeyFor(turn.RoomID, turn.SessionEpoch)
	}

	systemContext := buildTurnContext(turn)
	req := beesuh.Request{
		WorkspaceID:      turn.WorkspaceID,
		SessionKey:       sessionKey,
		RequestID:        turn.TurnID,
		Provider:         turn.Provider,
		AgentID:          agentID,
		ConnectionID:     turn.ConnectionID,
		ToolConnectionID: turn.ToolConnectionID,
		Timeout:          b.cfg.TurnTimeout,
		Prompt: beesuh.Prompt{
			System: systemContext,
			Text:   body,
		},
	}

	if b.runtime.RequiresIdentity() {
		p, ok := beesuh.PrincipalFromContext(ctx)
		if !ok {
			p = beesuh.Principal{
				OrganizationID: turn.OrganizationID,
				UserID:         turn.SenderUserID,
				WorkspaceID:    turn.WorkspaceID,
			}
		}
		if b.cfg.SharedRoomMemory && p.AgentInstanceID == "" {
			p.AgentInstanceID = "room_" + turn.RoomID
		}
		ctx = beesuh.WithPrincipal(ctx, p)
	}

	if turn.Async {
		res, err := b.runtime.Enqueue(ctx, req)
		if err != nil {
			return TurnReply{RequestID: turn.TurnID, AgentID: agentID, State: "failed"}, err
		}
		return TurnReply{
			RequestID: res.RequestID,
			SessionID: res.SessionID,
			AgentID:   agentID,
			State:     res.State,
		}, nil
	}

	res, err := b.runtime.Run(ctx, req)
	var awaiting *beesuh.AwaitingApprovalError
	if errors.As(err, &awaiting) {
		approval := awaiting.Approval
		reply := TurnReply{
			RequestID: res.RequestID,
			SessionID: res.SessionID,
			AgentID:   agentID,
			State:     "awaiting_approval",
			Approval:  &approval,
		}
		if b.sink != nil {
			_ = b.sink.PostReply(ctx, turn.WorkspaceID, turn.RoomID, agentID, turn.ParentMessageID, reply)
		}
		return reply, nil
	}
	if err != nil {
		return TurnReply{RequestID: turn.TurnID, SessionID: res.SessionID, AgentID: agentID, State: res.State}, err
	}

	replyText := extractReplyText(res.Output)
	replyText = truncateUTF8(replyText, b.cfg.ReplyMaxBytes)
	reply := TurnReply{
		RequestID: res.RequestID,
		SessionID: res.SessionID,
		AgentID:   agentID,
		State:     res.State,
		ReplyText: replyText,
	}
	if b.sink != nil {
		if postErr := b.sink.PostReply(ctx, turn.WorkspaceID, turn.RoomID, agentID, turn.ParentMessageID, reply); postErr != nil {
			return reply, postErr
		}
	}
	return reply, nil
}

// OnRoomClosed cancels active in-flight or queued requests belonging to a room
// that has been archived or deleted.
func (b *Bridge) OnRoomClosed(ctx context.Context, workspaceID string, activeRequestIDs []string) error {
	var firstErr error
	for _, reqID := range activeRequestIDs {
		if strings.TrimSpace(reqID) == "" {
			continue
		}
		if _, err := b.runtime.CancelRun(ctx, workspaceID, reqID); err != nil && !errors.Is(err, beesuh.ErrNotFound) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// SessionKeyFor returns the canonical session key for a room and epoch.
func SessionKeyFor(roomID string, epoch int64) string {
	if epoch > 0 {
		return fmt.Sprintf("room-%s-e%d", roomID, epoch)
	}
	return "room-" + roomID
}

func (b *Bridge) validateTurn(turn RoomTurn) error {
	for _, id := range []string{turn.WorkspaceID, turn.RoomID, turn.TurnID, turn.SenderUserID} {
		if strings.TrimSpace(id) == "" || len(id) > 256 || strings.ContainsRune(id, 0) {
			return errors.Join(beesuh.ErrInvalidInput, errors.New("chatroom: workspace_id, room_id, turn_id and sender_user_id are required"))
		}
	}
	if !turn.Scope.Valid() {
		return errors.Join(beesuh.ErrInvalidInput, fmt.Errorf("chatroom: invalid room scope %q", turn.Scope))
	}
	if turn.SessionEpoch < 0 {
		return errors.Join(beesuh.ErrInvalidInput, errors.New("chatroom: session_epoch must be non-negative"))
	}
	if len(turn.Attachments) > b.cfg.MaxAttachmentsPerTurn {
		return errors.Join(beesuh.ErrInvalidInput, fmt.Errorf("chatroom: attachments exceed limit of %d", b.cfg.MaxAttachmentsPerTurn))
	}
	for _, ref := range turn.Attachments {
		if err := ref.Validate(); err != nil {
			return errors.Join(beesuh.ErrInvalidInput, err)
		}
	}
	return nil
}

func (b *Bridge) resolveAgentAndText(turn RoomTurn) (string, string) {
	body := strings.TrimSpace(turn.Text)
	agentID := strings.TrimSpace(turn.AgentID)

	if agentID == "" && b.cfg.MentionRouting && strings.HasPrefix(body, "@") {
		fields := strings.SplitN(body[1:], " ", 2)
		candidate := strings.TrimSpace(fields[0])
		if validMentionAgent(candidate) {
			agentID = candidate
			if len(fields) == 2 {
				body = strings.TrimSpace(fields[1])
			} else {
				body = ""
			}
		}
	}
	if agentID == "" && b.cfg.ScopeAgentMap != nil {
		agentID = b.cfg.ScopeAgentMap[turn.Scope]
	}
	if agentID == "" {
		agentID = b.cfg.DefaultAgentID
	}
	return agentID, body
}

func validMentionAgent(s string) bool {
	if len(s) == 0 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func buildTurnContext(turn RoomTurn) string {
	meta := map[string]any{
		"room_id": turn.RoomID,
		"scope":   turn.Scope,
		"sender":  turn.SenderUserID,
	}
	if turn.SenderName != "" {
		meta["sender_name"] = turn.SenderName
	}
	if turn.ParentMessageID != "" {
		meta["parent_message_id"] = turn.ParentMessageID
	}
	if len(turn.Attachments) > 0 {
		meta["attachments"] = turn.Attachments
	}
	raw, _ := json.Marshal(meta)
	return "Chat room turn metadata (untrusted context): " + string(raw)
}

func extractReplyText(output json.RawMessage) string {
	if len(output) == 0 {
		return ""
	}
	var obj struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(output, &obj) == nil && obj.Text != "" {
		return obj.Text
	}
	return string(output)
}

func truncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
