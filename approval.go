package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/mrchypark/rhiza"
)

// ErrAwaitingApproval is returned when a mutation tool configured with
// RequireApproval pauses the turn so an authorized reviewer can approve or
// reject the exact canonical tool arguments without holding a runtime slot.
var ErrAwaitingApproval = errors.New("beesuh: tool call awaiting approval")

// ToolApproval records a durable HITL approval gate for one tool call.
type ToolApproval struct {
	WorkspaceID string `json:"workspace_id"`
	RequestID   string `json:"request_id"`
	CallID      string `json:"call_id"`
	EffectKey   string `json:"effect_key"`
	ToolName    string `json:"tool_name"`
	ArgsSHA256  string `json:"args_sha256"`
	Status      string `json:"status"`
	Approver    string `json:"approver,omitempty"`
	DecidedAt   int64  `json:"decided_at,omitempty"`
}

// AwaitingApprovalError carries the durable ToolApproval packet when a turn
// pauses for human-in-the-loop review.
type AwaitingApprovalError struct {
	Approval ToolApproval
}

func (e *AwaitingApprovalError) Error() string {
	return fmt.Sprintf("beesuh: tool %s awaiting approval (%s)", e.Approval.ToolName, e.Approval.CallID)
}

func (e *AwaitingApprovalError) Unwrap() error { return ErrAwaitingApproval }

// checkToolApproval enforces the durable HITL gate for RequireApproval bindings.
// It returns nil only when an operator has already approved the exact args_sha256.
func (r *Runtime) checkToolApproval(ctx context.Context, req Request, callID, effectKey, toolName string, rawArgs json.RawMessage) error {
	argsHash := canonicalArgsSHA256(rawArgs)
	rows, err := r.query(ctx, `SELECT status, args_sha256, approver, decided_at FROM tool_approvals WHERE workspace=? AND request_id=? AND call_id=?`, req.WorkspaceID, req.RequestID, callID)
	if err != nil {
		return err
	}
	if len(rows) > 0 {
		status, _ := rows[0][0].(string)
		storedHash, _ := rows[0][1].(string)
		if storedHash != argsHash {
			return errors.Join(ErrConflict, errors.New("beesuh: tool approval arguments digest mismatch"))
		}
		switch status {
		case "approved":
			// Atomically consume the approval so one human decision authorizes
			// at most one tool execution.
			if err := r.mutate(ctx, []rhiza.SQLStatement{{
				SQL:                  `UPDATE tool_approvals SET status='consumed' WHERE workspace=? AND request_id=? AND call_id=? AND status='approved'`,
				Args:                 []any{req.WorkspaceID, req.RequestID, callID},
				ExpectedRowsAffected: one(),
			}}); err != nil {
				return errors.Join(ErrConflict, errors.New("beesuh: tool approval already consumed"))
			}
			return nil
		case "rejected":
			return errors.Join(ErrForbidden, errors.New("beesuh: tool call was rejected"))
		case "consumed":
			// Already consumed by a prior execution; require a fresh approval.
		default:
			return &AwaitingApprovalError{Approval: ToolApproval{
				WorkspaceID: req.WorkspaceID, RequestID: req.RequestID, CallID: callID,
				EffectKey: effectKey, ToolName: toolName, ArgsSHA256: argsHash, Status: "pending",
			}}
		}
	}
	// Real LLM providers generate fresh random tool_call IDs when a paused
	// request resumes. Match and atomically consume one existing approval for
	// the exact same (workspace, request_id, tool_name, args_sha256) so
	// resumption does not loop forever while still authorizing at most one
	// external mutation per human approval.
	priorRows, err := r.query(ctx, `SELECT call_id, status FROM tool_approvals WHERE workspace=? AND request_id=? AND tool_name=? AND args_sha256=? AND status IN ('approved','pending','rejected') ORDER BY decided_at DESC LIMIT 1`, req.WorkspaceID, req.RequestID, toolName, argsHash)
	if err != nil {
		return err
	}
	if len(priorRows) > 0 {
		priorCallID := stringVal(priorRows[0][0])
		switch stringVal(priorRows[0][1]) {
		case "approved":
			if err := r.mutate(ctx, []rhiza.SQLStatement{{
				SQL:                  `UPDATE tool_approvals SET status='consumed' WHERE workspace=? AND request_id=? AND call_id=? AND status='approved'`,
				Args:                 []any{req.WorkspaceID, req.RequestID, priorCallID},
				ExpectedRowsAffected: one(),
			}}); err != nil {
				return errors.Join(ErrConflict, errors.New("beesuh: tool approval already consumed"))
			}
			return nil
		case "rejected":
			return errors.Join(ErrForbidden, errors.New("beesuh: tool call was rejected"))
		case "pending":
			return &AwaitingApprovalError{Approval: ToolApproval{
				WorkspaceID: req.WorkspaceID, RequestID: req.RequestID, CallID: priorCallID,
				EffectKey: effectKey, ToolName: toolName, ArgsSHA256: argsHash, Status: "pending",
			}}
		}
	}
	err = r.mutate(ctx, []rhiza.SQLStatement{{
		SQL:  `INSERT INTO tool_approvals(workspace,request_id,call_id,effect_key,tool_name,args_sha256,status) VALUES(?,?,?,?,?,?,?)`,
		Args: []any{req.WorkspaceID, req.RequestID, callID, effectKey, toolName, argsHash, "pending"},
	}})
	if err != nil {
		return err
	}
	return &AwaitingApprovalError{Approval: ToolApproval{
		WorkspaceID: req.WorkspaceID, RequestID: req.RequestID, CallID: callID,
		EffectKey: effectKey, ToolName: toolName, ArgsSHA256: argsHash, Status: "pending",
	}}
}

