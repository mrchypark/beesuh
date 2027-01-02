// Package beesuh runs durable assistant conversations with bounded concurrency.
package beesuh

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mrchypark/rhiza"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

var (
	ErrOverloaded   = errors.New("beesuh: waiting capacity exhausted")
	ErrConflict     = errors.New("beesuh: identity already used with different content or backend")
	ErrUncertain    = errors.New("beesuh: unresolved execution; inspect effects, then explicitly recover")
	ErrClosed       = errors.New("beesuh: runtime closed")
	ErrInvalidInput = errors.New("beesuh: invalid input")
	ErrNotFound     = errors.New("beesuh: run not found")
	ErrCapacity     = errors.New("beesuh: retained capacity reached")
	// ErrResolverReentry rejects a credential resolver that calls back into the
	// runtime. Run holds the lifecycle read lock for the whole execution, so a
	// nested read lock behind a pending Close would deadlock both operations and
	// context expiry cannot interrupt it.
	ErrResolverReentry = errors.New("beesuh: credential resolver must not call back into the runtime")
)

// Prompt carries a single turn's instructions, user text, and optional JSON
// Schema constraint for structured output.
type Prompt struct {
	System string          `json:"system,omitempty"`
	Text   string          `json:"text"`
	Schema json.RawMessage `json:"schema,omitempty"`
}

type Options struct {
	ResolveCredential func(context.Context, Connection) (Credential, error)
	// RevokeCredential must revoke only the supplied connection generation and
	// be idempotent for that identity. The host must not retarget its credential
	// reference to a newer credential while this callback can still run.
	RevokeCredential  func(context.Context, Connection) error
	RevocationTimeout time.Duration
	// RequireIdentity enables service-owned user isolation; Authorize checks current membership/activity.
	RequireIdentity bool
	Authorize       func(context.Context, Principal) error
	// PrepareAsync reconstructs host-private execution authority from a stored
	// Principal. The returned context is never persisted.
	PrepareAsync       func(context.Context, Principal) (context.Context, error)
	Native             *NativeOptions
	DataDir, BackendID string
	// Storage optionally supplies the Rhiza cluster/object-store settings for
	// multi-voter operation. The Beesuh data directory remains authoritative.
	Storage                   *rhiza.Config
	MaxConcurrent, MaxWaiting int
	// MaxConcurrentPerWorkspace optionally caps how many async tasks a single
	// workspace may run simultaneously inside the worker pool. Zero leaves it
	// bounded only by MaxConcurrent.
	MaxConcurrentPerWorkspace int
	Timeout                   time.Duration
	Capacity                  CapacityLimits
	// TokenQuota optionally bounds per-workspace daily and monthly token usage.
	// Zero fields mean unlimited.
	TokenQuota TokenQuotaLimits
	// OnOutcome optionally receives terminal or awaiting_approval outcomes from
	// background async tasks so host control planes can bridge notifications,
	// approval queues, or chat replies without polling.
	OnOutcome func(context.Context, Outcome)
	// ExternalConnections treats the host's ResolveCredential service as the
	// sole source of truth for external provider and tool-gateway connections,
	// bypassing Beesuh's local connections table. Requires RequireIdentity and
	// ResolveCredential.
	ExternalConnections bool
	// WorkerID enables Active-Active multi-worker mode with durable per-session
	// and per-target distributed leases. Leave empty for single-owner mode.
	WorkerID string
	// LeaseTTL configures the distributed session/task lease duration in
	// multi-worker mode (default 30s).
	LeaseTTL time.Duration
}

type Request struct {
	ConnectionID                       string `json:",omitempty"`
	ToolConnectionID                   string `json:",omitempty"`
	Provider                           string `json:",omitempty"`
	ModelTier                          string `json:",omitempty"`
	AgentID                            string `json:",omitempty"`
	TargetKey                          string `json:",omitempty"`
	ChainDepth                         int    `json:",omitempty"`
	MaxChainDepth                      int    `json:",omitempty"`
	WorkspaceID, SessionKey, RequestID string
	Prompt                             Prompt
	Timeout                            time.Duration
}

type Result struct {
	CancellationRequested bool            `json:"cancellation_requested,omitempty"`
	Provider              string          `json:"provider,omitempty"`
	RequestID             string          `json:"request_id,omitempty"`
	SessionID             string          `json:"session_id"`
	MessageID             string          `json:"message_id,omitempty"`
	State                 string          `json:"state"`
	Output                json.RawMessage `json:"output,omitempty"`
	Error                 string          `json:"error,omitempty"`
	// FailureCategory is a bounded public classification of a terminal failure.
	// It lets a replay return the same API category as the original execution
	// without parsing diagnostic text or serializing an error implementation.
	FailureCategory string `json:"failure_category,omitempty"`
}

