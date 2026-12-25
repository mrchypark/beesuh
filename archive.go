package beesuh

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/mrchypark/rhiza"
)

const (
	maxSessionSummaryBytes = 8192
	maxArchiveBatchRuns    = 500
	maxArchiveDecodedBytes = 32 << 20 // 32 MiB decompressed cap
	maxArchiveDecodedRuns  = 2000
)

// ArchivedJournalEntry is one journal record exported during run archival.
type ArchivedJournalEntry struct {
	Seq     int64           `json:"seq"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

// ArchivedRun bundles one terminal run and its journal entries for external
// archival (for example, to an immutable object or artifact store).
type ArchivedRun struct {
	WorkspaceID string                 `json:"workspace_id"`
	SessionKey  string                 `json:"session_key"`
	RequestID   string                 `json:"request_id"`
	State       string                 `json:"state"`
	Result      json.RawMessage        `json:"result,omitempty"`
	Journal     []ArchivedJournalEntry `json:"journal,omitempty"`
}

// ArchiveSink persists a batch of completed runs to an external immutable store
// and returns a validated content-addressed ArtifactRef.
type ArchiveSink func(ctx context.Context, runs []ArchivedRun) (ArtifactRef, error)

// RunArchiveRecord records an immutable external archive manifest created by
// ArchiveCompletedRuns.
type RunArchiveRecord struct {
	ID          int64       `json:"id,omitempty"`
	WorkspaceID string      `json:"workspace_id"`
	Artifact    ArtifactRef `json:"artifact"`
	RunCount    int         `json:"run_count"`
	ArchivedAt  int64       `json:"archived_at"`
}

// SessionSummary stores a durable rolling summary checkpoint for a long-running
// session so context beyond the recent turn window is preserved.
type SessionSummary struct {
	WorkspaceID   string `json:"workspace_id"`
	SessionKey    string `json:"session_key"`
	Summary       string `json:"summary"`
	LastRequestID string `json:"last_request_id,omitempty"`
	UpdatedAt     int64  `json:"updated_at"`
}

// ArchiveCompletedRuns exports the oldest terminal runs in workspace to sink,
// records the returned ArtifactRef in run_archives, and prunes those runs and
// their journal entries so retained capacity can be reclaimed safely.
//
// Runs with pending uncertain effects, pending tool approvals, or active
// session pointers are never archived or deleted. The newest keepRecent
// eligible runs remain hot in Rhiza.
func (r *Runtime) ArchiveCompletedRuns(ctx context.Context, workspace string, keepRecent, limit int, sink ArchiveSink) (RunArchiveRecord, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return RunArchiveRecord{}, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return RunArchiveRecord{}, ErrClosed
	}
	if err := validIdentity(workspace); err != nil || keepRecent < 0 || limit < 1 || limit > maxArchiveBatchRuns || sink == nil {
		return RunArchiveRecord{}, ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return RunArchiveRecord{}, err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return RunArchiveRecord{}, err
	}
	unlock, err := r.lockSession(ctx, "archive\x00"+scoped)
	if err != nil {
		return RunArchiveRecord{}, err
	}
	defer unlock()

	// Select only lightweight request_ids first so we do not load large result
	// blobs for runs outside the selected batch.
	idRows, err := r.query(ctx, `SELECT r.request_id
FROM runs r
WHERE r.workspace=?
  AND r.state IN ('succeeded','failed','cancelled','interrupted')
  AND NOT EXISTS (SELECT 1 FROM uncertain_effects u WHERE u.workspace=r.workspace AND u.request_id=r.request_id AND u.disposition=?)
  AND NOT EXISTS (SELECT 1 FROM tool_approvals a WHERE a.workspace=r.workspace AND a.request_id=r.request_id AND a.status='pending')
  AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.workspace=r.workspace AND s.active_request=r.request_id)
  AND NOT EXISTS (SELECT 1 FROM agent_tasks t WHERE t.workspace=r.workspace AND t.request_id=r.request_id)
