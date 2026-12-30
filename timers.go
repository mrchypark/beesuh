package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mrchypark/beesuh/auth"
	"github.com/mrchypark/rhiza"
)

const (
	ModelTierLight = "light"
	ModelTierDeep  = "deep"

	TimerKindSchedule = "schedule"
	TimerKindFollowUp = "follow_up"

	defaultMaxTimerChainDepth    = 3
	maxAllowedTimerChainDepth    = 16
	maxPendingTimersPerWorkspace = 256
	maxPendingTimersGlobal       = 10000
	maxTerminalTimersPerWS       = 512
)

func validModelTier(tier string) bool {
	return tier == "" || tier == ModelTierLight || tier == ModelTierDeep
}

// TimerSpec defines a durable scheduled or follow-up timer owned by Beesuh.
type TimerSpec struct {
	WorkspaceID      string    `json:"workspace_id"`
	TimerID          string    `json:"timer_id"`
	AgentID          string    `json:"agent_id,omitempty"`
	SessionKey       string    `json:"session_key"`
	TargetKey        string    `json:"target_key,omitempty"`
	Kind             string    `json:"kind,omitempty"`
	FireAt           time.Time `json:"fire_at"`
	CancelOnEventKey string    `json:"cancel_on_event_key,omitempty"`
	ChainDepth       int       `json:"chain_depth,omitempty"`
	MaxChainDepth    int       `json:"max_chain_depth,omitempty"`
	Provider         string    `json:"provider,omitempty"`
	ModelTier        string    `json:"model_tier,omitempty"`
	ConnectionID     string    `json:"connection_id,omitempty"`
	ToolConnectionID string    `json:"tool_connection_id,omitempty"`
	Prompt           Prompt    `json:"prompt"`
}

// AgentTimer is a persisted durable timer record.
type AgentTimer struct {
	WorkspaceID      string `json:"workspace_id"`
	TimerID          string `json:"timer_id"`
	AgentID          string `json:"agent_id,omitempty"`
	SessionKey       string `json:"session_key"`
	TargetKey        string `json:"target_key,omitempty"`
	Kind             string `json:"kind"`
	FireAt           int64  `json:"fire_at"`
	CancelOnEventKey string `json:"cancel_on_event_key,omitempty"`
	ChainDepth       int    `json:"chain_depth"`
	MaxChainDepth    int    `json:"max_chain_depth"`
	State            string `json:"state"`
	FiredRequestID   string `json:"fired_request_id,omitempty"`
	CreatedAt        int64  `json:"created_at"`
	UpdatedAt        int64  `json:"updated_at"`
}

func (r *Runtime) wakeTimerWorker() {
	select {
	case r.timerWake <- struct{}{}:
	default:
	}
}

// ScheduleTimer durably registers a scheduled or follow-up timer. When FireAt
// elapses, TimerWorker atomically marks the timer fired and enqueues a
// deterministic agent_tasks entry in a single Rhiza transaction.
func (r *Runtime) ScheduleTimer(ctx context.Context, spec TimerSpec) (AgentTimer, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return AgentTimer{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return AgentTimer{}, ErrClosed
	}
	var principal Principal
	var err error
	if r.opts.RequireIdentity {
		principal, err = r.requirePrincipal(ctx)
		if err != nil {
			return AgentTimer{}, err
		}
		if r.opts.PrepareAsync == nil {
			return AgentTimer{}, auth.ErrUnavailable
		}
	}
	return r.scheduleTimerLocked(ctx, principal, spec, 0)
}

