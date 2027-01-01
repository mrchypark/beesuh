package beesuh

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

const (
	defaultWorkerLeaseTTL = 30 * time.Second
	minWorkerLeaseTTL     = 5 * time.Second
	maxWorkerLeaseTTL     = 10 * time.Minute
)

func multiWorkerLeaseMigration(version int64) rhiza.Migration {
	return rhiza.Migration{
		Version: version,
		Name:    "multi-worker-session-leases",
		Statements: []rhiza.SQLStatement{
			{SQL: `CREATE TABLE session_leases (lease_key TEXT PRIMARY KEY, owner TEXT NOT NULL, epoch INTEGER NOT NULL, lease_until INTEGER NOT NULL)`},
			{SQL: `CREATE INDEX idx_session_leases_until ON session_leases(lease_until)`},
			{SQL: `ALTER TABLE agent_tasks ADD COLUMN lease_owner TEXT NOT NULL DEFAULT ''`},
			{SQL: `ALTER TABLE agent_tasks ADD COLUMN lease_until INTEGER NOT NULL DEFAULT 0`},
			{SQL: `ALTER TABLE agent_tasks ADD COLUMN lease_epoch INTEGER NOT NULL DEFAULT 0`},
			{SQL: `CREATE INDEX idx_agent_tasks_lease ON agent_tasks(state, lease_until)`},
		},
	}
}

// OpenManagedPeer opens a Runtime in Active-Active multi-worker mode against a
// managed Rhiza cluster prepared by PrepareManagedPassive. Multiple Pods may
// run concurrently on different (workspace, session_key, target_key) leases
// without requiring single-owner handoff or activation.
func OpenManagedPeer(ctx context.Context, opts Options, host *managedsql.Host, workerID string) (*Runtime, error) {
	if host == nil || !managedText(workerID, 256) || opts.Storage != nil {
		return nil, errors.New("beesuh: managed peer runtime requires host, worker ID and no direct storage")
	}
	if opts.Native == nil {
		return nil, errors.New("beesuh: managed peer runtime requires a native backend")
	}
	if opts.Native.BrowserCDP != "" && !filepath.IsAbs(opts.DataDir) {
		return nil, errors.New("beesuh: managed CDP requires an absolute persistent data directory")
	}
	if err := host.Ready(ctx); err != nil {
		return nil, err
	}
	opts.WorkerID = workerID
	d := &managedPeerDB{host: host, workerID: workerID}
	return openRuntime(ctx, opts, d)
}

// managedPeerDB executes SQL directly through a shared managedsql.Host for
// Active-Active multi-worker Pods. Per-session and per-target exclusion is
// enforced via durable session_leases and agent_tasks lease columns rather
// than a single cluster-wide managed_owner row.
type managedPeerDB struct {
	host     managedInboxHost
	workerID string
	closed   atomic.Bool
}

func (d *managedPeerDB) Close() error { d.closed.Store(true); return nil }

func (d *managedPeerDB) WatchTables(tables ...string) (<-chan uint64, func(), error) {
	if w, ok := d.host.(interface {
		WatchTables(...string) (<-chan uint64, func(), error)
	}); ok {
		return w.WatchTables(tables...)
	}
	return nil, func() {}, errors.New("beesuh: managed host does not support WatchTables")
}

func (d *managedPeerDB) Query(ctx context.Context, req rhiza.QueryRequest) (rhiza.QueryResponse, error) {
	if d.closed.Load() {
		return rhiza.QueryResponse{}, ErrClosed
	}
	res, err := d.host.Query(ctx, managedsql.QueryRequest{
		SQL:         req.SQL,
		Args:        req.Args,
		Consistency: "linearizable",
	})
	if err != nil {
		return rhiza.QueryResponse{}, err
	}
	return rhiza.QueryResponse{Columns: res.Columns, Rows: res.Rows}, nil
}

func (d *managedPeerDB) Execute(ctx context.Context, req rhiza.ExecuteRequest) (rhiza.ExecuteResponse, error) {
	if d.closed.Load() {
		return rhiza.ExecuteResponse{}, ErrClosed
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return rhiza.ExecuteResponse{}, err
	}
	reqID := "peer_" + hex.EncodeToString(raw[:])
	res, err := d.host.Execute(ctx, managedsql.ExecuteRequest{
		RequestID:  reqID,
		Statements: req.Statements,
	})
	if err != nil {
		return rhiza.ExecuteResponse{}, err
	}
	if err := managedReceipt(res); err != nil {
		if errors.Is(err, ErrManagedRejected) {
			// Return MutationRejected with nil err so Runtime.mutate constructs
			// storageMutationError{code: res.ErrorCode} identically to *rhiza.DB
			// and managedRuntimeDB (required for capacityRejected classification).
			return rhiza.ExecuteResponse{
				Status:    rhiza.MutationRejected,
				ErrorCode: res.ErrorCode,
			}, nil
		}
		return rhiza.ExecuteResponse{}, err
	}
	return rhiza.ExecuteResponse{
		Status:       rhiza.MutationCommitted,
		RowsAffected: res.RowsAffected,
	}, nil
}

