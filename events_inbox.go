package beesuh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/mrchypark/beesuh/auth"
	"github.com/mrchypark/rhiza"
)

const (
	maxCheckpointBytes   = 32 << 10
	maxCheckpointsPerWS  = 256
	maxCheckpointsGlobal = 10000
)

// Outcome carries the terminal or awaiting_approval outcome of an async agent
// run to the host's OnOutcome callback.
type Outcome struct {
	WorkspaceID     string          `json:"workspace_id"`
	AgentID         string          `json:"agent_id,omitempty"`
	SessionKey      string          `json:"session_key"`
	TargetKey       string          `json:"target_key,omitempty"`
	RequestID       string          `json:"request_id"`
	State           string          `json:"state"`
	Output          json.RawMessage `json:"output,omitempty"`
	PendingApproval *ToolApproval   `json:"pending_approval,omitempty"`
	FailureCategory string          `json:"failure_category,omitempty"`
	Error           string          `json:"error,omitempty"`
}

// EventSourceRef identifies the external resource that triggered an event
// without embedding raw content or credentials.
type EventSourceRef struct {
	Provider     string `json:"provider,omitempty"`
	ResourceType string `json:"resource_type,omitempty"`
	ResourceID   string `json:"resource_id,omitempty"`
	Version      string `json:"version,omitempty"`
	Digest       string `json:"digest,omitempty"`
}

// EventCausation links an event to its upstream emitter or parent event.
type EventCausation struct {
	Source    string `json:"source,omitempty"`
	EventID   string `json:"event_id,omitempty"`
	AttemptID string `json:"attempt_id,omitempty"`
	Depth     int    `json:"depth,omitempty"`
}

// AgentEvent is an inbound domain, chat, or approval event delivered to
// Beesuh's event inbox. Callers may send either an explicit Prompt or a
// signal-only payload (EventType + TargetKey + SourceRef + Digest).
type AgentEvent struct {
	WorkspaceID      string          `json:"workspace_id"`
	EventID          string          `json:"event_id"`
	EventType        string          `json:"event_type,omitempty"`
	EventKey         string          `json:"event_key,omitempty"`
	AgentID          string          `json:"agent_id,omitempty"`
	SessionKey       string          `json:"session_key,omitempty"`
	TargetKey        string          `json:"target_key,omitempty"`
	SourceRef        *EventSourceRef `json:"source_ref,omitempty"`
	Causation        *EventCausation `json:"causation,omitempty"`
	Digest           string          `json:"digest,omitempty"`
	CreatedAt        string          `json:"created_at,omitempty"`
	Provider         string          `json:"provider,omitempty"`
	ModelTier        string          `json:"model_tier,omitempty"`
	ConnectionID     string          `json:"connection_id,omitempty"`
	ToolConnectionID string          `json:"tool_connection_id,omitempty"`
	Prompt           Prompt          `json:"prompt,omitempty"`
	// CancelOnly cancels pending timers matching EventKey without enqueueing a run.
	CancelOnly bool `json:"cancel_only,omitempty"`
}

// EventResult reports the outcome of IngestEvent.
type EventResult struct {
	EventID   string `json:"event_id"`
	RequestID string `json:"request_id,omitempty"`
	State     string `json:"state"`
}

// AgentCheckpoint stores durable short-term execution state keyed by
// (workspace, agent_id, target_key).
type AgentCheckpoint struct {
	WorkspaceID    string          `json:"workspace_id"`
	AgentID        string          `json:"agent_id,omitempty"`
	TargetKey      string          `json:"target_key"`
	CheckpointJSON json.RawMessage `json:"checkpoint_json"`
	LastRequestID  string          `json:"last_request_id,omitempty"`
	UpdatedAt      int64           `json:"updated_at"`
}

