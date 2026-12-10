// Package server is the composition root: it wires the repository, service,
// handler, and NATS packages together. It is the only package allowed to
// import all layers.
package server

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	goraft "github.com/disaster37/go-raft"
	"github.com/disaster37/go-raft/discovery"
	raftk8s "github.com/disaster37/go-raft/k8s"
	"github.com/disaster37/go-raft/observ"
	"github.com/disaster37/go-raft/pki"
	"github.com/disaster37/go-raft/transport"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/urfave/cli/v2"
	"github.com/webcenter-fr/gohookbridge/internal/app"
	"github.com/webcenter-fr/gohookbridge/internal/domain"
	"github.com/webcenter-fr/gohookbridge/internal/handler"
	"github.com/webcenter-fr/gohookbridge/internal/repository"
	"github.com/webcenter-fr/gohookbridge/internal/service"
	"github.com/webcenter-fr/gohookbridge/internal/web"
	"github.com/webcenter-fr/gohookbridge/pkg/nats"
	"golang.org/x/crypto/acme/autocert"
	"k8s.io/client-go/kubernetes"
)

//go:embed templates/favicon.svg
var faviconSVG []byte

// Server is the assembled application: it holds every wired component so Run
// can serve HTTP.
type Server struct {
	repo             *repository.RaftStore
	svc              *service.Service
	broker           *nats.Broker
	rateLimiter      *service.RateLimiter
	banTracker       *service.BanTracker
	sessionSecret    [32]byte
	httpServer       *http.Server // internal listener (unchanged semantics)
	publicHTTPServer *http.Server // public listener; nil when disabled
	certFile         string
	certKey          string
	autoCert         bool
	publicURL        string
	cancelCtx        context.CancelFunc

	terminationGracePeriod time.Duration
	preStopWaitTimeout     time.Duration
	drainRaft              func(context.Context) (goraft.ShutdownMode, error)
	preStopExpired         prometheus.Counter
}

// listenerConfig holds the resolved bind addresses for the internal and public
// listeners. publicAddr is "" when the public listener is disabled.
type listenerConfig struct {
	internalAddr string
	publicAddr   string
}

// resolveListenerConfig validates --port/--public-port and returns the two
// bind addresses. Pure function, unit-tested.
func resolveListenerConfig(address string, port int, publicAddress string, publicPort int) (*listenerConfig, error) {
	if port <= 0 {
		return nil, errors.New("port must be greater than 0")
	}
	if publicPort < 0 {
		return nil, errors.New("public-port must be >= 0")
	}
	if publicPort == port {
		return nil, fmt.Errorf("public-port (%d) must differ from port (%d)", publicPort, port)
	}
	cfg := &listenerConfig{
		internalAddr: net.JoinHostPort(address, strconv.Itoa(port)),
	}
	if publicPort > 0 {
		cfg.publicAddr = net.JoinHostPort(publicAddress, strconv.Itoa(publicPort))
	}
	return cfg, nil
}

// effectivePublicAddr builds the host:port string used as the fallback public
// URL. It brackets IPv6 hosts via net.JoinHostPort so the fallback never
// produces a malformed URL like http://::1:8081.
func effectivePublicAddr(address string, port int) string {
	return net.JoinHostPort(address, strconv.Itoa(port))
}

