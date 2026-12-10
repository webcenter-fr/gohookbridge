package app

import (
	"time"

	"github.com/urfave/cli/v2"
)

const (
	DefaultTimeout       = 5
	SmeeChannel          = "messages"
	DefaultLocalDebugURL = "http://localhost:8080"
	DefaultServerPort    = 8081
	DefaultServerAddress = "localhost"
	DefaultPublicAddress = "0.0.0.0"
)

var CommonFlags = []cli.Flag{
	&cli.StringFlag{
		Name:    "output",
		Usage:   `Output format, one of "json", "pretty"`,
		Value:   "pretty",
		Aliases: []string{"o"},
	},
	&cli.StringSliceFlag{
		Name:    "ignore-event",
		Aliases: []string{"I"},
		Usage:   "Ignore these events",
	},
	&cli.StringFlag{
		Name:    "saveDir",
		Usage:   "Save payloads to `DIR` populated with shell scripts to replay easily.",
		Aliases: []string{"s"},
		EnvVars: []string{"GOHOOKBRIDGE_SAVEDIR"},
	},
	&cli.IntFlag{
		Name:    "target-connection-timeout",
		Usage:   "How long to wait when forwarding the request to the service",
		EnvVars: []string{"GOHOOKBRIDGE_TARGET_TIMEOUT"},
		Value:   DefaultTimeout,
	},
	&cli.BoolFlag{
		Name:    "noReplay",
		Usage:   "Do not replay payloads",
		Aliases: []string{"n"},
		Value:   false,
	},
	&cli.BoolFlag{
		Name:    "nocolor",
		Usage:   "Disable color output, automatically disabled when non tty",
		EnvVars: []string{"NO_COLOR"},
	},
	&cli.BoolFlag{
		Name:  "insecure-skip-tls-verify",
		Value: false,
		Usage: "If true, the target server's certificate will not be checked for validity. This will make your HTTPS connections insecure",
	},
	&cli.StringFlag{
		Name:    "exec",
		Usage:   "Shell command to execute on each incoming webhook event. The JSON payload is available via $GOHOOKBRIDGE_PAYLOAD_FILE and headers via $GOHOOKBRIDGE_HEADERS_FILE (temporary files, cleaned up after execution). Security warning: do not use this with untrusted webhook sources without proper input validation",
		EnvVars: []string{"GOHOOKBRIDGE_EXEC"},
	},
	&cli.StringSliceFlag{
		Name:    "exec-on-events",
		Aliases: []string{"E"},
		Usage:   "Only run --exec on these event types (e.g., push, pull_request). If not set, --exec runs on all events",
	},
	&cli.StringSliceFlag{
		Name:    "exec-env-vars",
		Usage:   "Additional environment variable names to pass through to --exec commands. Can be specified multiple times",
		EnvVars: []string{"GOHOOKBRIDGE_EXEC_ENV_VARS"},
	},
}

var ReplayFlags = []cli.Flag{
	&cli.StringFlag{
		Name:     "github-token",
		Usage:    "GitHub token to use to replay payloads",
		Required: true,
		Aliases:  []string{"t"},
	},
	&cli.BoolFlag{
		Name:    "list-hooks",
		Usage:   "List hooks and its IDs on a repository",
		Aliases: []string{"L"},
	},
	&cli.BoolFlag{
		Name:    "list-deliveries",
		Usage:   "List deliveries from on hook ID",
		Aliases: []string{"D"},
	},
	&cli.StringFlag{
		Name:    "time-since",
		Aliases: []string{"T"},
		Usage:   "Replay events from this time",
	},
}

var KeygenFlags = []cli.Flag{
	&cli.StringFlag{
		Name:     "key-file",
		Usage:    "Path to write the client keypair JSON file",
		Required: true,
		EnvVars:  []string{"GOHOOKBRIDGE_ENCRYPTION_KEY_FILE"},
	},
}

