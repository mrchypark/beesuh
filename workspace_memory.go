package beesuh

import (
	"context"
	"errors"
	"strings"

	"github.com/mrchypark/rhiza"
)

// WorkspaceMemorySessionKey is the reserved session key used to persist pinned
// user or role memories shared across all sessions within the same workspace.
const WorkspaceMemorySessionKey = "__workspace__"

// WorkspaceMemory is a pinned durable note shared across every session in a
// workspace (for example, user preferences or role persona directives).
type WorkspaceMemory struct {
	Name          string `json:"name"`
	Content       string `json:"content"`
	SourceRequest string `json:"source_request,omitempty"`
}

// SetWorkspaceMemory creates or updates a pinned note shared across every
// session in workspace.
func (r *Runtime) SetWorkspaceMemory(ctx context.Context, workspace, name, content string) error {
	if err := rejectResolverReentry(ctx); err != nil {
		return err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ErrClosed
	}
	name = strings.TrimSpace(name)
	if err := validIdentity(workspace); err != nil || name == "" || len(name) > 64 || len(content) == 0 || len(content) > 2048 {
		return ErrInvalidInput
	}
	if !memoryRecallItemFits(memoryRecallItem{Name: name, Content: content, Scope: "workspace"}) {
		return errors.Join(ErrInvalidInput, errors.New("beesuh: workspace memory note exceeds recall limit"))
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return err
	}
	err = r.mutate(ctx, []rhiza.SQLStatement{{
		SQL: `INSERT INTO memories(workspace,session_key,name,content,source_request)
SELECT ?,?,?,?,?
WHERE (SELECT COUNT(*) FROM memories WHERE workspace=? AND session_key=?) < 64
   OR EXISTS (SELECT 1 FROM memories WHERE workspace=? AND session_key=? AND name=?)
ON CONFLICT(workspace,session_key,name) DO UPDATE SET content=excluded.content,source_request=excluded.source_request`,
		Args:                 []any{scoped, WorkspaceMemorySessionKey, name, content, "", scoped, WorkspaceMemorySessionKey, scoped, WorkspaceMemorySessionKey, name},
		ExpectedRowsAffected: one(),
	}})
	if capacityRejected(err) {
		return &CapacityError{Resource: "workspace memories", Limit: 64}
	}
	return err
}

// DeleteWorkspaceMemory removes a pinned workspace-scoped note.
func (r *Runtime) DeleteWorkspaceMemory(ctx context.Context, workspace, name string) error {
	if err := rejectResolverReentry(ctx); err != nil {
		return err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ErrClosed
	}
	name = strings.TrimSpace(name)
	if err := validIdentity(workspace); err != nil || name == "" || len(name) > 64 {
		return ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return err
	}
	return r.mutate(ctx, []rhiza.SQLStatement{{
		SQL:  `DELETE FROM memories WHERE workspace=? AND session_key=? AND name=?`,
		Args: []any{scoped, WorkspaceMemorySessionKey, name},
	}})
}

// ListWorkspaceMemories returns all pinned workspace-scoped notes in sorted order.
func (r *Runtime) ListWorkspaceMemories(ctx context.Context, workspace string) ([]WorkspaceMemory, error) {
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
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return nil, err
	}
	rows, err := r.query(ctx, `SELECT name,content,source_request FROM memories WHERE workspace=? AND session_key=? ORDER BY name LIMIT 64`, scoped, WorkspaceMemorySessionKey)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceMemory, 0, len(rows))
	for _, row := range rows {
		out = append(out, WorkspaceMemory{
			Name:          stringVal(row[0]),
			Content:       stringVal(row[1]),
			SourceRequest: stringVal(row[2]),
		})
	}
	return out, nil
}