// newHTTPServer builds an HTTP server with bounded read/idle timeouts so slow
// or stalled clients cannot pin connections indefinitely (F11). WriteTimeout
// is deliberately unset: it would kill long-lived SSE streams, whose writes
// are bounded individually by per-write deadlines instead.
func newHTTPServer(addr string, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadTimeout:       5 * time.Minute,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// buildWebhookRouter builds the POST-only webhook ingestion sub-router with the
// ban, rate-limit, IP-restriction, and produce-scoped channel-access middleware
// and the webhook POST handler. Shared by the internal and public routers so the
// delivery machinery is defined once.
func buildWebhookRouter(
	broker *nats.Broker,
	svc *service.Service,
	banTracker *service.BanTracker,
	rateLimiter *service.RateLimiter,
) chi.Router {
	r := chi.NewRouter()
	// Attach the middlewares inline (r.With) instead of r.Use: chi runs
	// Use-registered middlewares BEFORE route matching, so chi.URLParam(r,
	// "channel") is still empty there and the per-channel IP restriction and
	// produce-token auth would silently resolve against an empty channel.
	// With() attaches them to the route, after {channel} has been matched.
	r.With(
		handler.BanMiddleware(banTracker, svc),
		handler.RateLimitMiddleware(rateLimiter, svc),
		handler.IPRestrictMiddleware(svc),
		handler.ChannelAccessMiddleware(svc, "produce", banTracker),
	).Post(handler.ChannelPath, handler.HandleWebhookPost(broker, svc, banTracker))
	return r
}

// buildPublicRouter builds the internet-facing listener router: health/version
// endpoints plus the webhook ingestion router. Deliberately NO /api, /events,
// /auth, OIDC, or SPA fallback.
func buildPublicRouter(
	broker *nats.Broker,
	svc *service.Service,
	banTracker *service.BanTracker,
	rateLimiter *service.RateLimiter,
	rs *repository.RaftStore,
) chi.Router {
	publicRouter := chi.NewRouter()
	publicRouter.Use(middleware.RequestID)
	publicRouter.Use(handler.SafeLogger)
	publicRouter.Use(middleware.Recoverer)
	publicRouter.Get("/health", handler.RetVersion)
	publicRouter.Get("/livez", handler.RetVersion)
	publicRouter.Get("/version", handler.RetVersion)
	publicRouter.Get("/readyz", handler.RetReadyz(rs))
	publicRouter.Get("/startup", handler.RetStartup(rs))
	publicRouter.Mount("/", buildWebhookRouter(broker, svc, banTracker, rateLimiter))
	// chi's NotFound wants an http.HandlerFunc; NotFoundHandler returns the
	// equivalent http.Handler (plain 404 — never leak the UI).
	publicRouter.NotFound(http.NotFoundHandler().ServeHTTP)
	return publicRouter
}

// NewServer performs the full dependency-injection wiring formerly done by
// serve(): it checks for deprecated env vars, starts Raft, applies the
// bootstrap config, starts NATS, resolves the session secret, and assembles
// the HTTP router. Call Run to serve.
func NewServer(c *cli.Context) (*Server, error) {
	//nolint:gosec
	deprecatedEnvVars := map[string]string{
		"GOSMEE_WEBHOOK_SIGNATURE":       "--webhook-signature",
		"GOSMEE_ALLOWED_IPS":             "--allowed-ips",
		"GOSMEE_TRUST_PROXY":             "--trust-proxy (deprecated, use global config server.behind_reverse_proxy)",
		"GOSMEE_FOOTER":                  "--footer",
		"GOSMEE_ENCRYPTED_CHANNELS_FILE": "--encrypted-channels-file",
		"GOSMEE_CORS_ORIGIN":             "--cors-origin",
		"GOSMEE_MAX_BODY_SIZE":           "--max-body-size",
		"GOSMEE_AUTH_CONFIG_FILE":        "--auth-config-file",
		"GOSMEE_AUTH_SESSION_SECRET":     "--auth-session-secret",
	}
	for envVar, flag := range deprecatedEnvVars {
		if os.Getenv(envVar) != "" {
			fmt.Fprintf(os.Stderr, "FATAL: Environment variable %s is no longer supported (was %s flag).\n", envVar, flag)
			fmt.Fprintf(os.Stderr, "Configuration is now managed via Raft-stored config (bootstrap.yaml or Admin UI).\n")
			fmt.Fprintf(os.Stderr, "See README.md and SECURITY.md for migration instructions.\n")
			os.Exit(1)
		}
	}

	ctx := context.Background()
	explicitPublicURL := c.String("public-url")

	hostname, _ := os.Hostname()
	raftBindAddr := c.String("raft-bind-addr")
	raftPort := 0
	if _, portStr, splitErr := net.SplitHostPort(raftBindAddr); splitErr == nil {
		if parsed, convErr := strconv.Atoi(portStr); convErr == nil {
			raftPort = parsed
		}
	}
	namespace := effectiveNamespace(c)
	statefulSetName := c.String("raft-statefulset-name")
	headlessService := c.String("raft-headless-service")
	statefulSetMode := statefulSetName != "" && headlessService != "" && namespace != ""

	discCfg := discovery.Config{
		NodeID:          c.String("raft-node-id"),
		AdvertiseAddr:   c.String("raft-advertise-addr"),
		BindAddr:        raftBindAddr,
		Peers:           discovery.ParseLegacyPeers(c.StringSlice("raft-peers")),
		Replicas:        c.Int("raft-replicas"),
		StatefulSetName: statefulSetName,
		HeadlessService: headlessService,
		Namespace:       namespace,
		ClusterDomain:   c.String("raft-cluster-domain"),
		RaftPort:        raftPort,
	}
	resolver := discovery.NewPeerResolver(&discCfg)
	advertise, err := discovery.DeriveAdvertiseAddr(&discCfg, hostname)
	if err != nil {
		return nil, fmt.Errorf("derive raft advertise addr: %w", err)
	}

	isMultiNode := c.Int("raft-replicas") > 1 || len(discCfg.Peers) > 1
	if isMultiNode && !c.Bool("raft-tls-enabled") {
		log.Printf("WARNING: raft TLS is disabled on a multi-node deployment; Raft traffic (password hashes, session secret, encryption keys) is sent in cleartext (CWE-319/311)")
	}
	if statefulSetMode && !c.Bool("raft-tls-enabled") {
		return nil, errors.New("StatefulSet lifecycle requires --raft-tls-enabled")
	}

	leaderWaitTimeout := c.Duration("raft-leader-wait-timeout")
	terminationGrace := c.Duration("raft-termination-grace-period")
	if terminationGrace <= 0 {
		terminationGrace = 60 * time.Second
	}
	preStopWait := c.Duration("raft-prestop-wait-timeout")
	pkiMode, err := parsePKIMode(c.String("raft-tls-pki-mode"))
	if err != nil {
		return nil, err
	}
	if err := validateRaftTimings(terminationGrace, preStopWait, c.Duration("raft-desired-peer-reap-after"),
		c.Duration("raft-tls-validity"), c.Duration("raft-tls-safety-margin"),
		c.Duration("raft-tls-ca-validity"), c.Duration("raft-tls-rotation-period"),
		c.Duration("raft-tls-rotation-check-interval"), c.Duration("raft-tls-reload-poll-interval")); err != nil {
		return nil, err
	}
	var keyringRotation *bool
	if c.IsSet("raft-tls-keyring-rotation") {
		value := c.Bool("raft-tls-keyring-rotation")
		keyringRotation = &value
	}
	// Parse (never default) the operator phase so an empty or misspelled value
	// fails startup instead of silently allowing an irreversible prune.
	rotationGate, err := repository.ParseRotationGatePhase(c.String("raft-tls-keyring-rotation-gate"))
	if err != nil {
		return nil, err
	}

	// One clientset, shared by the managed provider, generation store, replica
	// reader, and desired-peer resolver. StatefulSet lifecycle must fail closed
	// when it cannot be created instead of silently disabling fencing.
	var clientset kubernetes.Interface
	if statefulSetMode || namespace != "" || c.String("raft-tls-ca-secret") != "" {
		clientset, err = newK8sClientset()
		if err != nil {
			if statefulSetMode {
				return nil, fmt.Errorf("kubernetes client required for StatefulSet lifecycle: %w", err)
			}
			clientset = nil
			fmt.Fprintf(os.Stderr, "WARNING: Kubernetes client unavailable (%v); optional Secret-based Raft features disabled\n", err)
		}
	}

	// Automatic single-node collapse: when the operator scales the StatefulSet
	// down to one replica, Raft cannot commit the membership change that
	// removes the lost voters (no quorum). The surviving bootstrap node forces
	// the configuration instead, which is only authorized by an explicit
	// spec.replicas == 1 on the StatefulSet. Multi-voter deployments are
	// unaffected and still require --raft-recovery-mode for manual quorum loss.
	var replicaReader *raftk8s.StatefulSetReplicaReader
	singleNodeRecovery := false
	if statefulSetMode {
		replicaReader = newStatefulSetReplicaReader(clientset, namespace, statefulSetName)
		if replicaReader == nil {
			return nil, errors.New("StatefulSet lifecycle requires a Kubernetes clientset for replica reads")
		}
		liveReplicas, _, readErr := replicaReader.DesiredState(ctx)
		if readErr != nil {
			return nil, fmt.Errorf("read StatefulSet desired replicas: %w", readErr)
		}
		if liveReplicas == 1 {
			singleNodeRecovery = true
			fmt.Fprintf(os.Stderr, "WARNING: StatefulSet %s/%s has 1 replica; enabling single-node Raft recovery authorization\n", namespace, statefulSetName)
		}
	} else if namespace != "" && statefulSetName != "" {
		return nil, errors.New("raft StatefulSet discovery requires statefulset name, headless service, and namespace together")
	}

	manualTLS := c.String("raft-tls-ca-cert") != "" || c.String("raft-tls-cert") != "" || c.String("raft-tls-key") != ""
	if manualTLS && rotationGate != repository.RotationGateOff {
		return nil, fmt.Errorf("--raft-tls-keyring-rotation-gate=%q is incompatible with manual TLS: manual mode requires %q", rotationGate, repository.RotationGateOff)
	}
	if statefulSetMode && manualTLS {
		if err := requireImportedBootstrapSecret(ctx, clientset, namespace, c.String("raft-tls-ca-secret")); err != nil {
			return nil, err
		}
	}

	generationStore := newGenerationStore(clientset, namespace, c.String("raft-tls-ca-secret"))
	var desiredPeers *repository.ObservedDesiredPeers
	if statefulSetMode {
		source := newDesiredPeerResolver(clientset, namespace, statefulSetName, headlessService, c.String("raft-cluster-domain"), raftPort)
		if source == nil {
			return nil, errors.New("StatefulSet lifecycle requires a live desired peer source")
		}
		desiredPeers = repository.NewObservedDesiredPeers(source)
	}

	atRestKeeper, err := loadAtRestKeeper(c.String("at-rest-key-file"), c.Int("raft-replicas"), statefulSetMode, c.String("raft-dir"))
	if err != nil {
		return nil, err
	}

	registry := prometheus.NewRegistry()
	raftMetrics := observ.NewPrometheusMetrics(registry)
	identityWatcher := newClusterIdentityWatcher(registry)
	preStopExpired := prometheus.NewCounter(prometheus.CounterOpts{
		Name: "gohookbridge_raft_prestop_wait_expired_total",
		Help: "Number of bounded preStop waits that expired or failed and continued with partial serialization.",
	})
	registry.MustRegister(preStopExpired)

	rs, err := repository.NewRaftStore(repository.RaftConfig{
		Dir:                      c.String("raft-dir"),
		NodeID:                   c.String("raft-node-id"),
		BindAddr:                 raftBindAddr,
		AdvertiseAddr:            advertise,
		Peers:                    c.StringSlice("raft-peers"),
		BootstrapPath:            c.String("bootstrap-config-file"),
		Replicas:                 c.Int("raft-replicas"),
		StatefulSetName:          statefulSetName,
		HeadlessService:          headlessService,
		Namespace:                namespace,
		ClusterDomain:            c.String("raft-cluster-domain"),
		RecoveryMode:             c.Bool("raft-recovery-mode"),
		SingleNodeRecovery:       singleNodeRecovery,
		NoSnapshotRestore:        c.Bool("raft-no-snapshot-restore"),
		PerformanceMultiplier:    c.Float64("raft-performance-multiplier"),
		ApplyTimeout:             10 * time.Second,
		LeaderWaitTimeout:        leaderWaitTimeout,
		TerminationGracePeriod:   terminationGrace,
		Resolver:                 resolver,
		DesiredPeers:             observedDesiredPeers(desiredPeers),
		TLSEnabled:               c.Bool("raft-tls-enabled"),
		TLSDir:                   c.String("raft-tls-dir"),
		PKIMode:                  pkiMode,
		TLSValidity:              c.Duration("raft-tls-validity"),
		TLSSafetyMargin:          c.Duration("raft-tls-safety-margin"),
		CAValidity:               c.Duration("raft-tls-ca-validity"),
		TLSCACertPath:            c.String("raft-tls-ca-cert"),
		TLSCertPath:              c.String("raft-tls-cert"),
		TLSKeyPath:               c.String("raft-tls-key"),
		TLSCASecret:              c.String("raft-tls-ca-secret"),
		TLSCABootstrap:           discovery.ShouldCABootstrap(c.Bool("raft-tls-ca-bootstrap"), isMultiNode || statefulSetMode, hostname),
		TLSClientAuth:            c.Bool("raft-tls-client-auth"),
		TLSClientAuthSet:         true,
		TLSSecretPollTimeout:     leaderWaitTimeout,
		TLSKeyringRotation:       keyringRotation,
		TLSKeyringRotationGate:   rotationGate,
		TLSRotationPeriod:        c.Duration("raft-tls-rotation-period"),
		TLSRotationCheckInterval: c.Duration("raft-tls-rotation-check-interval"),
		TLSReloadPollInterval:    c.Duration("raft-tls-reload-poll-interval"),
		GenerationFencer:         generationFencerInterface(generationStore),
		ReplicaCountAuthorizer:   replicaAuthorizerInterface(replicaReader),
		Clientset:                clientset,
		AtRest:                   atRestKeeper,
		DesiredPeerReapAfter:     c.Duration("raft-desired-peer-reap-after"),
		Metrics:                  raftMetrics,
	})
	if err != nil {
		return nil, fmt.Errorf("init raft store: %w", err)
	}
	identityWatcher.bind(rs)
	startupCtx, cancelStartup := context.WithCancel(context.Background())
	go identityWatcher.run(startupCtx)

	// Wait for ANY leader (followers must not CrashLoop waiting for self
	// leadership); go-raft's Node.Start runs the membership join loop itself.
	leaderCtx, cancelLeader := context.WithTimeout(startupCtx, leaderWaitTimeout)
	defer cancelLeader()
	if err := rs.WaitForLeader(leaderCtx); err != nil {
		cancelStartup()
		_ = rs.Shutdown()
		return nil, fmt.Errorf("wait for raft leader: %w", err)
	}
	if replicaReader != nil && strings.HasSuffix(hostname, "-0") {
		go watchSingleNodeRecovery(startupCtx, replicaReader, rs, leaderWaitTimeout, terminateSelf)
	}
	if err := rs.WaitForCleanState(leaderCtx); err != nil {
		cancelStartup()
		_ = rs.Shutdown()
		return nil, fmt.Errorf("wait for raft clean state: %w", err)
	}

	// Apply bootstrap.yaml exactly once, on the leader, when the FSM is empty.
	if err := applyBootstrapOnce(ctx, rs, c.String("bootstrap-config-file"), effectiveNamespace(c)); err != nil {
		cancelStartup()
		_ = rs.Shutdown()
		return nil, err
	}

	if rs.IsLeader() {
		if err := rs.MigrateRBAC(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "WARNING: rbac migration error (server will continue): %v\n", err)
		}
	}

	natsCfg := nats.Config{
		NodeID:          c.String("raft-node-id"),
		Port:            c.Int("nats-port"),
		ClusterPort:     c.Int("nats-cluster-port"),
		BufferSize:      c.Int("nats-buffer-size"),
		BufferBytes:     c.Int("nats-buffer-bytes"),
		ClusterName:     c.String("nats-cluster-name"),
		ClusterUsername: c.String("nats-cluster-username"),
		ClusterPassword: c.String("nats-cluster-password"),
		DisableCluster:  false,
		MaxPayload:      c.Int("nats-max-payload"),
		MaxPending:      c.Int64("nats-max-pending"),
		SubQueueDepth:   c.Int("sse-queue-depth"),
		SubQueueBytes:   c.Int("sse-queue-bytes"),
	}
	if statefulSetMode {
		// Resolve once before startup; the live watcher reconciles afterwards.
		// An API error here aborts startup rather than deriving "no routes" from
		// an outage.
		peers, _, resolveErr := desiredPeers.ResolveDesiredPeers(ctx)
		if resolveErr != nil {
			cancelStartup()
			_ = rs.Shutdown()
			return nil, fmt.Errorf("resolve desired NATS routes: %w", resolveErr)
		}
		routes, routesErr := natsRoutesFromPeers(c.String("raft-node-id"), peers, c.Int("nats-cluster-port"))
		if routesErr != nil {
			cancelStartup()
			_ = rs.Shutdown()
			return nil, routesErr
		}
		natsCfg.Routes = routes
	} else {
		natsCfg.Routes = c.StringSlice("nats-routes")
		natsCfg.DisableCluster = c.Bool("nats-disable-cluster")
	}
	// Advertise the pod's stable DNS name (the same host Raft advertises) with
	// the NATS cluster port so gossiped route INFOs match the DNS-name routes
	// and the certificate's DNS SANs. Without this, peers gossip the observed
	// pod IP, which fails route-TLS verification and triggers an endless
	// implicit-reconnect storm.
	if host, _, err := net.SplitHostPort(advertise); err == nil {
		natsCfg.ClusterAdvertise = net.JoinHostPort(host, strconv.Itoa(c.Int("nats-cluster-port")))
	}
	if caFile, certFile, keyFile := c.String("nats-cluster-tls-ca"), c.String("nats-cluster-tls-cert"), c.String("nats-cluster-tls-key"); caFile != "" || certFile != "" || keyFile != "" {
		if caFile == "" || certFile == "" || keyFile == "" {
			cancelStartup()
			_ = rs.Shutdown()
			return nil, fmt.Errorf("nats cluster TLS: ca/cert/key must all be set together")
		}
		watcher, err := transport.NewFileWatcher(certFile, keyFile, caFile, 5*time.Second, pki.DefaultSafetyMargin, true, nil)
		if err != nil {
			cancelStartup()
			_ = rs.Shutdown()
			return nil, fmt.Errorf("nats cluster TLS: %w", err)
		}
		go watcher.Start(startupCtx)
		natsCfg.ClusterTLS = externalClusterTLSConfig(watcher.Provider())
	} else if c.Bool("raft-tls-enabled") && rs.TLSProvider() != nil {
		// Delegate trust to the Raft keyring (SharedCA x509 verification or
		// upstream self-signed pinning) instead of forking the verifier.
		natsCfg.ClusterTLS = clusterTLSConfig(rs.TLSProvider())
	}
	broker, natsErr := nats.New(natsCfg)
	if natsErr != nil {
		cancelStartup()
		_ = rs.Shutdown()
		return nil, fmt.Errorf("init nats broker: %w", natsErr)
	}
	if statefulSetMode {
		go watchNATSRoutes(startupCtx, desiredPeers, c.String("raft-node-id"), c.Int("nats-cluster-port"), broker)
	}

	svc := service.NewService(rs, &brokerTTLNotifier{broker: broker})

	channels, _ := svc.ListChannels(ctx)
	for _, ch := range channels {
		resolved, _ := svc.ResolveChannelConfig(ctx, ch.ID)
		if resolved.MessageTTLSeconds > 0 {
			broker.SetChannelTTL(ch.ID, time.Duration(resolved.MessageTTLSeconds)*time.Second)
		}
	}

	if c.Bool("dev-admin") {
		if err := initDevAdmin(ctx, svc, c.String("dev-admin-password"), c.String("raft-dir")); err != nil {
			cancelStartup()
			broker.Shutdown()
			_ = rs.Shutdown()
			return nil, fmt.Errorf("dev admin: %w", err)
		}
	}

	rateLimiterInst := service.NewRateLimiter()
	banTrackerInst := service.NewBanTracker()
	loginThrottleInst := service.NewLoginThrottle()

	autoCert := c.Bool("auto-cert")
	certFile := c.String("tls-cert")
	certKey := c.String("tls-key")
	sslEnabled := certFile != "" && certKey != ""
	portAddr := effectivePublicAddr(c.String("address"), c.Int("port"))
	publicURL := handler.EffectivePublicURL(explicitPublicURL, portAddr, sslEnabled)

	// Session cookies carry the Secure flag only when the effective
	// deployment is TLS (manual certs, auto-cert, or an https public URL);
	// plain-HTTP dev deployments keep working.
	cookieSecure := sslEnabled || autoCert || strings.HasPrefix(publicURL, "https://")

	// Session secret: the leader generates and replicates it; followers poll
	// for the replicated value before requiring it.
	secret := svc.SessionSecret(ctx)
	if secret == "" {
		if rs.IsLeader() {
			b := make([]byte, 32)
			if _, err := rand.Read(b); err != nil {
				cancelStartup()
				broker.Shutdown()
				_ = rs.Shutdown()
				return nil, fmt.Errorf("generate session secret: %w", err)
			}
			secret = hex.EncodeToString(b)
			if err := svc.SetSessionSecret(ctx, secret); err != nil {
				cancelStartup()
				broker.Shutdown()
				_ = rs.Shutdown()
				return nil, fmt.Errorf("persist generated session secret: %w", err)
			}
			fmt.Fprintf(os.Stderr, "WARNING: Generated random session secret and stored in Raft\n")
		} else {
			deadline := time.Now().Add(leaderWaitTimeout)
			for secret == "" && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
				secret = svc.SessionSecret(ctx)
			}
			if secret == "" {
				// Check if there are any users — if so, session secret is required
				users, _ := svc.ListUsers(ctx)
				providers, _ := svc.OIDCProviders(ctx)
				if len(users) > 0 || len(providers) > 0 {
					cancelStartup()
					broker.Shutdown()
					_ = rs.Shutdown()
					return nil, fmt.Errorf("no session secret configured and node is not the leader: set session_secret via bootstrap.yaml or on the leader node")
				}
			}
		}
	}
	var sessionSecret [32]byte
	if secret != "" {
		if err := service.ValidateSessionSecret(secret); err != nil {
			// Legacy stored secrets that are weaker than the current minimum
			// must not crash-loop existing deployments: warn and keep serving.
			fmt.Fprintf(os.Stderr, "WARNING: stored session_secret is weak: %v (rotate before relying on it)\n", err)
		}
		sessionSecret = service.DeriveSessionSecret(secret)
	}

	if err := svc.ValidateAuthConfig(ctx); err != nil {
		cancelStartup()
		broker.Shutdown()
		_ = rs.Shutdown()
		return nil, fmt.Errorf("auth configuration: %w", err)
	}

	handler.Version = app.Version

	mainRouter := chi.NewRouter()
	restrictedRouter := chi.NewRouter()

	mainRouter.Use(middleware.RequestID)
	mainRouter.Use(handler.StripForwardMarker)
	mainRouter.Use(handler.SecurityHeadersMiddleware)
	mainRouter.Use(handler.SafeLogger)
	mainRouter.Use(middleware.Recoverer)
	mainRouter.Use(handler.BanMiddleware(banTrackerInst, svc))
	mainRouter.Use(handler.RateLimitMiddleware(rateLimiterInst, svc))

	restrictedRouter.Use(middleware.RequestID)
	restrictedRouter.Use(handler.SafeLogger)
	restrictedRouter.Use(middleware.Recoverer)
	restrictedRouter.Mount("/", buildWebhookRouter(broker, svc, banTrackerInst, rateLimiterInst))

	// Unprotected routes
	mainRouter.Get("/favicon.ico", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write(faviconSVG)
	})
	mainRouter.Get("/version", handler.RetVersion)
	mainRouter.Get("/health", handler.RetVersion)
	mainRouter.Get("/livez", handler.RetVersion)
	mainRouter.Get("/readyz", handler.RetReadyz(rs))
	mainRouter.Get("/startup", handler.RetStartup(rs))

	mainRouter.Get(handler.EventsPath, handler.ChannelAccessMiddleware(svc, "consume", banTrackerInst)(handler.HandleEventsGet(broker, svc, c.Int("max-sse-connections"))).ServeHTTP)

	// OIDC routes: validate every configured provider at startup (fail fast on
	// invalid config), then register generic routes that resolve the provider
	// at request time so providers added/changed through the UI after boot get
	// working /login and /callback routes without a restart.
	providers, _ := svc.OIDCProviders(ctx)
	for _, provider := range providers {
		if _, err := handler.NewOIDCHandler(provider, sessionSecret, publicURL, cookieSecure); err != nil {
			cancelStartup()
			broker.Shutdown()
			_ = rs.Shutdown()
			return nil, fmt.Errorf("init OIDC handler for %s: %w", provider.ID, err)
		}
	}
	oidcResolver := newOIDCRouteResolver(svc, sessionSecret, publicURL, cookieSecure)
	mainRouter.Get("/auth/oidc/{provider}/login", oidcResolver.LoginHandler())
	mainRouter.Get("/auth/oidc/{provider}/callback", oidcResolver.CallbackHandler())

	// SPA handler — all unmatched GET routes serve the SPA
	mainRouter.NotFound(web.SPAHandler().ServeHTTP)

	// Public auth API routes — registered directly on mainRouter (before the
	// /api mount) so they bypass RequireAuthDynamic. They must NOT be mounted
	// at /api/auth: that mount would shadow the admin /api/auth/internal route
	// registered by RegisterAPIHandlers on the /api subrouter.
	mainRouter.Get("/api/auth/methods", handler.APIAuthMethodsHandler(svc))
	mainRouter.Post("/api/auth/login", handler.APILoginHandler(svc, sessionSecret, banTrackerInst, loginThrottleInst, cookieSecure))
	mainRouter.Post("/api/auth/logout", handler.APILogoutHandler(cookieSecure))

	// Leader forwarding: when clustered Raft TLS is enabled the internal
	// listener serves HTTPS from the Raft provider, and followers authenticate
	// to the leader with the same dynamic certificate/trust state (F13). A
	// purely external --tls-cert/--tls-key pair (without Raft TLS) keeps the
	// pre-existing file-based behavior.
	forwardScheme := "http"
	var forwardTLSProvider *transport.DynamicTLSProvider
	if c.Bool("raft-tls-enabled") && rs.TLSProvider() != nil {
		forwardTLSProvider = rs.TLSProvider()
		forwardScheme = "https"
	} else if certFile != "" && certKey != "" && c.String("raft-tls-ca-cert") != "" {
		watcher, err := transport.NewFileWatcher(certFile, certKey, c.String("raft-tls-ca-cert"), 5*time.Second, pki.DefaultSafetyMargin, false, nil)
		if err != nil {
			cancelStartup()
			broker.Shutdown()
			_ = rs.Shutdown()
			return nil, fmt.Errorf("leader-forward TLS: %w", err)
		}
		go watcher.Start(startupCtx)
		forwardTLSProvider = watcher.Provider()
		forwardScheme = "https"
	}

	// API routes — dynamic auth handles setup mode and authentication
	apiRouter := chi.NewRouter()
	// Mutating requests must reach the Raft leader; in an HA deployment the
	// Service load-balances over all replicas, so followers forward writes.
	apiRouter.Use(handler.LeaderForwardMiddleware(rs, c.Int("port"), forwardTLSProvider, forwardScheme))
	apiRouter.Use(handler.MutationOriginValidation(svc))
	apiRouter.Use(handler.RequireAuthDynamic(svc, sessionSecret, cookieSecure))
	handler.RegisterAPIHandlers(apiRouter, svc)
	handler.RegisterRaftStatusHandlers(apiRouter, svc, rs)
	apiRouter.With(handler.RequirePermission(svc, domain.PermGlobalRead)).
		Get("/raft/metrics", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}).ServeHTTP)
	// Channel-write-gated operational endpoints (no setup-mode bypass: in setup
	// mode there is no session, so RequirePermission returns 401).
	apiRouter.Group(func(r chi.Router) {
		r.Use(handler.ChannelContext) // first Use = outermost
		r.Use(handler.RequirePermission(svc, domain.PermChannelWrite))
		r.Post("/send/{channel:"+handler.ChannelIDPattern+"}", handler.HandleTestPayloadSend(broker, svc))
		r.Post("/channels/{channel:"+handler.ChannelIDPattern+"}/events/{eventId:"+handler.EventIDPattern+"}/replay", handler.HandleEventReplay(broker, svc))
	})
	// Admin-only endpoint.
	apiRouter.Group(func(r chi.Router) {
		r.Use(handler.RequirePermission(svc, domain.PermAll))
		r.Post("/channels/{channel:"+handler.ChannelIDPattern+"}/generate-encryption-key", handler.HandleGenerateEncryptionKey(svc))
	})
	apiRouter.Group(func(r chi.Router) {
		r.Use(handler.RequirePermission(svc, domain.PermGlobalRead))
		r.Get("/bans", handler.APIBansHandler(banTrackerInst))
		r.With(handler.RequirePermission(svc, domain.PermGlobalWrite)).Delete("/bans/{ip}", handler.APIUnbanHandler(banTrackerInst))
	})
	// Unmatched /api/* routes return a JSON 404 instead of the SPA HTML
	// fallback (which would surface as "Unexpected token '<'" in the UI).
	apiRouter.NotFound(handler.NotFoundJSON)
	mainRouter.Mount("/api", apiRouter)

	finalRouter := chi.NewRouter()

	finalRouter.Mount("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && !strings.HasPrefix(r.URL.Path, "/api/") {
			restrictedRouter.ServeHTTP(w, r)
		} else {
			mainRouter.ServeHTTP(w, r)
		}
	}))

	// Fail fast on invalid listener configuration before binding anything.
	cfg, err := resolveListenerConfig(c.String("address"), c.Int("port"), c.String("public-address"), c.Int("public-port"))
	if err != nil {
		cancelStartup()
		broker.Shutdown()
		_ = rs.Shutdown()
		return nil, fmt.Errorf("resolve listener config: %w", err)
	}

	var publicHTTPServer *http.Server
	if cfg.publicAddr != "" {
		publicHTTPServer = newHTTPServer(cfg.publicAddr, buildPublicRouter(broker, svc, banTrackerInst, rateLimiterInst, rs))
	}

	fmt.Fprintf(os.Stdout, "Serving for webhooks on %s\n", publicURL)
	fmt.Fprintf(os.Stdout, "Internal listener (UI, API, SSE, publish): %s\n", cfg.internalAddr)
	if publicHTTPServer != nil {
		fmt.Fprintf(os.Stdout, "Public listener (webhook ingestion): %s\n", publicHTTPServer.Addr)
	}

	internalHTTPServer := newHTTPServer(cfg.internalAddr, finalRouter)
	if forwardTLSProvider != nil {
		internalHTTPServer.TLSConfig = internalHTTPSConfig(forwardTLSProvider)
	}

	return &Server{
		repo:                   rs,
		svc:                    svc,
		broker:                 broker,
		rateLimiter:            rateLimiterInst,
		banTracker:             banTrackerInst,
		sessionSecret:          sessionSecret,
		publicURL:              publicURL,
		certFile:               certFile,
		certKey:                certKey,
		autoCert:               autoCert,
		cancelCtx:              cancelStartup,
		httpServer:             internalHTTPServer,
		publicHTTPServer:       publicHTTPServer,
		terminationGracePeriod: terminationGrace,
		preStopWaitTimeout:     preStopWait,
		drainRaft:              rs.DrainForShutdown,
		preStopExpired:         preStopExpired,
	}, nil
}