func (r *Runtime) isMultiWorker() bool {
	return r.opts.WorkerID != ""
}

func (r *Runtime) leaseTTL() time.Duration {
	if r.opts.LeaseTTL <= 0 {
		return defaultWorkerLeaseTTL
	}
	if r.opts.LeaseTTL < minWorkerLeaseTTL {
		return minWorkerLeaseTTL
	}
	if r.opts.LeaseTTL > maxWorkerLeaseTTL {
		return maxWorkerLeaseTTL
	}
	return r.opts.LeaseTTL
}

type leaseHandle struct {
	key   string
	owner string
	epoch int64
}

type runLeasesKey struct{}

// checkActiveLeases verifies that every distributed lease bound to ctx is
// still owned by this worker at its exact fencing epoch.
func (r *Runtime) checkActiveLeases(ctx context.Context) error {
	handles, _ := ctx.Value(runLeasesKey{}).([]leaseHandle)
	if len(handles) == 0 {
		return nil
	}
	nowMs := time.Now().UTC().UnixMilli()
	for _, h := range handles {
		rows, err := r.query(ctx, `SELECT 1 FROM session_leases WHERE lease_key=? AND owner=? AND epoch=? AND lease_until > ?`, h.key, h.owner, h.epoch, nowMs)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return errors.New("beesuh: distributed session lease lost")
		}
	}
	return nil
}

func (r *Runtime) releaseDistributedLease(h leaseHandle) {
	if h.key == "" {
		return
	}
	cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = r.mutate(cleanupCtx, []rhiza.SQLStatement{{
		SQL:  `DELETE FROM session_leases WHERE lease_key=? AND owner=? AND epoch=?`,
		Args: []any{h.key, h.owner, h.epoch},
	}})
}

// acquireRunLeases atomically acquires all distributed leases (request, optional
// target, session) in a single Rhiza transaction so an earlier key can never
// expire while waiting on a later key.
func (r *Runtime) acquireRunLeases(ctx context.Context, req Request) ([]leaseHandle, error) {
	keys := make([]string, 0, 3)
	keys = append(keys, "request\x00"+req.WorkspaceID+"\x00"+req.RequestID)
	if req.TargetKey != "" {
		keys = append(keys, "target\x00"+req.WorkspaceID+"\x00"+req.AgentID+"\x00"+req.TargetKey)
	}
	keys = append(keys, "session\x00"+req.WorkspaceID+"\x00"+req.SessionKey)
	return r.acquireLeaseBatch(ctx, keys)
}

func (r *Runtime) acquireLeaseBatch(ctx context.Context, keys []string) ([]leaseHandle, error) {
	ttl := r.leaseTTL()
	owner := r.opts.WorkerID

	var watch <-chan uint64
	stopWatch := func() {}
	if w, ok := r.db.(interface {
		WatchTables(...string) (<-chan uint64, func(), error)
	}); ok {
		if ch, stop, err := w.WatchTables("session_leases"); err == nil {
			watch, stopWatch = ch, stop
		}
	}
	defer stopWatch()

	pollInterval := ttl / 4
	if pollInterval > 250*time.Millisecond {
		pollInterval = 250 * time.Millisecond
	}
	if pollInterval < 50*time.Millisecond {
		pollInterval = 50 * time.Millisecond
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		nowMs := time.Now().UTC().UnixMilli()
		untilMs := nowMs + ttl.Milliseconds()
		stmts := make([]rhiza.SQLStatement, 0, len(keys))
		for _, k := range keys {
			stmts = append(stmts, rhiza.SQLStatement{
				SQL: `INSERT INTO session_leases(lease_key, owner, epoch, lease_until)
VALUES(?, ?, 1, ?)
ON CONFLICT(lease_key) DO UPDATE SET
  owner=excluded.owner,
  epoch=session_leases.epoch + 1,
  lease_until=excluded.lease_until
WHERE session_leases.lease_until <= ?`,
				Args:                 []any{k, owner, untilMs, nowMs},
				ExpectedRowsAffected: one(),
			})
		}
		err := r.mutate(ctx, stmts)
		if err == nil {
			handles := make([]leaseHandle, 0, len(keys))
			ok := true
			for _, k := range keys {
				rows, qerr := r.query(ctx, `SELECT epoch FROM session_leases WHERE lease_key=? AND owner=?`, k, owner)
				if qerr != nil || len(rows) != 1 || int64Val(rows[0][0]) <= 0 {
					ok = false
					break
				}
				handles = append(handles, leaseHandle{key: k, owner: owner, epoch: int64Val(rows[0][0])})
			}
			if ok {
				return handles, nil
			}
			// Clean up any partial leases if a peer preempted or read failed.
			cleanupCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			cleanup := make([]rhiza.SQLStatement, 0, len(keys))
			for _, k := range keys {
				cleanup = append(cleanup, rhiza.SQLStatement{
					SQL:  `DELETE FROM session_leases WHERE lease_key=? AND owner=?`,
					Args: []any{k, owner},
				})
			}
			_ = r.mutate(cleanupCtx, cleanup)
			cancel()
		} else {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if !capacityRejected(err) {
				// Fail fast on non-contention errors (e.g. ErrClosed, storage failure).
				return nil, err
			}
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case _, ok := <-watch:
			if !ok {
				watch = nil
			}
		case <-ticker.C:
		}
	}
}

