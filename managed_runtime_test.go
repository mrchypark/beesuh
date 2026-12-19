package beesuh

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/mrchypark/beesuh/opencode"
	"github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

func TestManagedRuntimeBorrowAndFence(t *testing.T) {
	ctx := t.Context()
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
	host := localInboxHost{db}
	inbox, err := newManagedInbox(host, "cluster")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := inbox.Submit(ctx, ManagedIntent{Operation: "handoff", Token: "first", NextOwner: "a"}); err != nil {
		t.Fatal(err)
	}
	adapter := &managedRuntimeDB{host: host, owner: "a", epoch: 1}
	refs := []rhiza.SQLStatementOutputRef{{StatementIndex: 0, ColumnName: "request_id", ArgIndex: 0}}
	result, err := adapter.Execute(ctx, rhiza.ExecuteRequest{RequestID: "seed", Statements: []rhiza.SQLStatement{
		{SQL: "INSERT INTO capacity_run_reservations VALUES ('w','r') RETURNING request_id", WantRows: true, ExpectedReturnedRows: one()},
		{SQL: "INSERT INTO capacity_run_reservations VALUES ('w2',?)", Args: []any{nil}, OutputRefs: refs},
	}})
	if err != nil || result.Status != rhiza.MutationCommitted || len(result.Statements) != 2 || refs[0].StatementIndex != 0 {
		t.Fatalf("refs: %+v %v", result, err)
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		completion(w, "done", "stop")
	}))
	defer server.Close()
	r, err := openRuntime(ctx, nativeOptions("", "", server.URL, nil), adapter)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := r.Close(); err != nil {
			t.Error(err)
		}
	})
	req := Request{WorkspaceID: "workspace", SessionKey: "s", RequestID: "run", Prompt: opencode.Prompt{Text: "hello"}}
	for range 2 {
		if _, err := r.Run(ctx, req); err != nil {
			t.Fatal(err)
		}
	}
	req.Prompt.Text = "changed"
	if _, err := r.Run(ctx, req); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	req.RequestID = "pending"
	_, _, hash, err := r.prepareRun(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.mutate(ctx, []rhiza.SQLStatement{{SQL: "INSERT INTO runs(workspace,request_id,session_key,input_hash,state) VALUES (?,?,?,?, 'running')", Args: []any{req.WorkspaceID, req.RequestID, req.SessionKey, hash}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, req); !errors.Is(err, ErrUncertain) || calls.Load() != 1 {
		t.Fatalf("unsafe replay: %v calls=%d", err, calls.Load())
	}
	before, err := r.query(ctx, "SELECT request_id FROM capacity_run_reservations WHERE request_id='r'")
	if err != nil || len(before) != 2 {
		t.Fatalf("startup removed reservations: %v %v", before, err)
	}
	lost := &lostPreparationHost{localInboxHost: host}
	old := &managedRuntimeDB{host: lost, owner: "a", epoch: 1}
	_, err = old.Execute(ctx, rhiza.ExecuteRequest{RequestID: "not-sent", Statements: []rhiza.SQLStatement{{SQL: "DELETE FROM runs"}}})
	if !errors.Is(err, ErrManagedOutcomeUnresolved) || lost.calls != 1 {
		t.Fatalf("unconfirmed preparation: %v calls=%d", err, lost.calls)
	}
	fresh := &managedRuntimeDB{host: host, owner: "a", epoch: 1}
	var pending *ManagedUnresolvedError
	if err := fresh.reconcile(ctx); !errors.As(err, &pending) || pending.RequestID != "not-sent" {
		t.Fatalf("lost durable intent: %v", err)
	}
	if _, err := inbox.Submit(ctx, ManagedIntent{Operation: "handoff", Token: "second", Owner: "a", Epoch: 1, NextOwner: "b"}); err != nil {
		t.Fatal(err)
	}
	next := &managedRuntimeDB{host: host, owner: "b", epoch: 2}
	if err := next.checkOwner(ctx); err != nil {
		t.Fatal(err)
	}
	retired, err := r.query(ctx, "SELECT request_id FROM managed_retired WHERE epoch=1")
	if err != nil || len(retired) != 1 || retired[0][0] != "not-sent" {
		t.Fatalf("lost retired evidence: %v %v", retired, err)
	}
	if r.CheckManagedOwner(ctx) == nil {
		t.Fatal("stale owner")
	}
	if err := r.mutate(ctx, []rhiza.SQLStatement{{SQL: "DELETE FROM capacity_run_reservations"}}); err == nil {
		t.Fatal("stale write")
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	rows, err := host.Query(ctx, rhiza.QueryRequest{SQL: "SELECT request_id FROM capacity_run_reservations WHERE request_id='r'", Consistency: "linearizable"})
	if err != nil || len(rows.Rows) != 0 {
		t.Fatalf("reservations or borrowed host lost: %v %v", rows, err)
	}
}

func TestManagedRuntimeRecoveryAndPoison(t *testing.T) {
	ctx := t.Context()
	receipt := managedsql.ExecuteResponse{MutationReceipt: rhiza.MutationReceipt{Status: rhiza.MutationCommitted, Slot: 1, RetryThroughSlot: 1}}
	h := &recoveryHost{result: managedsql.RecoveryResult{Kind: "sql", RequestID: []byte("original"), SQL: &receipt}}
	d := &managedRuntimeDB{host: preparedHost{h}, owner: "a", epoch: 1}
	q := rhiza.ExecuteRequest{RequestID: "original", Statements: []rhiza.SQLStatement{{SQL: "DELETE FROM sessions"}}}
	if res, err := d.Execute(ctx, q); err != nil || res.Status != rhiza.MutationCommitted || h.selected.RequestID != "original" || h.selected.Kind != "sql" || h.executed != 1 {
		t.Fatalf("recovery: %+v %v", res, err)
	}
	q.RequestID = "lost"
	_, err := d.Execute(ctx, q)
	var unresolved *ManagedUnresolvedError
	if !errors.As(err, &unresolved) || unresolved.RequestID != "lost" || !errors.Is(err, ErrManagedOutcomeUnresolved) {
		t.Fatal(err)
	}
	q.RequestID = "next"
	if _, next := d.Execute(ctx, q); next != err || d.checkOwner(ctx) != err || h.executed != 2 {
		t.Fatal("poison bypassed")
	}
}

func TestManagedRuntimeRejectsOpenCode(t *testing.T) {
	if _, err := OpenManaged(t.Context(), Options{}, new(managedsql.Host), "pod", 1); err == nil {
		t.Fatal("accepted OpenCode")
	}
}

type preparedHost struct{ *recoveryHost }

type lostPreparationHost struct {
	localInboxHost
	calls int
}

func (h *lostPreparationHost) Execute(ctx context.Context, q managedsql.ExecuteRequest) (managedsql.ExecuteResponse, error) {
	h.calls++
	res, err := h.localInboxHost.Execute(ctx, q)
	return res, errors.Join(err, errors.New("lost preparation ACK"))
}

func (h preparedHost) Execute(ctx context.Context, q managedsql.ExecuteRequest) (managedsql.ExecuteResponse, error) {
	if len(q.Statements) == 2 {
		return *h.result.SQL, nil
	}
	return h.recoveryHost.Execute(ctx, q)
}

func TestManagedRuntimeFreshPreparationNotSubmitted(t *testing.T) {
	h := &recoveryHost{err: &managedsql.SQLNotSubmittedError{Cause: context.Canceled}}
	d := &managedRuntimeDB{host: h, owner: "a", epoch: 1}
	q := rhiza.ExecuteRequest{RequestID: "one", Statements: []rhiza.SQLStatement{{SQL: "DELETE FROM sessions"}}}
	if _, err := d.Execute(t.Context(), q); !errors.Is(err, managedsql.ErrSQLNotSubmitted) || d.poison != nil || h.executed != 1 {
		t.Fatalf("fresh preparation: %v poison=%v", err, d.poison)
	}
	h.err = context.Canceled
	q.RequestID = "two"
	if _, err := d.Execute(t.Context(), q); !errors.Is(err, ErrManagedOutcomeUnresolved) || d.poison == nil || h.executed != 2 {
		t.Fatalf("ambiguous preparation: %v poison=%v", err, d.poison)
	}
}