// servers returns the HTTP servers to run: the internal listener always, plus
// the public listener when enabled.
func (s *Server) servers() []*http.Server {
	servers := []*http.Server{s.httpServer}
	if s.publicHTTPServer != nil {
		servers = append(servers, s.publicHTTPServer)
	}
	return servers
}

// serve runs one server with the correct listen mode (TLS/autocert only for the
// internal listener; public is plain HTTP).
func (s *Server) serve(srv *http.Server) error {
	switch {
	case srv == s.httpServer && srv.TLSConfig != nil && srv.TLSConfig.GetCertificate != nil:
		return srv.ListenAndServeTLS("", "")
	case srv == s.httpServer && s.certFile != "" && s.certKey != "":
		return srv.ListenAndServeTLS(s.certFile, s.certKey)
	case srv == s.httpServer && s.autoCert:
		return srv.Serve(autocert.NewListener(s.publicURL))
	default:
		return srv.ListenAndServe()
	}
}

// drainBudget returns the time available for the Raft drain:
// grace - preStopWait - cleanupReserve. The total grace is at least 15 seconds,
// at least 5 seconds must remain for the drain, and the only supported wait is
// 0s (signal-only preStop) or 100s (the evidence-gated H4 helper, which
// requires exactly 180s total grace and leaves 70s to drain). With a non-zero
// wait the wait must also cover the higher ordinals' drain budget plus a 10s
// margin. The highest ordinal uses the same 70s budget and only skips polling.
func drainBudget(grace, preStopWait time.Duration) (time.Duration, error) {
	if grace < minTerminationGracePeriod {
		return 0, fmt.Errorf("termination grace period must be at least %s, got %s", minTerminationGracePeriod, grace)
	}
	if preStopWait != preStopNoWait && preStopWait != preStopH4Wait {
		return 0, fmt.Errorf("preStop wait must be 0s or %s, got %s", preStopH4Wait, preStopWait)
	}
	budget := grace - preStopWait - shutdownCleanupReserve
	if budget < preStopMinDrain {
		return 0, fmt.Errorf("raft drain budget must be at least %s, got %s", preStopMinDrain, budget)
	}
	if preStopWait != preStopNoWait {
		if grace != preStopH4Grace {
			return 0, fmt.Errorf("preStop wait %s requires a %s termination grace period, got %s", preStopWait, preStopH4Grace, grace)
		}
		if preStopWait < budget+preStopMargin {
			return 0, fmt.Errorf("preStop wait %s must be at least the higher-ordinal drain (%s) + %s", preStopWait, budget, preStopMargin)
		}
	}
	return budget, nil
}