var ClientFlags = []cli.Flag{
	&cli.BoolFlag{
		Name:    "new-url",
		Aliases: []string{"u"},
		Usage:   "Generate a new URL from https://hook.pipelinesascode.com",
		Value:   false,
	},
	&cli.BoolFlag{
		Name:  "httpie",
		Usage: "Use httpie instead of curl in replay scripts (requires httpie installed)",
		Value: false,
	},
	&cli.StringFlag{
		Name:    "channel",
		Aliases: []string{"c"},
		Usage:   "gohookbridge channel to listen, only useful when you are not use smee.io",
		Value:   SmeeChannel,
	},
	&cli.StringFlag{
		Name:  "local-debug-url",
		Usage: "Local URL when debugging the payloads",
		Value: DefaultLocalDebugURL,
	},
	&cli.IntFlag{
		Name:    "health-port",
		Usage:   "Port to expose health endpoint for Kubernetes liveness/readiness probes",
		Value:   0,
		EnvVars: []string{"GOHOOKBRIDGE_HEALTH_PORT"},
	},
	&cli.IntFlag{
		Name:    "sse-buffer-size",
		Usage:   "SSE client buffer size in bytes",
		Value:   1048576, // 1MB
		EnvVars: []string{"GOHOOKBRIDGE_SSE_BUFFER_SIZE"},
	},
	&cli.StringFlag{
		Name:    "encryption-key-file",
		Usage:   "Path to the client encryption keypair JSON file",
		EnvVars: []string{"GOHOOKBRIDGE_ENCRYPTION_KEY_FILE"},
	},
	&cli.StringFlag{
		Name:    "encryption-key",
		Usage:   "AES-256 encryption key (base64) for server-side encrypted channels",
		EnvVars: []string{"GOHOOKBRIDGE_ENCRYPTION_KEY"},
	},
	&cli.BoolFlag{
		Name:    "resume",
		Aliases: []string{"r"},
		Usage:   "Resume from last seen position on reconnect (uses client-id)",
		Value:   false,
	},
	&cli.StringFlag{
		Name:    "client-id",
		Usage:   "Client identifier for resume tracking (auto-generated if not set)",
		EnvVars: []string{"GOHOOKBRIDGE_CLIENT_ID"},
	},
	&cli.StringFlag{
		Name:    "token",
		Usage:   "Access token for channel authentication",
		EnvVars: []string{"GOHOOKBRIDGE_TOKEN"},
	},
}

var ProduceFlags = []cli.Flag{
	&cli.StringFlag{
		Name:    "pubkey",
		Usage:   "Channel public key (base64url) for E2E encryption",
		EnvVars: []string{"GOHOOKBRIDGE_ENCRYPTION_PUBLIC_KEY"},
	},
	&cli.StringFlag{
		Name:    "pubkey-file",
		Usage:   "Path to keypair JSON file (uses public_key field)",
		EnvVars: []string{"GOHOOKBRIDGE_ENCRYPTION_KEY_FILE"},
	},
	&cli.StringFlag{
		Name:    "token",
		Usage:   "Access token for channel authentication (sent as URL query parameter)",
		EnvVars: []string{"GOHOOKBRIDGE_TOKEN"},
	},
}

