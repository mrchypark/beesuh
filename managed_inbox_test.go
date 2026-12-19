package beesuh

import (
	"context"
	"errors"
	"testing"

	"github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
	"github.com/mrchypark/rhiza/pkg/network"
)

type localInboxHost struct{ *rhiza.DB }

func (h localInboxHost) RecoverRequest(context.Context, network.RequestStatusRequest) (managedsql.RecoveryResult, error) {
	return managedsql.RecoveryResult{}, errors.New("local adapter cannot recover managed receipts")
}

func TestManagedInboxTransactionFencesAndRollsBack(t *testing.T) {
	ctx := context.Background()
	db, lock, err := openStorage(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := errors.Join(db.Close(), lock.Close()); err != nil {
			t.Error(err)
		}
	})
	if err := db.Migrate(ctx, managedMigrations()); err != nil {
		t.Fatal(err)
	}
	inbox, err := newManagedInbox(localInboxHost{db}, "cluster-uid")
	if err != nil {
		t.Fatal(err)
	}
	handoff := ManagedIntent{Operation: "handoff", Token: "handoff-1", NextOwner: "pod-a"}
	if _, err = inbox.Submit(ctx, handoff); err != nil {
		t.Fatalf("bootstrap: %v", err)
	}
	job := ManagedIntent{Operation: "enqueue", Token: "job-1", Owner: "pod-a", Epoch: 1, Workspace: "w", JobID: "j", SessionKey: "s", Message: "hello"}
	if _, err = inbox.Submit(ctx, job); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	restored, err := newManagedInbox(localInboxHost{db}, "replacement-uid")
	if err != nil {
		t.Fatal(err)
	}
	for _, original := range []ManagedIntent{handoff, job} {
		want, err := inbox.RequestID(original)
		if err != nil {
			t.Fatal(err)
		}
		if id, err := restored.VerifyRestoredIntent(ctx, "cluster-uid", original); err != nil || id != want {
			t.Fatalf("restored %s: %q, %v", original.Operation, id, err)
		}
		if _, err := restored.VerifyRestoredIntent(ctx, "replacement-uid", original); !errors.Is(err, ErrManagedOutcomeUnresolved) {
			t.Fatalf("wrong UID: %v", err)
		}
	}
	changed := job
	changed.Message = "different"
	if _, err := restored.VerifyRestoredIntent(ctx, "cluster-uid", changed); !errors.Is(err, ErrManagedOutcomeUnresolved) {
		t.Fatalf("changed intent: %v", err)
	}
	if _, err = inbox.Submit(ctx, ManagedIntent{Operation: "handoff", Token: "handoff-2", Owner: "pod-a", Epoch: 1, NextOwner: "pod-b"}); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	job.Token = "stale"
	job.JobID = "j2"
	if _, err = inbox.Submit(ctx, job); !errors.Is(err, ErrManagedRejected) {
		t.Fatalf("old owner: %v", err)
	}
	got, err := inbox.Lookup(ctx, "w", "j2")
	if err != nil || len(got.Rows) != 0 {
		t.Fatalf("stale write visible: %v %v", got.Rows, err)
	}
	job.Owner = "pod-b"
	job.Epoch = 2
	job.Token = "job-1"
	job.JobID = "j3"
	if _, err = inbox.Submit(ctx, job); !errors.Is(err, ErrManagedRejected) {
		t.Fatalf("reused operation token: %v", err)
	}
	if result, err := inbox.Lookup(ctx, "w", "j3"); err != nil || len(result.Rows) != 0 {
		t.Fatalf("reused token inserted job: %v %v", result.Rows, err)
	}
	job.Token = "new"
	job.JobID = "j"
	if _, err = inbox.Submit(ctx, job); !errors.Is(err, ErrManagedRejected) {
		t.Fatalf("duplicate key: %v", err)
	}
	// Failed second DML rolls back the unique operation marker too.
	rows, err := db.Query(ctx, rhiza.QueryRequest{SQL: `SELECT token FROM managed_operations WHERE token=?`, Args: []any{"new"}, Consistency: "linearizable"})
	if err != nil || len(rows.Rows) != 0 {
		t.Fatalf("operation marker was not rolled back: %v %v", rows.Rows, err)
	}
}

type recoveryHost struct {
	result   managedsql.RecoveryResult
	err      error
	executed int
	selected network.RequestStatusRequest
}