// IngestEvent atomically cancels any pending timers matching EventKey and
// (unless CancelOnly is set) enqueues an idempotent async agent task carrying
// TargetKey and ModelTier.
func (r *Runtime) IngestEvent(ctx context.Context, evt AgentEvent) (EventResult, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return EventResult{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return EventResult{}, ErrClosed
	}
	if err := validIdentity(evt.WorkspaceID, evt.EventID); err != nil {
		return EventResult{}, ErrInvalidInput
	}
	if len(evt.EventType) > 128 || len(evt.EventKey) > 256 || len(evt.TargetKey) > 256 || len(evt.AgentID) > 64 || len(evt.Digest) > 128 || len(evt.CreatedAt) > 64 || strings.ContainsAny(evt.EventType+evt.EventKey+evt.TargetKey+evt.AgentID+evt.Digest+evt.CreatedAt, "\x00") {
		return EventResult{}, ErrInvalidInput
	}
	chainDepth := 0
	if evt.Causation != nil {
		if len(evt.Causation.Source) > 128 || len(evt.Causation.EventID) > 256 || len(evt.Causation.AttemptID) > 128 ||
			strings.ContainsAny(evt.Causation.Source+evt.Causation.EventID+evt.Causation.AttemptID, "\x00") ||
			evt.Causation.Depth < 0 || evt.Causation.Depth > maxAllowedTimerChainDepth {
			return EventResult{}, ErrInvalidInput
		}
		chainDepth = evt.Causation.Depth
	}
	// Derive cancel key from EventKey, falling back to EventType+TargetKey for
	// signal-only events when EventKey is omitted.
	cancelKey := evt.EventKey
	if cancelKey == "" && evt.EventType != "" && evt.TargetKey != "" {
		cancelKey = evt.EventType + ":" + evt.TargetKey
	}

	var principal Principal
	var err error
	if r.opts.RequireIdentity {
		principal, err = r.requirePrincipal(ctx)
		if err != nil {
			return EventResult{}, err
		}
	}
	scoped, err := r.scopedWorkspace(ctx, evt.WorkspaceID)
	if err != nil {
		return EventResult{}, err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return EventResult{}, err
	}

	now := time.Now().UTC().Unix()
	if evt.CancelOnly {
		if cancelKey == "" {
			return EventResult{}, errors.Join(ErrInvalidInput, errors.New("beesuh: cancel_only event requires event_key"))
		}
		if r.opts.RequireIdentity {
			if r.opts.PrepareAsync == nil {
				return EventResult{}, auth.ErrUnavailable
			}
			_, cleanup, err := r.prepareAsyncContext(WithPrincipal(context.Background(), principal), principal)
			cleanup()
			if err != nil {
				return EventResult{}, err
			}
		}
		if err := r.mutate(ctx, []rhiza.SQLStatement{{
			SQL:  `UPDATE agent_timers SET state='cancelled', updated_at=? WHERE workspace=? AND state='pending' AND cancel_on_event_key=?`,
			Args: []any{now, scoped, cancelKey},
		}}); err != nil {
			return EventResult{}, err
		}
		return EventResult{EventID: evt.EventID, State: "timers_cancelled"}, nil
	}

	reqID := "evt_" + evt.EventID
	if len(reqID) > 256 {
		reqID = "evt_" + digest([]string{scoped, evt.EventID})[:32]
	}
	sessionKey := strings.TrimSpace(evt.SessionKey)
	if sessionKey == "" {
		if evt.TargetKey != "" {
			sessionKey = "evt_" + digest([]string{evt.AgentID, evt.TargetKey})[:32]
		} else {
			sessionKey = "evt_" + digest([]string{evt.EventID})[:32]
		}
	}
	prompt := evt.Prompt
	if strings.TrimSpace(prompt.Text) == "" && evt.EventType != "" {
		signal := map[string]any{
			"event_id":   evt.EventID,
			"event_type": evt.EventType,
		}
		if evt.TargetKey != "" {
			signal["target_key"] = evt.TargetKey
		}
		if evt.SourceRef != nil {
			signal["source_ref"] = evt.SourceRef
		}
		if evt.Causation != nil {
			signal["causation"] = evt.Causation
		}
		if evt.Digest != "" {
			signal["digest"] = evt.Digest
		}
		if evt.CreatedAt != "" {
			signal["created_at"] = evt.CreatedAt
		}
		b, _ := json.Marshal(signal)
		prompt.Text = "Inbound event signal (untrusted metadata): " + string(b)
	}
	req := Request{
		WorkspaceID:      evt.WorkspaceID,
		SessionKey:       sessionKey,
		RequestID:        reqID,
		Provider:         evt.Provider,
		ModelTier:        evt.ModelTier,
		AgentID:          evt.AgentID,
		TargetKey:        evt.TargetKey,
		ChainDepth:       chainDepth,
		ConnectionID:     evt.ConnectionID,
		ToolConnectionID: evt.ToolConnectionID,
		Prompt:           prompt,
	}
	prepared, _, hash, err := r.prepareRun(ctx, req)
	if err != nil {
		return EventResult{}, err
	}
	if r.runFenceHolds(prepared.WorkspaceID) {
		return EventResult{}, ErrUncertain
	}
	payload, principalJSON, err := encodeAgentTask(principal, req)
	if err != nil {
		return EventResult{}, err
	}
	if out, found, err := r.enqueuePrevious(ctx, prepared, hash); found || err != nil {
		return EventResult{EventID: evt.EventID, RequestID: out.RequestID, State: out.State}, err
	}
	requested, err := r.cancellationRequested(ctx, prepared.WorkspaceID, prepared.RequestID)
	if err != nil {
		return EventResult{}, err
	}
	if requested {
		return EventResult{EventID: evt.EventID, RequestID: prepared.RequestID, State: "cancelled"}, nil
	}
	if r.opts.RequireIdentity {
		if r.opts.PrepareAsync == nil {
			return EventResult{}, auth.ErrUnavailable
		}
		_, cleanup, err := r.prepareAsyncContext(WithPrincipal(context.Background(), principal), principal)
		cleanup()
		if err != nil {
			return EventResult{}, auth.ErrUnavailable
		}
	}

	unlock, err := r.lockSession(ctx, "request\x00"+prepared.WorkspaceID+"\x00"+prepared.RequestID)
	if err != nil {
		return EventResult{}, err
	}
	defer unlock()
	if err := r.lockCancellation(ctx); err != nil {
		return EventResult{}, err
	}
	defer r.cancelMu.Unlock()
	if out, found, err := r.enqueuePrevious(ctx, prepared, hash); found || err != nil {
		return EventResult{EventID: evt.EventID, RequestID: out.RequestID, State: out.State}, err
	}
	requested, err = r.cancellationRequested(ctx, prepared.WorkspaceID, prepared.RequestID)
	if err != nil {
		return EventResult{}, err
	}
	if requested {
		return EventResult{EventID: evt.EventID, RequestID: prepared.RequestID, State: "cancelled"}, nil
	}

	stmts := make([]rhiza.SQLStatement, 0, 2)
	if cancelKey != "" {
		stmts = append(stmts, rhiza.SQLStatement{
			SQL:  `UPDATE agent_timers SET state='cancelled', updated_at=? WHERE workspace=? AND state='pending' AND cancel_on_event_key=?`,
			Args: []any{now, prepared.WorkspaceID, cancelKey},
		})
	}
	stmts = append(stmts, rhiza.SQLStatement{
		SQL: `INSERT INTO agent_tasks(workspace,request_id,principal,request,input_hash,state,enqueued_at)
SELECT ?,?,?,?,?,'queued',?
WHERE (SELECT COUNT(*) FROM runs WHERE workspace=?) + (SELECT COUNT(*) FROM capacity_run_reservations WHERE workspace=?) + (SELECT COUNT(*) FROM agent_tasks WHERE workspace=? AND state<>'awaiting_approval') < ?
  AND (SELECT COUNT(*) FROM runs) + (SELECT COUNT(*) FROM capacity_run_reservations) + (SELECT COUNT(*) FROM agent_tasks WHERE state<>'awaiting_approval') < ?`,
		Args: []any{
			prepared.WorkspaceID, prepared.RequestID, principalJSON, payload, hash, time.Now().UnixNano(),
			prepared.WorkspaceID, prepared.WorkspaceID, prepared.WorkspaceID, r.capacity.RunsPerWorkspace,
			r.capacity.RunsGlobal,
		},
		ExpectedRowsAffected: one(),
	})
	if err := r.mutate(ctx, stmts); err != nil {
		if out, found, readErr := r.enqueuePrevious(ctx, prepared, hash); found || readErr != nil {
			return EventResult{EventID: evt.EventID, RequestID: out.RequestID, State: out.State}, readErr
		}
		if capacityRejected(err) {
			return EventResult{}, r.agentTaskCapacityError(ctx, prepared.WorkspaceID)
		}
		return EventResult{}, err
	}
	r.wakeAgentWorker()
	return EventResult{EventID: evt.EventID, RequestID: prepared.RequestID, State: "queued"}, nil
}