var ProxyFlags = []cli.Flag{
	&cli.StringFlag{
		Name:    "pubkey",
		Usage:   "Channel public key (base64url) for E2E encryption",
		EnvVars: []string{"GOHOOKBRIDGE_ENCRYPTION_PUBLIC_KEY"},
	},
	&cli.StringFlag{
		Name:    "pubkey-file",
		Usage:   "Path to keypair JSON file (uses public_key field)",
		EnvVars: []string{"GOHOOKBRIDGE_ENCRYPTION_KEY_FILE"},
	},
	&cli.StringFlag{
		Name:  "listen",
		Usage: "Address to listen on for incoming webhooks",
		Value: ":9090",
	},
	&cli.StringFlag{
		Name:     "target",
		Usage:    "Target gohookbridge server channel URL",
		Required: true,
	},
	&cli.StringFlag{
		Name:    "token",
		Usage:   "Access token for channel authentication (sent as URL query parameter)",
		EnvVars: []string{"GOHOOKBRIDGE_TOKEN"},
	},
	&cli.IntFlag{
		Name:    "max-body-size",
		Usage:   "Max accepted webhook body size in bytes",
		Value:   1048576, // 1 MiB, aligned with --nats-max-payload
		EnvVars: []string{"GOHOOKBRIDGE_MAX_BODY_SIZE"},
	},
}