type sessionLock struct {
	token chan struct{}
	refs  int
}

// Runtime owns its Rhiza directory exclusively and executes durable native
// agent conversations with bounded concurrency and external-effect fencing.
type Runtime struct {
	db      runtimeDB
	native  *nativeEngine
	opts    Options
	profile string
	file    *os.File
	life    sync.RWMutex
	closed  bool
	// runFenced holds workspaces with runs that require Recover. It is the only
	// volatile part of the fence: the durable effect half lives in
	// uncertain_effects, so a pending row written by another runtime is never
	// missed. Status takes r.mu across both halves of its observation, so a fence
	// install cannot slip between them.
	runFenced        map[string]struct{}
	slots, admission chan struct{}
	// fenceMu keeps an operator reconciliation from resolving an effect while
	// its POST is still in flight. Dispatch holds the read lock, resolution
	// holds the write lock, so a fence row can only change disposition while no
	// effect for it is being sent. Multiple dispatches stay concurrent.
	fenceMu  sync.RWMutex
	mu       sync.Mutex
	locks    map[string]*sessionLock
	capacity CapacityLimits
	// cancelMu never acquires a request/session lock held across execution.
	cancelMu      sync.Mutex
	controls      map[string]map[*runControl]struct{}
	workerMu      sync.Mutex
	workerClosing bool
	workerCtx     context.Context
	workerCancel  context.CancelFunc
	workerDone    chan struct{}
	agentWake     chan struct{}
	timerWake     chan struct{}
}

// runtimeDB keeps production on Rhiza while allowing deterministic storage
// acknowledgement-loss tests around the narrow persistence boundary.
type runtimeDB interface {
	Close() error
	Execute(context.Context, rhiza.ExecuteRequest) (rhiza.ExecuteResponse, error)
	Query(context.Context, rhiza.QueryRequest) (rhiza.QueryResponse, error)
}

func Open(ctx context.Context, opts Options) (*Runtime, error) {
	if opts.WorkerID != "" {
		return nil, errors.New("beesuh: WorkerID is only valid with OpenManagedPeer")
	}
	return openRuntime(ctx, opts, nil)
}

// CheckManagedOwner checks authority immediately before an effect. Direct
// runtimes use the directory lock instead. Callers may already hold life.RLock.
func (r *Runtime) CheckManagedOwner(ctx context.Context) error {
	if db, ok := r.db.(interface{ checkOwner(context.Context) error }); ok {
		return db.checkOwner(ctx)
	}
	if r.isMultiWorker() {
		return r.checkActiveLeases(ctx)
	}
	return nil
}

