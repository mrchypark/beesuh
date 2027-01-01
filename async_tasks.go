package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mrchypark/beesuh/auth"
	"github.com/mrchypark/rhiza"
)

const maxAgentTaskBytes = 64 << 10

type agentTaskPayload struct {
	WorkspaceID      string          `json:"workspace_id"`
	SessionKey       string          `json:"session_key"`
	RequestID        string          `json:"request_id"`
	Provider         string          `json:"provider,omitempty"`
	ModelTier        string          `json:"model_tier,omitempty"`
	AgentID          string          `json:"agent_id,omitempty"`
	TargetKey        string          `json:"target_key,omitempty"`
	ChainDepth       int             `json:"chain_depth,omitempty"`
	MaxChainDepth    int             `json:"max_chain_depth,omitempty"`
	ConnectionID     string          `json:"connection_id,omitempty"`
	ToolConnectionID string          `json:"tool_connection_id,omitempty"`
	Prompt           agentTaskPrompt `json:"prompt"`
	Timeout          time.Duration   `json:"timeout_ns,omitempty"`
}

type agentTaskPrompt struct {
	System string          `json:"system,omitempty"`
	Text   string          `json:"text"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

type agentTask struct {
	workspace, requestID, principal, request, hash, state, failureCategory string
	enqueuedAt                                                             int64
	leaseEpoch                                                             int64
}

type agentTaskWorkerKey struct{}

func isAgentTaskWorker(ctx context.Context) bool { return ctx.Value(agentTaskWorkerKey{}) != nil }

// Enqueue durably accepts a request without resolving its credential or
// dispatching it. Run remains the sole execution path.
func (r *Runtime) Enqueue(ctx context.Context, req Request) (Result, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return Result{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return Result{}, ErrClosed
	}

	var principal Principal
	var err error
	if r.opts.RequireIdentity {
		principal, err = r.requirePrincipal(ctx)
		if err != nil {
			return Result{}, err
		}
	}

	prepared, _, hash, err := r.prepareRun(ctx, req)
	if err != nil {
		return Result{}, err
	}
	if r.runFenceHolds(prepared.WorkspaceID) {
		return Result{}, ErrUncertain
	}
	payload, principalJSON, err := encodeAgentTask(principal, req)
	if err != nil {
		return Result{}, err
	}
	if out, found, err := r.enqueuePrevious(ctx, prepared, hash); found || err != nil {
		return out, err
	}
	requested, err := r.cancellationRequested(ctx, prepared.WorkspaceID, prepared.RequestID)
	if err != nil {
		return Result{}, err
	}
	if requested {
		return cancelledResult(prepared.RequestID), nil
	}
	if r.opts.RequireIdentity {
		if r.opts.PrepareAsync == nil {
			return Result{}, auth.ErrUnavailable
		}
		_, cleanup, err := r.prepareAsyncContext(WithPrincipal(context.Background(), principal), principal)
		cleanup()
		if err != nil {
			return Result{}, auth.ErrUnavailable
		}
	}

	unlock, err := r.lockSession(ctx, "request\x00"+prepared.WorkspaceID+"\x00"+prepared.RequestID)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	if err := r.lockCancellation(ctx); err != nil {
		return Result{}, err
	}
	defer r.cancelMu.Unlock()
	if out, found, err := r.enqueuePrevious(ctx, prepared, hash); found || err != nil {
		return out, err
	}
	requested, err = r.cancellationRequested(ctx, prepared.WorkspaceID, prepared.RequestID)
	if err != nil {
		return Result{}, err
	}
	if requested {
		return cancelledResult(prepared.RequestID), nil
	}

	err = r.mutate(ctx, []rhiza.SQLStatement{{SQL: `INSERT INTO agent_tasks(workspace,request_id,principal,request,input_hash,state,enqueued_at)
SELECT ?,?,?,?,?,'queued',?
WHERE (SELECT COUNT(*) FROM runs WHERE workspace=?) + (SELECT COUNT(*) FROM capacity_run_reservations WHERE workspace=?) + (SELECT COUNT(*) FROM agent_tasks WHERE workspace=? AND state<>'awaiting_approval') < ?
  AND (SELECT COUNT(*) FROM runs) + (SELECT COUNT(*) FROM capacity_run_reservations) + (SELECT COUNT(*) FROM agent_tasks WHERE state<>'awaiting_approval') < ?`, Args: []any{
		prepared.WorkspaceID, prepared.RequestID, principalJSON, payload, hash, time.Now().UnixNano(),
		prepared.WorkspaceID, prepared.WorkspaceID, prepared.WorkspaceID, r.capacity.RunsPerWorkspace,
		r.capacity.RunsGlobal,
	}, ExpectedRowsAffected: one()}})
	if err != nil {
		if out, found, readErr := r.enqueuePrevious(ctx, prepared, hash); found || readErr != nil {
			return out, readErr
		}
		if capacityRejected(err) {
			return Result{}, r.agentTaskCapacityError(ctx, prepared.WorkspaceID)
		}
		return Result{}, err
	}
	r.wakeAgentWorker()
	return Result{RequestID: prepared.RequestID, State: "queued"}, nil
}

func (r *Runtime) agentTaskCapacityError(ctx context.Context, workspace string) error {
	rows, err := r.query(ctx, "SELECT (SELECT COUNT(*) FROM runs WHERE workspace=?) + (SELECT COUNT(*) FROM capacity_run_reservations WHERE workspace=?) + (SELECT COUNT(*) FROM agent_tasks WHERE workspace=? AND state<>'awaiting_approval'), (SELECT COUNT(*) FROM runs) + (SELECT COUNT(*) FROM capacity_run_reservations) + (SELECT COUNT(*) FROM agent_tasks WHERE state<>'awaiting_approval')", workspace, workspace, workspace)
	if err == nil && len(rows) == 1 {
		perWorkspace, _ := rows[0][0].(int64)
		global, _ := rows[0][1].(int64)
		if global >= int64(r.capacity.RunsGlobal) {
			return &CapacityError{Resource: "agent tasks global", Limit: r.capacity.RunsGlobal}
		}
		if perWorkspace >= int64(r.capacity.RunsPerWorkspace) {
			return &CapacityError{Resource: "agent tasks", Limit: r.capacity.RunsPerWorkspace}
		}
	}
	return &CapacityError{Resource: "agent tasks", Limit: r.capacity.RunsPerWorkspace}
}

func (r *Runtime) enqueuePrevious(ctx context.Context, req Request, hash string) (Result, bool, error) {
	rows, err := r.query(ctx, `SELECT input_hash,state,result FROM runs WHERE workspace=? AND request_id=?`, req.WorkspaceID, req.RequestID)
	if err != nil {
		return Result{}, false, err
	}
	if len(rows) != 0 {
		if rows[0][0] != hash {
			return Result{}, true, ErrConflict
		}
		if rows[0][1] == "running" {
			return Result{RequestID: req.RequestID, State: "running"}, true, nil
		}
		var out Result
		if err := json.Unmarshal([]byte(rows[0][2].(string)), &out); err != nil {
			return Result{}, true, err
		}
		if out.State == "awaiting_approval" {
			return out, true, ErrAwaitingApproval
		}
		if out.State != "succeeded" && out.State != "cancelled" {
			return out, true, replayFailure(out.FailureCategory, out.Error)
		}
		return out, true, nil
	}
	return r.previousAgentTask(ctx, req, hash)
}

func (r *Runtime) previousAgentTask(ctx context.Context, req Request, hash string) (Result, bool, error) {
	task, found, err := r.agentTask(ctx, req.WorkspaceID, req.RequestID)
	if err != nil || !found {
		return Result{}, found, err
	}
	if task.hash != hash {
		return Result{}, true, ErrConflict
	}
	switch task.state {
	case "queued", "running":
		return Result{RequestID: req.RequestID, State: task.state}, true, nil
	case "awaiting_approval":
		return Result{RequestID: req.RequestID, State: "awaiting_approval"}, true, ErrAwaitingApproval
	case "blocked":
		message := PublicFailureMessage(task.failureCategory)
		return Result{RequestID: req.RequestID, State: "blocked", FailureCategory: task.failureCategory, Error: message}, true, replayFailure(task.failureCategory, message)
	default:
		return Result{}, true, ErrInvalidInput
	}
}

func encodeAgentTask(principal Principal, req Request) (string, string, error) {
	p := agentTaskPayload{
		WorkspaceID: req.WorkspaceID, SessionKey: req.SessionKey, RequestID: req.RequestID,
		Provider: req.Provider, ModelTier: req.ModelTier, AgentID: req.AgentID,
		TargetKey: req.TargetKey, ChainDepth: req.ChainDepth, MaxChainDepth: req.MaxChainDepth,
		ConnectionID: req.ConnectionID, ToolConnectionID: req.ToolConnectionID,
		Prompt:  agentTaskPrompt{System: req.Prompt.System, Text: req.Prompt.Text, Schema: req.Prompt.Schema},
		Timeout: req.Timeout,
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", "", errors.Join(ErrInvalidInput, err)
	}
	pb, err := json.Marshal(principal)
	if err != nil {
		return "", "", errors.Join(ErrInvalidInput, err)
	}
	if len(b)+len(pb) > maxAgentTaskBytes {
		return "", "", errors.Join(ErrInvalidInput, errors.New("beesuh: asynchronous task payload exceeds 64 KiB"))
	}
	return string(b), string(pb), nil
}

func decodeAgentTask(raw string) (Request, error) {
	var p agentTaskPayload
	if err := decodeAgentJSON(raw, &p); err != nil {
		return Request{}, err
	}
	req := Request{
		WorkspaceID: p.WorkspaceID, SessionKey: p.SessionKey, RequestID: p.RequestID,
		Provider: p.Provider, ModelTier: p.ModelTier, AgentID: p.AgentID,
		TargetKey: p.TargetKey, ChainDepth: p.ChainDepth, MaxChainDepth: p.MaxChainDepth,
		ConnectionID: p.ConnectionID, ToolConnectionID: p.ToolConnectionID,
		Prompt: Prompt{System: p.Prompt.System, Text: p.Prompt.Text, Schema: p.Prompt.Schema}, Timeout: p.Timeout,
	}
	return req, nil
}

func decodeAgentJSON(raw string, out any) error {
	if len(raw) > maxAgentTaskBytes {
		return errors.New("beesuh: asynchronous task payload exceeds 64 KiB")
	}
	d := json.NewDecoder(strings.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		return err
	}
	if err := d.Decode(new(any)); err != io.EOF {
		if err == nil {
			return errors.New("beesuh: trailing asynchronous task data")
		}
		return err
	}
	return nil
}

func decodeAgentPrincipal(raw string) (Principal, error) {
	var p Principal
	if len(raw) > 4096 {
		return p, ErrUnauthenticated
	}
	if err := decodeAgentJSON(raw, &p); err != nil || !validOrganizationID(p.OrganizationID) || !validOrganizationID(p.AgentInstanceID) || validIdentity(p.UserID, p.WorkspaceID) != nil || strings.ContainsAny(p.UserID+p.WorkspaceID, "\r\n") || !utf8.ValidString(p.UserID+p.WorkspaceID) {
		return Principal{}, ErrUnauthenticated
	}
	return p, nil
}

func (r *Runtime) prepareAsyncContext(ctx context.Context, p Principal) (context.Context, func(), error) {
	if !r.opts.RequireIdentity {
		return ctx, func() {}, nil
	}
	if r.opts.PrepareAsync == nil {
		return nil, func() {}, auth.ErrUnavailable
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return nil, func() {}, err
	}
	hookCtx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	prepared, err := r.opts.PrepareAsync(WithPrincipal(hookCtx, p), p)
	if err != nil || prepared == nil {
		cancel()
		return nil, func() {}, auth.ErrUnavailable
	}
	return WithPrincipal(prepared, p), cancel, nil
}

func (r *Runtime) wakeAgentWorker() {
	select {
	case r.agentWake <- struct{}{}:
	default:
	}
}

// StartAgentWorker reconciles durable intent and starts one FIFO worker. The
// worker can idle without PrepareAsync; Enqueue remains closed in that case.
func (r *Runtime) StartAgentWorker(ctx context.Context) error {
	for {
		r.workerMu.Lock()
		if r.workerClosing {
			r.workerMu.Unlock()
			return ErrClosed
		}
		r.life.RLock()
		if r.closed {
			r.life.RUnlock()
			r.workerMu.Unlock()
			return ErrClosed
		}
		if r.workerDone == nil {
			if ctx.Err() == nil {
				if err := r.reconcileAgentTasks(ctx); err != nil {
					r.life.RUnlock()
					r.workerMu.Unlock()
					return err
				}
			}
			workerCtx, cancel := context.WithCancel(ctx)
			done := make(chan struct{})
			r.workerCtx, r.workerCancel, r.workerDone = workerCtx, cancel, done
			go func() {
				var loops sync.WaitGroup
				loops.Add(2)
				go func() {
					defer loops.Done()
					r.agentLoop(workerCtx)
				}()
				go func() {
					defer loops.Done()
					r.timerLoop(workerCtx)
				}()
				loops.Wait()
				r.workerMu.Lock()
				if !r.workerClosing && r.workerDone == done {
					r.workerCtx, r.workerCancel, r.workerDone = nil, nil, nil
				}
				r.workerMu.Unlock()
				close(done)
			}()
			r.life.RUnlock()
			r.workerMu.Unlock()
			return nil
		}
		if r.workerCtx != nil && r.workerCtx.Err() == nil {
			r.life.RUnlock()
			r.workerMu.Unlock()
			return nil
		}
		done := r.workerDone
		r.life.RUnlock()
		r.workerMu.Unlock()
		<-done
	}
}

func (r *Runtime) stopAgentWorker() {
	r.workerMu.Lock()
	r.workerClosing = true
	cancel, done := r.workerCancel, r.workerDone
	r.workerMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

// A previous managed owner's claim may still be in flight. Absence of a
// run is not authority to dispatch it again, even during ordinary polling.
func (r *Runtime) interruptedAgentTask() rhiza.SQLStatement {
	if r.isManaged() {
		return rhiza.SQLStatement{SQL: `UPDATE agent_tasks SET state='blocked',failure_category=? WHERE state='running'`, Args: []any{FailureRequestConflict}}
	}
	return rhiza.SQLStatement{SQL: `UPDATE agent_tasks SET state='queued' WHERE state='running' AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id)`}
}

func (r *Runtime) reconcileAgentTasks(ctx context.Context) error {
	if err := r.CheckManagedOwner(ctx); err != nil {
		return err
	}
	if r.isMultiWorker() {
		if err := r.mutate(ctx, []rhiza.SQLStatement{
			{SQL: `DELETE FROM agent_tasks WHERE EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id AND runs.state NOT IN ('running','awaiting_approval'))`},
			{SQL: `DELETE FROM agent_tasks WHERE EXISTS (SELECT 1 FROM run_cancellations WHERE run_cancellations.workspace=agent_tasks.workspace AND run_cancellations.request_id=agent_tasks.request_id)`},
		}); err != nil {
			return err
		}
		return r.reclaimExpiredAgentTasks(ctx)
	}
	return r.mutate(ctx, []rhiza.SQLStatement{
		{SQL: `DELETE FROM agent_tasks WHERE EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id AND runs.state <> 'awaiting_approval')`},
		{SQL: `DELETE FROM agent_tasks WHERE EXISTS (SELECT 1 FROM run_cancellations WHERE run_cancellations.workspace=agent_tasks.workspace AND run_cancellations.request_id=agent_tasks.request_id)`},
		// Recover tasks whose worker crashed after runs.state='awaiting_approval'
		// was committed but before finishAgentTask parked agent_tasks.
		{SQL: `UPDATE agent_tasks SET state='awaiting_approval'