ORDER BY r.rowid ASC`, scoped, dispositionPending)
	if err != nil {
		return RunArchiveRecord{}, err
	}
	eligibleCount := len(idRows) - keepRecent
	if eligibleCount <= 0 {
		return RunArchiveRecord{}, nil
	}
	if eligibleCount > limit {
		eligibleCount = limit
	}
	reqIDs := make([]string, 0, eligibleCount)
	placeholders := make([]string, 0, eligibleCount)
	inArgs := make([]any, 0, 1+eligibleCount)
	inArgs = append(inArgs, scoped)
	for _, row := range idRows[:eligibleCount] {
		id := stringVal(row[0])
		reqIDs = append(reqIDs, id)
		placeholders = append(placeholders, "?")
		inArgs = append(inArgs, id)
	}
	inClause := strings.Join(placeholders, ",")

	rows, err := r.query(ctx, `SELECT request_id, session_key, state, result FROM runs WHERE workspace=? AND request_id IN (`+inClause+`) ORDER BY rowid ASC`, inArgs...)
	if err != nil {
		return RunArchiveRecord{}, err
	}
	batch := make([]ArchivedRun, 0, len(rows))
	indexByReq := make(map[string]int, len(rows))
	reqIDs = reqIDs[:0]
	for _, row := range rows {
		reqID := stringVal(row[0])
		rawResult := stringVal(row[3])
		var res json.RawMessage
		if rawResult != "" {
			res = json.RawMessage(rawResult)
		}
		indexByReq[reqID] = len(batch)
		reqIDs = append(reqIDs, reqID)
		batch = append(batch, ArchivedRun{
			WorkspaceID: scoped,
			SessionKey:  stringVal(row[1]),
			RequestID:   reqID,
			State:       stringVal(row[2]),
			Result:      res,
		})
	}
	if len(batch) == 0 {
		return RunArchiveRecord{}, nil
	}
	jRows, err := r.query(ctx, `SELECT request_id, seq, kind, payload FROM journal WHERE workspace=? AND request_id IN (`+inClause+`) ORDER BY seq ASC`, inArgs...)
	if err != nil {
		return RunArchiveRecord{}, err
	}
	for _, jr := range jRows {
		idx, ok := indexByReq[stringVal(jr[0])]
		if !ok {
			continue
		}
		batch[idx].Journal = append(batch[idx].Journal, ArchivedJournalEntry{
			Seq:     int64Val(jr[1]),
			Kind:    stringVal(jr[2]),
			Payload: json.RawMessage(stringVal(jr[3])),
		})
	}

	ref, err := sink(ctx, batch)
	if err != nil {
		return RunArchiveRecord{}, err
	}
	if err := ref.Validate(); err != nil {
		return RunArchiveRecord{}, errors.Join(ErrInvalidInput, err)
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return RunArchiveRecord{}, err
	}
	now := time.Now().UTC().Unix()
	// Atomically verify every selected run is still eligible in a single
	// batched DELETE (staying well within Rhiza's 128 KiB mutation limit even
	// at maxArchiveBatchRuns). ExpectedRowsAffected=len(reqIDs) aborts the
	// entire transaction if any run changed state concurrently.
	expectedDeleted := int64(len(reqIDs))
	runDeleteArgs := make([]any, 0, len(inArgs)+1)
	runDeleteArgs = append(runDeleteArgs, inArgs...)
	runDeleteArgs = append(runDeleteArgs, dispositionPending)
	stmts := []rhiza.SQLStatement{
		{
			SQL: `DELETE FROM runs
