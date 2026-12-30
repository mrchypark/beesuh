package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
)

func TestAlwaysOnTimerFireFollowUpAndEventCancel(t *testing.T) {
	ctx := context.Background()
	var outcomesMu sync.Mutex
	var outcomes []Outcome
	outcomeCh := make(chan Outcome, 8)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []model.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		last := body.Messages[len(body.Messages)-1]
		if last.Role == "user" && last.Content == "schedule followup" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call_fu_1","type":"function","function":{"name":"timers_create_followup","arguments":"{\"delay_seconds\":3600,\"prompt\":\"check payment\",\"timer_id\":\"fu_inv_42\",\"target_key\":\"inv:42\",\"cancel_on_event_key\":\"inv:42:paid\"}"}}]}}]}`))
			return
		}
		completion(w, "timer-ok", "stop")
	}))
	defer upstream.Close()

	rt, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-always-on",
		MaxConcurrent: 2,
		OnOutcome: func(_ context.Context, out Outcome) {
			outcomesMu.Lock()
			outcomes = append(outcomes, out)
			outcomesMu.Unlock()
			select {
			case outcomeCh <- out:
			default:
			}
		},
		Native: &NativeOptions{
			Provider:           model.Config{BaseURL: upstream.URL, APIKey: "k", Model: "m"},
			Timers:             true,
			MaxTimerChainDepth: 2,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := rt.StartAgentWorker(workerCtx); err != nil {
		t.Fatal(err)
	}

	// 1. Schedule an already-due timer; TimerWorker must fire it atomically and invoke OnOutcome.
	timer, err := rt.ScheduleTimer(ctx, TimerSpec{
		WorkspaceID: "ws-1",
		TimerID:     "sched-due-1",
		SessionKey:  "s-sched",
		TargetKey:   "deal:1",
		Kind:        TimerKindSchedule,
		FireAt:      time.Now().UTC().Add(-time.Second),
		Prompt:      Prompt{Text: "morning digest"},
	})
	if err != nil || timer.State != "pending" {
		t.Fatalf("ScheduleTimer = (%+v, %v)", timer, err)
	}
	select {
	case out := <-outcomeCh:
		if out.State != "succeeded" || out.TargetKey != "deal:1" {
			t.Fatalf("unexpected timer outcome: %+v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for due timer to fire and emit outcome")
	}

	// 2. Agent calls built-in timers_create_followup tool -> creates pending timer with chain_depth=1.
	if _, err := rt.Run(ctx, Request{
		WorkspaceID: "ws-1",
		SessionKey:  "s-fu",
		RequestID:   "req-fu-1",
		Prompt:      Prompt{Text: "schedule followup"},
	}); err != nil {
		t.Fatalf("Run followup: %v", err)
	}
	pending, err := rt.ListTimers(ctx, "ws-1", "inv:42")
	if err != nil || len(pending) != 1 || pending[0].TimerID != "fu_inv_42" || pending[0].ChainDepth != 1 {
		t.Fatalf("ListTimers = (%+v, %v)", pending, err)
	}

	// 3. Chain depth limit enforced fail-closed.
	if _, err := rt.ScheduleTimer(ctx, TimerSpec{
		WorkspaceID: "ws-1",
		TimerID:     "too-deep",
		SessionKey:  "s-fu",
		Kind:        TimerKindFollowUp,
		FireAt:      time.Now().UTC().Add(time.Minute),
		ChainDepth:  3, // MaxTimerChainDepth=2
		Prompt:      Prompt{Text: "loop"},
	}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden on chain_depth overflow, got %v", err)
	}

	// 4. IngestEvent with CancelOnly and matching EventKey cancels pending timer without enqueueing a run.
	evRes, err := rt.IngestEvent(ctx, AgentEvent{
		WorkspaceID: "ws-1",
		EventID:     "ev-paid-42",
		EventKey:    "inv:42:paid",
		CancelOnly:  true,
	})
	if err != nil || evRes.State != "timers_cancelled" {
		t.Fatalf("IngestEvent CancelOnly = (%+v, %v)", evRes, err)
	}
	pending, err = rt.ListTimers(ctx, "ws-1", "inv:42")
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected pending timer cancelled by event key, got %+v (err=%v)", pending, err)
	}
}

func TestTargetKeySerializationModelTiersAndCheckpoints(t *testing.T) {
	ctx := context.Background()

	// Part 1: TargetKey serialization across different sessions.
	releaseDoc1 := make(chan struct{})
	doc1Started := make(chan struct{}, 1)
	doc2Done := make(chan struct{}, 1)
	var doc1Concurrent atomic.Int32
	var doc1Overlap atomic.Bool

	serialUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []model.Message `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		text := body.Messages[len(body.Messages)-1].Content
		if text == "doc1-a" || text == "doc1-b" {
			if doc1Concurrent.Add(1) > 1 {
				doc1Overlap.Store(true)
			}
			defer doc1Concurrent.Add(-1)
		}
		if text == "doc1-a" {
			select {
			case doc1Started <- struct{}{}:
			default:
			}
			<-releaseDoc1
		}
		completion(w, "ok-"+text, "stop")
		if text == "doc2-a" {
			select {
			case doc2Done <- struct{}{}:
			default:
			}
		}
	}))
	defer serialUpstream.Close()

	rt, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-target-serial",
		MaxConcurrent: 2,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: serialUpstream.URL, APIKey: "k", Model: "m"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	wCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := rt.StartAgentWorker(wCtx); err != nil {
		t.Fatal(err)
	}

	if _, err := rt.IngestEvent(ctx, AgentEvent{WorkspaceID: "ws", EventID: "e1", SessionKey: "s1", TargetKey: "doc:1", Prompt: Prompt{Text: "doc1-a"}}); err != nil {
		t.Fatal(err)
	}
	<-doc1Started
	// Different session s2, SAME target_key doc:1 -> must wait; doc:2 in s3 -> must run concurrently.
	if _, err := rt.IngestEvent(ctx, AgentEvent{WorkspaceID: "ws", EventID: "e2", SessionKey: "s2", TargetKey: "doc:1", Prompt: Prompt{Text: "doc1-b"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.IngestEvent(ctx, AgentEvent{WorkspaceID: "ws", EventID: "e3", SessionKey: "s3", TargetKey: "doc:2", Prompt: Prompt{Text: "doc2-a"}}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doc2Done:
	case <-time.After(3 * time.Second):
		close(releaseDoc1)
		t.Fatal("doc:2 was blocked by doc:1 despite distinct target_key")
	}
	close(releaseDoc1)

	// Wait for doc1-b to finish and verify zero overlap.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		res, err := rt.GetRun(ctx, "ws", "evt_e2")
		if err == nil && res.State == "succeeded" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if doc1Overlap.Load() {
		t.Fatal("two tasks with the same target_key executed concurrently")
	}

	// Part 2: Model tier routing (light vs deep) + Checkpoints.
	var lightHits, deepHits atomic.Int32
	lightSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lightHits.Add(1)
		completion(w, "light-resp", "stop")
	}))
	defer lightSrv.Close()
	deepSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		deepHits.Add(1)
		completion(w, "deep-resp", "stop")
	}))
	defer deepSrv.Close()

	rtTier, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-tiers",
		MaxConcurrent: 1,
		Native: &NativeOptions{
			Providers: map[string]model.Config{
				"fast":  {BaseURL: lightSrv.URL, APIKey: "k", Model: "m-fast"},
				"smart": {BaseURL: deepSrv.URL, APIKey: "k", Model: "m-smart"},
			},
			DefaultProvider: "fast",
			ModelTiers: map[string]string{
				ModelTierLight: "fast",
				ModelTierDeep:  "smart",
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rtTier.Close()

	resLight, err := rtTier.Run(ctx, Request{WorkspaceID: "ws", SessionKey: "s1", RequestID: "r-light", ModelTier: ModelTierLight, Prompt: Prompt{Text: "hi"}})
	if err != nil || resLight.Provider != "fast" || lightHits.Load() != 1 {
		t.Fatalf("light tier = (%+v, %v, hits=%d)", resLight, err, lightHits.Load())
	}
	resDeep, err := rtTier.Run(ctx, Request{WorkspaceID: "ws", SessionKey: "s1", RequestID: "r-deep", ModelTier: ModelTierDeep, Prompt: Prompt{Text: "analyze"}})
	if err != nil || resDeep.Provider != "smart" || deepHits.Load() != 1 {
		t.Fatalf("deep tier = (%+v, %v, hits=%d)", resDeep, err, deepHits.Load())
	}

	// Checkpoints round-trip.
	if err := rtTier.SetCheckpoint(ctx, "ws", "reviewer", "pr:10", json.RawMessage(`{"step":2,"cursor":"abc"}`), "r-deep"); err != nil {
		t.Fatalf("SetCheckpoint: %v", err)
	}
	cp, found, err := rtTier.GetCheckpoint(ctx, "ws", "reviewer", "pr:10")
	if err != nil || !found || cp.LastRequestID != "r-deep" || string(cp.CheckpointJSON) != `{"step":2,"cursor":"abc"}` {
		t.Fatalf("GetCheckpoint = (%+v, %v, %v)", cp, found, err)
	}
}

func TestSignalOnlyEventAndProfileTimerPolicyCron(t *testing.T) {
	ctx := context.Background()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		completion(w, "signal-handled", "stop")
	}))
	defer upstream.Close()

	rt, err := Open(ctx, Options{
		DataDir:       t.TempDir(),
		BackendID:     "test-signal-cron",
		MaxConcurrent: 1,
		Native: &NativeOptions{
			Provider: model.Config{BaseURL: upstream.URL, APIKey: "k", Model: "m"},
			Timers:   true,
			AgentProfiles: map[string]AgentProfile{
				"doc-watcher": {AgentID: "doc-watcher", Version: "v1", System: "Watch docs"},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer rt.Close()

	// 1. ListAgentProfiles returns doc-watcher.
	profiles := rt.ListAgentProfiles()
	if len(profiles) != 1 || profiles[0].AgentID != "doc-watcher" || profiles[0].ProfileDigest == "" {
		t.Fatalf("ListAgentProfiles = %+v", profiles)
	}

	// 2. SyncProfileTimerPolicy with recurring cron + Asia/Seoul timezone.
	policy, err := rt.SyncProfileTimerPolicy(ctx, "doc-watcher", ProfileTimerPolicy{
		WorkspaceID: "ws-1",
		Schedules: []ProfileSchedule{{
			ScheduleID: "daily-doc-freshness",
			Cron:       "0 9 * * *",
			Timezone:   "Asia/Seoul",
			TargetKey:  "ws:docs",
			Enabled:    true,
		}},
		FollowUpPolicy: FollowUpPolicy{
			Enabled:               true,
			MaxChainDepth:         2,
			MaxActivePerWorkspace: 50,
			MaxTTLSeconds:         3600,
		},
	})
	if err != nil || len(policy.Schedules) != 1 {
		t.Fatalf("SyncProfileTimerPolicy = (%+v, %v)", policy, err)
	}
	pending, err := rt.ListTimers(ctx, "ws-1", "ws:docs")
	if err != nil || len(pending) != 1 || pending[0].TimerID != "sched_doc-watcher_daily-doc-freshness" {
		t.Fatalf("expected 1 synced cron timer, got (%+v, %v)", pending, err)
	}

	// Disabling schedule cancels the pending cron timer.
	policy.Schedules[0].Enabled = false
	if _, err := rt.SyncProfileTimerPolicy(ctx, "doc-watcher", policy); err != nil {
		t.Fatalf("SyncProfileTimerPolicy disable: %v", err)
	}
	pending, err = rt.ListTimers(ctx, "ws-1", "ws:docs")
	if err != nil || len(pending) != 0 {
		t.Fatalf("expected 0 pending timers after disable, got (%+v, %v)", pending, err)
	}

	// 3. Signal-only IngestEvent (no session_key, no prompt) derives session + prompt.
	res, err := rt.IngestEvent(ctx, AgentEvent{
		WorkspaceID: "ws-1",
		EventID:     "sig-001",
		EventType:   "chat.mention.created",
		AgentID:     "doc-watcher",
		TargetKey:   "chat:room_09",
		SourceRef:   &EventSourceRef{Provider: "chat", ResourceType: "chat_room", ResourceID: "room_09", Version: "seq-42", Digest: "abc123"},
		Causation:   &EventCausation{Source: "events", EventID: "parent-1"},
		Digest:      "abc123",
		CreatedAt:   "2026-12-30T06:00:00Z",
	})
	if err != nil || res.State != "queued" || res.RequestID != "evt_sig-001" {
		t.Fatalf("signal-only IngestEvent = (%+v, %v)", res, err)
	}

	// 4. Cron edge cases: dow 5-7, 0-7, dom/dow OR semantics, and leap day 29 Feb.
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC) // Sunday 2026-03-01
	if next, err := nextCronTime("0 9 * * 5-7", "UTC", base); err != nil || next.Weekday() != time.Sunday || next.Hour() != 9 {
		t.Fatalf("dow 5-7 next = (%v, %v)", next, err)
	}
	if next, err := nextCronTime("0 9 * * 0-7", "UTC", time.Date(2026, 3, 2, 8, 0, 0, 0, time.UTC)); err != nil || next.Weekday() != time.Monday {
		t.Fatalf("dow 0-7 next = (%v, %v)", next, err)
	}
	// Both dom=15 and dow=1 (Monday): 2026-03-02 is Monday (matches dow even though dom!=15).
	if next, err := nextCronTime("0 9 15 * 1", "UTC", base); err != nil || next.Day() != 2 || next.Weekday() != time.Monday {
		t.Fatalf("dom/dow OR next = (%v, %v)", next, err)
	}
	// Leap day from 2026 -> 2028-02-29.
	if next, err := nextCronTime("0 0 29 2 *", "UTC", base); err != nil || next.Year() != 2028 || next.Month() != time.February || next.Day() != 29 {
		t.Fatalf("leap day next = (%v, %v)", next, err)
	}
	// Reserved sched_ prefix rejected in ScheduleTimer.
	if _, err := rt.ScheduleTimer(ctx, TimerSpec{
		WorkspaceID: "ws-1",
		TimerID:     "sched_manual_collision",
		SessionKey:  "s1",
		FireAt:      time.Now().UTC().Add(time.Minute),
		Prompt:      Prompt{Text: "hi"},
	}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("expected ErrInvalidInput for sched_ timer_id, got %v", err)
	}
}