func (r *Runtime) scheduleTimerLocked(ctx context.Context, principal Principal, spec TimerSpec, maxPendingFollowUpsPerProfile int) (AgentTimer, error) {
	if spec.Kind == "" {
		spec.Kind = TimerKindSchedule
	}
	if spec.Kind != TimerKindSchedule && spec.Kind != TimerKindFollowUp {
		return AgentTimer{}, errors.Join(ErrInvalidInput, errors.New("beesuh: timer kind must be schedule or follow_up"))
	}
	if err := validIdentity(spec.WorkspaceID, spec.TimerID, spec.SessionKey); err != nil {
		return AgentTimer{}, err
	}
	if strings.HasPrefix(spec.TimerID, "sched_") {
		return AgentTimer{}, errors.Join(ErrInvalidInput, errors.New("beesuh: timer_id prefix sched_ is reserved for profile schedule sync"))
	}
	if spec.SessionKey == WorkspaceMemorySessionKey {
		return AgentTimer{}, errors.Join(ErrInvalidInput, errors.New("beesuh: session_key cannot use reserved workspace memory namespace"))
	}
	if len(spec.AgentID) > 64 || len(spec.TargetKey) > 256 || len(spec.CancelOnEventKey) > 256 || strings.ContainsAny(spec.AgentID+spec.TargetKey+spec.CancelOnEventKey, "\x00") {
		return AgentTimer{}, ErrInvalidInput
	}
	if !validModelTier(spec.ModelTier) {
		return AgentTimer{}, ErrInvalidInput
	}
	if spec.FireAt.IsZero() {
		return AgentTimer{}, errors.Join(ErrInvalidInput, errors.New("beesuh: timer fire_at is required"))
	}
	runtimeMaxDepth := r.native.opts.MaxTimerChainDepth
	maxDepth := spec.MaxChainDepth
	if maxDepth == 0 {
		maxDepth = runtimeMaxDepth
	}
	if maxDepth < 0 || spec.ChainDepth < 0 {
		return AgentTimer{}, ErrInvalidInput
	}
	if maxDepth > runtimeMaxDepth {
		return AgentTimer{}, errors.Join(ErrForbidden, fmt.Errorf("beesuh: max_chain_depth %d exceeds runtime ceiling %d", maxDepth, runtimeMaxDepth))
	}
	if spec.ChainDepth > maxDepth {
		return AgentTimer{}, errors.Join(ErrForbidden, fmt.Errorf("beesuh: timer chain_depth %d exceeds max_chain_depth %d", spec.ChainDepth, maxDepth))
	}

	scoped, err := r.scopedWorkspace(ctx, spec.WorkspaceID)
	if err != nil {
		return AgentTimer{}, err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return AgentTimer{}, err
	}

	firedReqID := "timer_" + digest([]string{scoped, spec.TimerID})[:32]
	req := Request{
		WorkspaceID:      spec.WorkspaceID,
		SessionKey:       spec.SessionKey,
		RequestID:        firedReqID,
		Provider:         spec.Provider,
		ModelTier:        spec.ModelTier,
		AgentID:          spec.AgentID,
		TargetKey:        spec.TargetKey,
		ChainDepth:       spec.ChainDepth,
		MaxChainDepth:    maxDepth,
		ConnectionID:     spec.ConnectionID,
		ToolConnectionID: spec.ToolConnectionID,
		Prompt:           spec.Prompt,
	}
	// Run full prepareRun validation (bindRequest, connection check, schema
	// compilation, profile check) so invalid timers fail immediately and the
	// resolved provider matches fireDueTimers's hash calculation.
	prepared, _, _, err := r.prepareRun(ctx, req)
	if err != nil {
		return AgentTimer{}, err
	}
	if r.opts.RequireIdentity {
		_, cleanup, err := r.prepareAsyncContext(WithPrincipal(context.Background(), principal), principal)
		cleanup()
		if err != nil {
			return AgentTimer{}, auth.ErrUnavailable
		}
	}
	// Persist the resolved provider on the unscoped request so fireDueTimers and
	// processAgentTask compute the exact same digest(prepared) input_hash.
	req.Provider = prepared.Provider
	payload, principalJSON, err := encodeAgentTask(principal, req)
	if err != nil {
		return AgentTimer{}, err
	}

	// Reject duplicate timer_id cleanly with ErrConflict.
	existing, qerr := r.query(ctx, `SELECT 1 FROM agent_timers WHERE workspace=? AND timer_id=?`, scoped, spec.TimerID)
	if qerr != nil {
		return AgentTimer{}, qerr
	}
	if len(existing) > 0 {
		return AgentTimer{}, ErrConflict
	}

	now := time.Now().UTC().Unix()
	fireAt := spec.FireAt.UTC().Unix()
	if fireAt < now {
		fireAt = now
	}
	insertSQL := `INSERT INTO agent_timers(workspace,timer_id,agent_id,session_key,target_key,kind,fire_at,cancel_on_event_key,chain_depth,max_chain_depth,principal,request,state,fired_request_id,created_at,updated_at)
SELECT ?,?,?,?,?,?,?,?,?,?,?,?,'pending','',?,?
WHERE (SELECT COUNT(*) FROM agent_timers WHERE workspace=? AND state='pending') < ?
  AND (SELECT COUNT(*) FROM agent_timers WHERE state='pending') < ?`
	insertArgs := []any{
		scoped, spec.TimerID, spec.AgentID, spec.SessionKey, spec.TargetKey, spec.Kind,
		fireAt, spec.CancelOnEventKey, spec.ChainDepth, maxDepth, principalJSON, payload,
		now, now, scoped, maxPendingTimersPerWorkspace, maxPendingTimersGlobal,
	}
	if maxPendingFollowUpsPerProfile > 0 && spec.Kind == TimerKindFollowUp {
		insertSQL += ` AND (SELECT COUNT(*) FROM agent_timers WHERE workspace=? AND agent_id=? AND kind='follow_up' AND state='pending') < ?`
		insertArgs = append(insertArgs, scoped, spec.AgentID, maxPendingFollowUpsPerProfile)
	}
	err = r.mutate(ctx, []rhiza.SQLStatement{
		// Keep terminal timer history bounded per workspace.
		{
			SQL: `DELETE FROM agent_timers WHERE workspace=? AND state IN ('fired','cancelled') AND timer_id NOT IN (
SELECT timer_id FROM agent_timers WHERE workspace=? AND state IN ('fired','cancelled') ORDER BY updated_at DESC, timer_id DESC LIMIT ?
)`,
			Args: []any{scoped, scoped, maxTerminalTimersPerWS},
		},
		{
			SQL:                  insertSQL,
			Args:                 insertArgs,
			ExpectedRowsAffected: one(),
		},
	})
	if err != nil {
		if existing, rerr := r.query(ctx, `SELECT 1 FROM agent_timers WHERE workspace=? AND timer_id=?`, scoped, spec.TimerID); rerr == nil && len(existing) > 0 {
			return AgentTimer{}, ErrConflict
		}
		if capacityRejected(err) {
			if maxPendingFollowUpsPerProfile > 0 && maxPendingFollowUpsPerProfile < maxPendingTimersPerWorkspace {
				return AgentTimer{}, &CapacityError{Resource: "profile pending follow-up timers", Limit: maxPendingFollowUpsPerProfile}
			}
			return AgentTimer{}, &CapacityError{Resource: "pending timers", Limit: maxPendingTimersPerWorkspace}
		}
		return AgentTimer{}, err
	}
	r.wakeTimerWorker()
	return AgentTimer{
		WorkspaceID:      spec.WorkspaceID,
		TimerID:          spec.TimerID,
		AgentID:          spec.AgentID,
		SessionKey:       spec.SessionKey,
		TargetKey:        spec.TargetKey,
		Kind:             spec.Kind,
		FireAt:           fireAt,
		CancelOnEventKey: spec.CancelOnEventKey,
		ChainDepth:       spec.ChainDepth,
		MaxChainDepth:    maxDepth,
		State:            "pending",
		CreatedAt:        now,
		UpdatedAt:        now,
	}, nil
}

