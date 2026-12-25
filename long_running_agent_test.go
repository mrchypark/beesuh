package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/beesuh/toolgateway"
)

func TestAsyncApprovalAutoResumeAndReject(t *testing.T) {
	ctx := context.Background()
	var modelCalls atomic.Int32
	var toolExecs atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []model.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		modelCalls.Add(1)
		for _, m := range body.Messages {
			if m.Role == "tool" {
				completion(w, "mutation completed", "stop")
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		callID := fmt.Sprintf("call_approve_%d", modelCalls.Load())
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"` + callID + `","type":"function","function":{"name":"deploy_release","arguments":"{\"version\":\"1.0\"}"}}]}}]}`))
	}))
	defer upstream.Close()

	rt, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-auto-resume",
		MaxConcurrent: 2,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: upstream.URL, APIKey: "k", Model: "m"},
			ToolGateway: &toolgateway.Config{
				Tools: []toolgateway.ToolSpec{{
					Name:            "deploy_release",
					Mode:            toolgateway.ModeMutation,
					RequireApproval: true,
					InputSchema:     json.RawMessage(`{"type":"object","properties":{"version":{"type":"string"}},"required":["version"]}`),
				}},
				Executor: toolgateway.ExecutorFunc(func(ctx context.Context, call toolgateway.Call) (json.RawMessage, error) {
					toolExecs.Add(1)
					return json.RawMessage(`{"deployed":true}`), nil
				}),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	if err := rt.StartAgentWorker(workerCtx); err != nil {
		t.Fatal(err)
	}

	// 1. Enqueue async task; worker should pause at awaiting_approval.
	res, err := rt.Enqueue(ctx, Request{
		WorkspaceID: "ws-approve",
		SessionKey:  "sess-1",
		RequestID:   "req-auto-1",
		Prompt:      Prompt{Text: "deploy 1.0"},
	})
	if err != nil || res.State != "queued" {
		t.Fatalf("Enqueue = (%+v, %v), want queued", res, err)
	}

	var pending []ToolApproval
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pending, err = rt.ListPendingApprovals(ctx, "ws-approve")
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("expected 1 pending approval, got %d", len(pending))
	}
	if toolExecs.Load() != 0 {
		t.Fatalf("tool executed before approval: %d", toolExecs.Load())
	}

	// 2. Approve: worker must automatically re-queue and complete without caller re-enqueueing.
	if _, err := rt.DecideToolApproval(ctx, "ws-approve", "req-auto-1", pending[0].CallID, pending[0].ArgsSHA256, "reviewer-1", true); err != nil {
		t.Fatalf("DecideToolApproval approve: %v", err)
	}

	deadline = time.Now().Add(5 * time.Second)
	var finalRun Result
	for time.Now().Before(deadline) {
		finalRun, err = rt.GetRun(ctx, "ws-approve", "req-auto-1")
		if err == nil && finalRun.State == "succeeded" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if finalRun.State != "succeeded" {
		t.Fatalf("expected auto-resumed run to succeed, got %+v (err=%v)", finalRun, err)
	}
	if toolExecs.Load() != 1 {
		t.Fatalf("expected exactly 1 tool execution after approval, got %d", toolExecs.Load())
	}

	// Verify journal for req-auto-1 has no orphaned tool_calls from the paused attempt.
	jRows, err := rt.query(ctx, `SELECT payload FROM journal WHERE workspace='ws-approve' AND request_id='req-auto-1' AND kind='message' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	var userMsgs int
	for _, jr := range jRows {
		var m model.Message
		if json.Unmarshal([]byte(stringVal(jr[0])), &m) == nil && m.Role == "user" {
			userMsgs++
		}
	}
	if userMsgs != 1 {
		t.Fatalf("expected exactly 1 user message in resumed journal (no orphaned paused attempt), got %d", userMsgs)
	}

	// 3. Reject path: enqueue second task, reject, verify cancelled and task removed.
	if _, err := rt.Enqueue(ctx, Request{
		WorkspaceID: "ws-approve",
		SessionKey:  "sess-2",
		RequestID:   "req-auto-2",
		Prompt:      Prompt{Text: "deploy 1.0"},
	}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pending, err = rt.ListPendingApprovals(ctx, "ws-approve")
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) == 1 && pending[0].RequestID == "req-auto-2" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("expected pending approval for req-auto-2, got %+v", pending)
	}
	if _, err := rt.DecideToolApproval(ctx, "ws-approve", "req-auto-2", pending[0].CallID, pending[0].ArgsSHA256, "reviewer-1", false); err != nil {
		t.Fatalf("DecideToolApproval reject: %v", err)
	}
	var got Result
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got, err = rt.GetRun(ctx, "ws-approve", "req-auto-2")
		if err == nil && got.State == "cancelled" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || got.State != "cancelled" {
		t.Fatalf("expected rejected run to be cancelled, got (%+v, %v)", got, err)
	}

	// 4. CancelRun on awaiting_approval must cancel run, reject approval, and block later approval.
	if _, err := rt.Enqueue(ctx, Request{
		WorkspaceID: "ws-approve",
		SessionKey:  "sess-3",
		RequestID:   "req-auto-3",
		Prompt:      Prompt{Text: "deploy 1.0"},
	}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		pending, err = rt.ListPendingApprovals(ctx, "ws-approve")
		if err != nil {
			t.Fatal(err)
		}
		if len(pending) == 1 && pending[0].RequestID == "req-auto-3" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if len(pending) != 1 {
		t.Fatalf("expected pending approval for req-auto-3, got %+v", pending)
	}
	// Wait briefly for runs.state='awaiting_approval' to settle before CancelRun.
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r3, rerr := rt.GetRun(ctx, "ws-approve", "req-auto-3")
		if rerr == nil && r3.State == "awaiting_approval" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancelRes, err := rt.CancelRun(ctx, "ws-approve", "req-auto-3")
	if err != nil || cancelRes.State != "cancelled" {
		t.Fatalf("CancelRun on awaiting_approval = (%+v, %v), want cancelled", cancelRes, err)
	}
	if _, err := rt.DecideToolApproval(ctx, "ws-approve", "req-auto-3", pending[0].CallID, pending[0].ArgsSHA256, "reviewer-1", true); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict when approving cancelled run, got %v", err)
	}
}