func openRuntime(ctx context.Context, opts Options, db runtimeDB) (*Runtime, error) {
	direct := db == nil
	if !opts.Capacity.valid() {
		return nil, errors.New("beesuh: capacity limits cannot be negative")
	}
	opts.Capacity = opts.Capacity.withDefaults()
	if opts.Native == nil {
		return nil, errors.New("beesuh: native options are required")
	}
	if opts.RequireIdentity {
		if opts.Native.BrowserImage != "" || opts.Native.BrowserCDP != "" {
			return nil, errors.New("beesuh: browser is unavailable in service mode")
		}
		if opts.Authorize == nil || opts.ResolveCredential == nil {
			return nil, errors.New("beesuh: service mode requires authorization and credential resolvers")
		}
		if opts.Native.ToolGateway != nil {
			return nil, errors.New("beesuh: service mode requires named scoped tool gateway connections")
		}
		for _, cfg := range opts.Native.ToolGateways {
			if !cfg.RequireScope || cfg.Executor != nil {
				return nil, errors.New("beesuh: service tool gateway requires scope enforcement and no static executor")
			}
		}
	} else if opts.Authorize != nil || opts.ResolveCredential != nil {
		return nil, errors.New("beesuh: authorization callback requires service mode")
	} else if len(opts.Native.ToolGateways) != 0 {
		// Operator mode has no connection IDs and no principal scoping, so a named
		// target can never be resolved. Advertising those tools would consume model
		// turns before reporting a misconfiguration.
		return nil, errors.New("beesuh: named tool gateway targets require service mode")
	}
	if opts.ExternalConnections && (!opts.RequireIdentity || opts.ResolveCredential == nil) {
		return nil, errors.New("beesuh: ExternalConnections requires RequireIdentity and ResolveCredential")
	}

	if (direct && opts.DataDir == "") || strings.TrimSpace(opts.BackendID) == "" || len(opts.BackendID) > 256 || opts.MaxConcurrent < 1 || opts.MaxWaiting < 0 || opts.MaxConcurrent > 1024 || opts.MaxWaiting > 10000 || opts.MaxConcurrentPerWorkspace < 0 || opts.MaxConcurrentPerWorkspace > opts.MaxConcurrent {
		return nil, errors.New("beesuh: data directory, backend identity and bounded positive concurrency are required")
	}
	if !opts.TokenQuota.valid() {
		return nil, errors.New("beesuh: token quota limits cannot be negative")
	}
	if opts.Timeout == 0 {
		opts.Timeout = 5 * time.Minute
	}
	if opts.Timeout < 0 {
		return nil, errors.New("beesuh: timeout must be positive")
	}

	var native *nativeEngine
	var err error
	if opts.RequireIdentity {
		native, err = newServiceNative(*opts.Native)
	} else {
		native, err = newNative(*opts.Native)
	}
	if err != nil {
		return nil, err
	}

	var f *os.File
	if direct {
		db, f, err = openMigratedStorage(ctx, opts)
		if err != nil {
			return nil, err
		}
	}
	if native.browser != nil && opts.DataDir != "" {
		native.browser.markerPath = filepath.Join(opts.DataDir, "browser-cdp-active")
	}
	r := &Runtime{
		db:        db,
		native:    native,
		opts:      opts,
		profile:   native.profile,
		file:      f,
		slots:     make(chan struct{}, opts.MaxConcurrent),
		admission: make(chan struct{}, opts.MaxConcurrent+opts.MaxWaiting),
		locks:     make(map[string]*sessionLock),
		capacity:  opts.Capacity,
		agentWake: make(chan struct{}, 1),
		timerWake: make(chan struct{}, 1),
	}
	err = r.CheckManagedOwner(ctx)
	if err == nil {
		err = r.pinIdentityMode(ctx)
	}
	if err == nil && direct {
		// This process exclusively owns the directory. startRun atomically
		// creates a running row and removes its reservation before dispatch.
		// Surviving reservations therefore represent pre-dispatch work only.
		err = r.mutate(ctx, []rhiza.SQLStatement{{SQL: `DELETE FROM capacity_run_reservations`}})
	}
	if err == nil && !r.isMultiWorker() {
		// A run left mid-flight by a crash is unresolved evidence, so its workspace
		// fence starts closed for it and recovery stays explicit. The evidence is
		// recorded per workspace rather than in one runtime-wide flag: a crash in
		// workspace A says nothing about workspace B.
		var rows [][]any
		rows, err = r.query(ctx, `SELECT DISTINCT workspace FROM runs WHERE state='running'`)
		if err == nil {
			r.runFenced = make(map[string]struct{}, len(rows))
			for _, row := range rows {
				r.runFenced[row[0].(string)] = struct{}{}
			}
		}
	} else if err == nil {
		r.runFenced = make(map[string]struct{})
	}
	if err == nil {
		var pending bool
		pending, err = r.hasPendingEffect(ctx)
		if err == nil && pending {
			slog.Warn("beesuh: opening with unresolved external effects; mutation dispatch is refused until an operator resolves them", "backend", opts.BackendID)
		}
	}
	if err != nil {
		r.Close()
		return nil, err
	}
	return r, nil
}