WHERE state='running'
  AND EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id AND runs.state='awaiting_approval')
  AND EXISTS (SELECT 1 FROM tool_approvals WHERE tool_approvals.workspace=agent_tasks.workspace AND tool_approvals.request_id=agent_tasks.request_id AND tool_approvals.status='pending')`},
		r.interruptedAgentTask(),
	})
}

func (r *Runtime) agentLoop(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	var watch <-chan uint64
	stopWatch := func() {}
	if w, ok := r.db.(interface {
		WatchTables(...string) (<-chan uint64, func(), error)
	}); ok {
		if ch, stop, err := w.WatchTables("agent_tasks"); err == nil {
			watch, stopWatch = ch, stop
		}
	}
	defer stopWatch()
	maxWorkers := max(1, r.opts.MaxConcurrent)
	maxPerWorkspace := r.opts.MaxConcurrentPerWorkspace
	sem := make(chan struct{}, maxWorkers)
	var wg sync.WaitGroup
	defer wg.Wait()
	var inFlightMu sync.Mutex
	inFlightSessions := map[string]bool{}
	inFlightTargets := map[string]bool{}
	inFlightByWorkspace := map[string]int{}
	inFlightCount := 0
	for {
		for ctx.Err() == nil {
			select {
			case sem <- struct{}{}:
			default:
				goto waitWake
			}
			inFlightMu.Lock()
			busy := make(map[string]bool, len(inFlightSessions))
			for k := range inFlightSessions {
				busy[k] = true
			}
			busyTargets := make(map[string]bool, len(inFlightTargets))
			for k := range inFlightTargets {
				busyTargets[k] = true
			}
			var busyWorkspaces map[string]bool
			if maxPerWorkspace > 0 {
				busyWorkspaces = make(map[string]bool, len(inFlightByWorkspace))
				for ws, count := range inFlightByWorkspace {
					if count >= maxPerWorkspace {
						busyWorkspaces[ws] = true
					}
				}
			}
			idle := inFlightCount == 0
			inFlightMu.Unlock()

			task, sessionKey, targetKey, found, err := r.claimAgentTaskWithLimits(ctx, busy, busyTargets, busyWorkspaces, idle)
			if err != nil {
				<-sem
				if ctx.Err() == nil {
					slog.Error("beesuh: claiming agent task failed", "error", err)
				}
				break
			}
			if !found {
				<-sem
				break
			}
			inFlightMu.Lock()
			inFlightSessions[sessionKey] = true
			if targetKey != "" {
				inFlightTargets[targetKey] = true
			}
			inFlightByWorkspace[task.workspace]++
			inFlightCount++
			inFlightMu.Unlock()
			wg.Add(1)
			go func(t agentTask, sk, tk string) {
				defer wg.Done()
				defer func() {
					inFlightMu.Lock()
					delete(inFlightSessions, sk)
					if tk != "" {
						delete(inFlightTargets, tk)
					}
					if n := inFlightByWorkspace[t.workspace] - 1; n <= 0 {
						delete(inFlightByWorkspace, t.workspace)
					} else {
						inFlightByWorkspace[t.workspace] = n
					}
					inFlightCount--
					inFlightMu.Unlock()
					<-sem
					r.wakeAgentWorker()
				}()
				r.processAgentTask(ctx, t)
			}(task, sessionKey, targetKey)
		}
	waitWake:
		select {
		case <-ctx.Done():
			return
		case <-r.agentWake:
		case _, ok := <-watch:
			if !ok {
				watch = nil
			}
		case <-ticker.C:
		}
	}
}

func (r *Runtime) claimAgentTaskFor(ctx context.Context, busySessions map[string]bool, noLocalInFlight bool) (agentTask, string, bool, error) {
	t, sk, _, found, err := r.claimAgentTaskWithLimits(ctx, busySessions, nil, nil, noLocalInFlight)
	return t, sk, found, err
}

func (r *Runtime) claimAgentTaskWithLimits(ctx context.Context, busySessions, busyTargets, busyWorkspaces map[string]bool, noLocalInFlight bool) (agentTask, string, string, bool, error) {
	if err := r.CheckManagedOwner(ctx); err != nil {
		return agentTask{}, "", "", false, err
	}
	// The poll is only a hint. A concurrent enqueue wakes the worker; the
	// fenced conditional update below remains the authority to dispatch.
	if r.isManaged() {
		rows, err := r.query(ctx, `SELECT 1 FROM agent_tasks WHERE state IN ('queued','running') LIMIT 1`)
		if err != nil || len(rows) == 0 {
			return agentTask{}, "", "", false, err
		}
	}
	r.cancelMu.Lock()
	defer r.cancelMu.Unlock()
	cleanupSQL := `DELETE FROM agent_tasks WHERE EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id AND runs.state <> 'awaiting_approval')`
	if r.isMultiWorker() {
		cleanupSQL = `DELETE FROM agent_tasks WHERE EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id AND runs.state NOT IN ('running','awaiting_approval'))`
	}
	cleanupStmts := []rhiza.SQLStatement{
		{SQL: cleanupSQL},
	}
	if !r.isMultiWorker() && noLocalInFlight {
		cleanupStmts = append(cleanupStmts, r.interruptedAgentTask())
	}
	if err := r.mutate(ctx, cleanupStmts); err != nil {
		return agentTask{}, "", "", false, err
	}
	if r.isMultiWorker() {
		if err := r.reclaimExpiredAgentTasks(ctx); err != nil {
			return agentTask{}, "", "", false, err
		}
	}
	rows, err := r.query(ctx, `SELECT workspace,request_id,principal,request,input_hash,state,failure_category,enqueued_at FROM agent_tasks WHERE state='queued' ORDER BY enqueued_at,workspace,request_id LIMIT 128`)
	if err != nil || len(rows) == 0 {
		return agentTask{}, "", "", false, err
	}
	for _, row := range rows {
		task, err := taskFromRow(row)
		if err != nil {
			return agentTask{}, "", "", false, err
		}
		if busyWorkspaces[task.workspace] {
			continue
		}
		sk := task.workspace + "\x00" + task.requestID
		tk := ""
		sessionLeaseKey := "session\x00" + task.workspace + "\x00" + task.requestID
		targetLeaseKey := ""
		if decoded, decErr := decodeAgentTask(task.request); decErr == nil {
			sk = task.workspace + "\x00" + decoded.SessionKey
			sessionLeaseKey = "session\x00" + task.workspace + "\x00" + decoded.SessionKey
			if decoded.TargetKey != "" {
				tk = task.workspace + "\x00" + decoded.AgentID + "\x00" + decoded.TargetKey
				targetLeaseKey = "target\x00" + task.workspace + "\x00" + decoded.AgentID + "\x00" + decoded.TargetKey
			}
		}
		if busySessions[sk] || (tk != "" && busyTargets[tk]) {
			continue
		}
		requested, err := r.cancellationRequested(ctx, task.workspace, task.requestID)
		if err != nil {
			return agentTask{}, "", "", false, err
		}
		if requested {
			if err := r.deleteAgentTask(ctx, task.workspace, task.requestID); err != nil {
				return agentTask{}, "", "", false, err
			}
			continue
		}
		if r.isMultiWorker() {
			nowMs := time.Now().UTC().UnixMilli()
			untilMs := nowMs + r.leaseTTL().Milliseconds()
			err = r.mutate(ctx, []rhiza.SQLStatement{{
				SQL: `UPDATE agent_tasks
