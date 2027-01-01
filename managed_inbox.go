package beesuh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedsql"
	"github.com/mrchypark/rhiza/pkg/network"
)

// This migration belongs only to the operator-managed application path.
var managedInboxMigration = managedsql.Migration{Version: 2, Name: "managed-inbox-and-owner", Statements: []rhiza.SQLStatement{
	{SQL: `CREATE TABLE managed_owner (id INTEGER PRIMARY KEY, owner TEXT NOT NULL, epoch INTEGER NOT NULL)`},
	{SQL: `INSERT INTO managed_owner (id,owner,epoch) VALUES (1,'',0)`},
	{SQL: `CREATE TABLE managed_operations (token TEXT PRIMARY KEY, intent_id TEXT NOT NULL)`},
	{SQL: `CREATE TABLE managed_inbox (workspace TEXT NOT NULL, job_id TEXT NOT NULL, session_key TEXT NOT NULL, message TEXT NOT NULL, intent_id TEXT NOT NULL, PRIMARY KEY(workspace,job_id))`},
}}

var managedPendingMigration = managedsql.Migration{Version: 3, Name: "managed-runtime-pending", Statements: []rhiza.SQLStatement{
	{SQL: `CREATE TABLE managed_pending (id INTEGER PRIMARY KEY CHECK(id=1), owner TEXT NOT NULL, epoch INTEGER NOT NULL, request_id TEXT NOT NULL, intent_hash TEXT NOT NULL)`},
	{SQL: `CREATE TABLE managed_retired (epoch INTEGER PRIMARY KEY, owner TEXT NOT NULL, request_id TEXT NOT NULL, intent_hash TEXT NOT NULL)`},
}}

func managedMigrations() []managedsql.Migration {
	all := []managedsql.Migration{
		coreSchemaMigration(),
		managedInboxMigration,
		managedPendingMigration,
		longRunningKernelMigration(4),
		alwaysOnRuntimeMigration(5),
		multiWorkerLeaseMigration(6),
	}
	sort.Slice(all, func(i, j int) bool { return all[i].Version < all[j].Version })
	return all
}

type managedInboxHost interface {
	Execute(context.Context, managedsql.ExecuteRequest) (managedsql.ExecuteResponse, error)
	RecoverRequest(context.Context, network.RequestStatusRequest) (managedsql.RecoveryResult, error)
	Query(context.Context, managedsql.QueryRequest) (managedsql.QueryResponse, error)
}

// ManagedInbox is a fenced durable admission journal; it does not dispatch jobs.
// Only this implementation may use its request-ID namespace or mutate its tables.
// A trusted caller must durably retain the COMPLETE intent before Submit, and use
// Recover (not Submit) after any ambiguous result, including across restarts.
type ManagedInbox struct {
	host       managedInboxHost
	clusterUID string
}

func NewManagedInbox(host *managedsql.Host, clusterUID string) (*ManagedInbox, error) {
	if host == nil {
		return nil, errors.New("managed inbox: host required")
	}
	return newManagedInbox(host, clusterUID)
}
func newManagedInbox(host managedInboxHost, clusterUID string) (*ManagedInbox, error) {
	if !managedText(clusterUID, 256) {
		return nil, errors.New("managed inbox: cluster UID required")
	}
	return &ManagedInbox{host: host, clusterUID: clusterUID}, nil
}