// Run serves HTTP until ctx is canceled or a signal arrives, then drains Raft
// with a bounded budget and shuts the HTTP servers down. A bind failure on any
// listener triggers the same path and is returned as the first error.
func (s *Server) Run(ctx context.Context) error {
	defer func() {
		if s.cancelCtx != nil {
			s.cancelCtx()
		}
		if s.repo != nil {
			_ = s.repo.Shutdown()
		}
		if s.broker != nil {
			s.broker.Shutdown()
		}
	}()

	runCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	servers := s.servers()

	// Bounded lifecycle shutdown: drain Raft first (restart transfer or
	// committed scale-down removal), then spend the reserved window shutting
	// HTTP down. There is no standalone StepDown, LeaveCluster, or second
	// membership operation.
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-runCtx.Done()
		fmt.Fprintf(os.Stderr, "shutdown observed; draining raft before HTTP shutdown\n")
		s.consumePreStopExpiryMarker()
		budget, budgetErr := drainBudget(s.terminationGracePeriod, s.preStopWaitTimeout)
		if budgetErr != nil {
			fmt.Fprintf(os.Stderr, "WARNING: invalid termination grace period: %v\n", budgetErr)
			budget = preStopMinDrain
		}
		drainCtx, cancelDrain := context.WithTimeout(context.WithoutCancel(runCtx), budget)
		mode, drainErr := s.drainRaft(drainCtx)
		cancelDrain()
		if drainErr != nil {
			fmt.Fprintf(os.Stderr, "WARNING: raft drain (%s): %v\n", mode, drainErr)
		} else {
			fmt.Fprintf(os.Stderr, "raft drain completed (mode=%s)\n", mode)
		}

		shutdownCtx, cancelShutdown := context.WithTimeout(context.WithoutCancel(runCtx), shutdownCleanupReserve)
		defer cancelShutdown()
		for _, srv := range servers {
			_ = srv.Shutdown(shutdownCtx)
		}
	}()

	errCh := make(chan error, len(servers))
	for _, srv := range servers {
		go func() {
			errCh <- s.serve(srv)
		}()
	}

	var serveErr error
	for range servers {
		err := <-errCh
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			continue
		}
		if serveErr == nil {
			serveErr = err
		}
		stop() // drain the remaining servers gracefully
	}
	// Ensure the shutdown path ran (e.g. all listeners returned without an
	// explicit signal) and wait for drain/HTTP cleanup to finish before the
	// deferred storage close.
	stop()
	<-shutdownDone
	return serveErr
}