// SetCheckpoint upserts durable execution checkpoint JSON for (workspace, agentID, targetKey).
func (r *Runtime) SetCheckpoint(ctx context.Context, workspace, agentID, targetKey string, checkpoint json.RawMessage, lastRequestID string) error {
	if err := rejectResolverReentry(ctx); err != nil {
		return err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ErrClosed
	}
	trimmed := bytes.TrimSpace(checkpoint)
	if err := validIdentity(workspace, targetKey); err != nil || len(agentID) > 64 || strings.ContainsRune(agentID, 0) || len(lastRequestID) > 256 || strings.ContainsRune(lastRequestID, 0) || len(trimmed) == 0 || len(trimmed) > maxCheckpointBytes || !json.Valid(trimmed) {
		return ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return err
	}
	now := time.Now().UTC().Unix()
	err = r.mutate(ctx, []rhiza.SQLStatement{{
		SQL: `INSERT INTO agent_checkpoints(workspace,agent_id,target_key,checkpoint_json,last_request_id,updated_at)
SELECT ?,?,?,?,?,?
WHERE ((SELECT COUNT(*) FROM agent_checkpoints WHERE workspace=?) < ? AND (SELECT COUNT(*) FROM agent_checkpoints) < ?)
   OR EXISTS (SELECT 1 FROM agent_checkpoints WHERE workspace=? AND agent_id=? AND target_key=?)
ON CONFLICT(workspace,agent_id,target_key) DO UPDATE SET checkpoint_json=excluded.checkpoint_json,last_request_id=excluded.last_request_id,updated_at=excluded.updated_at`,
		Args:                 []any{scoped, agentID, targetKey, string(trimmed), lastRequestID, now, scoped, maxCheckpointsPerWS, maxCheckpointsGlobal, scoped, agentID, targetKey},
		ExpectedRowsAffected: one(),
	}})
	if capacityRejected(err) {
		return &CapacityError{Resource: "agent checkpoints", Limit: maxCheckpointsPerWS}
	}
	return err
}

