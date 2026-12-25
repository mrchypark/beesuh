package beesuh

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"

	"github.com/mrchypark/rhiza"
)

func reconstructFinishedRunWithLostAcknowledgement(t *testing.T, r *Runtime, req Request) Result {
	t.Helper()
	id, err := r.session(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.mutate(t.Context(), []rhiza.SQLStatement{
		{SQL: `INSERT INTO runs(workspace,request_id,session_key,input_hash,state) VALUES(?,?,?,?,'running')`, Args: []any{req.WorkspaceID, req.RequestID, req.SessionKey, digest(req)}},
		{SQL: `UPDATE sessions SET active_request=? WHERE workspace=? AND session_key=? AND active_request=''`, Args: []any{req.RequestID, req.WorkspaceID, req.SessionKey}, ExpectedRowsAffected: one()},
	}); err != nil {
		t.Fatal(err)
	}
	terminal := Result{RequestID: req.RequestID, SessionID: id, State: "succeeded", Output: json.RawMessage(`{"text":"durable"}`)}
	if err := r.finish(t.Context(), req.WorkspaceID, req.SessionKey, req.RequestID, terminal); err != nil {
		t.Fatal(err)
	}
	r.fenceWorkspace(req.WorkspaceID)
	return terminal
}

func reserveRunningRun(t *testing.T, r *Runtime, req Request) string {
	t.Helper()
	id, err := r.session(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.mutate(t.Context(), []rhiza.SQLStatement{
		{SQL: `INSERT INTO runs(workspace,request_id,session_key,input_hash,state) VALUES(?,?,?,?,'running')`, Args: []any{req.WorkspaceID, req.RequestID, req.SessionKey, digest(req)}},
		{SQL: `UPDATE sessions SET active_request=? WHERE workspace=? AND session_key=? AND active_request=''`, Args: []any{req.RequestID, req.WorkspaceID, req.SessionKey}, ExpectedRowsAffected: one()},
	}); err != nil {
		t.Fatal(err)
	}
	return id
}

func insertOrphanedRunningRun(t *testing.T, r *Runtime, req Request) {
	t.Helper()
	if err := r.mutate(t.Context(), []rhiza.SQLStatement{{SQL: `INSERT INTO runs(workspace,request_id,session_key,input_hash,state) VALUES(?,?,?,?,'running')`, Args: []any{req.WorkspaceID, req.RequestID, req.SessionKey, digest(req)}}}); err != nil {
		t.Fatal(err)
	}
}

func TestRecoverLiftsFenceAfterFinishCommittedButAcknowledgementWasLost(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	req := testRequest("session", "finished", "first")
	terminal := reconstructFinishedRunWithLostAcknowledgement(t, r, req)
	if !r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("reconstructed lost-acknowledgement state must start fenced")
	}

	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover = %v", err)
	}
	if r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("Recover left a fence after its run was already durably finished")
	}
	replayed, err := r.Run(t.Context(), req)
	if err != nil || !reflect.DeepEqual(replayed, terminal) {
		t.Fatalf("replay = %+v, %v; want %+v", replayed, err, terminal)
	}
	if _, err := r.Run(t.Context(), testRequest("session", "next", "second")); err != nil {
		t.Fatalf("next run after Recover = %v", err)
	}
	if prompts, _ := f.counts(); prompts != 1 {
		t.Fatalf("prompts=%d, want 1", prompts)
	}
}

func TestRecoverQueryFailureKeepsLostAcknowledgementFence(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	req := testRequest("session", "finished", "first")
	reconstructFinishedRunWithLostAcknowledgement(t, r, req)
	if err := r.mutate(t.Context(), []rhiza.SQLStatement{{SQL: `ALTER TABLE runs RENAME TO runs_recover_fault`}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Recover(t.Context()); err == nil {
		t.Fatal("Recover unexpectedly succeeded after its durable-state query failed")
	}
	if !r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("Recover cleared the fence after it could not read durable state")
	}
	if err := r.mutate(t.Context(), []rhiza.SQLStatement{{SQL: `ALTER TABLE runs_recover_fault RENAME TO runs`}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("second Recover = %v", err)
	}
	if r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("healthy Recover did not clear the retained stale fence")
	}
	if prompts, _ := f.counts(); prompts != 0 {
		t.Fatalf("prompts=%d, want 0", prompts)
	}
}

func TestRecoverLiftsStaleRunFenceButKeepsPendingExternalEffectBlocking(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	req := testRequest("session", "finished", "first")
	reconstructFinishedRunWithLostAcknowledgement(t, r, req)
	if err := r.recordUncertainIntent(t.Context(), req, "effect", "deploy"); err != nil {
		t.Fatal(err)
	}
	if err := r.Recover(t.Context()); err != nil {
		t.Fatal(err)
	}
	if r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("Recover did not release the stale run fence")
	}
	if err := r.assertWorkspaceRecoverable(t.Context(), req.WorkspaceID); !errors.Is(err, ErrUncertain) {
		t.Fatalf("pending external effect = %v, want ErrUncertain", err)
	}
	if status, err := r.Status(t.Context()); err != nil || !status.Blocked {
		t.Fatalf("status after stale fence recovery = %+v, %v; want blocked", status, err)
	}
}