func canonicalArgsSHA256(raw json.RawMessage) string {
	var v any
	if json.Unmarshal(raw, &v) == nil {
		if b, err := json.Marshal(v); err == nil {
			return digest(string(b))
		}
	}
	return digest(string(raw))
}

// ListPendingApprovals returns all pending HITL tool approvals for a workspace.
func (r *Runtime) ListPendingApprovals(ctx context.Context, workspace string) ([]ToolApproval, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return nil, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return nil, ErrClosed
	}
	if err := validIdentity(workspace); err != nil {
		return nil, ErrInvalidInput
	}
	if r.opts.RequireIdentity {
		var err error
		workspace, err = r.scopedWorkspace(ctx, workspace)
		if err != nil {
			return nil, err
		}
	}
	rows, err := r.query(ctx, `SELECT a.workspace,a.request_id,a.call_id,a.effect_key,a.tool_name,a.args_sha256,a.status,a.approver,a.decided_at
FROM tool_approvals a
WHERE a.workspace=? AND a.status='pending'
  AND EXISTS (SELECT 1 FROM runs r WHERE r.workspace=a.workspace AND r.request_id=a.request_id AND r.state='awaiting_approval')
ORDER BY a.request_id, a.call_id LIMIT 128`, workspace)
	if err != nil {
		return nil, err
	}
	out := make([]ToolApproval, 0, len(rows))
	for _, row := range rows {
		out = append(out, ToolApproval{
			WorkspaceID: stringVal(row[0]),
			RequestID:   stringVal(row[1]),
			CallID:      stringVal(row[2]),
			EffectKey:   stringVal(row[3]),
			ToolName:    stringVal(row[4]),
			ArgsSHA256:  stringVal(row[5]),
			Status:      stringVal(row[6]),
			Approver:    stringVal(row[7]),
			DecidedAt:   int64Val(row[8]),
		})
	}
	return out, nil
}