func coreSchemaMigration() rhiza.Migration {
	return rhiza.Migration{
		Version: 1,
		Name:    "core-schema",
		Statements: []rhiza.SQLStatement{
			{SQL: `CREATE TABLE sessions (workspace TEXT NOT NULL, session_key TEXT NOT NULL, backend TEXT NOT NULL, directory TEXT NOT NULL DEFAULT '', profile TEXT NOT NULL, session_id TEXT NOT NULL, active_request TEXT NOT NULL DEFAULT '', PRIMARY KEY(workspace,session_key))`},
			{SQL: `CREATE TABLE runs (workspace TEXT NOT NULL, request_id TEXT NOT NULL, session_key TEXT NOT NULL, input_hash TEXT NOT NULL, state TEXT NOT NULL, result TEXT NOT NULL DEFAULT '', PRIMARY KEY(workspace,request_id))`},
			{SQL: `CREATE INDEX runs_workspace_session_state ON runs(workspace,session_key,state)`},
			{SQL: `CREATE TABLE journal (seq INTEGER PRIMARY KEY AUTOINCREMENT, workspace TEXT NOT NULL, session_key TEXT NOT NULL, request_id TEXT NOT NULL, kind TEXT NOT NULL, payload TEXT NOT NULL)`},
			{SQL: `CREATE INDEX journal_session ON journal(workspace,session_key,seq)`},
			{SQL: `CREATE INDEX journal_request ON journal(workspace,request_id)`},
			{SQL: `CREATE TABLE memories (workspace TEXT NOT NULL, session_key TEXT NOT NULL, name TEXT NOT NULL, content TEXT NOT NULL, source_request TEXT NOT NULL, PRIMARY KEY(workspace,session_key,name))`},
			{SQL: `CREATE TABLE connections (id TEXT PRIMARY KEY, organization_id TEXT NOT NULL DEFAULT '', user_id TEXT NOT NULL, workspace_id TEXT NOT NULL, kind TEXT NOT NULL, target_id TEXT NOT NULL, state TEXT NOT NULL, credential_ref TEXT NOT NULL DEFAULT '', generation INTEGER NOT NULL DEFAULT 1)`},
			{SQL: `CREATE INDEX connections_owner ON connections(user_id,workspace_id,id)`},
			{SQL: `CREATE INDEX connections_organization_owner ON connections(organization_id,user_id,workspace_id,id)`},
			{SQL: `CREATE TABLE runtime_identity (id INTEGER PRIMARY KEY CHECK(id=1), mode TEXT NOT NULL)`},
			{SQL: `CREATE TABLE uncertain_effects (workspace TEXT NOT NULL, effect_key TEXT NOT NULL, session_key TEXT NOT NULL, request_id TEXT NOT NULL, event TEXT NOT NULL, disposition TEXT NOT NULL, recorded_at INTEGER NOT NULL, PRIMARY KEY(workspace,effect_key))`},
			{SQL: `CREATE INDEX uncertain_effects_pending ON uncertain_effects(workspace,disposition)`},
			{SQL: `CREATE INDEX uncertain_effects_request ON uncertain_effects(workspace,request_id,effect_key)`},
			{SQL: `CREATE TABLE connection_revocations (connection_id TEXT PRIMARY KEY, generation INTEGER NOT NULL, state TEXT NOT NULL CHECK(state IN ('pending','confirmed','unavailable')))`},
			{SQL: `CREATE TABLE capacity_run_reservations (workspace TEXT NOT NULL, request_id TEXT NOT NULL, PRIMARY KEY(workspace,request_id))`},
			{SQL: `CREATE TABLE run_cancellations (workspace TEXT NOT NULL, request_id TEXT NOT NULL, recorded_at INTEGER NOT NULL, PRIMARY KEY(workspace,request_id))`},
			{SQL: `CREATE TABLE agent_tasks (workspace TEXT NOT NULL, request_id TEXT NOT NULL, principal TEXT NOT NULL, request TEXT NOT NULL CHECK(length(request) <= 65536), input_hash TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','running','blocked')), failure_category TEXT NOT NULL DEFAULT '' CHECK(length(failure_category) <= 64), enqueued_at INTEGER NOT NULL, PRIMARY KEY(workspace,request_id))`},
			{SQL: `CREATE INDEX agent_tasks_queue ON agent_tasks(state,enqueued_at,workspace,request_id)`},
			{SQL: `CREATE TABLE tool_approvals (workspace TEXT NOT NULL, request_id TEXT NOT NULL, call_id TEXT NOT NULL, effect_key TEXT NOT NULL, tool_name TEXT NOT NULL, args_sha256 TEXT NOT NULL, status TEXT NOT NULL, approver TEXT NOT NULL DEFAULT '', decided_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(workspace,request_id,call_id))`},
			{SQL: `CREATE INDEX tool_approvals_status ON tool_approvals(workspace,status)`},
		},
	}
}

func longRunningKernelMigration(version int64) rhiza.Migration {
	return rhiza.Migration{
		Version: version,
		Name:    "long-running-agent-kernel",
		Statements: []rhiza.SQLStatement{
			{SQL: `CREATE TABLE agent_tasks_v2 (workspace TEXT NOT NULL, request_id TEXT NOT NULL, principal TEXT NOT NULL, request TEXT NOT NULL CHECK(length(request) <= 65536), input_hash TEXT NOT NULL, state TEXT NOT NULL CHECK(state IN ('queued','running','blocked','awaiting_approval')), failure_category TEXT NOT NULL DEFAULT '' CHECK(length(failure_category) <= 64), enqueued_at INTEGER NOT NULL, PRIMARY KEY(workspace,request_id))`},
			{SQL: `INSERT INTO agent_tasks_v2(workspace,request_id,principal,request,input_hash,state,failure_category,enqueued_at) SELECT workspace,request_id,principal,request,input_hash,state,failure_category,enqueued_at FROM agent_tasks`},
			{SQL: `DROP TABLE agent_tasks`},
			{SQL: `ALTER TABLE agent_tasks_v2 RENAME TO agent_tasks`},
			{SQL: `CREATE INDEX agent_tasks_queue ON agent_tasks(state,enqueued_at,workspace,request_id)`},
			{SQL: `CREATE TABLE session_summaries (workspace TEXT NOT NULL, session_key TEXT NOT NULL, summary TEXT NOT NULL, last_request_id TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL, PRIMARY KEY(workspace,session_key))`},
			{SQL: `CREATE TABLE run_archives (id INTEGER PRIMARY KEY AUTOINCREMENT, workspace TEXT NOT NULL, artifact_uri TEXT NOT NULL, artifact_sha256 TEXT NOT NULL, run_count INTEGER NOT NULL, archived_at INTEGER NOT NULL)`},
			{SQL: `CREATE INDEX run_archives_workspace ON run_archives(workspace,archived_at)`},
			{SQL: `CREATE TABLE workspace_token_usage (workspace TEXT NOT NULL, period_kind TEXT NOT NULL, period_key TEXT NOT NULL, prompt_tokens INTEGER NOT NULL DEFAULT 0, completion_tokens INTEGER NOT NULL DEFAULT 0, total_tokens INTEGER NOT NULL DEFAULT 0, PRIMARY KEY(workspace,period_kind,period_key))`},
		},
	}
}

