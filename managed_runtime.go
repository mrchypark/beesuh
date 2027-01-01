package beesuh

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
	"github.com/mrchypark/rhiza/pkg/network"
)

// OpenManaged borrows a host prepared by PrepareManagedPassive. The caller
// must drain the previous worker before handoff and retain the host until
// Close returns. CDP requires a dedicated persistent marker directory.
func OpenManaged(ctx context.Context, opts Options, host *managedsql.Host, owner string, epoch int64) (*Runtime, error) {
	if host == nil || !managedText(owner, 256) || epoch <= 0 || opts.Storage != nil || opts.WorkerID != "" {
		return nil, errors.New("beesuh: managed runtime requires host, owner, positive epoch and no direct storage or WorkerID")
	}
	if opts.Native == nil {
		return nil, errors.New("beesuh: managed runtime requires a native backend")
	}
	if opts.Native.BrowserCDP != "" && !filepath.IsAbs(opts.DataDir) {
		return nil, errors.New("beesuh: managed CDP requires an absolute persistent data directory")
	}
	if err := host.Ready(ctx); err != nil {
		return nil, err
	}
	d := &managedRuntimeDB{host: host, owner: owner, epoch: epoch}
	if err := d.reconcile(ctx); err != nil {
		return nil, err
	}
	return openRuntime(ctx, opts, d)
}

// ManagedUnresolvedError identifies the original SQL submission. Reconcile
// this ID before activating another worker; never resubmit its statements.
type ManagedUnresolvedError struct {
	RequestID string
	cause     error
}

func (e *ManagedUnresolvedError) Error() string {
	return fmt.Sprintf("beesuh: unresolved managed SQL request %s", e.RequestID)
}
func (e *ManagedUnresolvedError) Unwrap() error { return e.cause }

type managedRuntimeDB struct {
	writeMu sync.Mutex
	poison  error
	host    managedInboxHost
	owner   string
	epoch   int64
	closed  atomic.Bool
}

func (d *managedRuntimeDB) Close() error { d.closed.Store(true); return nil }

func (d *managedRuntimeDB) WatchTables(tables ...string) (<-chan uint64, func(), error) {
	if w, ok := d.host.(interface {
		WatchTables(...string) (<-chan uint64, func(), error)
	}); ok {
		return w.WatchTables(tables...)
	}
	return nil, func() {}, errors.New("beesuh: managed host does not support WatchTables")
}

func (d *managedRuntimeDB) checkOwner(ctx context.Context) error {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.poison != nil {
		return d.poison
	}
	res, err := d.Query(ctx, rhiza.QueryRequest{SQL: "SELECT owner FROM managed_owner WHERE id=1 AND owner=? AND epoch=? AND NOT EXISTS (SELECT 1 FROM managed_pending)", Args: []any{d.owner, d.epoch}})
	if err != nil {
		return err
	}
	if len(res.Rows) != 1 || len(res.Rows[0]) != 1 || res.Rows[0][0] != d.owner {
		return errors.New("beesuh: managed owner or epoch mismatch")
	}
	return nil
}

func (d *managedRuntimeDB) Query(ctx context.Context, q rhiza.QueryRequest) (rhiza.QueryResponse, error) {
	if d.closed.Load() {
		return rhiza.QueryResponse{}, ErrClosed
	}
	q.Consistency = rhiza.ConsistencyLinearizable
	return d.host.Query(ctx, q)
}

func (d *managedRuntimeDB) Execute(ctx context.Context, q rhiza.ExecuteRequest) (rhiza.ExecuteResponse, error) {
	d.writeMu.Lock()
	defer d.writeMu.Unlock()
	if d.poison != nil {
		return rhiza.ExecuteResponse{}, d.poison
	}
	if d.closed.Load() {
		return rhiza.ExecuteResponse{}, ErrClosed
	}
	if q.RequestID == "" || len(q.Statements) == 0 {
		return rhiza.ExecuteResponse{}, errors.New("beesuh: missing managed mutation identity or statements")
	}
	batch := make([]rhiza.SQLStatement, len(q.Statements)+1)
	batch[0] = d.guard()
	for i, s := range q.Statements {
		s.OutputRefs = slices.Clone(s.OutputRefs)
		for j, ref := range s.OutputRefs {
			if ref.StatementIndex < 0 || ref.StatementIndex >= i {
				return rhiza.ExecuteResponse{}, errors.New("beesuh: invalid managed output reference")
			}
			s.OutputRefs[j].StatementIndex++
		}
		batch[i+1] = s
	}
	raw, err := json.Marshal(q)
	if err != nil {
		return rhiza.ExecuteResponse{}, err
	}
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	id := q.RequestID
	prepare := rhiza.SQLStatement{SQL: "INSERT INTO managed_pending(id,owner,epoch,request_id,intent_hash) VALUES(1,?,?,?,?)", Args: []any{d.owner, d.epoch, id, hash}, ExpectedRowsAffected: one()}
	if err := d.metadata(ctx, prepare); err != nil {
		if freshNotSubmitted(err) {
			return rhiza.ExecuteResponse{}, err
		}
		blockID := id
		var unresolved *ManagedUnresolvedError
		if errors.As(err, &unresolved) && unresolved.RequestID != "" {
			blockID = unresolved.RequestID
		}
		return rhiza.ExecuteResponse{}, d.block(blockID, err)
	}
	// A missing or replaced intent rolls back the entire business transaction.
	clear := d.clear(id, hash)
	q.Statements = append(batch, clear)
	res, err := d.host.Execute(ctx, q)
	if err != nil || errors.Is(managedReceipt(res), ErrManagedOutcomeUnresolved) {
		recovery, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		// This is the first and only submission of a freshly generated business ID.
		// An ambiguous wrapper or a retained earlier request is not such proof.
		if freshNotSubmitted(err) {
			if cleanErr := d.metadata(recovery, clear); cleanErr != nil {
				return rhiza.ExecuteResponse{}, d.block(id, errors.Join(err, cleanErr))
			}
			return rhiza.ExecuteResponse{}, err
		}
		recovered, recoverErr := d.recoverSQL(recovery, id)
		if recoverErr != nil {
			return rhiza.ExecuteResponse{}, d.block(id, errors.Join(err, recoverErr))
		}
		res = recovered
	}
	if res.Status == rhiza.MutationRejected {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if err := d.metadata(cleanup, clear); err != nil {
			return rhiza.ExecuteResponse{}, d.block(id, err)
		}
	}
	if len(res.Statements) >= 2 {
		res.Statements = res.Statements[1 : len(res.Statements)-1]
	} else {
		res.Statements = nil
	}
	return res, nil
}