func TestWorkspacePinnedMemorySharedAcrossSessions(t *testing.T) {
	ctx := context.Background()
	var seenSystems []string
	var mu sync.Mutex

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []model.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		if len(body.Messages) > 0 {
			seenSystems = append(seenSystems, body.Messages[0].Content)
		}
		mu.Unlock()
		// First request saves a workspace-scoped note via tool call.
		if len(body.Messages) == 2 && body.Messages[1].Content == "save workspace preference" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_mem_1","type":"function","function":{"name":"memory_save","arguments":"{\"name\":\"tone\",\"content\":\"concise bullet points\",\"scope\":\"workspace\"}"}}]}}]}`))
			return
		}
		completion(w, "ok", "stop")
	}))
	defer upstream.Close()

	rt, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-ws-mem",
		MaxConcurrent: 1,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: upstream.URL, APIKey: "k", Model: "m"},
			Memory:   true,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	if err := rt.SetWorkspaceMemory(ctx, "ws-user", "language", "always answer in Korean"); err != nil {
		t.Fatalf("SetWorkspaceMemory: %v", err)
	}

	// Reserved __workspace__ session key must be rejected.
	if _, err := rt.Run(ctx, Request{
		WorkspaceID: "ws-user",
		SessionKey:  WorkspaceMemorySessionKey,
		RequestID:   "req-reserved",
		Prompt:      Prompt{Text: "hi"},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for reserved session key, got %v", err)
	}

	// Session A saves another workspace memory via tool.
	if _, err := rt.Run(ctx, Request{
		WorkspaceID: "ws-user",
		SessionKey:  "session-a",
		RequestID:   "req-1",
		Prompt:      Prompt{Text: "save workspace preference"},
	}); err != nil {
		t.Fatalf("Run session-a: %v", err)
	}

	// Session B (completely separate session) must receive both pinned workspace memories.
	if _, err := rt.Run(ctx, Request{
		WorkspaceID: "ws-user",
		SessionKey:  "session-b",
		RequestID:   "req-2",
		Prompt:      Prompt{Text: "hello"},
	}); err != nil {
		t.Fatalf("Run session-b: %v", err)
	}

	mu.Lock()
	lastSystem := seenSystems[len(seenSystems)-1]
	mu.Unlock()
	if !strings.Contains(lastSystem, "always answer in Korean") || !strings.Contains(lastSystem, "concise bullet points") {
		t.Fatalf("expected both workspace memories in session-b system prompt, got: %s", lastSystem)
	}

	list, err := rt.ListWorkspaceMemories(ctx, "ws-user")
	if err != nil || len(list) != 2 {
		t.Fatalf("ListWorkspaceMemories = (%+v, %v), want 2 items", list, err)
	}
	if err := rt.DeleteWorkspaceMemory(ctx, "ws-user", "language"); err != nil {
		t.Fatalf("DeleteWorkspaceMemory: %v", err)
	}
	list, err = rt.ListWorkspaceMemories(ctx, "ws-user")
	if err != nil || len(list) != 1 || list[0].Name != "tone" {
		t.Fatalf("after delete ListWorkspaceMemories = (%+v, %v), want only tone", list, err)
	}
}

func TestArchiveCompletedRunsAndSessionSummary(t *testing.T) {
	ctx := context.Background()
	var lastSystem string

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []model.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Messages) > 0 {
			lastSystem = body.Messages[0].Content
		}
		completion(w, "done", "stop")
	}))
	defer upstream.Close()

	rt, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-archive",
		MaxConcurrent: 1,
		Capacity:      CapacityLimits{RunsPerWorkspace: 3, RunsGlobal: 10},
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: upstream.URL, APIKey: "k", Model: "m"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	for _, id := range []string{"r1", "r2", "r3"} {
		if _, err := rt.Run(ctx, Request{
			WorkspaceID: "ws-arch",
			SessionKey:  "s1",
			RequestID:   id,
			Prompt:      Prompt{Text: "turn " + id},
		}); err != nil {
			t.Fatalf("Run %s: %v", id, err)
		}
	}

	// 4th run hits capacity limit.
	if _, err := rt.Run(ctx, Request{
		WorkspaceID: "ws-arch",
		SessionKey:  "s1",
		RequestID:   "r4",
		Prompt:      Prompt{Text: "turn r4"},
	}); !errors.Is(err, ErrCapacity) {
		t.Fatalf("expected ErrCapacity at limit, got %v", err)
	}

	// Archive oldest 2 runs, keeping 1 hot.
	var exported []ArchivedRun
	rec, err := rt.ArchiveCompletedRuns(ctx, "ws-arch", 1, 10, func(ctx context.Context, runs []ArchivedRun) (ArtifactRef, error) {
		exported = runs
		b, _ := json.Marshal(runs)
		return ArtifactRef{
			URI:    "artifact://archives/ws-arch/batch-1",
			SHA256: digest(string(b)),
		}, nil
	})
	if err != nil {
		t.Fatalf("ArchiveCompletedRuns: %v", err)
	}
	if rec.RunCount != 2 || len(exported) != 2 || exported[0].RequestID != "r1" || exported[1].RequestID != "r2" {
		t.Fatalf("unexpected archive batch: rec=%+v exported=%+v", rec, exported)
	}
	if len(exported[0].Journal) == 0 {
		t.Fatalf("expected archived run to include journal entries")
	}

	archives, err := rt.ListRunArchives(ctx, "ws-arch", 10)
	if err != nil || len(archives) != 1 || archives[0].Artifact.URI != "artifact://archives/ws-arch/batch-1" {
		t.Fatalf("ListRunArchives = (%+v, %v)", archives, err)
	}

	// Set a rolling session summary and run r4 now that capacity is reclaimed.
	if err := rt.SetSessionSummary(ctx, "ws-arch", "s1", "User previously asked about Q4 budget and approved vendor A.", "r2"); err != nil {
		t.Fatalf("SetSessionSummary: %v", err)
	}
	sum, found, err := rt.GetSessionSummary(ctx, "ws-arch", "s1")
	if err != nil || !found || sum.LastRequestID != "r2" {
		t.Fatalf("GetSessionSummary = (%+v, %v, %v)", sum, found, err)
	}

	if _, err := rt.Run(ctx, Request{
		WorkspaceID: "ws-arch",
		SessionKey:  "s1",
		RequestID:   "r4",
		Prompt:      Prompt{Text: "what did we decide?"},
	}); err != nil {
		t.Fatalf("Run r4 after archival: %v", err)
	}
	if !strings.Contains(lastSystem, "Q4 budget and approved vendor A") {
		t.Fatalf("expected session summary in system prompt, got: %s", lastSystem)
	}
}

func TestFairWorkspaceSchedulingAndTokenQuota(t *testing.T) {
	ctx := context.Background()

	// Part 1: Fair per-workspace concurrency limit.
	releaseBurst := make(chan struct{})
	burstStarted := make(chan struct{}, 1)
	otherDone := make(chan struct{}, 1)

	fairUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []model.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		text := body.Messages[len(body.Messages)-1].Content
		if text == "burst-1" {
			select {
			case burstStarted <- struct{}{}:
			default:
			}
			<-releaseBurst
		}
		completion(w, "ok-"+text, "stop")
		if text == "other-1" {
			select {
			case otherDone <- struct{}{}:
			default:
			}
		}
	}))
	defer fairUpstream.Close()

	rtFair, err := Open(ctx, Options{
		DataDir:                   t.TempDir(),
		BackendID:                 "test-fair",
		MaxConcurrent:             2,
		MaxConcurrentPerWorkspace: 1,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: fairUpstream.URL, APIKey: "k", Model: "m"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtFair.Close()

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := rtFair.StartAgentWorker(workerCtx); err != nil {
		t.Fatal(err)
	}

	if _, err := rtFair.Enqueue(ctx, Request{WorkspaceID: "ws-burst", SessionKey: "s1", RequestID: "b1", Prompt: Prompt{Text: "burst-1"}}); err != nil {
		t.Fatal(err)
	}
	<-burstStarted
	// Enqueue second task for ws-burst (different session) and one task for ws-other.
	if _, err := rtFair.Enqueue(ctx, Request{WorkspaceID: "ws-burst", SessionKey: "s2", RequestID: "b2", Prompt: Prompt{Text: "burst-2"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := rtFair.Enqueue(ctx, Request{WorkspaceID: "ws-other", SessionKey: "s1", RequestID: "o1", Prompt: Prompt{Text: "other-1"}}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-otherDone:
	case <-time.After(3 * time.Second):
		close(releaseBurst)
		t.Fatal("ws-other was starved by ws-burst despite MaxConcurrentPerWorkspace=1")
	}
	close(releaseBurst)

	// Part 2: Per-workspace token quota enforcement.
	var quotaCalls atomic.Int32
	quotaUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		quotaCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":60,"completion_tokens":50,"total_tokens":110}}`))
	}))
	defer quotaUpstream.Close()

	rtQuota, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-quota",
		MaxConcurrent: 1,
		TokenQuota:    TokenQuotaLimits{DailyTokensPerWorkspace: 100},
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: quotaUpstream.URL, APIKey: "k", Model: "m"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtQuota.Close()

	if _, err := rtQuota.Run(ctx, Request{WorkspaceID: "ws-q", SessionKey: "s1", RequestID: "q1", Prompt: Prompt{Text: "first"}}); err != nil {
		t.Fatalf("first run failed: %v", err)
	}
	snap, err := rtQuota.WorkspaceTokenUsage(ctx, "ws-q")
	if err != nil || snap.DailyTokens != 110 || snap.MonthlyTokens != 110 {
		t.Fatalf("WorkspaceTokenUsage = (%+v, %v), want 110/110", snap, err)
	}
	if _, err := rtQuota.Run(ctx, Request{WorkspaceID: "ws-q", SessionKey: "s1", RequestID: "q2", Prompt: Prompt{Text: "second"}}); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatalf("expected ErrQuotaExceeded on second run, got %v", err)
	}
	if quotaCalls.Load() != 1 {
		t.Fatalf("upstream should not be called after quota exceeded; calls=%d", quotaCalls.Load())
	}
}