// applyBootstrapOnce applies bootstrap.yaml exactly once: only on the leader,
// and only while the FSM is still empty. ApplyBootstrap also guards HasData
// internally; the leader-only + once semantics guarantee a single application.
func applyBootstrapOnce(ctx context.Context, rs *repository.RaftStore, path, namespace string) error {
	if path == "" || !rs.IsLeader() {
		return nil
	}
	hasData, err := rs.HasData()
	if err != nil {
		return err
	}
	if hasData {
		return nil
	}
	cfg, err := repository.LoadBootstrap(path)
	if err != nil {
		return fmt.Errorf("load bootstrap: %w", err)
	}
	if hasBootstrapSecretRefs(cfg) {
		clientset, err := newK8sClientset()
		if err != nil {
			return fmt.Errorf("resolve bootstrap secrets: %w", err)
		}
		if err := resolveBootstrapSecretRefs(ctx, cfg, clientset, namespace); err != nil {
			return fmt.Errorf("resolve bootstrap secrets: %w", err)
		}
	}
	if cfg.Global != nil && cfg.Global.Server.SessionSecret != "" {
		if err := service.ValidateSessionSecret(cfg.Global.Server.SessionSecret); err != nil {
			return fmt.Errorf("bootstrap session_secret: %w", err)
		}
	}
	if err := rs.ApplyBootstrap(ctx, cfg); err != nil {
		return fmt.Errorf("apply bootstrap: %w", err)
	}
	return nil
}