SET state='running', lease_owner=?, lease_until=?, lease_epoch=lease_epoch+1
WHERE workspace=? AND request_id=? AND state='queued'
  AND NOT EXISTS (SELECT 1 FROM session_leases WHERE lease_key=? AND lease_until>?)
  AND (?='' OR NOT EXISTS (SELECT 1 FROM session_leases WHERE lease_key=? AND lease_until>?))`,
				Args: []any{
					r.opts.WorkerID, untilMs, task.workspace, task.requestID,
					sessionLeaseKey, nowMs, targetLeaseKey, targetLeaseKey, nowMs,
				},
				ExpectedRowsAffected: one(),
			}})
			if err != nil {
				if capacityRejected(err) {
					// Another peer claimed this task or holds its session/target lease.
					continue
				}
				return agentTask{}, "", "", false, err
			}
			epRows, qerr := r.query(ctx, `SELECT lease_epoch FROM agent_tasks WHERE workspace=? AND request_id=? AND lease_owner=?`, task.workspace, task.requestID, r.opts.WorkerID)
			if qerr != nil || len(epRows) != 1 {
				continue
			}
			task.leaseEpoch = int64Val(epRows[0][0])
		} else {
			err = r.mutate(ctx, []rhiza.SQLStatement{{SQL: `UPDATE agent_tasks SET state='running' WHERE workspace=? AND request_id=? AND state='queued'`, Args: []any{task.workspace, task.requestID}, ExpectedRowsAffected: one()}})
			if err != nil {
				return agentTask{}, "", "", false, err
			}
		}
		task.state = "running"
		return task, sk, tk, true, nil
	}
	return agentTask{}, "", "", false, nil
}

func (r *Runtime) processAgentTask(ctx context.Context, task agentTask) {
	if err := r.CheckManagedOwner(ctx); err != nil {
		return
	}
	if r.isMultiWorker() && task.leaseEpoch > 0 {
		var stopTaskLease func()
		ctx, stopTaskLease = r.startTaskLeaseRenewal(ctx, task.workspace, task.requestID, task.leaseEpoch)
		defer stopTaskLease()
	}
	req, err := decodeAgentTask(task.request)
	if err != nil {
		r.blockAgentTaskWithLease(task.workspace, task.requestID, task.leaseEpoch, errors.Join(ErrInvalidInput, err))
		return
	}
	base := ctx
	cleanup := func() {}
	defer func() { cleanup() }()
	var principal Principal
	if r.opts.RequireIdentity {
		principal, err = decodeAgentPrincipal(task.principal)
		if err == nil {
			base, cleanup, err = r.prepareAsyncContext(ctx, principal)
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			r.blockAgentTaskWithLease(task.workspace, task.requestID, task.leaseEpoch, err)
			return
		}
	}
	prepared, _, hash, err := r.prepareRun(base, req)
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		r.blockAgentTaskWithLease(task.workspace, task.requestID, task.leaseEpoch, err)
		return
	}
	if prepared.WorkspaceID != task.workspace || prepared.RequestID != task.requestID || hash != task.hash {
		r.blockAgentTaskWithLease(task.workspace, task.requestID, task.leaseEpoch, ErrConflict)
		return
	}
	workerCtx := context.WithValue(base, agentTaskWorkerKey{}, true)
	if err := r.CheckManagedOwner(workerCtx); err != nil {
		return
	}
	res, runErr := r.Run(workerCtx, req)
	r.finishAgentTask(ctx, task, runErr)
	r.emitOutcome(ctx, req, res, runErr)
}

func (r *Runtime) finishAgentTask(ctx context.Context, task agentTask, runErr error) {
	cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	rows, err := r.query(cleanup, `SELECT state FROM runs WHERE workspace=? AND request_id=?`, task.workspace, task.requestID)
	if err != nil {
		slog.Error("beesuh: checking completed agent task failed", "workspace", task.workspace, "request", task.requestID, "error", err)
		return
	}
	if errors.Is(runErr, ErrAwaitingApproval) {
		cancelledJSON, _ := json.Marshal(Result{RequestID: task.requestID, State: "cancelled"})
		leaseCond := ""
		leaseArgs := []any{}
		if r.isMultiWorker() && task.leaseEpoch > 0 {
			leaseCond = " AND lease_owner=? AND lease_epoch=?"
			leaseArgs = []any{r.opts.WorkerID, task.leaseEpoch}
		}
		if err := r.mutate(cleanup, []rhiza.SQLStatement{
			// Case 1: Approval is still pending -> park task as awaiting_approval.
			{
				SQL: `UPDATE agent_tasks SET state='awaiting_approval', lease_owner='', lease_until=0