func TestArchiveNDJSONZstdRoundTrip(t *testing.T) {
	in := []ArchivedRun{
		{
			WorkspaceID: "ws-1",
			SessionKey:  "s-1",
			RequestID:   "req-1",
			State:       "succeeded",
			Result:      json.RawMessage(`{"text":"hello"}`),
			Journal: []ArchivedJournalEntry{
				{Seq: 1, Kind: "message", Payload: json.RawMessage(`{"role":"user","content":"hi"}`)},
			},
		},
		{
			WorkspaceID: "ws-1",
			SessionKey:  "s-1",
			RequestID:   "req-2",
			State:       "cancelled",
		},
	}

	zstBytes, sum, err := EncodeArchivedRunsNDJSONZstd(in)
	if err != nil {
		t.Fatalf("EncodeArchivedRunsNDJSONZstd: %v", err)
	}
	ref := ArtifactRef{URI: "blob://archives/ws-1/seg-1.ndjson.zst", SHA256: sum, MediaType: "application/x-ndjson+zstd", SizeBytes: int64(len(zstBytes))}
	if err := ref.Validate(); err != nil {
		t.Fatalf("ArtifactRef.Validate: %v", err)
	}
	decoded, err := DecodeArchivedRunsNDJSONZstd(zstBytes)
	if err != nil || len(decoded) != 2 || decoded[0].RequestID != "req-1" || decoded[1].RequestID != "req-2" || len(decoded[0].Journal) != 1 {
		t.Fatalf("DecodeArchivedRunsNDJSONZstd(zst) = (%+v, %v)", decoded, err)
	}

	// Legacy uncompressed NDJSON also decodes transparently.
	line1, _ := json.Marshal(in[0])
	line2, _ := json.Marshal(in[1])
	legacy := append(append(line1, '\n'), append(line2, '\n')...)
	decodedLegacy, err := DecodeArchivedRunsNDJSONZstd(legacy)
	if err != nil || len(decodedLegacy) != 2 || decodedLegacy[1].State != "cancelled" {
		t.Fatalf("DecodeArchivedRunsNDJSONZstd(legacy) = (%+v, %v)", decodedLegacy, err)
	}
}