func (r *Runtime) startLeaseRenewal(parentCtx context.Context, handles []leaseHandle) (context.Context, func()) {
	boundCtx := context.WithValue(parentCtx, runLeasesKey{}, handles)
	runCtx, cancel := context.WithCancel(boundCtx)
	ttl := r.leaseTTL()
	interval := ttl / 3
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	confirmedUntilMs := time.Now().UTC().UnixMilli() + ttl.Milliseconds()

	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-runCtx.Done():
				return
			case <-ticker.C:
				nowMs := time.Now().UTC().UnixMilli()
				untilMs := nowMs + ttl.Milliseconds()
				stmts := make([]rhiza.SQLStatement, 0, len(handles))
				for _, h := range handles {
					stmts = append(stmts, rhiza.SQLStatement{
						SQL:                  `UPDATE session_leases SET lease_until=? WHERE lease_key=? AND owner=? AND epoch=?`,
						Args:                 []any{untilMs, h.key, h.owner, h.epoch},
						ExpectedRowsAffected: one(),
					})
				}
				renewTimeout := ttl / 2
				if renewTimeout < time.Second {
					renewTimeout = time.Second
				}
				renewCtx, renewCancel := context.WithTimeout(runCtx, renewTimeout)
				err := r.mutate(renewCtx, stmts)
				renewCancel()
				if err == nil {
					confirmedUntilMs = untilMs
					continue
				}
				if runCtx.Err() != nil {
					return
				}
				if capacityRejected(err) || time.Now().UTC().UnixMilli() >= confirmedUntilMs {
					slog.Warn("beesuh: distributed lease lost; fencing run", "worker", r.opts.WorkerID, "error", err)
					cancel()
					return
				}
			}
		}
	}()

	var once sync.Once
	release := func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
			cancel()
			for i := len(handles) - 1; i >= 0; i-- {
				r.releaseDistributedLease(handles[i])
			}
		})
	}
	return runCtx, release
}

// reclaimExpiredAgentTasks transitions running agent_tasks whose worker lease
// has expired back to awaiting_approval, blocked, or queued.
func (r *Runtime) reclaimExpiredAgentTasks(ctx context.Context) error {
	nowMs := time.Now().UTC().UnixMilli()
	return r.mutate(ctx, []rhiza.SQLStatement{
		// Recover tasks whose worker crashed after runs.state='awaiting_approval'
		// was committed but before finishAgentTask parked agent_tasks.
		{
			SQL: `UPDATE agent_tasks SET state='awaiting_approval', lease_owner='', lease_until=0
WHERE state='running' AND lease_until > 0 AND lease_until <= ?
  AND EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id AND runs.state='awaiting_approval')
  AND EXISTS (SELECT 1 FROM tool_approvals WHERE tool_approvals.workspace=agent_tasks.workspace AND tool_approvals.request_id=agent_tasks.request_id AND tool_approvals.status='pending')`,
			Args: []any{nowMs},
		},
		{
			SQL: `UPDATE agent_tasks SET state='blocked', failure_category=?, lease_owner='', lease_until=0
WHERE state='running' AND lease_until > 0 AND lease_until <= ?
  AND EXISTS (SELECT 1 FROM uncertain_effects WHERE uncertain_effects.workspace=agent_tasks.workspace AND uncertain_effects.request_id=agent_tasks.request_id AND uncertain_effects.disposition='pending')`,
			Args: []any{FailureCategory(ErrUncertain), nowMs},
		},
		{
			SQL: `UPDATE agent_tasks SET state='queued', lease_owner='', lease_until=0
WHERE state='running' AND lease_until > 0 AND lease_until <= ?
  AND NOT EXISTS (SELECT 1 FROM runs WHERE runs.workspace=agent_tasks.workspace AND runs.request_id=agent_tasks.request_id AND runs.state <> 'awaiting_approval')`,
			Args: []any{nowMs},
		},
	})
}

