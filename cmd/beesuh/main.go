package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/mrchypark/beesuh"
	"github.com/mrchypark/beesuh/httpapi"
	"github.com/mrchypark/beesuh/model"
	"github.com/mrchypark/rhiza"
	"github.com/mrchypark/rhiza/pkg/managedruntime"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func closeWithError(err *error, close func() error) {
	*err = errors.Join(*err, close())
}

func run() (err error) {
	var (
		dataDir                  = flag.String("data-dir", ".beesuh", "Rhiza data directory")
		rhizaEnv                 = flag.Bool("rhiza-env", false, "load Rhiza cluster and object-store settings from RHIZA_* environment variables")
		storageInit              = flag.Bool("storage-init", false, "initialize and validate retained local Rhiza storage without starting services; main uses the same -data-dir")
		backendID                = flag.String("backend-id", "local", "runtime backend identity")
		session                  = flag.String("session", "", "required logical session key")
		message                  = flag.String("message", "", "direct user message")
		workspaceID              = flag.String("workspace", "", "workspace ID for a direct message")
		requestID                = flag.String("request-id", "", "request ID for a direct message")
		maxConcurrent            = flag.Int("max-concurrent", 4, "maximum concurrent sessions")
		maxWaiting               = flag.Int("max-waiting", 32, "maximum queued requests")
		retainedRuns             = flag.Int("retained-runs", 10000, "maximum retained runs per workspace")
		totalRuns                = flag.Int("retained-runs-total", 100000, "maximum retained runs in the data directory")
		retainedSessions         = flag.Int("retained-sessions", 1000, "maximum retained sessions per workspace")
		totalSessions            = flag.Int("retained-sessions-total", 10000, "maximum retained sessions in the data directory")
		retainedConnections      = flag.Int("retained-connections", 1000, "maximum retained connections per workspace")
		totalConnections         = flag.Int("retained-connections-total", 10000, "maximum retained connections in the data directory")
		timeout                  = flag.Duration("timeout", 5*time.Minute, "maximum request duration")
		recoverOnly              = flag.Bool("recover", false, "abort and reconcile uncertain owned sessions")
		providersFile            = flag.String("providers", "", "native provider registry file")
		providerID               = flag.String("provider", "", "native provider ID from -providers")
		modelName                = flag.String("model", os.Getenv("BEESUH_MODEL"), "native model ID")
		modelURL                 = flag.String("model-url", os.Getenv("BEESUH_MODEL_URL"), "native OpenAI-compatible model URL")
		system                   = flag.String("system", "", "native system prompt")
		skillsDir                = flag.String("skills-dir", "", "native skills directory")
		memory                   = flag.Bool("memory", false, "enable native durable memory")
		browserImage             = flag.String("browser-image", "", "enable operator-only browser with a trusted Lightpanda image pinned by digest")
		browserCDP               = flag.String("browser-cdp", "", "operator-only trusted Lightpanda WebSocket endpoint")
		maxTurns                 = flag.Int("max-turns", 12, "native maximum model/tool turns")
		maxContext               = flag.Int("max-context-bytes", 65536, "native maximum saved context bytes")
		maxOutput                = flag.Int("max-output-tokens", 2048, "native maximum completion tokens")
		tokenBudget              = flag.String("token-budget-policy", string(beesuh.TokenBudgetStrict), "native token budget policy: strict, advisory, or unlimited")
		interactive              = flag.Bool("interactive", false, "read direct chat messages, one line at a time")
		listen                   = flag.String("listen", "", "HTTP listen address; direct chat requires -service-config, -backend native and -providers")
		managedWorker            = flag.Bool("managed-worker", false, "serve managed inbox and native chat. POST /managed/activate with owner and epoch after handoff. Before non-genesis handoff, POST /managed/drain on old worker or verify termination, reconcile inflight effects, then send X-Beesuh-Handoff: drained-and-reconciled on /managed/submit")
		managedMultiWorker       = flag.Bool("managed-multi-worker", false, "serve Active-Active multi-worker peers on a managed Rhiza cluster using durable per-session and per-target leases (no single-owner handoff)")
		workerLeaseTTL           = flag.Duration("worker-lease-ttl", 0, "distributed session/task lease TTL in -managed-multi-worker mode (default 30s)")
		peerAffinityDNS          = flag.String("peer-affinity-dns", "", "optional headless Service DNS name for peercache session affinity in -managed-multi-worker mode")
		peerAffinitySelf         = flag.String("peer-affinity-self", "", "optional reachable URL for this peer (defaults to http://$POD_IP:<listen-port>)")
		peerAffinityPort         = flag.Int("peer-affinity-port", 0, "optional peer HTTP port for DNS discovery (defaults to -listen port)")
		peerAffinitySecretFile   = flag.String("peer-affinity-secret-file", "", "optional shared secret file (>=32 bytes) to authenticate X-Beesuh-Peer-Hop and prevent client spoofing")
		peerAffinityInterval     = flag.Duration("peer-affinity-interval", 0, "optional DNS membership refresh interval for peer affinity (default 10s)")
		managedWorkerReadyActive = flag.Bool("managed-worker-ready-requires-active", false, "return 503 on /readyz while a -managed-worker replica is inactive so traffic Services route /v1/* only to the active owner (use a publishNotReadyAddresses headless Service for /managed/* control)")
		managedPassive           = flag.Bool("managed-passive", false, "run the operator-managed Rhiza host with probes only; business is disabled")
		managedInbox             = flag.Bool("managed-inbox", false, "run fenced inbox admission without job execution (default with Rhiza managed identity)")
		managedTokenFile         = flag.String("managed-token-file", "", "private bearer token for managed operator routes and, without service configuration, worker chat")
		serviceFile              = flag.String("service-config", "", "OAuth2/OIDC service configuration file")
		chatroomFile             = flag.String("chatroom-config", "", "optional standalone chatroom.Bridge HTTP adapter configuration file")
		writeTimeout             = flag.Duration("write-timeout", 0, "maximum HTTP response duration; 0 derives it from -timeout plus the handler write budget")
	)
	flag.StringVar(serviceFile, "service", "", "managed worker OAuth2/OIDC service configuration file")
	flag.Parse()
	if *managedWorker && *managedMultiWorker {
		return errors.New("-managed-worker and -managed-multi-worker are mutually exclusive")
	}
	if explicitFlag("worker-lease-ttl") && !*managedMultiWorker {
		return errors.New("-worker-lease-ttl requires -managed-multi-worker")
	}
	for _, pf := range []string{"peer-affinity-dns", "peer-affinity-self", "peer-affinity-port", "peer-affinity-secret-file", "peer-affinity-interval"} {
		if explicitFlag(pf) && !*managedMultiWorker {
			return fmt.Errorf("-%s requires -managed-multi-worker", pf)
		}
	}
	if explicitFlag("peer-affinity-dns") && strings.TrimSpace(*peerAffinityDNS) == "" {
		return errors.New("-peer-affinity-dns cannot be empty")
	}
	for _, pf := range []string{"peer-affinity-self", "peer-affinity-port", "peer-affinity-secret-file", "peer-affinity-interval"} {
		if explicitFlag(pf) && strings.TrimSpace(*peerAffinityDNS) == "" {
			return fmt.Errorf("-%s requires -peer-affinity-dns", pf)
		}
	}
	if explicitFlag("peer-affinity-port") && (*peerAffinityPort <= 0 || *peerAffinityPort > 65535) {
		return errors.New("-peer-affinity-port must be between 1 and 65535")
	}
	if explicitFlag("peer-affinity-interval") && *peerAffinityInterval <= 0 {
		return errors.New("-peer-affinity-interval must be positive")
	}
	if explicitFlag("service") && ((!*managedWorker && !*managedMultiWorker) || explicitFlag("service-config")) {
		return errors.New("-service requires -managed-worker or -managed-multi-worker and cannot be combined with -service-config")
	}
	if (*managedWorker || *managedMultiWorker) && (explicitFlag("service") || explicitFlag("service-config")) && strings.TrimSpace(*serviceFile) == "" {
		return errors.New("managed service requires a configuration file")
	}
	if explicitFlag("managed-worker-ready-requires-active") && !*managedWorker {
		return errors.New("-managed-worker-ready-requires-active requires -managed-worker")
	}
	if strings.TrimSpace(*chatroomFile) != "" && strings.TrimSpace(*listen) == "" {
		return errors.New("-chatroom-config requires -listen")
	}
	mode, modeSet := os.LookupEnv("RHIZA_APP_MODE")
	injected := mode == "managed"
	for _, name := range []string{"RHIZA_CLUSTER_NAME", "RHIZA_CLUSTER_UID"} {
		if _, set := os.LookupEnv(name); set {
			injected = true
		}
	}
	if _, set := os.LookupEnv("RHIZA_PVC_CONFIG"); set {
		return errors.New("beesuh: RHIZA_PVC_CONFIG conflicts with managed or local storage")
	}
	if modeSet && mode != "managed" && (mode != "direct" || injected) {
		return errors.New("beesuh: invalid or conflicting RHIZA_APP_MODE")
	}
	if *managedWorker {
		if *managedPassive || (explicitFlag("managed-inbox") && !*managedInbox) {
			return errors.New("-managed-worker requires managed inbox, not passive mode")
		}
		*managedInbox = true
	}
	if *managedMultiWorker {
		if *managedPassive || explicitFlag("managed-inbox") {
			return errors.New("-managed-multi-worker cannot be combined with -managed-passive or -managed-inbox")
		}
		if flag.NArg() != 0 || strings.TrimSpace(*listen) == "" {
			return errors.New("-managed-multi-worker requires -listen and no positional arguments")
		}
		var incompatible string
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "managed-multi-worker" || f.Name == "worker-lease-ttl" || f.Name == "managed-token-file" || f.Name == "listen" ||
				f.Name == "peer-affinity-dns" || f.Name == "peer-affinity-self" || f.Name == "peer-affinity-port" || f.Name == "peer-affinity-secret-file" || f.Name == "peer-affinity-interval" ||
				workerFlag(f.Name) {
				return
			}
			if incompatible == "" {
				incompatible = f.Name
			}
		})
		if incompatible != "" {
			return fmt.Errorf("-managed-multi-worker cannot be combined with -%s", incompatible)
		}
		config, configErr := managedruntime.AppConfigFromEnvironment()
		if configErr != nil {
			return fmt.Errorf("managed multi-worker requires a valid managed Rhiza environment: %w", configErr)
		}
		if !injected || config != nil {
			return errors.New("managed multi-worker requires a valid managed Rhiza environment")
		}
	}
	if injected && !*managedPassive && !*managedInbox && !*managedMultiWorker {
		disabled := false
		flag.Visit(func(f *flag.Flag) {
			if f.Name == "managed-inbox" {
				disabled = true
			}
		})
		if disabled {
			return errors.New("managed identity cannot disable inbox without -managed-passive")
		}
		*managedInbox = true
	}
	if *managedPassive || *managedInbox {
		if *managedPassive && *managedInbox {
			return errors.New("-managed-passive and -managed-inbox are mutually exclusive")
		}
		if flag.NArg() != 0 || strings.TrimSpace(*listen) == "" {
			return errors.New("managed startup requires -listen and no positional arguments")
		}
		var incompatible string
		flag.Visit(func(f *flag.Flag) {
			if *managedWorker && workerFlag(f.Name) {
				return
			}
			if f.Name != "managed-passive" && f.Name != "managed-inbox" && f.Name != "managed-token-file" && f.Name != "listen" && incompatible == "" {
				incompatible = f.Name
			}
		})
		if incompatible != "" {
			return fmt.Errorf("managed startup cannot be combined with -%s", incompatible)
		}
		if *managedPassive && *managedTokenFile != "" {
			return errors.New("-managed-token-file requires -managed-inbox")
		}
		if *managedInbox && *managedTokenFile == "" {
			return errors.New("-managed-inbox requires -managed-token-file")
		}
		config, configErr := managedruntime.AppConfigFromEnvironment()
		if configErr != nil {
			return fmt.Errorf("managed startup requires a valid managed Rhiza environment: %w", configErr)
		}
		if !injected || config != nil {
			return errors.New("managed startup requires a valid managed Rhiza environment")
		}
		if !*managedWorker {
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return serveManaged(ctx, *listen, *managedInbox, *managedTokenFile, nil)
		}
	}
	if *managedTokenFile != "" && !*managedWorker && !*managedMultiWorker {
		return errors.New("-managed-token-file requires -managed-inbox")
	}
	var storage *rhiza.Config
	if modeSet && !*managedWorker && !*managedMultiWorker {
		storage, err = managedruntime.AppConfigFromEnvironment()
		if err != nil {
			return fmt.Errorf("invalid Rhiza direct environment: %w", err)
		}
		if configured, set := os.LookupEnv("RHIZA_DATA_DIR"); set {
			requested, err := filepath.Abs(configured)
			if err != nil || strings.TrimSpace(configured) == "" {
				return errors.New("beesuh: invalid RHIZA_DATA_DIR")
			}
			expected, err := filepath.Abs(filepath.Join(*dataDir, "rhiza"))
			if err != nil || requested != expected {
				return errors.New("beesuh: RHIZA_DATA_DIR must match -data-dir/rhiza")
			}
		}
	} else if *rhizaEnv {
		cfg, err := rhiza.ConfigFromEnv()
		if err != nil {
			return fmt.Errorf("invalid Rhiza environment: %w", err)
		}
		storage = &cfg
	}
	if *storageInit {
		if flag.NArg() != 0 {
			return errors.New("unexpected positional arguments")
		}
		var incompatible string
		flag.Visit(func(f *flag.Flag) {
			if f.Name != "storage-init" && f.Name != "data-dir" && f.Name != "rhiza-env" && incompatible == "" {
				incompatible = f.Name
			}
		})
		if incompatible != "" {
			return fmt.Errorf("-storage-init cannot be combined with -%s", incompatible)
		}
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		return beesuh.InitStorageWithConfig(ctx, *dataDir, storage)
	}
	if *listen != "" && !*managedWorker && !*managedMultiWorker && (strings.TrimSpace(*serviceFile) == "" || strings.TrimSpace(*providersFile) == "") {
		return errors.New("-listen requires -service-config and -providers")
	}
	if (*browserImage != "" || *browserCDP != "") && ((*listen != "" && !*managedWorker && !*managedMultiWorker) || *serviceFile != "") {
		return errors.New("browser options require operator native mode")
	}
	if *serviceFile != "" && (*listen == "" || *providersFile == "") {
		return errors.New("-service-config requires -listen and -providers")
	}
	options := beesuh.Options{
		DataDir:       *dataDir,
		Storage:       storage,
		BackendID:     *backendID,
		MaxConcurrent: *maxConcurrent,
		MaxWaiting:    *maxWaiting,
		Timeout:       *timeout,
		LeaseTTL:      *workerLeaseTTL,
		Capacity: beesuh.CapacityLimits{RunsPerWorkspace: *retainedRuns, RunsGlobal: *totalRuns,
			SessionsPerWorkspace: *retainedSessions, SessionsGlobal: *totalSessions,
			ConnectionsPerWorkspace: *retainedConnections, ConnectionsGlobal: *totalConnections},
	}
	var requestProvider string
	var native *beesuh.NativeOptions
	if strings.TrimSpace(*providersFile) != "" {
		if explicitFlag("model") || explicitFlag("model-url") {
			return errors.New("-providers cannot be combined with -model or -model-url")
		}
		loadProviders := model.LoadProviders
		if *serviceFile != "" {
			loadProviders = model.LoadServiceProviders
		}
		providers, defaultProvider, err := loadProviders(*providersFile)
		if err != nil {
			return err
		}
		native = &beesuh.NativeOptions{Providers: providers, DefaultProvider: defaultProvider, System: *system, SkillsDir: *skillsDir, Memory: *memory, MaxTurns: *maxTurns, MaxContextBytes: *maxContext, MaxOutputTokens: *maxOutput, TokenBudgetPolicy: beesuh.TokenBudgetPolicy(*tokenBudget)}
		requestProvider = *providerID
	} else {
		if strings.TrimSpace(*providerID) != "" {
			return errors.New("-provider requires -providers")
		}
		if strings.TrimSpace(*modelURL) == "" || strings.TrimSpace(*modelName) == "" {
			return errors.New("-model-url (or BEESUH_MODEL_URL) and -model (or BEESUH_MODEL) are required")
		}
		native = &beesuh.NativeOptions{Provider: model.Config{BaseURL: *modelURL, APIKey: os.Getenv("BEESUH_MODEL_API_KEY"), Model: *modelName}, System: *system, SkillsDir: *skillsDir, Memory: *memory, MaxTurns: *maxTurns, MaxContextBytes: *maxContext, MaxOutputTokens: *maxOutput, TokenBudgetPolicy: beesuh.TokenBudgetPolicy(*tokenBudget)}
	}
	if *listen != "" && requestProvider != "" {
		native.DefaultProvider = requestProvider
		requestProvider = ""
	}
	native.BrowserImage = *browserImage
	native.BrowserCDP = *browserCDP
	options.Native = native
	if flag.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *listen != "" && (*recoverOnly || *message != "" || *interactive) {
		return errors.New("-listen cannot be combined with one-shot modes")
	}
	if *recoverOnly && (*message != "" || *interactive) {
		return errors.New("-recover cannot be combined with an input")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var service *serviceConfig
	if *serviceFile != "" {
		service, err = loadService(*serviceFile)
		if err != nil {
			return err
		}
		if err = service.configure(&options); err != nil {
			return err
		}
	}
	var chatroomCfg *chatroomAdapterConfig
	if strings.TrimSpace(*chatroomFile) != "" {
		chatroomCfg, err = loadChatroomAdapterConfig(*chatroomFile)
		if err != nil {
			return err
		}
	}
	write := *writeTimeout
	if write <= 0 {
		write = *timeout + 2*httpapi.WriteBudget
	}
	if *managedMultiWorker {
		if *browserCDP != "" && !filepath.IsAbs(*dataDir) {
			return errors.New("managed CDP requires an absolute persistent -data-dir")
		}
		var affinity *peerAffinityConfig
		if strings.TrimSpace(*peerAffinityDNS) != "" {
			affinity = &peerAffinityConfig{
				DNSHost:    *peerAffinityDNS,
				Port:       *peerAffinityPort,
				SelfAddr:   *peerAffinitySelf,
				SecretFile: *peerAffinitySecretFile,
				Interval:   *peerAffinityInterval,
			}
		}
		return serveManagedMultiWorker(ctx, *listen, *managedTokenFile, &workerConfig{
			options:      options,
			service:      service,
			chatroom:     chatroomCfg,
			peerAffinity: affinity,
			writeTimeout: write,
		})
	}
	if *managedWorker {
		if *browserCDP != "" && !filepath.IsAbs(*dataDir) {
			return errors.New("managed CDP requires an absolute persistent -data-dir")
		}
		return serveManaged(ctx, *listen, true, *managedTokenFile, &workerConfig{
			options:             options,
			service:             service,
			chatroom:            chatroomCfg,
			writeTimeout:        write,
			readyRequiresActive: *managedWorkerReadyActive,
		})
	}
	runtime, err := beesuh.Open(ctx, options)
	if err != nil {
		return err
	}
	defer closeWithError(&err, runtime.Close)
	if *listen != "" {
		if err := runtime.StartAgentWorker(ctx); err != nil {
			return err
		}
		apiHandler, err := httpapi.NewAuthenticated(runtime, service.authenticate)
		if err != nil {
			return err
		}
		var handler http.Handler = apiHandler
		if chatroomCfg != nil {
			chatHandler, err := chatroomCfg.handler(runtime, service)
			if err != nil {
				return err
			}
			mux := http.NewServeMux()
			mux.Handle("/v1/chatroom/", chatHandler)
			mux.Handle("/", apiHandler)
			handler = mux
		}
		listener, err := net.Listen("tcp", *listen)
		if err != nil {
			return err
		}
		// The write budget must cover the full request plus the handler's bounded
		// response write. A client that stops reading is cut off; it can refetch the
		// durable result with a new request.
		server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: write, IdleTimeout: 60 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
		finished := make(chan error, 1)
		go func() { finished <- server.Serve(listener) }()
		fmt.Fprintln(os.Stderr, "beesuh listening on", listener.Addr())
		select {
		case err := <-finished:
			if errors.Is(err, http.ErrServerClosed) {
				return nil
			}
			return err
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdown); err != nil {
				_ = server.Close()
				return err
			}
			return nil
		}
	}
	if *recoverOnly {
		return runtime.Recover(ctx)
	}
	if strings.TrimSpace(*session) == "" {
		return errors.New("-session is required")
	}
	if *interactive {
		if *message != "" || strings.TrimSpace(*workspaceID) == "" {
			return errors.New("-interactive requires -workspace and -session, and cannot be combined with -message")
		}
		return runInteractive(ctx, runtime, *workspaceID, *session, requestProvider)
	}
	if *message == "" {
		return errors.New("nonempty -message is required")
	}
	if strings.TrimSpace(*workspaceID) == "" || strings.TrimSpace(*requestID) == "" {
		return errors.New("-workspace and -request-id are required with -message")
	}
	request := beesuh.Request{
		WorkspaceID: *workspaceID,
		SessionKey:  *session,
		RequestID:   *requestID,
		Provider:    requestProvider,
		Prompt:      beesuh.Prompt{Text: *message},
	}
	result, runErr := runtime.Run(ctx, request)
	if err := json.NewEncoder(os.Stdout).Encode(result); err != nil {
		return err
	}
	return runErr
}

func runInteractive(ctx context.Context, runtime *beesuh.Runtime, workspace, session, provider string) error {
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 4096), 256<<10)
	lines := make(chan string)
	go func() {
		defer close(lines)
		for scanner.Scan() {
			select {
			case lines <- scanner.Text():
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		var line string
		select {
		case <-ctx.Done():
			return nil
		case value, ok := <-lines:
			if !ok {
				return scanner.Err()
			}
			line = value
		}
		if line == "/quit" {
			return nil
		}
		if strings.TrimSpace(line) == "" {
			continue
		}
		out, err := runtime.Run(ctx, beesuh.Request{WorkspaceID: workspace, SessionKey: session, RequestID: "req_" + rand.Text(), Provider: provider, Prompt: beesuh.Prompt{Text: line}})
		if encodeErr := json.NewEncoder(os.Stdout).Encode(out); encodeErr != nil {
			return encodeErr
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}
}

func explicitFlag(name string) bool {
	found := false
	flag.Visit(func(current *flag.Flag) { found = found || current.Name == name })
	return found
}