func (h *recoveryHost) Execute(context.Context, managedsql.ExecuteRequest) (managedsql.ExecuteResponse, error) {
	h.executed++
	return managedsql.ExecuteResponse{}, h.err
}
func (h *recoveryHost) Query(context.Context, managedsql.QueryRequest) (managedsql.QueryResponse, error) {
	return managedsql.QueryResponse{}, nil
}
func (h *recoveryHost) RecoverRequest(_ context.Context, req network.RequestStatusRequest) (managedsql.RecoveryResult, error) {
	h.selected = req
	return h.result, h.err
}
func TestManagedInboxExactRecoveryFailsClosed(t *testing.T) {
	h := &recoveryHost{}
	m, _ := newManagedInbox(h, "cluster")
	i := ManagedIntent{Operation: "enqueue", Token: "upstream-1", Owner: "pod", Epoch: 1, Workspace: "w", JobID: "j", SessionKey: "s", Message: "hello"}
	id, err := m.RequestID(i)
	if err != nil {
		t.Fatal(err)
	}
	h.err = errors.New("lost response")
	if _, err = m.Submit(context.Background(), i); !errors.Is(err, ErrManagedOutcomeUnresolved) || h.executed != 1 {
		t.Fatalf("submit %v calls %d", err, h.executed)
	}
	committed := managedsql.ExecuteResponse{MutationReceipt: rhiza.MutationReceipt{Status: rhiza.MutationCommitted, Slot: 10, RetryThroughSlot: 10}}
	h.err = nil
	h.result = managedsql.RecoveryResult{Kind: "sql", RequestID: []byte(id), SQL: &committed}
	if _, err = m.Recover(context.Background(), i); err != nil || h.selected.Kind != "sql" || h.selected.RequestID != id || h.executed != 1 {
		t.Fatalf("recovery: %v", err)
	}
	for _, bad := range []managedsql.RecoveryResult{{}, {Kind: "kv", RequestID: []byte(id), SQL: &committed}, {Kind: "sql", RequestID: []byte("wrong"), SQL: &committed}} {
		h.result = bad
		if _, err = m.Recover(context.Background(), i); !errors.Is(err, ErrManagedOutcomeUnresolved) {
			t.Fatalf("accepted mismatched receipt: %v", err)
		}
	}
	committed.Slot = 0
	h.result = managedsql.RecoveryResult{Kind: "sql", RequestID: []byte(id), SQL: &committed}
	if _, err = m.Recover(context.Background(), i); !errors.Is(err, ErrManagedOutcomeUnresolved) {
		t.Fatalf("accepted invalid receipt: %v", err)
	}
	committed.Status = rhiza.MutationRejected
	committed.ErrorCode = "precondition_failed"
	if _, err = m.Recover(context.Background(), i); !errors.Is(err, ErrManagedOutcomeUnresolved) {
		t.Fatalf("accepted rejection without a valid receipt: %v", err)
	}
	j := i
	j.Message = "changed"
	other, _ := m.RequestID(j)
	if id == other {
		t.Fatal("different intent shares ID")
	}
}

func TestManagedInboxRejectsInvalidUTF8(t *testing.T) {
	h := &recoveryHost{}
	if _, err := newManagedInbox(h, "cluster\xff"); err == nil {
		t.Fatal("accepted invalid cluster UID")
	}
	m, err := newManagedInbox(h, "cluster")
	if err != nil {
		t.Fatal(err)
	}
	valid := ManagedIntent{Operation: "enqueue", Token: "token", Owner: "pod", Epoch: 1, Workspace: "w", JobID: "j", SessionKey: "s", Message: "hello"}
	for name, change := range map[string]func(*ManagedIntent){
		"token":     func(i *ManagedIntent) { i.Token = "\xff" },
		"owner":     func(i *ManagedIntent) { i.Owner = "\xff" },
		"workspace": func(i *ManagedIntent) { i.Workspace = "\xff" },
		"job":       func(i *ManagedIntent) { i.JobID = "\xff" },
		"session":   func(i *ManagedIntent) { i.SessionKey = "\xff" },
		"message":   func(i *ManagedIntent) { i.Message = "\xff" },
	} {
		t.Run(name, func(t *testing.T) {
			intent := valid
			change(&intent)
			if _, err := m.RequestID(intent); err == nil {
				t.Fatal("accepted invalid UTF-8")
			}
			if _, err := m.Submit(context.Background(), intent); err == nil {
				t.Fatal("submitted invalid UTF-8")
			}
			if _, err := m.Recover(context.Background(), intent); err == nil {
				t.Fatal("recovered invalid UTF-8")
			}
		})
	}
	if _, err := m.RequestID(ManagedIntent{Operation: "handoff", Token: "handoff", NextOwner: "\xff"}); err == nil {
		t.Fatal("accepted invalid next owner")
	}
	if h.executed != 0 {
		t.Fatal("invalid intent reached host")
	}
}
