package beesuh

import (
	"context"
	"errors"
	"testing"

	"github.com/mrchypark/rhiza"
)

func seedInterruptedRun(t *testing.T, r *Runtime, workspace, sessionKey, requestID string) {
	t.Helper()
	if err := r.mutate(context.Background(), []rhiza.SQLStatement{
		{SQL: `INSERT INTO sessions(workspace,session_key,backend,directory,profile,session_id,active_request) VALUES(?,?,?,'',?,?,?)`, Args: []any{workspace, sessionKey, r.opts.BackendID, r.profile, "ses_" + sessionKey, requestID}},
		{SQL: `INSERT INTO runs(workspace,request_id,session_key,input_hash,state) VALUES(?,?,?,'hash','running')`, Args: []any{workspace, requestID, sessionKey}},
	}); err != nil {
		t.Fatal(err)
	}
	r.fenceWorkspace(workspace)
}

func TestEffectResolutionKeepsRunFenceUntilRecovery(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	stuck := testRequest("stuck", "stuck-request", "first")
	seedInterruptedRun(t, r, stuck.WorkspaceID, stuck.SessionKey, stuck.RequestID)
	if err := r.recordUncertainIntent(context.Background(), stuck, "effect-1", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := r.ResolveUncertainEffect(context.Background(), stuck.WorkspaceID, "effect-1", dispositionResolved); err != nil {
		t.Fatal(err)
	}

	if _, err := r.Run(context.Background(), testRequest("later", "later-request", "second")); !errors.Is(err, ErrUncertain) {
		t.Fatalf("run after effect resolution = %v, want ErrUncertain until Recover", err)
	}
	if status, err := r.Status(context.Background()); err != nil || !status.Blocked {
		t.Fatalf("status after effect resolution = %+v, %v; want blocked", status, err)
	}

	if err := r.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, err := r.Status(context.Background()); err != nil || status.Blocked {
		t.Fatalf("status after Recover = %+v, %v; want unblocked", status, err)
	}
	if _, err := r.Run(context.Background(), testRequest("later", "later-request", "second")); err != nil {
		t.Fatalf("run after Recover = %v", err)
	}
}

func TestFenceStateIsWorkspaceScopedAndStatusIncludesPendingEffects(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 2)
	defer r.Close()

	seedInterruptedRun(t, r, "workspace-a", "a", "a-request")
	if _, err := r.Run(context.Background(), Request{WorkspaceID: "workspace-b", SessionKey: "b", RequestID: "b-request", Prompt: Prompt{Text: "b"}}); err != nil {
		t.Fatalf("workspace-b should remain runnable: %v", err)
	}
	if err := r.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, err := r.Status(context.Background()); err != nil || status.Blocked {
		t.Fatalf("status after Recover = %+v, %v", status, err)
	}
	if err := r.recordUncertainIntent(context.Background(), Request{WorkspaceID: "workspace-a", SessionKey: "a", RequestID: "a-effect"}, "eff-1", "deploy"); err != nil {
		t.Fatal(err)
	}
	if status, err := r.Status(context.Background()); err != nil || !status.Blocked {
		t.Fatalf("status with pending effect = %+v, %v; want blocked", status, err)
	}
}

func TestForeignPendingEffectStillBlocksDispatch(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	if err := r.mutate(context.Background(), []rhiza.SQLStatement{{
		SQL:  `INSERT INTO uncertain_effects(workspace,effect_key,session_key,request_id,event,disposition,recorded_at) VALUES('workspace','foreign-key','s','r','deploy','pending',1)`,
		Args: nil,
	}}); err != nil {
		t.Fatal(err)
	}
	if err := r.assertWorkspaceRecoverable(context.Background(), "workspace"); !errors.Is(err, ErrUncertain) {
		t.Fatalf("expected ErrUncertain for foreign pending effect, got %v", err)
	}
}

func TestStatusReportsRunFenceAndStopsAfterLifted(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	seedInterruptedRun(t, r, "workspace", "s", "r1")
	if status, err := r.Status(context.Background()); err != nil || !status.Blocked {
		t.Fatalf("status while fenced = %+v, %v", status, err)
	}
	if err := r.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	if status, err := r.Status(context.Background()); err != nil || status.Blocked {
		t.Fatalf("status after lift = %+v, %v", status, err)
	}
}