func (d *managedRuntimeDB) guard() rhiza.SQLStatement {
	return rhiza.SQLStatement{SQL: "UPDATE managed_owner SET owner=owner WHERE id=1 AND owner=? AND epoch=?", Args: []any{d.owner, d.epoch}, ExpectedRowsAffected: one()}
}
func (d *managedRuntimeDB) clear(id, hash string) rhiza.SQLStatement {
	return rhiza.SQLStatement{SQL: "DELETE FROM managed_pending WHERE id=1 AND owner=? AND epoch=? AND request_id=? AND intent_hash=?", Args: []any{d.owner, d.epoch, id, hash}, ExpectedRowsAffected: one()}
}
func (d *managedRuntimeDB) block(id string, cause error) error {
	d.poison = &ManagedUnresolvedError{RequestID: id, cause: errors.Join(ErrManagedOutcomeUnresolved, cause)}
	return d.poison
}

func freshNotSubmitted(err error) bool {
	ns, ok := err.(*managedsql.SQLNotSubmittedError)
	return ok && !ns.RecoveryRequired && !errors.Is(ns, network.ErrCommitUnknown) && !errors.Is(ns.Cause, managedsql.ErrSQLNotSubmitted)
}

// Metadata never dispatches business work. Even a lost preparation ACK
// stops this activation; a late insert can only obstruct, not authorize work.
func (d *managedRuntimeDB) metadata(ctx context.Context, s rhiza.SQLStatement) error {
	id := rand.Text()
	res, err := d.host.Execute(ctx, rhiza.ExecuteRequest{RequestID: id, Statements: []rhiza.SQLStatement{d.guard(), s}})
	if freshNotSubmitted(err) {
		return err
	}
	if err != nil || errors.Is(managedReceipt(res), ErrManagedOutcomeUnresolved) {
		return &ManagedUnresolvedError{RequestID: id, cause: errors.Join(ErrManagedOutcomeUnresolved, err)}
	}
	return managedReceipt(res)
}

func (d *managedRuntimeDB) recoverSQL(ctx context.Context, id string) (rhiza.ExecuteResponse, error) {
	r, err := d.host.RecoverRequest(ctx, network.RequestStatusRequest{Kind: "sql", RequestID: id})
	if err != nil || r.Kind != "sql" || string(r.RequestID) != id || r.SQL == nil || errors.Is(managedReceipt(*r.SQL), ErrManagedOutcomeUnresolved) {
		return rhiza.ExecuteResponse{}, errors.Join(ErrManagedOutcomeUnresolved, err)
	}
	return *r.SQL, nil
}

// A surviving intent may be preparation-only. Never replay it or infer
// rejection from a missing receipt. A drained epoch handoff can retire it.
func (d *managedRuntimeDB) reconcile(ctx context.Context) error {
	rows, err := d.Query(ctx, rhiza.QueryRequest{SQL: "SELECT request_id,intent_hash FROM managed_pending WHERE id=1 AND owner=? AND epoch=?", Args: []any{d.owner, d.epoch}})
	if err != nil || len(rows.Rows) == 0 {
		return err
	}
	if len(rows.Rows) != 1 || len(rows.Rows[0]) != 2 {
		return ErrManagedOutcomeUnresolved
	}
	id, _ := rows.Rows[0][0].(string)
	hash, _ := rows.Rows[0][1].(string)
	if id == "" || len(hash) != 64 {
		return ErrManagedOutcomeUnresolved
	}
	res, err := d.recoverSQL(ctx, id)
	if err != nil {
		return d.block(id, err)
	}
	if res.Status == rhiza.MutationRejected {
		if err := d.metadata(ctx, d.clear(id, hash)); err != nil {
			return d.block(id, err)
		}
	}
	// A committed result must already have removed the intent; checkOwner
	// verifies this invariant before any business work is allowed.
	return d.checkOwner(ctx)
}