WHERE workspace=? AND request_id=? AND state='running'` + leaseCond + `
  AND EXISTS (SELECT 1 FROM tool_approvals WHERE workspace=? AND request_id=? AND status='pending')`,
				Args: append(append([]any{task.workspace, task.requestID}, leaseArgs...), task.workspace, task.requestID),
			},
			// Case 2: Rejected before finishAgentTask ran -> cancel run and remove task.
			{
				SQL: `UPDATE runs SET state='cancelled', result=?
WHERE workspace=? AND request_id=? AND state='awaiting_approval'
  AND EXISTS (SELECT 1 FROM tool_approvals WHERE workspace=? AND request_id=? AND status='rejected')`,
				Args: []any{string(cancelledJSON), task.workspace, task.requestID, task.workspace, task.requestID},
			},
			{
				SQL: `DELETE FROM agent_tasks
WHERE workspace=? AND request_id=? AND state='running'` + leaseCond + `
  AND EXISTS (SELECT 1 FROM tool_approvals WHERE workspace=? AND request_id=? AND status='rejected')`,
				Args: append(append([]any{task.workspace, task.requestID}, leaseArgs...), task.workspace, task.requestID),
			},
			// Case 3: Approved before finishAgentTask ran -> clear parked run and its partial journal, then re-queue immediately.
			{
				SQL: `DELETE FROM journal