// ManagedIntent is an immutable, upstream-durable operation. Handoff compares
// Owner/Epoch and changes them to NextOwner/Epoch+1. Only hand off after
// stopping and draining the old worker. Enqueue stores one message.
// Token identifies this precise logical operation and must never be repurposed.
type ManagedIntent struct {
	Operation  string `json:"operation"`
	Token      string `json:"token"`
	Owner      string `json:"owner"`
	Epoch      int64  `json:"epoch"`
	NextOwner  string `json:"next_owner,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	JobID      string `json:"job_id,omitempty"`
	SessionKey string `json:"session_key,omitempty"`
	Message    string `json:"message,omitempty"`
}

func managedText(s string, limit int) bool {
	return len(s) > 0 && len(s) <= limit && utf8.ValidString(s) && strings.TrimSpace(s) == s && !strings.ContainsRune(s, 0)
}
func (m *ManagedInbox) request(intent ManagedIntent) (managedsql.ExecuteRequest, error) {
	if !managedText(intent.Token, 256) || intent.Epoch < 0 || intent.Epoch == math.MaxInt64 || (intent.Owner != "" && !managedText(intent.Owner, 256)) {
		return managedsql.ExecuteRequest{}, errors.New("managed inbox: invalid identity")
	}
	switch intent.Operation {
	case "handoff":
		if !managedText(intent.NextOwner, 256) || intent.NextOwner == intent.Owner || intent.Workspace != "" || intent.JobID != "" || intent.SessionKey != "" || intent.Message != "" {
			return managedsql.ExecuteRequest{}, errors.New("managed inbox: invalid handoff")
		}
	case "enqueue":
		if !managedText(intent.Owner, 256) || intent.Epoch == 0 || intent.NextOwner != "" || !managedText(intent.Workspace, 256) || !managedText(intent.JobID, 256) || !managedText(intent.SessionKey, 256) || !managedText(intent.Message, 16384) {
			return managedsql.ExecuteRequest{}, errors.New("managed inbox: invalid job")
		}
	default:
		return managedsql.ExecuteRequest{}, errors.New("managed inbox: invalid operation")
	}
	// Canonical JSON of a fixed Go struct binds the ID to the cluster and all intent fields.
	raw, err := json.Marshal(struct {
		Domain  string        `json:"domain"`
		Cluster string        `json:"cluster"`
		Intent  ManagedIntent `json:"intent"`
	}{"beesuh-managed-inbox-v1", m.clusterUID, intent})
	if err != nil {
		return managedsql.ExecuteRequest{}, err
	}
	hash := sha256.Sum256(raw)
	id := hex.EncodeToString(hash[:])
	one := int64(1)
	req := managedsql.ExecuteRequest{RequestID: id}
	if intent.Operation == "handoff" {
		req.Statements = []rhiza.SQLStatement{
			{SQL: `UPDATE managed_owner SET owner=?,epoch=? WHERE id=1 AND owner=? AND epoch=?`, Args: []any{intent.NextOwner, intent.Epoch + 1, intent.Owner, intent.Epoch}, ExpectedRowsAffected: &one},
			// A committed business batch removes its pending row atomically.
			// The epoch CAS excludes any future old-owner commit. Preserve
			// unresolved evidence without treating absence as a receipt.
			{SQL: `INSERT INTO managed_retired(epoch,owner,request_id,intent_hash) SELECT epoch,owner,request_id,intent_hash FROM managed_pending WHERE owner=? AND epoch=?`, Args: []any{intent.Owner, intent.Epoch}},
			{SQL: `DELETE FROM managed_pending WHERE owner=? AND epoch=?`, Args: []any{intent.Owner, intent.Epoch}},
			{SQL: `DELETE FROM capacity_run_reservations`},
			{SQL: `INSERT INTO managed_operations (token,intent_id) VALUES (?,?)`, Args: []any{intent.Token, id}},
		}
	} else {
		req.Statements = []rhiza.SQLStatement{
			{SQL: `UPDATE managed_owner SET owner=owner WHERE id=1 AND owner=? AND epoch=?`, Args: []any{intent.Owner, intent.Epoch}, ExpectedRowsAffected: &one},
			{SQL: `INSERT INTO managed_operations (token,intent_id) VALUES (?,?)`, Args: []any{intent.Token, id}},
			{SQL: `INSERT INTO managed_inbox (workspace,job_id,session_key,message,intent_id) VALUES (?,?,?,?,?)`, Args: []any{intent.Workspace, intent.JobID, intent.SessionKey, intent.Message, id}},
		}
	}
	return req, nil
}

// RequestID is deterministic only for the same cluster UID and complete intent.
func (m *ManagedInbox) RequestID(intent ManagedIntent) (string, error) {
	req, err := m.request(intent)
	return req.RequestID, err
}

var ErrManagedOutcomeUnresolved = errors.New("managed inbox: outcome unresolved; recover the original intent")
var ErrManagedRejected = errors.New("managed inbox: mutation rejected")

func managedReceipt(r managedsql.ExecuteResponse) error {
	if r.Status == rhiza.MutationRejected {
		if r.Slot == 0 || r.RetryThroughSlot < r.Slot || r.ErrorCode == "" {
			return ErrManagedOutcomeUnresolved
		}
		return fmt.Errorf("%w: %s", ErrManagedRejected, r.ErrorCode)
	}
	if r.Status != rhiza.MutationCommitted || r.Slot == 0 || r.RetryThroughSlot < r.Slot || r.ErrorCode != "" {
		return ErrManagedOutcomeUnresolved
	}
	return nil
}

// Submit attempts exactly once; on any error callers must retain the original.
// It does not retry or perform external effects. Even a nil-error receipt is checked.
func (m *ManagedInbox) Submit(ctx context.Context, intent ManagedIntent) (managedsql.ExecuteResponse, error) {
	req, err := m.request(intent)
	if err != nil {
		return managedsql.ExecuteResponse{}, err
	}
	res, err := m.host.Execute(ctx, req)
	if err != nil {
		return res, errors.Join(ErrManagedOutcomeUnresolved, err)
	}
	return res, managedReceipt(res)
}

// Recover resolves exactly the original request. Errors, absent receipts, ID or
// kind mismatches and expiry never mean the operation did not happen.
func (m *ManagedInbox) Recover(ctx context.Context, intent ManagedIntent) (managedsql.ExecuteResponse, error) {
	req, err := m.request(intent)
	if err != nil {
		return managedsql.ExecuteResponse{}, err
	}
	r, err := m.host.RecoverRequest(ctx, network.RequestStatusRequest{Kind: "sql", RequestID: req.RequestID})
	if err != nil {
		return managedsql.ExecuteResponse{}, errors.Join(ErrManagedOutcomeUnresolved, err)
	}
	if r.Kind != "sql" || !bytes.Equal(r.RequestID, []byte(req.RequestID)) || r.SQL == nil {
		return managedsql.ExecuteResponse{}, ErrManagedOutcomeUnresolved
	}
	return *r.SQL, managedReceipt(*r.SQL)
}

// VerifyRestoredIntent checks restored business evidence, not SQL receipts or
// external effects. The caller supplies the original, independently saved UID.
func (m *ManagedInbox) VerifyRestoredIntent(ctx context.Context, sourceClusterUID string, intent ManagedIntent) (string, error) {
	source, err := newManagedInbox(m.host, sourceClusterUID)
	if err != nil {
		return "", err
	}
	id, err := source.RequestID(intent)
	if err != nil {
		return "", err
	}
	q := managedsql.QueryRequest{
		Consistency: "linearizable",
		SQL:         "SELECT intent_id FROM managed_operations WHERE token=? AND intent_id=?",
		Args:        []any{intent.Token, id},
	}
	if intent.Operation == "enqueue" {
		q.SQL += " AND EXISTS (SELECT 1 FROM managed_inbox WHERE workspace=? AND job_id=? AND session_key=? AND message=? AND intent_id=?)"
		q.Args = append(q.Args, intent.Workspace, intent.JobID, intent.SessionKey, intent.Message, id)
	}
	res, err := m.host.Query(ctx, q)
	if err != nil || len(res.Rows) != 1 || len(res.Rows[0]) != 1 || res.Rows[0][0] != id {
		return "", errors.Join(ErrManagedOutcomeUnresolved, err)
	}
	return id, nil
}

// Lookup performs a linearizable read of an admitted job, not proof that an
// unresolved submission was absent. It does not run or acknowledge the job.
func (m *ManagedInbox) Lookup(ctx context.Context, workspace, jobID string) (managedsql.QueryResponse, error) {
	if !managedText(workspace, 256) || !managedText(jobID, 256) {
		return managedsql.QueryResponse{}, errors.New("managed inbox: invalid job key")
	}
	return m.host.Query(ctx, managedsql.QueryRequest{SQL: `SELECT session_key,message,intent_id FROM managed_inbox WHERE workspace=? AND job_id=?`, Args: []any{workspace, jobID}, Consistency: "linearizable"})
}

// Owner reads the current owner and epoch linearly; this observation alone does
// not prove the previous owner has drained external work.
func (m *ManagedInbox) Owner(ctx context.Context) (managedsql.QueryResponse, error) {
	return m.host.Query(ctx, managedsql.QueryRequest{SQL: `SELECT owner,epoch FROM managed_owner WHERE id=1`, Consistency: "linearizable"})
}