var ServerFlags = []cli.Flag{
	&cli.StringFlag{
		Name:  "public-url",
		Usage: "Public URL to show to user, useful when you are behind a proxy.",
	},
	&cli.IntFlag{
		Name:    "port",
		Aliases: []string{"p"},
		Value:   DefaultServerPort,
		Usage:   "Port to listen on",
	},
	&cli.IntFlag{
		Name:    "public-port",
		Usage:   "Port for the public (internet-facing) webhook ingestion listener. 0 disables it (single-listener mode: webhooks are served on --port).",
		Value:   0,
		EnvVars: []string{"GOHOOKBRIDGE_PUBLIC_PORT"},
	},
	&cli.StringFlag{
		Name:    "public-address",
		Usage:   "Bind address for the public webhook ingestion listener (ignored when --public-port is 0).",
		Value:   DefaultPublicAddress,
		EnvVars: []string{"GOHOOKBRIDGE_PUBLIC_ADDRESS"},
	},
	&cli.BoolFlag{
		Name:  "auto-cert",
		Value: false,
		Usage: "Automatically generate letsencrypt certs",
	},
	&cli.StringFlag{
		Name:    "address",
		Aliases: []string{"a"},
		Value:   DefaultServerAddress,
		Usage:   "Address to listen on",
	},
	&cli.StringFlag{
		Name:    "tls-cert",
		Usage:   "TLS certificate file",
		EnvVars: []string{"GOHOOKBRIDGE_TLS_CERT"},
	},
	&cli.StringFlag{
		Name:    "tls-key",
		Usage:   "TLS key file",
		EnvVars: []string{"GOHOOKBRIDGE_TLS_KEY"},
	},
	&cli.StringFlag{
		Name:    "raft-dir",
		Usage:   "Raft data directory (BoltDB stores)",
		Value:   "./raft-data",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_DIR"},
	},
	&cli.StringFlag{
		Name:    "raft-node-id",
		Usage:   "Unique Raft node ID",
		Value:   "node1",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_NODE_ID"},
	},
	&cli.StringFlag{
		Name:    "raft-bind-addr",
		Usage:   "Raft TCP bind address for inter-node communication",
		Value:   "127.0.0.1:6001",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_BIND_ADDR"},
	},
	&cli.StringSliceFlag{
		Name:    "raft-peers",
		Usage:   "Raft voter IDs and addresses (id=addr,id=addr). Include this node; the first peer bootstraps. Not needed for single-node",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_PEERS"},
	},
	&cli.StringFlag{
		Name:    "raft-advertise-addr",
		Usage:   "Raft advertise host:port for peers. Empty derives the pod FQDN from the StatefulSet/headless Service flags",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_ADVERTISE_ADDR"},
	},
	&cli.IntFlag{
		Name:    "raft-replicas",
		Usage:   "Number of Raft voters for DNS discovery",
		Value:   1,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_REPLICAS"},
	},
	&cli.StringFlag{
		Name:    "raft-statefulset-name",
		Usage:   "StatefulSet name for DNS peer discovery (<sts>-<i> pod names)",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_STATEFULSET_NAME"},
	},
	&cli.StringFlag{
		Name:    "raft-headless-service",
		Usage:   "Headless Service name for DNS peer discovery",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_HEADLESS_SERVICE"},
	},
	&cli.StringFlag{
		Name:    "raft-namespace",
		Usage:   "Namespace for DNS peer discovery. Empty uses the POD_NAMESPACE env var",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_NAMESPACE"},
	},
	&cli.StringFlag{
		Name:    "raft-cluster-domain",
		Usage:   "Cluster DNS suffix appended to peer addresses. Empty ends at .svc",
		Value:   "cluster.local",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_CLUSTER_DOMAIN"},
	},
	&cli.DurationFlag{
		Name:    "raft-leader-wait-timeout",
		Usage:   "Budget for waiting for a leader and a clean Raft state at startup",
		Value:   60 * time.Second,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_LEADER_WAIT_TIMEOUT"},
	},
	&cli.BoolFlag{
		Name:    "raft-recovery-mode",
		Usage:   "Clear stale Raft state (BoltDB, snapshots) and bootstrap a fresh cluster. Manual quorum-loss recovery only",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_RECOVERY_MODE"},
	},
	&cli.BoolFlag{
		Name:    "raft-no-snapshot-restore",
		Usage:   "Disable automatic snapshot restore on start (data loss after log compaction; leave false)",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_NO_SNAPSHOT_RESTORE"},
	},
	&cli.Float64Flag{
		Name:    "raft-performance-multiplier",
		Usage:   "Scale Raft election/heartbeat/lease timeouts (Helm sets 5.0)",
		Value:   1.0,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_PERFORMANCE_MULTIPLIER"},
	},
	&cli.BoolFlag{
		Name:    "raft-tls-enabled",
		Usage:   "Enable mTLS for the Raft transport",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_ENABLED"},
	},
	&cli.StringFlag{
		Name:    "raft-tls-ca-secret",
		Usage:   "Kubernetes Secret name used to share the internal Raft CA across nodes",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_CA_SECRET"},
	},
	&cli.BoolFlag{
		Name:    "raft-tls-ca-bootstrap",
		Usage:   "Force this node to mint and share the Raft CA (else ordinal 0 does)",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_CA_BOOTSTRAP"},
	},
	&cli.StringFlag{
		Name:    "raft-tls-dir",
		Usage:   "Directory for Raft TLS material. Default <raft-dir>/tls",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_DIR"},
	},
	&cli.DurationFlag{
		Name:    "raft-tls-validity",
		Usage:   "Validity of the Raft leaf certificate",
		Value:   8760 * time.Hour,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_VALIDITY"},
	},
	&cli.StringFlag{
		Name:    "raft-tls-pki-mode",
		Usage:   "Raft TLS PKI mode: empty preserves shared-ca; otherwise exactly \"shared-ca\" or \"self-signed\"",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_PKI_MODE"},
	},
	&cli.DurationFlag{
		Name:    "raft-tls-ca-validity",
		Usage:   "Validity of the managed Raft CA certificate (goca clamps the effective lifetime to 3650 days/10 years)",
		Value:   262800 * time.Hour,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_CA_VALIDITY"},
	},
	&cli.DurationFlag{
		Name:    "raft-tls-safety-margin",
		Usage:   "Re-issue the leaf this long before expiry; must be positive and shorter than the leaf validity",
		Value:   168 * time.Hour,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_SAFETY_MARGIN"},
	},
	&cli.BoolFlag{
		Name:    "raft-tls-keyring-rotation",
		Usage:   "Enable in-band keyring rotation (default: auto, true for managed TLS and false for manual certificates)",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_KEYRING_ROTATION"},
	},
	&cli.StringFlag{
		Name:    "raft-tls-keyring-rotation-gate",
		Usage:   "Operator phase gate for in-band keyring rotation: off, staged, active-dual, or prune (default off; held phases only withhold transitions)",
		Value:   "off",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_KEYRING_ROTATION_GATE"},
	},
	&cli.DurationFlag{
		Name:    "raft-tls-rotation-period",
		Usage:   "Interval between in-band keyring rotations",
		Value:   24 * time.Hour,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_ROTATION_PERIOD"},
	},
	&cli.DurationFlag{
		Name:    "raft-tls-rotation-check-interval",
		Usage:   "How often the rotator checks whether a rotation is due (must not exceed the rotation period)",
		Value:   30 * time.Second,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_ROTATION_CHECK_INTERVAL"},
	},
	&cli.DurationFlag{
		Name:    "raft-tls-reload-poll-interval",
		Usage:   "Poll interval for hot-reloading manual certificate files",
		Value:   5 * time.Second,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_RELOAD_POLL_INTERVAL"},
	},
	&cli.DurationFlag{
		Name:    "raft-termination-grace-period",
		Usage:   "Pod termination grace period; the server reserves 10s for HTTP/process cleanup and drains Raft within the remainder",
		Value:   60 * time.Second,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TERMINATION_GRACE_PERIOD"},
	},
	&cli.DurationFlag{
		Name:    "raft-prestop-wait-timeout",
		Usage:   "Maximum preStop wait for higher-ordinal Pod objects to disappear (only 0s or 100s; 100s requires a 180s termination grace period)",
		Value:   0,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_PRESTOP_WAIT_TIMEOUT"},
	},
	&cli.DurationFlag{
		Name:    "raft-desired-peer-reap-after",
		Usage:   "Minimum no-contact age before a dead, non-desired voter is reaped. 0 derives 2x the termination grace period (120s at 60s grace); positive values below that minimum are rejected",
		Value:   0,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_DESIRED_PEER_REAP_AFTER"},
	},
	&cli.BoolFlag{
		Name:    "raft-tls-client-auth",
		Usage:   "Require and verify peer client certificates (mTLS)",
		Value:   true,
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_CLIENT_AUTH"},
	},
	&cli.StringFlag{
		Name:    "raft-tls-ca-cert",
		Usage:   "Manual CA certificate path (disables auto CA mode)",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_CA_CERT"},
	},
	&cli.StringFlag{
		Name:    "raft-tls-cert",
		Usage:   "Manual leaf certificate path (disables auto CA mode)",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_CERT"},
	},
	&cli.StringFlag{
		Name:    "raft-tls-key",
		Usage:   "Manual leaf key path (disables auto CA mode)",
		EnvVars: []string{"GOHOOKBRIDGE_RAFT_TLS_KEY"},
	},
	&cli.StringFlag{
		Name:    "bootstrap-config-file",
		Usage:   "Path to bootstrap YAML/JSON config file (read once when FSM is empty)",
		EnvVars: []string{"GOHOOKBRIDGE_BOOTSTRAP_CONFIG_FILE"},
	},
	&cli.IntFlag{
		Name:    "nats-port",
		Usage:   "NATS embedded server port",
		Value:   4222,
		EnvVars: []string{"GOHOOKBRIDGE_NATS_PORT"},
	},
	&cli.IntFlag{
		Name:    "nats-cluster-port",
		Usage:   "NATS cluster route port for inter-node communication",
		Value:   6222,
		EnvVars: []string{"GOHOOKBRIDGE_NATS_CLUSTER_PORT"},
	},
	&cli.StringSliceFlag{
		Name:    "nats-routes",
		Usage:   "NATS cluster routes (nats://host:6222). Required for HA, same hosts as raft-peers",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_ROUTES"},
	},
	&cli.StringFlag{
		Name:    "nats-cluster-name",
		Usage:   "NATS cluster name shared by all HA nodes (must match on every node for routes to connect)",
		Value:   "gohookbridge",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_CLUSTER_NAME"},
	},
	&cli.IntFlag{
		Name:    "nats-buffer-size",
		Usage:   "Max number of webhook entries to keep in ring buffer",
		Value:   10000,
		EnvVars: []string{"GOHOOKBRIDGE_NATS_BUFFER_SIZE"},
	},
	&cli.IntFlag{
		Name:    "nats-buffer-bytes",
		Usage:   "Max retained payload bytes in the ring buffer (0 = unbounded)",
		Value:   67108864, // 64 MiB
		EnvVars: []string{"GOHOOKBRIDGE_NATS_BUFFER_BYTES"},
	},
	&cli.IntFlag{
		Name:    "nats-max-payload",
		Usage:   "Max single NATS message payload in bytes",
		Value:   1048576, // 1 MiB
		EnvVars: []string{"GOHOOKBRIDGE_NATS_MAX_PAYLOAD"},
	},
	&cli.Int64Flag{
		Name:    "nats-max-pending",
		Usage:   "Max pending bytes buffered per NATS client connection",
		Value:   67108864, // 64 MiB
		EnvVars: []string{"GOHOOKBRIDGE_NATS_MAX_PENDING"},
	},
	&cli.StringFlag{
		Name:    "nats-cluster-username",
		Usage:   "Username for NATS cluster route authentication",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_CLUSTER_USERNAME"},
	},
	&cli.StringFlag{
		Name:    "nats-cluster-password",
		Usage:   "Password for NATS cluster route authentication",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_CLUSTER_PASSWORD"},
	},
	&cli.StringFlag{
		Name:    "nats-cluster-tls-ca",
		Usage:   "CA certificate file for NATS cluster route TLS",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_CLUSTER_TLS_CA"},
	},
	&cli.StringFlag{
		Name:    "nats-cluster-tls-cert",
		Usage:   "Client certificate file for NATS cluster route TLS",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_CLUSTER_TLS_CERT"},
	},
	&cli.StringFlag{
		Name:    "nats-cluster-tls-key",
		Usage:   "Client key file for NATS cluster route TLS",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_CLUSTER_TLS_KEY"},
	},
	&cli.BoolFlag{
		Name:    "nats-disable-cluster",
		Usage:   "Disable the NATS cluster listener and routes (single-node)",
		EnvVars: []string{"GOHOOKBRIDGE_NATS_DISABLE_CLUSTER"},
	},
	&cli.IntFlag{
		Name:    "sse-queue-depth",
		Usage:   "Per-subscriber SSE queue depth",
		Value:   100,
		EnvVars: []string{"GOHOOKBRIDGE_SSE_QUEUE_DEPTH"},
	},
	&cli.IntFlag{
		Name:    "sse-queue-bytes",
		Usage:   "Per-subscriber SSE queue byte budget",
		Value:   4194304,
		EnvVars: []string{"GOHOOKBRIDGE_SSE_QUEUE_BYTES"},
	},
	&cli.IntFlag{
		Name:    "max-sse-connections",
		Usage:   "Maximum concurrent SSE connections",
		Value:   1000,
		EnvVars: []string{"GOHOOKBRIDGE_MAX_SSE_CONNECTIONS"},
	},
	&cli.StringFlag{
		Name:    "at-rest-key-file",
		Usage:   "Path to the at-rest encryption key file (JSON). Required in production.",
		EnvVars: []string{"GOHOOKBRIDGE_AT_REST_KEY_FILE"},
	},
	&cli.DurationFlag{
		Name:    "exec-timeout",
		Usage:   "Timeout for client exec commands",
		Value:   30 * time.Second,
		EnvVars: []string{"GOHOOKBRIDGE_EXEC_TIMEOUT"},
	},
	&cli.BoolFlag{
		Name:  "dev-admin",
		Usage: "Auto-create an admin user on first boot when no users exist (development only). Password is written to raft-data/admin-password.txt.",
	},
	&cli.StringFlag{
		Name:  "dev-admin-password",
		Usage: "Password for the dev admin user. If empty, a random password is generated.",
	},
}