// recoverExpiredMultiWorkerRuns safely settles orphaned runs.state='running' /
// sessions.active_request rows whose session lease is missing or expired,
// without ever disturbing live runs owned by healthy peer Pods.
func (r *Runtime) recoverExpiredMultiWorkerRuns(ctx context.Context) error {
	nowMs := time.Now().UTC().UnixMilli()
	rows, err := r.query(ctx, `SELECT workspace,session_key,session_id,active_request,backend,directory,profile
FROM sessions
WHERE active_request<>''
  AND NOT EXISTS (
    SELECT 1 FROM session_leases
    WHERE lease_key=('session' || char(0) || sessions.workspace || char(0) || sessions.session_key)
      AND lease_until > ?
  )`, nowMs)
	if err != nil {
		return err
	}
	for _, row := range rows {
		ws := row[0].(string)
		sessionKey := row[1].(string)
		sessionID := row[2].(string)
		activeReq := row[3].(string)
		if row[4] != r.opts.BackendID || row[5] != "" || !r.compatibleProfile(row[6].(string)) {
			return ErrConflict
		}
		// Atomically acquire the session & request lease before settling so a
		// healthy peer cannot race with recovery.
		handles, err := r.acquireLeaseBatch(ctx, []string{
			"request\x00" + ws + "\x00" + activeReq,
			"session\x00" + ws + "\x00" + sessionKey,
		})
		if err != nil {
			return err
		}
		out := Result{SessionID: sessionID, State: "interrupted", Error: "execution interrupted; external tool effects may have occurred"}
		b, _ := json.Marshal(out)
		settleErr := r.mutate(ctx, []rhiza.SQLStatement{
			{SQL: `UPDATE runs SET state=?,result=? WHERE workspace=? AND request_id=? AND state='running'`, Args: []any{out.State, string(b), ws, activeReq}},
			{SQL: `UPDATE sessions SET active_request='' WHERE workspace=? AND session_key=? AND active_request=?`, Args: []any{ws, sessionKey, activeReq}},
			{SQL: `DELETE FROM capacity_run_reservations WHERE workspace=? AND request_id=?`, Args: []any{ws, activeReq}},
		})
		for i := len(handles) - 1; i >= 0; i-- {
			r.releaseDistributedLease(handles[i])
		}
		if settleErr != nil {
			return settleErr
		}
	}
	return r.reclaimExpiredAgentTasks(ctx)
}

func (r *Runtime) startTaskLeaseRenewal(parentCtx context.Context, workspace, requestID string, leaseEpoch int64) (context.Context, func()) {
	taskCtx, cancel := context.WithCancel(parentCtx)
	ttl := r.leaseTTL()
	interval := ttl / 3
	if interval < 200*time.Millisecond {
		interval = 200 * time.Millisecond
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	confirmedUntilMs := time.Now().UTC().UnixMilli() + ttl.Milliseconds()
	go func() {
		defer close(doneCh)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopCh:
				return
			case <-taskCtx.Done():
				return
			case <-ticker.C:
				untilMs := time.Now().UTC().UnixMilli() + ttl.Milliseconds()
				renewTimeout := ttl / 2
				if renewTimeout < time.Second {
					renewTimeout = time.Second
				}
				renewCtx, renewCancel := context.WithTimeout(taskCtx, renewTimeout)
				err := r.mutate(renewCtx, []rhiza.SQLStatement{{
					SQL:                  `UPDATE agent_tasks SET lease_until=? WHERE workspace=? AND request_id=? AND state='running' AND lease_owner=? AND lease_epoch=?`,
					Args:                 []any{untilMs, workspace, requestID, r.opts.WorkerID, leaseEpoch},
					ExpectedRowsAffected: one(),
				}})
				renewCancel()
				if err == nil {
					confirmedUntilMs = untilMs
					continue
				}
				if taskCtx.Err() != nil {
					return
				}
				if capacityRejected(err) || time.Now().UTC().UnixMilli() >= confirmedUntilMs {
					slog.Warn("beesuh: task lease lost; cancelling task", "worker", r.opts.WorkerID, "workspace", workspace, "request", requestID, "error", err)
					cancel()
					return
				}
			}
		}
	}()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			close(stopCh)
			<-doneCh
			cancel()
		})
	}
	return taskCtx, stop
}
