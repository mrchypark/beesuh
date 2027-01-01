package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/httpapi"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

func workerFlag(name string) bool {
	switch name {
	case "service", "service-config", "write-timeout", "managed-worker-ready-requires-active", "chatroom-config":
		return true
	case "managed-worker", "model", "model-url", "providers", "provider", "system", "skills-dir", "memory", "browser-image", "browser-cdp", "data-dir", "max-turns", "max-context-bytes", "max-output-tokens", "token-budget-policy", "max-concurrent", "max-waiting", "timeout", "retained-runs", "retained-runs-total", "retained-sessions", "retained-sessions-total", "retained-connections", "retained-connections-total":
		return true
	}
	return false
}

type workerConfig struct {
	options             beesuh.Options
	service             *serviceConfig
	chatroom            *chatroomAdapterConfig
	peerAffinity        *peerAffinityConfig
	writeTimeout        time.Duration
	readyRequiresActive bool
}

type workerIdentity struct {
	Owner string `json:"owner"`
	Epoch int64  `json:"epoch"`
}
type workerSession struct {
	ctx      context.Context
	cancel   context.CancelFunc
	epoch    int64
	handler  http.Handler
	close    func() error
	requests sync.WaitGroup
}

type workerGate struct {
	identity            bool
	hasChatroom         bool
	readyRequiresActive bool
	ctx                 context.Context
	pod                 string
	matches             func(context.Context, int64) bool
	watchOwner          func() (<-chan uint64, func(), error)
	open                func(context.Context, int64) (http.Handler, func() error, error)
	activeEpoch         atomic.Int64
	mu                  sync.Mutex
	current             *workerSession
	relinquished        int64
	closeErr            error
	watchers            sync.WaitGroup
}

func newWorkerGate(ctx context.Context, host *managedsql.Host, inbox inboxAPI, pod string, token []byte, cfg workerConfig) *workerGate {
	g := &workerGate{ctx: ctx, pod: pod, identity: cfg.service != nil, hasChatroom: cfg.chatroom != nil, readyRequiresActive: cfg.readyRequiresActive}
	g.watchOwner = func() (<-chan uint64, func(), error) {
		return host.WatchTables("managed_owner")
	}
	g.matches = func(ctx context.Context, epoch int64) bool {
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		res, err := host.Query(ctx, managedsql.QueryRequest{SQL: "SELECT owner FROM managed_owner WHERE id=1 AND owner=? AND epoch=?", Args: []any{pod, epoch}, Consistency: "linearizable"})
		return err == nil && len(res.Rows) == 1 && len(res.Rows[0]) == 1 && res.Rows[0][0] == pod
	}
	g.open = func(ctx context.Context, epoch int64) (http.Handler, func() error, error) {
		rt, err := beesuh.OpenManaged(ctx, cfg.options, host, pod, epoch)
		if err != nil {
			return nil, nil, err
		}
		var api http.Handler
		if g.identity {
			api, err = httpapi.NewAuthenticated(rt, cfg.service.authenticate)
		} else {
			api, err = httpapi.New(rt, string(token))
		}
		if err == nil && !g.matches(ctx, epoch) {
			err = errors.New("ownership lost")
		}
		if err == nil {
			err = rt.StartAgentWorker(ctx)
		}
		if err != nil {
			return nil, rt.Close, err
		}
		mux := http.NewServeMux()
		if cfg.chatroom != nil {
			chatHandler, chatErr := cfg.chatroom.handler(rt, cfg.service)
			if chatErr != nil {
				return nil, rt.Close, chatErr
			}
			mux.Handle("/v1/chatroom/", chatHandler)
		}
		mux.Handle("/v1/", api)
		mux.HandleFunc("POST /managed/worker/recover", func(w http.ResponseWriter, r *http.Request) {
			if rt.Recover(r.Context()) != nil {
				http.Error(w, "recovery unresolved", 503)
				return
			}
			w.WriteHeader(204)
		})
		if !g.identity {
			mux.HandleFunc("POST /managed/dispatch", dispatchJob(inbox, rt.Enqueue))
		}
		return mux, rt.Close, nil
	}
	return g
}

func decodeControl(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid request", 400)
		return false
	}
	return true
}