WHERE workspace=? AND request_id IN (` + inClause + `)
  AND state IN ('succeeded','failed','cancelled','interrupted')
  AND NOT EXISTS (SELECT 1 FROM uncertain_effects u WHERE u.workspace=runs.workspace AND u.request_id=runs.request_id AND u.disposition=?)
  AND NOT EXISTS (SELECT 1 FROM tool_approvals a WHERE a.workspace=runs.workspace AND a.request_id=runs.request_id AND a.status='pending')
  AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.workspace=runs.workspace AND s.active_request=runs.request_id)
  AND NOT EXISTS (SELECT 1 FROM agent_tasks t WHERE t.workspace=runs.workspace AND t.request_id=runs.request_id)`,
			Args:                 runDeleteArgs,
			ExpectedRowsAffected: &expectedDeleted,
		},
		{
			SQL:  `DELETE FROM journal WHERE workspace=? AND request_id IN (` + inClause + `)`,
			Args: inArgs,
		},
		{
			SQL:  `DELETE FROM tool_approvals WHERE workspace=? AND request_id IN (` + inClause + `)`,
			Args: inArgs,
		},
		{
			SQL:  `INSERT INTO run_archives(workspace,artifact_uri,artifact_sha256,run_count,archived_at) VALUES(?,?,?,?,?)`,
			Args: []any{scoped, ref.URI, ref.SHA256, len(batch), now},
		},
	}
	if err := r.mutate(ctx, stmts); err != nil {
		return RunArchiveRecord{}, err
	}
	return RunArchiveRecord{
		WorkspaceID: scoped,
		Artifact:    ref,
		RunCount:    len(batch),
		ArchivedAt:  now,
	}, nil
}

// ListRunArchives returns recent external archive manifests for workspace.
func (r *Runtime) ListRunArchives(ctx context.Context, workspace string, limit int) ([]RunArchiveRecord, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return nil, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return nil, ErrClosed
	}
	if err := validIdentity(workspace); err != nil || limit < 0 || limit > 200 {
		return nil, ErrInvalidInput
	}
	if limit == 0 {
		limit = 50
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return nil, err
	}
	rows, err := r.query(ctx, `SELECT id, workspace, artifact_uri, artifact_sha256, run_count, archived_at FROM run_archives WHERE workspace=? ORDER BY id DESC LIMIT ?`, scoped, limit)
	if err != nil {
		return nil, err
	}
	out := make([]RunArchiveRecord, 0, len(rows))
	for _, row := range rows {
		out = append(out, RunArchiveRecord{
			ID:          int64Val(row[0]),
			WorkspaceID: stringVal(row[1]),
			Artifact: ArtifactRef{
				URI:    stringVal(row[2]),
				SHA256: stringVal(row[3]),
			},
			RunCount:   int(int64Val(row[4])),
			ArchivedAt: int64Val(row[5]),
		})
	}
	return out, nil
}

// SetSessionSummary stores or updates a durable rolling summary checkpoint for
// a long-running session.
func (r *Runtime) SetSessionSummary(ctx context.Context, workspace, sessionKey, summary, lastRequestID string) error {
	if err := rejectResolverReentry(ctx); err != nil {
		return err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return ErrClosed
	}
	summary = strings.TrimSpace(summary)
	if err := validIdentity(workspace, sessionKey); err != nil || sessionKey == WorkspaceMemorySessionKey || summary == "" || len(summary) > maxSessionSummaryBytes || len(lastRequestID) > 256 {
		return ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return err
	}
	if err := r.CheckManagedOwner(ctx); err != nil {
		return err
	}
	now := time.Now().UTC().Unix()
	return r.mutate(ctx, []rhiza.SQLStatement{{
		SQL:  `INSERT INTO session_summaries(workspace,session_key,summary,last_request_id,updated_at) VALUES(?,?,?,?,?) ON CONFLICT(workspace,session_key) DO UPDATE SET summary=excluded.summary,last_request_id=excluded.last_request_id,updated_at=excluded.updated_at`,
		Args: []any{scoped, sessionKey, summary, lastRequestID, now},
	}})
}

// GetSessionSummary loads the stored rolling summary checkpoint for a session.
func (r *Runtime) GetSessionSummary(ctx context.Context, workspace, sessionKey string) (SessionSummary, bool, error) {
	if err := rejectResolverReentry(ctx); err != nil {
		return SessionSummary{}, false, err
	}
	r.life.RLock()
	defer r.life.RUnlock()
	if r.closed {
		return SessionSummary{}, false, ErrClosed
	}
	if err := validIdentity(workspace, sessionKey); err != nil || sessionKey == WorkspaceMemorySessionKey {
		return SessionSummary{}, false, ErrInvalidInput
	}
	scoped, err := r.scopedWorkspace(ctx, workspace)
	if err != nil {
		return SessionSummary{}, false, err
	}
	return r.loadSessionSummary(ctx, scoped, sessionKey)
}

func (r *Runtime) loadSessionSummary(ctx context.Context, scopedWorkspace, sessionKey string) (SessionSummary, bool, error) {
	rows, err := r.query(ctx, `SELECT summary, last_request_id, updated_at FROM session_summaries WHERE workspace=? AND session_key=?`, scopedWorkspace, sessionKey)
	if err != nil || len(rows) == 0 {
		return SessionSummary{}, false, err
	}
	return SessionSummary{
		WorkspaceID:   scopedWorkspace,
		SessionKey:    sessionKey,
		Summary:       stringVal(rows[0][0]),
		LastRequestID: stringVal(rows[0][1]),
		UpdatedAt:     int64Val(rows[0][2]),
	}, true, nil
}

var zstdMagic = []byte{0x28, 0xb5, 0x2f, 0xfd}

// EncodeArchivedRunsNDJSONZstd serializes runs as zstd-compressed NDJSON
// (.ndjson.zst) and returns the compressed bytes alongside their lowercase
// 64-hex SHA-256 digest for direct use in ArtifactRef.
func EncodeArchivedRunsNDJSONZstd(runs []ArchivedRun) ([]byte, string, error) {
	var buf bytes.Buffer
	enc, err := zstd.NewWriter(&buf)
	if err != nil {
		return nil, "", err
	}
	for _, run := range runs {
		line, err := json.Marshal(run)
		if err != nil {
			_ = enc.Close()
			return nil, "", err
		}
		if _, err := enc.Write(append(line, '\n')); err != nil {
			_ = enc.Close()
			return nil, "", err
		}
	}
	if err := enc.Close(); err != nil {
		return nil, "", err
	}
	out := buf.Bytes()
	sum := sha256.Sum256(out)
	return out, hex.EncodeToString(sum[:]), nil
}

// DecodeArchivedRunsNDJSONZstd decodes archived runs from either
// zstd-compressed NDJSON (.ndjson.zst) or legacy uncompressed NDJSON.
// Decompression is bounded in window size, total bytes, and record count to
// defend against decompression bombs.
func DecodeArchivedRunsNDJSONZstd(data []byte) ([]ArchivedRun, error) {
	var r io.Reader = bytes.NewReader(data)
	if len(data) >= len(zstdMagic) && bytes.Equal(data[:len(zstdMagic)], zstdMagic) {
		dec, err := zstd.NewReader(bytes.NewReader(data),
			zstd.WithDecoderMaxWindow(8<<20),
			zstd.WithDecoderMaxMemory(16<<20),
			zstd.WithDecoderConcurrency(1),
		)
		if err != nil {
			return nil, err
		}
		defer dec.Close()
		r = dec
	}
	limited := io.LimitReader(r, maxArchiveDecodedBytes+1)
	var totalBytes int
	scanner := bufio.NewScanner(limited)
	scanner.Buffer(make([]byte, 0, 64<<10), 16<<20)
	var runs []ArchivedRun
	for scanner.Scan() {
		totalBytes += len(scanner.Bytes()) + 1
		if totalBytes > maxArchiveDecodedBytes {
			return nil, errors.New("beesuh: decoded archive exceeds 32 MiB limit")
		}
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		if len(runs) >= maxArchiveDecodedRuns {
			return nil, errors.New("beesuh: decoded archive exceeds maximum run count")
		}
		var run ArchivedRun
		if err := json.Unmarshal(line, &run); err != nil {
			return nil, err
		}
		runs = append(runs, run)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return runs, nil
}
