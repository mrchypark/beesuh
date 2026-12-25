package beesuh

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/rhiza"
)

// Browser fixtures run without a managed owner.
func browserRead(ctx context.Context, image, raw string) (json.RawMessage, error) {
	return browserReadChecked(ctx, image, raw, directBrowserFixture, nil)
}
func (b *statefulBrowser) call(ctx context.Context, workspace, session, action, raw, selector, value string) (json.RawMessage, error) {
	return b.callChecked(ctx, workspace, session, action, raw, selector, value, directBrowserFixture, nil)
}
func directBrowserFixture(context.Context) error { return nil }

type effectOwnerDB struct {
	runtimeDB
	denied error
	writes int
}

func (db *effectOwnerDB) checkOwner(context.Context) error { return db.denied }
func (db *effectOwnerDB) Execute(ctx context.Context, req rhiza.ExecuteRequest) (rhiza.ExecuteResponse, error) {
	db.writes++
	return db.runtimeDB.Execute(ctx, req)
}

func TestEffectOwnerDeniesDispatch(t *testing.T) {
	ctx := context.Background()
	lost := errors.New("lost owner")
	r := &Runtime{db: &effectOwnerDB{denied: lost}}
	if _, _, err := r.completeModel(ctx, Request{}, "", "", "", model.Request{}); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	if _, err := r.nativeTool(ctx, Request{}, model.ToolCall{}); !errors.Is(err, lost) || !errors.Is(err, ErrUncertain) {
		t.Fatal(err)
	}
	if _, err := new(statefulBrowser).callChecked(ctx, "w", "s", "browser_close", "", "", "", r.checkToolOwner, nil); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	if _, _, _, err := r.claimAgentTaskFor(ctx, nil, true); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	if err := r.reconcileAgentTasks(ctx); !errors.Is(err, lost) {
		t.Fatal(err)
	}
	r.processAgentTask(ctx, agentTask{})
}