func alwaysOnRuntimeMigration(version int64) rhiza.Migration {
	return rhiza.Migration{
		Version: version,
		Name:    "always-on-timers-and-checkpoints",
		Statements: []rhiza.SQLStatement{
			{SQL: `CREATE TABLE agent_timers (workspace TEXT NOT NULL, timer_id TEXT NOT NULL, agent_id TEXT NOT NULL DEFAULT '', session_key TEXT NOT NULL, target_key TEXT NOT NULL DEFAULT '', kind TEXT NOT NULL CHECK(kind IN ('schedule','follow_up')), fire_at INTEGER NOT NULL, cron_expr TEXT NOT NULL DEFAULT '', timezone TEXT NOT NULL DEFAULT '', cancel_on_event_key TEXT NOT NULL DEFAULT '', chain_depth INTEGER NOT NULL DEFAULT 0 CHECK(chain_depth >= 0), max_chain_depth INTEGER NOT NULL DEFAULT 3 CHECK(max_chain_depth >= 0), principal TEXT NOT NULL DEFAULT '{}', request TEXT NOT NULL CHECK(length(request) <= 65536), state TEXT NOT NULL CHECK(state IN ('pending','fired','cancelled')), fired_request_id TEXT NOT NULL DEFAULT '', created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, PRIMARY KEY(workspace,timer_id))`},
			{SQL: `CREATE INDEX agent_timers_due ON agent_timers(state,fire_at,workspace,timer_id)`},
			{SQL: `CREATE INDEX agent_timers_cancel_event ON agent_timers(workspace,state,cancel_on_event_key)`},
			{SQL: `CREATE TABLE agent_timer_policies (workspace TEXT NOT NULL, agent_id TEXT NOT NULL, policy_json TEXT NOT NULL CHECK(length(policy_json) <= 32768), updated_at INTEGER NOT NULL, PRIMARY KEY(workspace,agent_id))`},
			{SQL: `CREATE TABLE agent_checkpoints (workspace TEXT NOT NULL, agent_id TEXT NOT NULL DEFAULT '', target_key TEXT NOT NULL, checkpoint_json TEXT NOT NULL CHECK(length(checkpoint_json) <= 32768), last_request_id TEXT NOT NULL DEFAULT '', updated_at INTEGER NOT NULL, PRIMARY KEY(workspace,agent_id,target_key))`},
		},
	}
}

func storageMigrations() []rhiza.Migration {
	return []rhiza.Migration{coreSchemaMigration(), longRunningKernelMigration(2), alwaysOnRuntimeMigration(3), multiWorkerLeaseMigration(4)}
}

func waitStorageReady(ctx context.Context, db *rhiza.DB) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for !db.Ready() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return nil
}

func (r *Runtime) Close() error {
	r.stopAgentWorker()
	r.life.Lock()
	defer r.life.Unlock()
	r.cancelMu.Lock()
	defer r.cancelMu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	var browserErr error
	if r.native != nil && r.native.browser != nil {
		browserErr = r.native.browser.close()
	}
	dbErr := r.db.Close()
	if r.file == nil {
		return errors.Join(browserErr, dbErr)
	}
	return errors.Join(browserErr, dbErr, r.file.Close())
}