// CancelTimer marks a pending timer cancelled so it will not fire.
func (r *Runtime) CancelTimer(ctx context.Context, workspace, timerID string) error {
	if err := rejectResolverReentry(ctx); err != nil {
		return err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ErrClosed
	}
	if err := validIdentity(workspace, timerID); err != nil {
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
	return r.mutate(ctx, []rhiza.SQLStatement{{
		SQL:  `UPDATE agent_timers SET state='cancelled', updated_at=? WHERE workspace=? AND timer_id=? AND state='pending'`,
		Args: []any{now, scoped, timerID},
	}})
}

// ListTimers returns pending timers for workspace (optionally filtered by targetKey).
func (r *Runtime) ListTimers(ctx context.Context, workspace, targetKey string) ([]AgentTimer, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return nil, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return nil, ErrClosed
	}
	if err := validIdentity(workspace); err != nil || len(targetKey) > 256 || strings.ContainsRune(targetKey, 0) {
		return nil, ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return nil, err
	}
	return r.listTimersLocked(ctx, scoped, workspace, "", targetKey)
}

func (r *Runtime) listTimersLocked(ctx context.Context, scopedWorkspace, publicWorkspace, agentID, targetKey string) ([]AgentTimer, error) {
	sql := `SELECT timer_id,agent_id,session_key,target_key,kind,fire_at,cancel_on_event_key,chain_depth,max_chain_depth,state,fired_request_id,created_at,updated_at FROM agent_timers WHERE workspace=? AND state='pending'`
	args := []any{scopedWorkspace}
	if agentID != "" {
		sql += ` AND agent_id=?`
		args = append(args, agentID)
	}
	if targetKey != "" {
		sql += ` AND target_key=?`
		args = append(args, targetKey)
	}
	sql += ` ORDER BY fire_at ASC, timer_id ASC LIMIT 128`
	rows, err := r.query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	out := make([]AgentTimer, 0, len(rows))
	for _, row := range rows {
		out = append(out, AgentTimer{
			WorkspaceID:      publicWorkspace,
			TimerID:          stringVal(row[0]),
			AgentID:          stringVal(row[1]),
			SessionKey:       stringVal(row[2]),
			TargetKey:        stringVal(row[3]),
			Kind:             stringVal(row[4]),
			FireAt:           int64Val(row[5]),
			CancelOnEventKey: stringVal(row[6]),
			ChainDepth:       int(int64Val(row[7])),
			MaxChainDepth:    int(int64Val(row[8])),
			State:            stringVal(row[9]),
			FiredRequestID:   stringVal(row[10]),
			CreatedAt:        int64Val(row[11]),
			UpdatedAt:        int64Val(row[12]),
		})
	}
	return out, nil
}