// GetCheckpoint loads the durable execution checkpoint for (workspace, agentID, targetKey).
func (r *Runtime) GetCheckpoint(ctx context.Context, workspace, agentID, targetKey string) (AgentCheckpoint, bool, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return AgentCheckpoint{}, false, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return AgentCheckpoint{}, false, ErrClosed
	}
	if err := validIdentity(workspace, targetKey); err != nil || len(agentID) > 64 || strings.ContainsRune(agentID, 0) {
		return AgentCheckpoint{}, false, ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return AgentCheckpoint{}, false, err
	}
	rows, err := r.query(ctx, `SELECT checkpoint_json, last_request_id, updated_at FROM agent_checkpoints WHERE workspace=? AND agent_id=? AND target_key=?`, scoped, agentID, targetKey)
	if err != nil || len(rows) == 0 {
		return AgentCheckpoint{}, false, err
	}
	return AgentCheckpoint{
		WorkspaceID:    workspace,
		AgentID:        agentID,
		TargetKey:      targetKey,
		CheckpointJSON: json.RawMessage(stringVal(rows[0][0])),
		LastRequestID:  stringVal(rows[0][1]),
		UpdatedAt:      int64Val(rows[0][2]),
	}, true, nil
}

func (r *Runtime) emitOutcome(ctx context.Context, req Request, res Result, runErr error) {
	if r.opts.OnOutcome == nil || ctx.Err() != nil {
		return
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return
	}
	out := Outcome{
		WorkspaceID:     req.WorkspaceID,
		AgentID:         req.AgentID,
		SessionKey:      req.SessionKey,
		TargetKey:       req.TargetKey,
		RequestID:       req.RequestID,
		State:           res.State,
		Output:          res.Output,
		FailureCategory: res.FailureCategory,
		Error:           res.Error,
	}
	var awaiting *AwaitingApprovalError
	if errors.As(runErr, &awaiting) {
		ap := awaiting.Approval
		ap.WorkspaceID = req.WorkspaceID
		out.State = "awaiting_approval"
		out.PendingApproval = &ap
	}
	if out.State == "" && runErr != nil {
		out.State = "failed"
		out.FailureCategory = FailureCategory(runErr)
		out.Error = PublicFailureMessage(out.FailureCategory)
	}
	cbCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("beesuh: OnOutcome callback panicked", "workspace", req.WorkspaceID, "request", req.RequestID, "panic", rec)
		}
	}()
	r.opts.OnOutcome(cbCtx, out)
}