func TestRecoverKeepsFenceForOrphanedRunningRun(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	req := testRequest("orphan", "orphan", "first")
	insertOrphanedRunningRun(t, r, req)
	if r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("orphaned durable run unexpectedly started with a process-local fence")
	}

	if err := r.Recover(t.Context()); !errors.Is(err, ErrUncertain) {
		t.Fatalf("Recover = %v, want ErrUncertain for an orphaned running row", err)
	}
	if !r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("Recover reopened a workspace with an orphaned running row")
	}
	if _, err := r.Run(t.Context(), testRequest("later", "later", "second")); !errors.Is(err, ErrUncertain) {
		t.Fatalf("run in workspace with orphaned recovery = %v, want ErrUncertain", err)
	}
	if prompts, _ := f.counts(); prompts != 0 {
		t.Fatalf("prompts=%d, want 0", prompts)
	}
}

func TestRecoverKeepsFenceForOrphanAfterSettlingOtherRunInWorkspace(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	orphan := testRequest("orphan", "orphan", "first")
	insertOrphanedRunningRun(t, r, orphan)
	active := testRequest("active", "active", "second")
	reserveRunningRun(t, r, active)
	r.fenceWorkspace(orphan.WorkspaceID)

	if err := r.Recover(t.Context()); !errors.Is(err, ErrUncertain) {
		t.Fatalf("Recover = %v, want ErrUncertain for the orphaned running row", err)
	}
	settled, err := r.GetRun(t.Context(), active.WorkspaceID, active.RequestID)
	if err != nil || settled.State != "interrupted" {
		t.Fatalf("active run after Recover = %+v, %v; want interrupted", settled, err)
	}
	if !r.runFenceHolds(orphan.WorkspaceID) {
		t.Fatal("Recover reopened the workspace after settling only its mapped run")
	}
	if _, err := r.Run(t.Context(), testRequest("later", "later", "third")); !errors.Is(err, ErrUncertain) {
		t.Fatalf("run in workspace with orphaned recovery = %v, want ErrUncertain", err)
	}
	if prompts, _ := f.counts(); prompts != 0 {
		t.Fatalf("prompts=%d, want 0", prompts)
	}
}

func TestClearCompletedRunFenceReadFailureRetainsFinishedRunFence(t *testing.T) {
	f := newFakeModelServer(t)
	r := openTestRuntime(t, f, t.TempDir(), 1)
	defer r.Close()

	req := testRequest("session", "interrupted", "first")
	id := reserveRunningRun(t, r, req)
	r.fenceWorkspace(req.WorkspaceID)

	r.life.Lock()
	func() {
		defer r.life.Unlock()
		out := Result{SessionID: id, State: "interrupted", Error: "execution interrupted; external tool effects may have occurred"}
		if err := r.finish(t.Context(), req.WorkspaceID, req.SessionKey, req.RequestID, out); err != nil {
			t.Fatal(err)
		}
		if err := r.mutate(t.Context(), []rhiza.SQLStatement{{SQL: `ALTER TABLE runs RENAME TO runs_clear_fence_fault`}}); err != nil {
			t.Fatal(err)
		}
		if err := r.clearCompletedRunFence(t.Context(), req.WorkspaceID); err == nil {
			t.Fatal("clearCompletedRunFence unexpectedly succeeded while its durable query was unavailable")
		}
		if !r.runFenceHolds(req.WorkspaceID) {
			t.Fatal("completion proof cleared the fence after its authoritative read failed")
		}
	}()
	if err := r.mutate(t.Context(), []rhiza.SQLStatement{{SQL: `ALTER TABLE runs_clear_fence_fault RENAME TO runs`}}); err != nil {
		t.Fatal(err)
	}
	if err := r.Recover(t.Context()); err != nil {
		t.Fatalf("Recover after restoring durable reads = %v", err)
	}
	if r.runFenceHolds(req.WorkspaceID) {
		t.Fatal("Recover did not clear the retained fence after its durable read recovered")
	}
	stored, err := r.GetRun(t.Context(), req.WorkspaceID, req.RequestID)
	if err != nil || stored.State != "interrupted" {
		t.Fatalf("stored run = %+v, %v; want interrupted", stored, err)
	}
	if prompts, _ := f.counts(); prompts != 0 {
		t.Fatalf("prompts=%d, want 0", prompts)
	}
}