// raftLeaderView is the subset of the Raft store used by the single-node
// recovery watcher.
type raftLeaderView interface {
	IsLeader() bool
	LeaderAddress() string
}

// desiredReplicaReader reads the live StatefulSet replica count.
type desiredReplicaReader interface {
	DesiredReplicas(ctx context.Context) (int32, error)
}

const singleNodeRecoveryPollInterval = 5 * time.Second

// singleNodeRecoveryWatcher restarts the bootstrap node only when the Raft
// cluster has been leaderless for leaderWaitTimeout while the StatefulSet is
// scaled to exactly one replica. A 3-voter cluster that already lost quorum
// (for example two pods gone without a committed removal) cannot elect a
// leader or commit a membership change; the restart re-enters serve(), which
// sees spec.replicas == 1 and collapses the configuration to this node via
// RecoverCluster.
//
// A healthy desired scale-down (including direct 3->1) never triggers this:
// the drain transfers leadership to a desired survivor and the committed
// removals keep a quorum throughout, so the survivor is leader or has a known
// leader well before the timeout. The Kubernetes replica count remains the
// only authorization; a multi-replica deployment or a failed read never
// triggers it.
type singleNodeRecoveryWatcher struct {
	reader            desiredReplicaReader
	raft              raftLeaderView
	leaderWaitTimeout time.Duration
	terminate         func()
	now               func() time.Time
	leaderlessSince   time.Time
}