// Dispatch uses the committed payload and stable job ID, never caller-supplied
// replacement text. Admission alone does not trigger external work.
func dispatchJob(inbox inboxAPI, enqueue func(context.Context, beesuh.Request) (beesuh.Result, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var key struct {
			Workspace string `json:"workspace"`
			JobID     string `json:"job_id"`
		}
		if !decodeControl(w, r, &key) {
			return
		}
		res, err := inbox.Lookup(r.Context(), key.Workspace, key.JobID)
		if err != nil {
			http.Error(w, "lookup unavailable", 503)
			return
		}
		if len(res.Rows) != 1 || len(res.Rows[0]) != 3 {
			http.Error(w, "job unavailable", 409)
			return
		}
		session, _ := res.Rows[0][0].(string)
		message, _ := res.Rows[0][1].(string)
		if session == "" || message == "" {
			http.Error(w, "invalid job", 409)
			return
		}
		out, err := enqueue(r.Context(), beesuh.Request{WorkspaceID: key.Workspace, SessionKey: session, RequestID: key.JobID, Prompt: beesuh.Prompt{Text: message}})
		if err != nil {
			http.Error(w, "dispatch unresolved", 503)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(202)
		_ = json.NewEncoder(w).Encode(out)
	}
}

func (g *workerGate) active() bool { return g.activeEpoch.Load() > 0 }

// readyActive reports whether this pod is currently the active worker AND
// still matches managed_owner (linearizable). Lock-free so readiness probes
// shed traffic immediately during drain without blocking on g.mu.
func (g *workerGate) readyActive(ctx context.Context) bool {
	epoch := g.activeEpoch.Load()
	if epoch <= 0 {
		return false
	}
	if g.matches != nil && !g.matches(ctx, epoch) {
		return false
	}
	return g.activeEpoch.Load() == epoch
}

func (g *workerGate) control(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "method not allowed", 405)
		return
	}
	var id workerIdentity
	if !decodeControl(w, r, &id) {
		return
	}
	if id.Owner != g.pod || id.Epoch <= 0 {
		http.Error(w, "wrong identity", 403)
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.URL.Path == "/managed/drain" {
		if g.current == nil || g.current.epoch != id.Epoch {
			http.Error(w, "not active", 409)
			return
		}
		g.stopLocked()
		// Reject delayed activation requests for a drained generation.
		g.relinquished = id.Epoch
		if g.closeErr != nil {
			http.Error(w, "drain failed", 503)
			return
		}
	} else {
		if g.current != nil || id.Epoch <= g.relinquished || g.closeErr != nil || g.ctx.Err() != nil || !g.matches(r.Context(), id.Epoch) || r.Context().Err() != nil {
			http.Error(w, "activation refused", 409)
			return
		}
		ctx, cancel := context.WithCancel(g.ctx)
		handler, closeFn, err := g.open(ctx, id.Epoch)
		if err != nil {
			cancel()
			if closeFn != nil {
				g.closeErr = closeFn()
			}
			http.Error(w, "worker unavailable", 503)
			return
		}
		s := &workerSession{ctx: ctx, cancel: cancel, epoch: id.Epoch, handler: handler, close: closeFn}
		g.current = s
		g.activeEpoch.Store(id.Epoch)
		g.watchers.Add(1)
		go g.watch(s)
	}
	w.WriteHeader(204)
}

// Cancellation also interrupts in-flight HTTP work. Keep admission closed
// until both the HTTP users and Runtime.Close (including agent loop) finish.
func (g *workerGate) stopLocked() {
	s := g.current
	if s == nil {
		return
	}
	// Shed active readiness probes immediately before waiting for in-flight requests.
	g.activeEpoch.Store(0)
	g.current = nil
	s.cancel()
	s.requests.Wait()
	g.closeErr = s.close()
}
func (g *workerGate) close() error {
	g.mu.Lock()
	g.stopLocked()
	g.mu.Unlock()
	g.watchers.Wait()
	return g.closeErr
}
func (g *workerGate) watch(s *workerSession) {
	defer g.watchers.Done()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	var ownerCh <-chan uint64
	stopWatch := func() {}
	if g.watchOwner != nil {
		if ch, stop, err := g.watchOwner(); err == nil {
			ownerCh, stopWatch = ch, stop
		}
	}
	defer stopWatch()
	for {
		select {
		case <-s.ctx.Done():
		case _, ok := <-ownerCh:
			if !ok {
				ownerCh = nil
				continue
			}
			if g.matches(s.ctx, s.epoch) {
				continue
			}
		case <-ticker.C:
			if g.matches(s.ctx, s.epoch) {
				continue
			}
		}
		g.mu.Lock()
		if g.current == s {
			g.stopLocked()
		}
		g.mu.Unlock()
		return
	}
}
func (g *workerGate) business(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	s := g.current
	if s == nil || s.ctx.Err() != nil {
		g.mu.Unlock()
		http.Error(w, "worker inactive", 503)
		return
	}
	s.requests.Add(1)
	g.mu.Unlock()
	if !g.matches(s.ctx, s.epoch) {
		s.requests.Done()
		g.mu.Lock()
		if g.current == s {
			g.stopLocked()
		}
		g.mu.Unlock()
		http.Error(w, "worker inactive", 503)
		return
	}
	defer s.requests.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	s.handler.ServeHTTP(w, r.WithContext(ctx))
}
