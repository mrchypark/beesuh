package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
			return nil
		case "rejected":
			return errors.Join(ErrForbidden, errors.New("beesuh: tool call was rejected"))
		default:
			return &AwaitingApprovalError{Approval: ToolApproval{
				WorkspaceID: req.WorkspaceID, RequestID: req.RequestID, CallID: callID,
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
	if r.opts.RequireIdentity {
		var err error
		workspace, err = r.scopedWorkspace(ctx, workspace)
		if err != nil {
			return nil, err
		}
	}
	rows, err := r.query(ctx, `SELECT workspace,request_id,call_id,effect_key,tool_name,args_sha256,status,approver,decided_at FROM tool_approvals WHERE workspace=? AND status='pending' ORDER BY request_id, call_id LIMIT 128`, workspace)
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
		SQL:                  `UPDATE tool_approvals SET status=?, approver=?, decided_at=? WHERE workspace=? AND request_id=? AND call_id=? AND status='pending' AND args_sha256=?`,
		Args:                 []any{nextStatus, approver, now, workspace, requestID, callID, argsSHA256},
		ExpectedRowsAffected: one(),
	}}
	if approve {
		// Allow the paused run to resume cleanly with the exact same request_id.
		stmts = append(stmts, rhiza.SQLStatement{
			SQL:  `DELETE FROM runs WHERE workspace=? AND request_id=? AND state='awaiting_approval'`,
			Args: []any{workspace, requestID},
		})
	} else {
		cancelledJSON, _ := json.Marshal(Result{RequestID: requestID, State: "cancelled"})
		stmts = append(stmts, rhiza.SQLStatement{
			SQL:  `UPDATE runs SET state='cancelled', result=? WHERE workspace=? AND request_id=? AND state='awaiting_approval'`,
			Args: []any{string(cancelledJSON), workspace, requestID},
		})
	}
	if err := r.mutate(ctx, stmts); err != nil {
		return ToolApproval{}, err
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
		return int64(n)
	case int:
		return int64(n)
	default:
		return 0
	}
}
