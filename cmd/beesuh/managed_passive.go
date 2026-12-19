package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/rhiza/pkg/managedruntime"
	"github.com/mrchypark/rhiza/pkg/managedsql"
)

type passiveHost interface {
	Ready(context.Context) error
	Query(context.Context, managedsql.QueryRequest) (managedsql.QueryResponse, error)
}

func passiveHandler(host passiveHost) http.Handler {
	mux := http.NewServeMux()
	readyGate := make(chan struct{}, 1)
	mux.HandleFunc("/livez", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		select {
		case readyGate <- struct{}{}:
			defer func() { <-readyGate }()
		default:
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := host.Ready(ctx); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		// A linearizable schema read checks the application schema as well as the host.
		if _, err := host.Query(ctx, managedsql.QueryRequest{SQL: "SELECT 1 FROM sessions LIMIT 1", Consistency: "linearizable"}); err != nil {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"mode": "managed-passive", "business": "disabled"})
	})
	return mux
}

func serveManaged(ctx context.Context, address string, inboxEnabled bool, tokenFile string, options *workerConfig) (err error) {
	var token []byte
	var podUID, clusterUID string
	if inboxEnabled {
		token, err = readManagedToken(tokenFile)
		if err != nil {
			return err
		}
		podUID, clusterUID = os.Getenv("POD_UID"), os.Getenv("RHIZA_CLUSTER_UID")
		if podUID == "" || clusterUID == "" {
			return errors.New("managed inbox requires POD_UID and RHIZA_CLUSTER_UID")
		}
	}
	// Runtime lifetime is independent of signal cancellation so HTTP can drain first.
	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopStartup := context.AfterFunc(ctx, cancel)
	defer stopStartup()
	rt, err := managedruntime.OpenFromEnvironment(lifetime)
	if err != nil {
		return fmt.Errorf("open managed host: %w", err)
	}
	defer closeWithError(&err, rt.Close)
	if err := beesuh.PrepareManagedPassive(ctx, rt.Host()); err != nil {
		return err
	}
	if !stopStartup() || ctx.Err() != nil {
		return ctx.Err()
	}
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	handler := passiveHandler(rt.Host())
	if inboxEnabled {
		inbox, err := beesuh.NewManagedInbox(rt.Host(), clusterUID)
		if err != nil {
			_ = listener.Close()
			return err
		}
		var worker *workerGate
		if options != nil {
			worker = newWorkerGate(ctx, rt.Host(), inbox, podUID, token, *options)
			defer closeWithError(&err, worker.close)
		}
		handler = managedHandler(handler, inbox, podUID, token, worker)
	}
	// Reserve the operator challenge outside every application mux, but inside
	// the drain barrier so Host.Close never races an in-flight GuardProbe.
	handler = managedGuardHandler(handler, rt.Host().GuardProbe)
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second}
	if options != nil {
		server.WriteTimeout = options.writeTimeout
		server.ReadTimeout = 30 * time.Second
		server.IdleTimeout = 60 * time.Second
	}
	return servePassiveHTTP(ctx, server, listener)
}

// handlerDrain closes admission before waiting, including on Serve failure.
type handlerDrain struct {
	mu      sync.Mutex
	closing bool
	wg      sync.WaitGroup
	next    http.Handler
}

func (d *handlerDrain) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	d.mu.Lock()
	if d.closing {
		d.mu.Unlock()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	d.wg.Add(1)
	d.mu.Unlock()
	defer d.wg.Done()
	d.next.ServeHTTP(w, r)
}

func servePassiveHTTP(ctx context.Context, server *http.Server, listener net.Listener) error {
	drain := &handlerDrain{next: server.Handler}
	server.Handler = drain
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	var serveErr error
	select {
	case serveErr = <-done:
	case <-ctx.Done():
	}
	drain.mu.Lock()
	drain.closing = true
	drain.mu.Unlock()
	shutdown, stop := context.WithTimeout(context.Background(), 15*time.Second)
	defer stop()
	shutdownErr := server.Shutdown(shutdown)
	if shutdownErr != nil {
		shutdownErr = errors.Join(shutdownErr, server.Close())
	}
	if serveErr == nil {
		serveErr = <-done
	}
	// Close cancels active request contexts, but does not itself wait for handlers.
	drain.wg.Wait()
	if errors.Is(serveErr, http.ErrServerClosed) {
		serveErr = nil
	}
	return errors.Join(serveErr, shutdownErr)
}