// Run stores the result before returning it. Repeating an identical request
// returns that stored result; it never sends a second prompt.
func (r *Runtime) Run(ctx context.Context, req Request) (result Result, resultErr error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return Result{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return Result{}, ErrClosed
	}
	var schema *jsonschema.Schema
	var hash string
	var err error
	req, schema, hash, err = r.prepareRun(ctx, req)
	if err != nil {
		return Result{}, err
	}
	timeout := r.opts.Timeout
	if req.Timeout > 0 && req.Timeout < timeout {
		timeout = req.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	unregister := r.registerRun(req.WorkspaceID, req.RequestID, cancel)
	defer unregister()
	defer r.cancelledAdmission(req.WorkspaceID, req.RequestID, &result, &resultErr)
	if out, found, err := r.cancellationReplay(ctx, req.WorkspaceID, req.RequestID); found || err != nil {
		return out, err
	}
	select {
	case r.admission <- struct{}{}:
		defer func() { <-r.admission }()
	default:
		return Result{}, ErrOverloaded
	}
	// Request IDs are workspace-wide, including across different sessions.
	// Claim request identity before the session lock to avoid concurrent INSERT
	// collisions being misclassified as uncertain storage outcomes.
	unlockRequest, err := r.lockSession(ctx, "request\x00"+req.WorkspaceID+"\x00"+req.RequestID)
	if err != nil {
		return Result{}, err
	}
	defer unlockRequest()
	if req.TargetKey != "" {
		unlockTarget, err := r.lockSession(ctx, "target\x00"+req.WorkspaceID+"\x00"+req.AgentID+"\x00"+req.TargetKey)
		if err != nil {
			return Result{}, err
		}
		defer unlockTarget()
	}
	unlock, err := r.lockSession(ctx, req.WorkspaceID+"\x00"+req.SessionKey)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	if r.isMultiWorker() {
		leases, err := r.acquireRunLeases(ctx, req)
		if err != nil {
			return Result{}, err
		}
		var releaseLeases func()
		ctx, releaseLeases = r.startLeaseRenewal(ctx, leases)
		defer releaseLeases()
	}
	if out, found, err := r.previous(ctx, req, hash); found || err != nil {
		return out, err
	}
	// A workspace with a recovery fence admits no new run: an earlier run in it
	// was left unresolved and only Recover can settle that.
	if r.runFenceHolds(req.WorkspaceID) {
		return Result{}, ErrUncertain
	}
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	if r.runFenceHolds(req.WorkspaceID) {
		return Result{}, ErrUncertain
	}
	if err := r.authorizeContext(ctx); err != nil {
		return Result{}, err
	}
	if r.opts.RequireIdentity {
		if err := r.checkConnection(ctx, req.ConnectionID, "provider", req.Provider); err != nil {
			return Result{}, err
		}
	}
	if err := r.reserveRun(ctx, req); err != nil {
		if cleanupErr := r.releaseRunReservation(req); cleanupErr != nil {
			return Result{}, errors.Join(err, cleanupErr)
		}
		return Result{}, err
	}
	reserved := true
	defer func() {
		if reserved {
			if err := r.releaseRunReservation(req); err != nil {
				slog.Error("beesuh: releasing failed run admission reservation", "workspace", req.WorkspaceID, "request", req.RequestID, "error", err)
			}
		}
	}()
	sessionID, err := r.session(ctx, req)
	if err != nil {
		return Result{}, err
	}
	err = r.startCancellableRun(ctx, req, hash)
	if err != nil {
		return Result{}, err
	}
	reserved = false
	return r.runNative(ctx, req, sessionID, schema)
}

func (r *Runtime) previous(ctx context.Context, req Request, hash string) (Result, bool, error) {
	rows, err := r.query(ctx, `SELECT input_hash,state,result FROM runs WHERE workspace=? AND request_id=?`, req.WorkspaceID, req.RequestID)
	if err != nil {
		return Result{}, false, err
	}
	if len(rows) == 0 && !isAgentTaskWorker(ctx) {
		return r.previousAgentTask(ctx, req, hash)
	}
	if len(rows) == 0 {
		return Result{}, false, nil
	}
	if rows[0][0] != hash {
		return Result{}, true, ErrConflict
	}
	if rows[0][1] == "running" {
		return Result{}, true, ErrUncertain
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

func (r *Runtime) prepareRun(ctx context.Context, req Request) (Request, *jsonschema.Schema, string, error) {
	if err := r.bindRequest(ctx, &req); err != nil {
		return Request{}, nil, "", err
	}
	if r.native.named && req.Provider == "" {
		req.Provider = r.native.selectedProviderFor(req)
	}
	if req.AgentID != "" {
		if _, err := r.native.profileDigestFor(req.AgentID); err != nil {
			return Request{}, nil, "", err
		}
	}
	if err := r.native.validate(req); err != nil {
		return Request{}, nil, "", errors.Join(ErrInvalidInput, err)
	}
	if err := validateRequest(req); err != nil {
		return Request{}, nil, "", errors.Join(ErrInvalidInput, err)
	}
	schema, err := compileSchema(req.Prompt.Schema)
	if err != nil {
		return Request{}, nil, "", errors.Join(ErrInvalidInput, err)
	}
	return req, schema, digest(req), nil
}

func (r *Runtime) session(ctx context.Context, req Request) (string, error) {
	targetProfile, err := r.profileFor(req)
	if err != nil {
		return "", err
	}
	rows, err := r.query(ctx, `SELECT backend,directory,profile,session_id,active_request FROM sessions WHERE workspace=? AND session_key=?`, req.WorkspaceID, req.SessionKey)
	if err != nil {
		return "", err
	}
	if len(rows) > 0 {
		row := rows[0]
		if row[0] != r.opts.BackendID || row[1] != "" {
			return "", ErrConflict
		}
		existingProfile := row[2].(string)
		if req.AgentID != "" {
			if !r.native.profileCompatible(req.AgentID, existingProfile, targetProfile) {
				return "", ErrConflict
			}
			if existingProfile != targetProfile {
				if err := r.mutate(ctx, []rhiza.SQLStatement{{
					SQL:                  `UPDATE sessions SET profile=? WHERE workspace=? AND session_key=? AND profile=?`,
					Args:                 []any{targetProfile, req.WorkspaceID, req.SessionKey, existingProfile},
					ExpectedRowsAffected: one(),
				}}); err != nil {
					return "", err
				}
			}
		} else if !r.compatibleProfile(existingProfile) {
			return "", ErrConflict
		}
		if row[4] != "" {
			return "", ErrUncertain
		}
		return row[3].(string), nil
	}
	id := "ses_" + rand.Text()
	err = r.insertSession(ctx, req, id)
	return id, err
}

// Recover explicitly aborts unresolved runs without admitting a new run.
// It never retries tools or claims that their external effects rolled back.
func (r *Runtime) Recover(ctx context.Context) error {
	if err := rejectResolverReentry(ctx); err != nil {
		return err
	}
	r.life.Lock()
	defer r.life.Unlock()
	if r.closed {
		return ErrClosed
	}
	ctx, cancel := context.WithTimeout(ctx, r.opts.Timeout)
	defer cancel()
	if r.isMultiWorker() {
		return r.recoverExpiredMultiWorkerRuns(ctx)
	}
	return r.recoverRuns(ctx)
}

// recoverRuns requires the exclusive lifecycle lock held by Recover.
func (r *Runtime) recoverRuns(ctx context.Context) error {
	rows, err := r.query(ctx, `SELECT workspace,session_key,session_id,active_request,backend,directory,profile FROM sessions WHERE active_request<>'' ORDER BY workspace,session_key`)
	if err != nil {
		return err
	}
	outstanding, err := r.query(ctx, `SELECT workspace FROM sessions WHERE active_request<>'' UNION SELECT workspace FROM runs WHERE state='running'`)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.runFenced = make(map[string]struct{}, len(outstanding))
	for _, row := range outstanding {
		r.runFenced[row[0].(string)] = struct{}{}
	}
	r.mu.Unlock()
	pending := make(map[string]int)
	for _, row := range rows {
		pending[row[0].(string)]++
	}
	for _, row := range rows {
		if row[4] != r.opts.BackendID || row[5] != "" || !r.compatibleProfile(row[6].(string)) {
			return ErrConflict
		}
		workspace := row[0].(string)
		if err := r.recoverRun(ctx, workspace, row); err != nil {
			return err
		}
		pending[workspace]--
		if pending[workspace] == 0 {
			if err := r.clearCompletedRunFence(ctx, workspace); err != nil {
				return err
			}
		}
	}
	r.mu.Lock()
	unresolved := len(r.runFenced) != 0
	r.mu.Unlock()
	if unresolved {
		return errors.Join(ErrUncertain, errors.New("beesuh: running work remains without a recoverable session"))
	}
	return nil
}

func (r *Runtime) clearCompletedRunFence(ctx context.Context, workspace string) error {
	remaining, err := r.query(ctx, `SELECT 1 FROM sessions WHERE workspace=? AND active_request<>'' UNION ALL SELECT 1 FROM runs WHERE workspace=? AND state='running' LIMIT 1`, workspace, workspace)
	if err != nil {
		return err
	}
	if len(remaining) == 0 {
		r.unfenceRunWorkspace(workspace)
	}
	return nil
}

func (r *Runtime) recoverRun(ctx context.Context, workspace string, row []any) error {
	id := row[2].(string)
	out := Result{SessionID: id, State: "interrupted", Error: "execution interrupted; external tool effects may have occurred"}
	return r.finish(ctx, workspace, row[1].(string), row[3].(string), out)
}

func (r *Runtime) finish(ctx context.Context, workspace, key, request string, out Result) error {
	return r.finishResult(ctx, workspace, key, request, &out)
}

func (r *Runtime) finishStored(ctx context.Context, workspace, key, request string, out Result) error {
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	return r.mutate(ctx, []rhiza.SQLStatement{
		{SQL: `UPDATE runs SET state=?,result=? WHERE workspace=? AND request_id=? AND state='running'`, Args: []any{out.State, string(b), workspace, request}, ExpectedRowsAffected: one()},
		{SQL: `UPDATE sessions SET active_request='' WHERE workspace=? AND session_key=? AND active_request=?`, Args: []any{workspace, key, request}, ExpectedRowsAffected: one()},
	})
}

func (r *Runtime) query(ctx context.Context, sql string, args ...any) ([][]any, error) {
	res, err := r.db.Query(ctx, rhiza.QueryRequest{SQL: sql, Args: args, Consistency: rhiza.ConsistencyLinearizable})
	return res.Rows, err
}

func (r *Runtime) mutate(ctx context.Context, statements []rhiza.SQLStatement) error {
	res, err := r.db.Execute(ctx, rhiza.ExecuteRequest{RequestID: rand.Text(), Statements: statements})
	if err != nil {
		return err
	}
	if res.Status != rhiza.MutationCommitted {
		return storageMutationError{code: res.ErrorCode}
	}
	return nil
}

type storageMutationError struct{ code string }

func (e storageMutationError) Error() string {
	return fmt.Sprintf("beesuh: storage mutation rejected (%s)", e.code)
}

func (r *Runtime) lockSession(ctx context.Context, key string) (func(), error) {
	r.mu.Lock()
	l := r.locks[key]
	if l == nil {
		l = &sessionLock{token: make(chan struct{}, 1)}
		r.locks[key] = l
	}
	l.refs++
	r.mu.Unlock()
	release := func() {
		r.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(r.locks, key)
		}
		r.mu.Unlock()
	}
	select {
	case l.token <- struct{}{}:
		return func() { <-l.token; release() }, nil
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	}
}

func validateRequest(req Request) error {
	for _, id := range []string{req.WorkspaceID, req.SessionKey, req.RequestID} {
		if strings.TrimSpace(id) == "" || len(id) > 256 || strings.ContainsRune(id, 0) {
			return errors.New("beesuh: identities must be nonempty, at most 256 bytes, without NUL")
		}
	}
	if req.SessionKey == WorkspaceMemorySessionKey {
		return errors.New("beesuh: session_key cannot use reserved workspace memory namespace")
	}
	if req.Timeout < 0 || strings.TrimSpace(req.Prompt.Text) == "" {
		return errors.New("beesuh: prompt text required; negative timeout unsupported")
	}
	if req.ChainDepth < 0 || req.ChainDepth > maxAllowedTimerChainDepth || req.MaxChainDepth < 0 || req.MaxChainDepth > maxAllowedTimerChainDepth {
		return errors.New("beesuh: invalid chain_depth")
	}
	if len(req.TargetKey) > 256 || strings.ContainsRune(req.TargetKey, 0) {
		return errors.New("beesuh: invalid target_key")
	}
	if !validModelTier(req.ModelTier) {
		return errors.New("beesuh: model_tier must be empty, light, or deep")
	}
	if len(req.Prompt.Text)+len(req.Prompt.System)+len(req.Prompt.Schema) > 256<<10 {
		return errors.New("beesuh: input exceeds 256 KiB")
	}
	return nil
}

type noExternalSchema struct{}

func (noExternalSchema) Load(string) (any, error) {
	return nil, errors.New("beesuh: external schema references unsupported")
}
func compileSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(noExternalSchema{})
	if err := c.AddResource("https://beesuh.invalid/output.json", doc); err != nil {
		return nil, err
	}
	return c.Compile("https://beesuh.invalid/output.json")
}

func digest(v any) string { b, _ := json.Marshal(v); return fmt.Sprintf("%x", sha256.Sum256(b)) }
func one() *int64         { v := int64(1); return &v }

func (r *Runtime) profileFor(req Request) (string, error) {
	if req.AgentID != "" {
		return r.native.profileDigestFor(req.AgentID)
	}
	return r.profile, nil
}

func (r *Runtime) compatibleProfile(profile string) bool {
	return r.native.compatibleProfile(profile)
}

func (r *Runtime) isManaged() bool {
	_, ok := r.db.(interface{ checkOwner(context.Context) error })
	return ok
}