func TestEffectOwnerCrashAndIdlePoll(t *testing.T) {
	for _, startup := range []bool{true, false} {
		var calls atomic.Int32
		provider := asyncProvider(t, &calls, "answer", nil, false)
		r := asyncRuntime(t, t.TempDir(), provider.URL, func(ctx context.Context, _ Principal) (context.Context, error) { return ctx, nil })
		insertRunningTask(t, r, asyncRequest("alice", "interrupted", "hello"))
		db := &effectOwnerDB{runtimeDB: r.db}
		r.db = db
		ctx := context.Background()
		if startup {
			if err := r.reconcileAgentTasks(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if _, _, found, err := r.claimAgentTaskFor(ctx, nil, true); err != nil || found {
			t.Fatalf("reclaimed interrupted task: found=%v err=%v", found, err)
		}
		rows, err := r.query(ctx, "SELECT state FROM agent_tasks WHERE request_id='interrupted'")
		if err != nil || len(rows) != 1 || rows[0][0] != "blocked" {
			t.Fatalf("state=%v err=%v", rows, err)
		}
		before := db.writes
		if _, _, found, err := r.claimAgentTaskFor(ctx, nil, true); err != nil || found || db.writes != before {
			t.Fatalf("idle poll: found=%v err=%v writes=%d", found, err, db.writes-before)
		}
	}
}

func TestEffectOwnerLostAfterClaim(t *testing.T) {
	var calls atomic.Int32
	provider := asyncProvider(t, &calls, "answer", nil, false)
	r := asyncRuntime(t, t.TempDir(), provider.URL, func(ctx context.Context, _ Principal) (context.Context, error) { return ctx, nil })
	db := &effectOwnerDB{runtimeDB: r.db}
	r.db = db
	if _, err := r.Enqueue(principalContext("alice"), asyncRequest("alice", "lost", "hello")); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	task, _, found, err := r.claimAgentTaskFor(ctx, nil, true)
	if err != nil || !found {
		t.Fatalf("claim: found=%v err=%v", found, err)
	}
	db.denied = errors.New("owner changed")
	before := db.writes
	r.processAgentTask(ctx, task)
	if calls.Load() != 0 || db.writes != before {
		t.Fatalf("stale worker: calls=%d writes=%d", calls.Load(), db.writes-before)
	}
	db.denied = nil
	if _, _, found, err := r.claimAgentTaskFor(ctx, nil, true); err != nil || found {
		t.Fatalf("replayed old claim: found=%v err=%v", found, err)
	}
}

func TestEffectOwnerInterruptedModel(t *testing.T) {
	for _, mode := range []string{"shutdown", "client-timeout", "user-cancel", "direct"} {
		t.Run(mode, func(t *testing.T) {
			var calls atomic.Int32
			started, release := make(chan struct{}), make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if _, err := io.Copy(io.Discard, req.Body); err != nil {
					return
				}
				if calls.Add(1) != 1 {
					t.Error("replayed model request")
					return
				}
				close(started)
				select {
				case <-req.Context().Done():
				case <-release:
				}
			}))
			defer server.Close()
			defer close(release)
			opts := nativeOptions(t.TempDir(), t.TempDir(), server.URL, nil)
			if mode == "client-timeout" {
				opts.Native.Provider.HTTPClient = &http.Client{Timeout: 500 * time.Millisecond}
			}
			r := nativeOpen(t, opts)
			defer r.Close()
			if mode != "direct" {
				r.db = &effectOwnerDB{runtimeDB: r.db}
			}
			req := Request{WorkspaceID: "work", SessionKey: "s", RequestID: "old", Prompt: Prompt{Text: "hello"}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan cancellationOutcome, 1)
			go func() { out, err := r.Run(ctx, req); done <- cancellationOutcome{out, err} }()
			select {
			case <-started:
			case got := <-done:
				t.Fatalf("pre-dispatch: %+v", got)
			case <-time.After(5 * time.Second):
				t.Fatal("no POST")
			}
			switch mode {
			case "user-cancel":
				if _, err := r.CancelRun(t.Context(), "work", "old"); err != nil {
					t.Fatal(err)
				}
			case "shutdown", "direct":
				cancel()
			}
			got := awaitCancellationRun(t, done)
			stored, err := r.GetRun(t.Context(), "work", "old")
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "direct":
				if !errors.Is(got.err, context.Canceled) || stored.State != "failed" || stored.FailureCategory != FailureDeadlineExceeded || r.runFenceHolds("work") {
					t.Fatalf("direct: %+v %+v", got, stored)
				}
			case "user-cancel":
				if got.err != nil || stored.State != "cancelled" || !stored.CancellationRequested || r.runFenceHolds("work") {
					t.Fatalf("cancel: %+v %+v", got, stored)
				}
			default:
				if !errors.Is(got.err, ErrUncertain) || got.out.State != "uncertain" || stored.State != "running" || !r.runFenceHolds("work") {
					t.Fatalf("before recovery: %+v %+v", got, stored)
				}
				if err := r.Recover(t.Context()); err != nil {
					t.Fatal(err)
				}
				stored, err = r.GetRun(t.Context(), "work", "old")
				if err != nil || stored.State != "interrupted" || r.runFenceHolds("work") {
					t.Fatalf("after recovery: %+v %v", stored, err)
				}
				if replay, _ := r.Run(t.Context(), req); replay.State != "interrupted" || calls.Load() != 1 {
					t.Fatalf("replay: %+v calls=%d", replay, calls.Load())
				}
			}
		})
	}
}

func TestEffectOwnerBeforeModelWrite(t *testing.T) {
	r := nativeOpen(t, nativeOptions(t.TempDir(), t.TempDir(), "http://127.0.0.1:1", nil))
	defer r.Close()
	r.db = &effectOwnerDB{runtimeDB: r.db}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := r.completeModel(ctx, Request{}, "", "", "", model.Request{}); !errors.Is(err, context.Canceled) || errors.Is(err, ErrUncertain) {
		t.Fatalf("pre-dispatch: %v", err)
	}
}