// poll evaluates one observation window and returns true when it terminated
// the process. A leader or reachable leader resets the leaderless clock.
func (w *singleNodeRecoveryWatcher) poll(ctx context.Context) bool {
	if w.raft.IsLeader() || w.raft.LeaderAddress() != "" {
		w.leaderlessSince = time.Time{}
		return false
	}
	now := w.now()
	if w.leaderlessSince.IsZero() {
		w.leaderlessSince = now
		return false
	}
	if now.Sub(w.leaderlessSince) < w.leaderWaitTimeout {
		return false
	}
	replicas, err := w.reader.DesiredReplicas(ctx)
	if err != nil || replicas != 1 {
		return false
	}
	log.Printf("WARNING: no Raft leader for %s while the StatefulSet has 1 replica; restarting to force single-node recovery", w.leaderWaitTimeout)
	w.terminate()
	return true
}

func watchSingleNodeRecovery(ctx context.Context, reader desiredReplicaReader, raft raftLeaderView, leaderWaitTimeout time.Duration, terminate func()) {
	watcher := &singleNodeRecoveryWatcher{
		reader:            reader,
		raft:              raft,
		leaderWaitTimeout: leaderWaitTimeout,
		terminate:         terminate,
		now:               time.Now,
	}
	ticker := time.NewTicker(singleNodeRecoveryPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if watcher.poll(ctx) {
				return
			}
		}
	}
}

type brokerTTLNotifier struct {
	broker *nats.Broker
}

func (n *brokerTTLNotifier) OnChannelChanged(channelID string, ttlSeconds int) {
	if ttlSeconds > 0 {
		n.broker.SetChannelTTL(channelID, time.Duration(ttlSeconds)*time.Second)
	}
}

func initDevAdmin(ctx context.Context, svc *service.Service, password, raftDir string) error {
	if !svc.IsSetupMode(ctx) {
		return nil
	}
	if password == "" {
		var err error
		password, err = service.GenerateRandomHex()
		if err != nil {
			return fmt.Errorf("generate dev admin password: %w", err)
		}
	}
	if err := svc.CreateDevAdmin(ctx, password); err != nil {
		return fmt.Errorf("create dev admin: %w", err)
	}
	passwordFile := raftDir + "/admin-password.txt"
	if err := os.WriteFile(passwordFile, []byte(password+"\n"), 0o600); err != nil {
		return fmt.Errorf("write password file: %w", err)
	}
	fmt.Fprintf(os.Stdout, "Dev admin account created. Username: admin. Password saved to %s\n", passwordFile)
	return nil
}