WHERE workspace=? AND request_id=?
  AND EXISTS (SELECT 1 FROM runs WHERE workspace=? AND request_id=? AND state='awaiting_approval')
  AND NOT EXISTS (SELECT 1 FROM tool_approvals WHERE workspace=? AND request_id=? AND status IN ('pending','rejected'))`,
				Args: []any{task.workspace, task.requestID, task.workspace, task.requestID, task.workspace, task.requestID},
			},
			{
				SQL: `DELETE FROM runs
WHERE workspace=? AND request_id=? AND state='awaiting_approval'
  AND NOT EXISTS (SELECT 1 FROM tool_approvals WHERE workspace=? AND request_id=? AND status IN ('pending','rejected'))`,
				Args: []any{task.workspace, task.requestID, task.workspace, task.requestID},
			},
			{
				SQL: `UPDATE agent_tasks SET state='queued', lease_owner='', lease_until=0
WHERE workspace=? AND request_id=? AND state='running'` + leaseCond + `
  AND NOT EXISTS (SELECT 1 FROM tool_approvals WHERE workspace=? AND request_id=? AND status IN ('pending','rejected'))`,
				Args: append(append([]any{task.workspace, task.requestID}, leaseArgs...), task.workspace, task.requestID),
			},
		}); err != nil {
			slog.Error("beesuh: settling awaiting_approval agent task failed", "workspace", task.workspace, "request", task.requestID, "error", err)
			return
		}
		r.wakeAgentWorker()
		return
	}
	if len(rows) != 0 {
		if r.isMultiWorker() && task.leaseEpoch > 0 {
			if err := r.mutate(cleanup, []rhiza.SQLStatement{{
				SQL:  `DELETE FROM agent_tasks WHERE workspace=? AND request_id=? AND lease_owner=? AND lease_epoch=?`,
				Args: []any{task.workspace, task.requestID, r.opts.WorkerID, task.leaseEpoch},
			}}); err != nil {
				slog.Error("beesuh: deleting completed agent task failed", "workspace", task.workspace, "request", task.requestID, "error", err)
			}
			return
		}
		if err := r.deleteAgentTask(cleanup, task.workspace, task.requestID); err != nil {
			slog.Error("beesuh: deleting completed agent task failed", "workspace", task.workspace, "request", task.requestID, "error", err)
		}
		return
	}
	requested, cancelErr := r.cancellationRequested(cleanup, task.workspace, task.requestID)
	if cancelErr != nil {
		slog.Error("beesuh: checking agent task cancellation failed", "workspace", task.workspace, "request", task.requestID, "error", cancelErr)
		return
	}
	if requested {
		if err := r.deleteAgentTask(cleanup, task.workspace, task.requestID); err != nil {
			slog.Error("beesuh: deleting cancelled agent task failed", "workspace", task.workspace, "request", task.requestID, "error", err)
		}
		return
	}
	if ctx.Err() != nil {
		// Reconciliation distinguishes direct shutdown from managed handoff.
		return
	}
	r.blockAgentTaskWithLease(task.workspace, task.requestID, task.leaseEpoch, runErr)
}

func (r *Runtime) blockAgentTask(workspace, request string, err error) {
	r.blockAgentTaskWithLease(workspace, request, 0, err)
}

func (r *Runtime) blockAgentTaskWithLease(workspace, request string, leaseEpoch int64, err error) {
	category := FailureCategory(err)
	if category == "" {
		category = FailureUpstream
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sql := `UPDATE agent_tasks SET state='blocked',failure_category=?,lease_owner='',lease_until=0 WHERE workspace=? AND request_id=? AND state='running'`
	args := []any{category, workspace, request}
	if r.isMultiWorker() && leaseEpoch > 0 {
		sql += ` AND lease_owner=? AND lease_epoch=?`
		args = append(args, r.opts.WorkerID, leaseEpoch)
	}
	if err := r.mutate(ctx, []rhiza.SQLStatement{{SQL: sql, Args: args}}); err != nil {
		slog.Error("beesuh: blocking agent task failed", "workspace", workspace, "request", request, "error", err)
	}
}

func (r *Runtime) deleteAgentTask(ctx context.Context, workspace, request string) error {
	return r.mutate(ctx, []rhiza.SQLStatement{{SQL: `DELETE FROM agent_tasks WHERE workspace=? AND request_id=?`, Args: []any{workspace, request}}})
}

func (r *Runtime) agentTask(ctx context.Context, workspace, request string) (agentTask, bool, error) {
	rows, err := r.query(ctx, `SELECT workspace,request_id,principal,request,input_hash,state,failure_category,enqueued_at FROM agent_tasks WHERE workspace=? AND request_id=?`, workspace, request)
	if err != nil || len(rows) == 0 {
		return agentTask{}, false, err
	}
	task, err := taskFromRow(rows[0])
	return task, err == nil, err
}

func taskFromRow(row []any) (agentTask, error) {
	if len(row) != 8 {
		return agentTask{}, fmt.Errorf("beesuh: invalid agent task row")
	}
	workspace, a := row[0].(string)
	requestID, b := row[1].(string)
	principal, c := row[2].(string)
	request, d := row[3].(string)
	hash, e := row[4].(string)
	state, f := row[5].(string)
	category, g := row[6].(string)
	enqueued, h := row[7].(int64)
	if !a || !b || !c || !d || !e || !f || !g || !h {
		return agentTask{}, fmt.Errorf("beesuh: invalid agent task row")
	}
	return agentTask{workspace: workspace, requestID: requestID, principal: principal, request: request, hash: hash, state: state, failureCategory: category, enqueuedAt: enqueued}, nil
}

func agentTaskResult(request, state, category string) Result {
	out := Result{RequestID: request, State: state, FailureCategory: category}
	if category != "" {
		out.Error = PublicFailureMessage(category)
	}
	return out
}