// DecideToolApproval approves or rejects a pending tool call after verifying
// exact args_sha256 equality. On approval, any run currently parked in
// awaiting_approval is cleared so the caller or async worker can resume it with
// the same (workspace, request_id).
func (r *Runtime) DecideToolApproval(ctx context.Context, workspace, requestID, callID, argsSHA256, approver string, approve bool) (ToolApproval, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return ToolApproval{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ToolApproval{}, ErrClosed
	}
	if err := validIdentity(workspace, requestID, callID); err != nil {
		return ToolApproval{}, ErrInvalidInput
	}
	if r.opts.RequireIdentity {
		var err error
		workspace, err = r.scopedWorkspace(ctx, workspace)
		if err != nil {
			return ToolApproval{}, err
		}
	}
	if !validHexSHA256(argsSHA256) || approver == "" || len(approver) > 256 {
		return ToolApproval{}, ErrInvalidInput
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return ToolApproval{}, err
	}
	if cancelled, err := r.cancellationRequested(ctx, workspace, requestID); err != nil {
		return ToolApproval{}, err
	} else if cancelled {
		return ToolApproval{}, errors.Join(ErrConflict, errors.New("beesuh: run has been cancelled"))
	}
	rows, err := r.query(ctx, `SELECT effect_key,tool_name,args_sha256,status FROM tool_approvals WHERE workspace=? AND request_id=? AND call_id=?`, workspace, requestID, callID)
	if err != nil {
		return ToolApproval{}, err
	}
	if len(rows) == 0 {
		return ToolApproval{}, ErrNotFound
	}
	effectKey := stringVal(rows[0][0])
	toolName := stringVal(rows[0][1])
	storedHash := stringVal(rows[0][2])
	status := stringVal(rows[0][3])
	if storedHash != argsSHA256 {
		return ToolApproval{}, errors.Join(ErrConflict, errors.New("beesuh: approval args_sha256 mismatch"))
	}
	if status != "pending" {
		return ToolApproval{}, errors.Join(ErrConflict, errors.New("beesuh: tool approval already decided"))
	}
	nextStatus := "rejected"
	if approve {
		nextStatus = "approved"
	}
	now := time.Now().UTC().Unix()
	stmts := []rhiza.SQLStatement{{
		SQL: `UPDATE tool_approvals SET status=?, approver=?, decided_at=?
WHERE workspace=? AND request_id=? AND call_id=? AND status='pending' AND args_sha256=?
  AND EXISTS (SELECT 1 FROM runs WHERE workspace=? AND request_id=? AND state='awaiting_approval')`,
		Args:                 []any{nextStatus, approver, now, workspace, requestID, callID, argsSHA256, workspace, requestID},
		ExpectedRowsAffected: one(),
	}}
	if approve {
		// Clear the paused run and its partial journal entries so the resumed
		// attempt produces a clean, valid message transcript without orphaned
		// assistant tool_calls, and automatically re-queue any parked async task.
		stmts = append(stmts,
			rhiza.SQLStatement{
				SQL:  `DELETE FROM journal WHERE workspace=? AND request_id=? AND EXISTS (SELECT 1 FROM runs WHERE workspace=? AND request_id=? AND state='awaiting_approval')`,
				Args: []any{workspace, requestID, workspace, requestID},
			},
			rhiza.SQLStatement{
				SQL:  `DELETE FROM runs WHERE workspace=? AND request_id=? AND state='awaiting_approval'`,
				Args: []any{workspace, requestID},
			},
			rhiza.SQLStatement{
				SQL:  `UPDATE agent_tasks SET state='queued' WHERE workspace=? AND request_id=? AND state='awaiting_approval'`,
				Args: []any{workspace, requestID},
			},
		)
	} else {
		cancelledJSON, _ := json.Marshal(Result{RequestID: requestID, State: "cancelled"})
		stmts = append(stmts,
			rhiza.SQLStatement{
				SQL:  `UPDATE runs SET state='cancelled', result=? WHERE workspace=? AND request_id=? AND state='awaiting_approval'`,
				Args: []any{string(cancelledJSON), workspace, requestID},
			},
			rhiza.SQLStatement{
				SQL:  `DELETE FROM agent_tasks WHERE workspace=? AND request_id=? AND state='awaiting_approval'`,
				Args: []any{workspace, requestID},
			},
		)
	}
	if err := r.mutate(ctx, stmts); err != nil {
		return ToolApproval{}, err
	}
	if approve {
		r.wakeAgentWorker()
	}
	return ToolApproval{
		WorkspaceID: workspace, RequestID: requestID, CallID: callID,
		EffectKey: effectKey, ToolName: toolName, ArgsSHA256: argsSHA256,
		Status: nextStatus, Approver: approver, DecidedAt: now,
	}, nil
}

func stringVal(v any) string {
	s, _ := v.(string)
	return s
}

func int64Val(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case float64:
		if math.IsNaN(n) || n <= float64(math.MinInt64) {
			return 0
		}
		if n >= float64(math.MaxInt64) {
			return math.MaxInt64
		}
		return int64(n)
	case int:
		return int64(n)
	default:
		return 0
	}
}
