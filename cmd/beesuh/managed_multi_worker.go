package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/httpapi"
	"github.com/mrchypark/rhiza/pkg/managedruntime"
)

// serveManagedMultiWorker runs an Active-Active peer Pod on a managed Rhiza
// cluster. Every healthy Pod serves /v1/* and runs background workers using
// durable per-session and per-target leases rather than single-owner handoff.
func serveManagedMultiWorker(ctx context.Context, address string, tokenFile string, cfg *workerConfig) (err error) {
	if cfg == nil {
		return errors.New("managed multi-worker requires worker configuration")
	}
	var token []byte
	if cfg.service != nil {
		if tokenFile != "" {
			return errors.New("-managed-token-file cannot be combined with -service-config in Active-Active -managed-worker mode")
		}
	} else {
		if tokenFile == "" {
			return errors.New("-managed-worker requires -service-config or -managed-token-file")
		}
		token, err = readManagedToken(tokenFile)
		if err != nil {
			return err
		}
	}
	podUID := os.Getenv("POD_UID")
	if podUID == "" {
		return errors.New("managed multi-worker requires POD_UID")
	}
	var nonce [4]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	workerID := podUID + "-" + hex.EncodeToString(nonce[:])

	// Keep Rhiza host and Runtime alive until servePassiveHTTP has finished
	// draining all in-flight HTTP handlers and GuardProbe requests.
	lifetime, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopStartup := context.AfterFunc(ctx, cancel)
	defer stopStartup()

	managedHost, err := managedruntime.OpenFromEnvironment(lifetime)
	if err != nil {
		return fmt.Errorf("open managed host: %w", err)
	}
	defer closeWithError(&err, managedHost.Close)
	if err := beesuh.PrepareManagedPassive(ctx, managedHost.Host()); err != nil {
		return err
	}
	if !stopStartup() || ctx.Err() != nil {
		return ctx.Err()
	}

	rt, err := beesuh.OpenManagedPeer(lifetime, cfg.options, managedHost.Host(), workerID)
	if err != nil {
		return err
	}
	defer closeWithError(&err, rt.Close)
	if err := rt.StartAgentWorker(lifetime); err != nil {
		return err
	}

	var api http.Handler
	if cfg.service != nil {
		api, err = httpapi.NewAuthenticated(rt, cfg.service.authenticate)
	} else {
		api, err = httpapi.New(rt, string(token))
	}
	if err != nil {
		return err
	}

	if !cfg.peerAffinity.enabled() {
		return errors.New("-managed-worker requires -peer-affinity-dns and -peer-affinity-secret-file")
	}
	relayTimeout := cfg.writeTimeout
	if relayTimeout <= 0 {
		relayTimeout = 5*time.Minute + 2*httpapi.WriteBudget
	}
	relay, relayErr := startPeerAffinityRelay(lifetime, *cfg.peerAffinity, address, relayTimeout)
	if relayErr != nil {
		return relayErr
	}
	authHdr := ""
	var tokenSource func() ([]byte, error)
	if cfg.service != nil && cfg.service.isTrustedGateway() {
		authHdr = cfg.service.gatewayTokenHeader()
		tokenSource = cfg.service.readGatewayServiceToken
	} else if len(token) > 0 {
		staticCopy := append([]byte(nil), token...)
		tokenSource = func() ([]byte, error) { return staticCopy, nil }
	}
	apiHandler := gatePeerAffinityAuth(relay.Wrap(stripPeerHopHeader(api)), tokenSource, authHdr)

	probes := passiveHandler(managedHost.Host())
	mux := http.NewServeMux()
	if cfg.chatroom != nil {
		chatHandler, chatErr := cfg.chatroom.handler(rt, cfg.service)
		if chatErr != nil {
			return chatErr
		}
		mux.Handle("/v1/chatroom/", chatHandler)
	}
	mux.Handle("/v1/", apiHandler)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"mode":      "managed-multi-worker",
				"worker_id": workerID,
				"active":    true,
			})
			return
		}
		probes.ServeHTTP(w, r)
	})

	// Reserve the Rhiza operator /recovery/probe challenge outside application
	// routing and inside servePassiveHTTP's drain barrier.
	handler := managedGuardHandler(mux, managedHost.Host().GuardProbe)

	listener, err := net.Listen("tcp", address)
	if err != nil {
		return err
	}
	writeTimeout := cfg.writeTimeout
	if writeTimeout <= 0 {
		writeTimeout = 5*time.Minute + 2*httpapi.WriteBudget
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       60 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	fmt.Fprintln(os.Stderr, "beesuh managed multi-worker listening on", listener.Addr(), "worker:", workerID)
	return servePassiveHTTP(ctx, server, listener)
}