func (r *Runtime) timerLoop(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var watch <-chan uint64
	stopWatch := func() {}
	if w, ok := r.db.(interface {
		WatchTables(...string) (<-chan uint64, func(), error)
	}); ok {
		if ch, stop, err := w.WatchTables("agent_timers"); err == nil {
			watch, stopWatch = ch, stop
		}
	}
	defer stopWatch()
	for {
		if ctx.Err() != nil {
			return
		}
		if err := r.fireDueTimers(ctx); err != nil && ctx.Err() == nil {
			slog.Error("beesuh: firing due timers failed", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-r.timerWake:
		case _, ok := <-watch:
			if !ok {
				watch = nil
			}
		case <-ticker.C:
		}
	}
}

func (r *Runtime) fireDueTimers(ctx context.Context) error {
	if err := r.CheckManagedOwner(ctx); err != nil {
		return err
	}
	now := time.Now().UTC().Unix()
	rows, err := r.query(ctx, `SELECT t.workspace,t.timer_id,t.principal,t.request,t.fire_at,t.cron_expr,t.timezone
FROM agent_timers t
WHERE t.state='pending' AND t.fire_at<=?
  AND ((SELECT COUNT(*) FROM runs r WHERE r.workspace=t.workspace)
     + (SELECT COUNT(*) FROM capacity_run_reservations c WHERE c.workspace=t.workspace)
     + (SELECT COUNT(*) FROM agent_tasks a WHERE a.workspace=t.workspace AND a.state<>'awaiting_approval')) < ?
ORDER BY t.fire_at ASC, t.workspace ASC, t.timer_id ASC LIMIT 128`, now, r.capacity.RunsPerWorkspace)
	if err != nil || len(rows) == 0 {
		return err
	}
	firedAny := false
	skippedWorkspaces := map[string]bool{}
	for _, row := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		ws := stringVal(row[0])
		if skippedWorkspaces[ws] {
			continue
		}
		timerID := stringVal(row[1])
		principalJSON := stringVal(row[2])
		rawReq := stringVal(row[3])
		dueFireAt := int64Val(row[4])
		cronExpr := stringVal(row[5])
		tz := stringVal(row[6])
		req, decErr := decodeAgentTask(rawReq)
		if decErr != nil {
			_ = r.mutate(ctx, []rhiza.SQLStatement{{
				SQL:  `UPDATE agent_timers SET state='cancelled', updated_at=? WHERE workspace=? AND timer_id=? AND state='pending'`,
				Args: []any{now, ws, timerID},
			}})
			continue
		}
		var timerStmt rhiza.SQLStatement
		firedReqID := req.RequestID
		taskRawReq := rawReq
		if cronExpr != "" {
			nextFire, cerr := nextCronTime(cronExpr, tz, time.Unix(now, 0).UTC())
			if cerr != nil {
				_ = r.mutate(ctx, []rhiza.SQLStatement{{
					SQL:  `UPDATE agent_timers SET state='cancelled', updated_at=? WHERE workspace=? AND timer_id=? AND state='pending'`,
					Args: []any{now, ws, timerID},
				}})
				continue
			}
			firedReqID = "sched_" + digest([]string{ws, timerID, fmt.Sprint(dueFireAt)})[:32]
			req.RequestID = firedReqID
			var pObj Principal
			_ = json.Unmarshal([]byte(principalJSON), &pObj)
			if encoded, _, eErr := encodeAgentTask(pObj, req); eErr == nil {
				taskRawReq = encoded
			}
			timerStmt = rhiza.SQLStatement{
				SQL:                  `UPDATE agent_timers SET fire_at=?, fired_request_id=?, updated_at=? WHERE workspace=? AND timer_id=? AND state='pending' AND fire_at=?`,
				Args:                 []any{nextFire.UTC().Unix(), firedReqID, now, ws, timerID, dueFireAt},
				ExpectedRowsAffected: one(),
			}
		} else {
			if firedReqID == "" {
				firedReqID = "timer_" + digest([]string{ws, timerID})[:32]
			}
			timerStmt = rhiza.SQLStatement{
				SQL:                  `UPDATE agent_timers SET state='fired', fired_request_id=?, updated_at=? WHERE workspace=? AND timer_id=? AND state='pending'`,
				Args:                 []any{firedReqID, now, ws, timerID},
				ExpectedRowsAffected: one(),
			}
		}
		reqForHash := req
		reqForHash.WorkspaceID = ws
		reqForHash.RequestID = firedReqID
		hash := r.requestInputHash(reqForHash)
		err := r.mutate(ctx, []rhiza.SQLStatement{
			timerStmt,
			{
				SQL: `INSERT INTO agent_tasks(workspace,request_id,principal,request,input_hash,state,enqueued_at)
SELECT ?,?,?,?,?,'queued',?
WHERE (SELECT COUNT(*) FROM runs WHERE workspace=?) + (SELECT COUNT(*) FROM capacity_run_reservations WHERE workspace=?) + (SELECT COUNT(*) FROM agent_tasks WHERE workspace=? AND state<>'awaiting_approval') < ?
  AND (SELECT COUNT(*) FROM runs) + (SELECT COUNT(*) FROM capacity_run_reservations) + (SELECT COUNT(*) FROM agent_tasks WHERE state<>'awaiting_approval') < ?`,
				Args: []any{
					ws, firedReqID, principalJSON, taskRawReq, hash, time.Now().UnixNano(),
					ws, ws, ws, r.capacity.RunsPerWorkspace, r.capacity.RunsGlobal,
				},
				ExpectedRowsAffected: one(),
			},
		})
		if err != nil {
			if capacityRejected(err) {
				// Workspace capacity is full (or timer already settled); skip
				// remaining due timers for this workspace so other workspaces
				// are never starved.
				skippedWorkspaces[ws] = true
				continue
			}
			// Isolate per-timer conflicts (e.g. duplicate request_id already in
			// agent_tasks/runs) so one poison-pill row never halts other workspaces.
			dupRows, derr := r.query(ctx, `SELECT 1 FROM agent_tasks WHERE workspace=? AND request_id=? UNION ALL SELECT 1 FROM runs WHERE workspace=? AND request_id=? LIMIT 1`, ws, firedReqID, ws, firedReqID)
			if derr == nil && len(dupRows) > 0 {
				_ = r.mutate(ctx, []rhiza.SQLStatement{timerStmt})
				continue
			}
			slog.Error("beesuh: firing timer failed; skipping row", "workspace", ws, "timer_id", timerID, "error", err)
			continue
		}
		firedAny = true
	}
	if firedAny {
		r.wakeAgentWorker()
	}
	return nil
}

func (r *Runtime) requestInputHash(req Request) string {
	if r.native.named && req.Provider == "" {
		req.Provider = r.native.selectedProviderFor(req)
	}
	return digest(req)
}

func encodeToolResultJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}
