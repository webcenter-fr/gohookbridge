# Security

## Security Model and Trust Boundaries

gohookbridge is a **relay**, not a firewall. It forwards webhook payloads from a public ingress point to clients running in private networks — it does not inspect, filter, or sanitize payload content beyond the controls described in this document.

```text
internet → [gohookbridge server] → [/login] → [API /admin]
                                    ↓
                              [Raft cluster] → [BoltDB]
                                    ↓
                         SSE stream → [gohookbridge client] → local service
```

**What gohookbridge can protect:**

- Webhook authenticity (signature validation, IP allowlisting)
- Payload confidentiality on the relay stream (end-to-end encryption)
- Server availability (payload size and channel ID length limits)
- **API and admin access via RBAC/ACL (session authentication + permission model)**
- **Raft-cluster-stored configuration (no live flag/env-var re-reading)**

**What gohookbridge does not handle by itself:**

- TLS for the server — terminate TLS at a reverse proxy (nginx, Caddy, etc.)
- Sanitization of payload content delivered to local services

---

## Threat Model

| Threat | Relevant controls |
|---|---|---|
| Forged or tampered webhooks from untrusted senders | Signature validation, IP allowlisting |
| Eavesdropping on the SSE relay stream | End-to-end encryption |
| Unauthorized replay injection | Per-project or global replay token via Raft config |
| Payload-based resource exhaustion (DoS) | Per-project or global max_body_size, channel ID length limit |
| Command injection via exec scripts | `--exec` hardening, signature validation, IP allowlisting |
| Unauthorized access to protected channels | Encrypted channels with public-key authentication |
| Unauthorized admin/API access | RBAC ACL + session authentication (HMAC-signed cookies) |
| Session cookie hijacking | Secure/HttpOnly cookie + HMAC-SHA256 signed tokens with 24h expiry |
| Raft log tampering | Raft consensus protocol + BoltDB integrity |
| Unauthorized config mutations | RBAC permission checks (global:write, users:write, rbac:write, project:write) |
| NATS cluster eavesdropping / unauthorized connection | Firewall NATS cluster port (`6222`) to peer nodes only; use secure overlay network |
| NATS ring buffer memory exhaustion | Configure `--nats-buffer-size` and `--nats-buffer-ttl` to limit memory consumption |
| Brute force / credential stuffing across endpoints | IP ban system (automatic banning after N unique credential failures) |
| DoS via excessive requests from single IP | IP rate limiting (configurable requests per time window per IP) |

---

## Recommended Baseline

If you do nothing else, apply these controls before deploying gohookbridge in production, ordered by impact:

- [ ] Run gohookbridge server behind TLS (nginx, Caddy, or similar)
- [ ] Configure projects via Admin UI or `bootstrap.yaml` with webhook signatures and allowed IPs
- [ ] Set `max_body_size` globally or per-project via `bootstrap.yaml` or Admin UI
- [ ] Create an admin user in `bootstrap.yaml` on first boot
- [ ] Set `session_secret` in `bootstrap.yaml` global config
- [ ] Run as a non-root user with minimal filesystem permissions
- [ ] Enable encrypted channels for sensitive payloads per-project
- [ ] Set replay tokens per-project or globally via `bootstrap.yaml` or Admin UI
- [ ] Configure CORS origin globally via `bootstrap.yaml` or Admin UI
- [ ] If using `--exec`, validate and sanitize all payload fields in scripts before passing them to shell commands
- [ ] Enable IP rate limiting via Admin UI (`rate_limit_enabled: true`) to prevent DoS from single IPs
- [ ] Enable IP ban system via Admin UI (`ban_enabled: true`) to automatically block brute force attempts

---

## Protecting the Webhook Intake

IP allowlisting and signature validation are complementary controls. Use both where possible: IP restrictions are coarse-grained (network-level, easy to configure) and signatures are fine-grained (cryptographic, provider-verified). An attacker who spoofs a source IP still fails signature validation; an attacker who obtains a signature secret but sends from a blocked IP is still rejected.

### Restricting Webhook Sources by IP

If you know which IP ranges your webhooks will come from, restrict them with `allowed_ips` configured per-project or globally via `bootstrap.yaml` or Admin UI. Requests from other IPs receive a 403 and are logged. The restriction applies only to POST requests — the web UI remains open.

Set `behind_reverse_proxy: true` in global config (via `bootstrap.yaml` or Admin UI) when gohookbridge sits behind a reverse proxy. **Only enable `behind_reverse_proxy` when gohookbridge is reachable exclusively through a trusted proxy that overwrites the forwarded headers** (see the warning under [Behind a Reverse Proxy Safely](#behind-a-reverse-proxy-safely) below). If gohookbridge is directly reachable, leave `behind_reverse_proxy` off so the allowlist is enforced against the real connection address.

> **Legacy CLI note:** The examples below use the deprecated `--trust-proxy` flag and `--allowed-ips` flag for historical context. Configuration is now managed via `bootstrap.yaml` or Admin UI. Use `behind_reverse_proxy: true` in global config instead of `--trust-proxy`, and set `allowed_ips` per-channel or in global defaults instead of `--allowed-ips`.

```yaml
# bootstrap.yaml — IP restriction example (behind a reverse proxy)
global:
  server:
    behind_reverse_proxy: true
  defaults:
    allowed_ips:
      - 192.30.252.0/22    # GitHub
      - 185.199.108.0/22
      - 140.82.112.0/20
      # - 35.231.145.151   # GitLab.com
      # - 34.74.90.64
      # - 34.74.226.93
      # - 34.199.54.113    # Bitbucket Cloud
      # - 34.232.119.183
      # - 34.236.25.177
      # - 35.171.175.212
```

Set `behind_reverse_proxy: true` in global config when gohookbridge sits behind a reverse proxy so that `X-Forwarded-For` / `X-Real-IP` headers are used for the client IP. Both IPv4 and IPv6 addresses and CIDR ranges are supported. Allowed IPs can be set via `bootstrap.yaml` or Admin UI in the `allowed_ips` field per-channel or in global defaults.

Official IP range docs: [GitHub](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/about-githubs-ip-addresses) · [GitLab.com](https://docs.gitlab.com/ee/user/gitlab_com/index.html#ipv4-addresses) · [Bitbucket Cloud](https://support.atlassian.com/bitbucket-cloud/docs/what-are-the-bitbucket-cloud-ip-addresses-i-should-use-to-configure-my-corporate-firewall/)

### Behind a Reverse Proxy Safely

When `behind_reverse_proxy: true` is set in global config (via `bootstrap.yaml` or Admin UI), gohookbridge derives the client IP from the `X-Forwarded-For` (first value) and `X-Real-IP` request headers instead of the network connection's source address. These headers are trivially set by any HTTP client.

> **Warning:** `behind_reverse_proxy` makes `allowed_ips` only as trustworthy as whatever sets those headers. If gohookbridge is reachable directly (not solely through your proxy), an attacker can send `X-Forwarded-For: <an-allowed-ip>` and bypass the allowlist entirely. The same spoofing also forges the client IP shown in logs.

Only enable `behind_reverse_proxy` when **both** of these hold:

- **gohookbridge is not directly reachable.** Bind it to `localhost` (the default) or an internal interface, or firewall the listening port so the reverse proxy is the only path to it. Do not expose the gohookbridge port to the public internet while `behind_reverse_proxy` is on.
- **The proxy overwrites the forwarded headers.** Configure your proxy to *replace* `X-Forwarded-For` / `X-Real-IP` with the real connection address rather than appending to or passing through client-supplied values. A proxy that appends (so a client-controlled value ends up first) is unsafe, because gohookbridge trusts the first `X-Forwarded-For` entry.

If you cannot guarantee both conditions, leave `behind_reverse_proxy` off. Without it, gohookbridge uses the connection's source address, which cannot be spoofed by the client — though behind a proxy that means every request appears to come from the proxy, so `allowed_ips` should then contain the proxy's address (or you should enforce source IPs at the proxy/firewall instead). Pair IP allowlisting with webhook signature validation so a spoofed or proxy-originated request still fails cryptographic validation.

### Validating Webhook Signatures

Signature validation ensures that incoming webhooks are genuinely from your provider and haven't been tampered with. Enable it by configuring `webhook_signatures` per-project or globally via `bootstrap.yaml` or Admin UI.

gohookbridge automatically detects the provider from the request headers and validates accordingly:

| Provider | Header validated |
|---|---|
| GitHub | `X-Hub-Signature-256` (HMAC-SHA256) |
| GitLab | `X-Gitlab-Token` (constant-time comparison) |
| Bitbucket Cloud/Server | `X-Hub-Signature` (HMAC-SHA256) |
| Gitea / Forgejo | `X-Gitea-Signature` (HMAC-SHA256) |

Requests with a missing or invalid signature are rejected with HTTP 401. When multiple secrets are configured, each is tried in turn — useful when migrating secrets or receiving webhooks from multiple sources. The overhead is negligible (~2 μs per request).

Secrets can also be migrated from the deprecated `GOSMEE_WEBHOOK_SIGNATURE` environment variable (comma-separated) with `gohookbridge server migrate-config`; setting it directly on the server now fails fast with migration instructions.

---

## Protecting the Replay Endpoint

The `/replay/{channel}` endpoint re-sends a captured event to all SSE subscribers on that channel. This is useful for debugging and incident replay, but it is also a write path into your relay stream.

Without authentication, anyone who can reach the server can POST to `/replay/{channel}` and inject payloads into any known channel.

Set `replay_token` per-project or globally via `bootstrap.yaml` (or Admin UI) to require bearer-token authentication.

When set, replay requests must include:

```text
Authorization: Bearer <token>
```

Missing or incorrect tokens are rejected with HTTP 401.

The web UI Replay button will prompt you to enter the token when you first attempt to replay an event. The token is stored in your browser's sessionStorage for convenience during the session.

If no replay token is configured for the project or globally, the replay endpoint remains open for backward compatibility.

---

## Protecting the Relay Stream

Once a webhook passes ingress checks (IP allowlisting, signature validation), it travels over the SSE stream to the client. End-to-end encryption protects this leg of the relay from eavesdropping, even if the SSE connection itself is unencrypted.

TLS for the connection is a complement, not a substitute — enable it at your reverse proxy to protect the transport layer.

### How End-to-End Encryption Works

gohookbridge uses **NaCl `box`** (Curve25519 + XSalsa20-Poly1305). For each SSE message on a protected channel, the server generates a fresh ephemeral Curve25519 keypair and a random 24-byte nonce, then seals the payload with `box.Seal` addressed to the recipient's public key. This gives per-message forward secrecy: even if a key is later compromised, past messages cannot be decrypted. The server never has access to plaintext after encryption.

The wire format is a JSON envelope:

```json
{
  "encrypted": true,
  "version": 1,
  "epk": "<base64 ephemeral public key>",
  "nonce": "<base64 24-byte nonce>",
  "ciphertext": "<base64 ciphertext>"
}
```

On receipt, the client calls `box.Open` with its static private key and the ephemeral public key to recover the original payload.

### Setting Up a Client Keypair

Generate a keypair once and store it locally:

```shell
gohookbridge keygen --key-file ~/.config/gohookbridge/key.json
```

This writes a `0600`-mode JSON file and prints the public key to stdout in base64 URL-safe format — paste that value into the server's channels config. Then pass the key file when starting the client:

```shell
gohookbridge client --encryption-key-file ~/.config/gohookbridge/key.json <server-url> <local-url>
```

Keep the key file private. Anyone with the private key can decrypt messages addressed to that keypair.

### Configuring the Server

Configure protected channels per-project via `bootstrap.yaml` or Admin UI by setting `encryption_enabled: true` and `encryption_public_keys` on the project.

When a subscriber connects to a protected channel, the server checks their public key against the list. Unauthorized clients get a generic not-found response — no information about the channel is leaked. Channels not listed in the config remain normal plaintext channels.

### What Is and Isn't Encrypted

Encryption covers the **server-to-client SSE leg only**. Incoming webhook POST bodies arrive at the server in plaintext, as does all web UI traffic.

| Encrypted | Not encrypted |
|---|---|
| SSE payload delivery to authorized clients | Incoming webhook POST bodies |
| | Unlisted (plaintext) channels |
| | Web UI and `/new` endpoint |
| | TLS transport (use a reverse proxy) |

Encryption requires gohookbridge's own server — smee.io is not supported.

### Restricting SSE Cross-Origin Access

The SSE endpoint (`/events/{channel}`) sets `Access-Control-Allow-Origin`. By default, it is `*`.

That default means any website that knows a channel ID can open an `EventSource` connection and receive all payloads for that channel.

Configure `cors_origin` in global config via `bootstrap.yaml` or Admin UI to control this header:

```yaml
# bootstrap.yaml
global:
  server:
    cors_origin: "https://dashboard.example.com"
```

To omit the header entirely (same-origin browser access only), set `cors_origin: ""`.

The default `*` preserves backward compatibility for existing deployments.

---

## Resource Protection

These controls protect server availability against large or malformed payloads.

### Payload Size Limits

gohookbridge enforces a 25 MB limit on incoming webhook bodies by default, matching GitHub's maximum. Raise or lower it by setting `max_body_size` per-project or globally via `bootstrap.yaml` or Admin UI (in bytes):

```yaml
# bootstrap.yaml
global:
  server:
    max_body_size: 10485760  # 10 MB
```

On the client side, the SSE receive buffer defaults to 1 MB. If you're forwarding large payloads, increase it to match:

```shell
gohookbridge client --sse-buffer-size 5242880 <SMEE_URL> <TARGET_URL>  # 5 MB
```

Raising these limits increases memory consumption proportionally. A server with a very high `--max-body-size` is also a more attractive DoS target. If you run gohookbridge in Kubernetes, update the memory `requests` and `limits` in your deployment manifests when you change these values, or Pods may be OOMKilled under load.

### Channel ID Length Limit

Channel names are capped at 64 characters across all endpoints. This guards against resource exhaustion from pathologically long names — no configuration is needed.

---

## Safe Command Execution

The `--exec` flag runs a shell command for each incoming webhook, with the payload written to `$GOHOOKBRIDGE_PAYLOAD_FILE` and headers to `$GOHOOKBRIDGE_HEADERS_FILE`. If you've already enabled signature validation and IP allowlisting, the scripts are much safer — but the payload content itself is still untrusted until your script validates it.

**The risk:** if your server accepts webhooks from untrusted sources and your exec script passes payload fields directly to shell commands (e.g. `$(jq -r .field)`), an attacker can craft a payload that executes arbitrary code.

**Mitigations:**

- Use `--webhook-signature` to verify that webhooks are from a trusted provider before they reach your script.
- Use `--allowed-ips` to restrict which hosts can send webhooks at all.
- In your scripts, treat all payload values as untrusted input — validate and sanitize before passing to any shell command.
- Use `--exec-on-events` to limit execution to specific event types, reducing attack surface.

---

## Operational Security

### Rotating Webhook Secrets

Webhook secrets are stored in the Raft store (per-project or globally). Rotate them via the Admin UI or the Admin API at `/api/projects/{id}` — no restart needed. To rotate a secret, update the project's `webhook_signatures` with the new secret alongside the old one, then remove the old secret once all clients have migrated.

### Rotating Encryption Keys

Generate a new keypair with `gohookbridge keygen`, add the new public key to the project's `encryption_public_keys` in the Admin UI or API, and redistribute the new key file to clients out-of-band. Once all clients have switched to the new keypair, remove the old public key. There is no built-in key rotation — this process is manual.

### What to Monitor in Server Logs

- **HTTP 403** from POST requests — IP allowlist rejections. A spike may indicate a scan or a misconfigured provider IP range.
- **HTTP 401** from POST requests — signature validation failures. Could indicate a misconfigured secret, a replay attempt, or an active forgery attempt.
- **Large payload rejections** — repeated hits against `--max-body-size` may indicate a DoS attempt.

### Kubernetes Considerations

When changing `--max-body-size` or `--sse-buffer-size`, update the memory `requests` and `limits` in your deployment manifests proportionally. Pods that exceed their memory limit are OOMKilled without warning.

## IP Rate Limiting

Rate limiting restricts the number of HTTP requests a single IP address can make within a configurable time window. When the limit is exceeded, the server returns HTTP 429 (Too Many Requests).

Both rate limiting and IP banning are **disabled by default** (opt-in) to avoid breaking existing deployments.

### Configuration

Configure via Admin UI (Global Config → Rate Limiting) or `bootstrap.yaml`:

```yaml
global:
  server:
    rate_limit_enabled: true
    rate_limit_requests: 100        # max requests per window
    rate_limit_window_seconds: 60   # 1-minute sliding window
```

### Architecture

- **In-memory only** — Rate limit state is per-node, not shared across Raft cluster. This avoids Raft write overhead on every request and keeps the feature simple.
- **Sliding window** — Each IP's request timestamps are tracked in a sorted list. Expired entries are pruned on each check. Under typical load, memory usage is negligible (~100 entries × ~24 bytes = ~2.4KB per active IP).
- **Proxy-aware** — Uses the existing `getRealIP()` function with the `behind_reverse_proxy` setting to resolve the client's real IP.

---

## IP Ban System (Brute Force Detection)

The IP ban system automatically detects and blocks IP addresses that attempt to authenticate with **multiple different credentials** — a strong signal of brute force or credential stuffing attacks. IPs using the **same** failing credential repeatedly are treated as misconfiguration (wrong password, expired token, outdated webhook secret) and **never trigger a ban**.

### How It Works

1. Each authentication failure logs the IP and a **SHA-256 hash** of the credential type + value (never stores raw credentials).
2. Credential fingerprints are **deduplicated per IP** — an IP failing 100 times with the same password only generates **one unique fingerprint**. Login fingerprints normalize the username (lowercased and trimmed) before hashing so case/whitespace variants of the same account are not counted as distinct credentials.
3. If the count of **unique fingerprints** from one IP within the observation window reaches the threshold, the IP is banned.
4. Banned IPs receive HTTP 403 for all requests during the ban duration.

### Credential Fingerprinting Points

| Failure Type | Fingerprint Formula |
|---|---|
| Invalid login (username/password) | `SHA-256("login:" + lower(trim(username)))` |
| Invalid channel access token | `SHA-256("token:" + token)` |
| Invalid webhook signature | `SHA-256("signature:" + channel + ":" + signatureValue)` |

### Configuration

Configure via Admin UI (Global Config → IP Ban) or `bootstrap.yaml`:

```yaml
global:
  server:
    ban_enabled: true
    ban_max_unique_failures: 5      # unique credentials before ban
    ban_window_seconds: 300         # 5-minute observation window
    ban_duration_seconds: 3600      # 1-hour ban
```

### Examples

| Scenario | Result |
|---|---|
| IP sends 100 requests with same wrong password | Logged as errors, **no ban** |
| IP sends requests with 5 different usernames | Ban triggered (5 unique fingerprints) |
| IP sends requests with 5 different access tokens | Ban triggered |
| IP sends requests with same expired token repeatedly | **No ban** (1 unique fingerprint) |
| Mix: 2 different usernames + 3 different tokens | Ban triggered (5 unique fingerprints) |

### Managing Bans

Administrators can view and manually unban IPs via the Admin UI (Banned IPs page) or the Admin API:

- `GET /api/bans` — list all currently banned IPs (requires `global:read`)
- `DELETE /api/bans/{ip}` — unban an IP (requires `global:write`)

### Architecture

- **In-memory only** — Ban state is per-node, not shared across Raft cluster. Bans are transient by nature. This avoids Raft write overhead on every authentication failure.
- **No credential storage** — Only SHA-256 hashes of credentials are stored, never raw passwords, tokens, or secrets.
- **Proxy-aware** — Uses the existing `getRealIP()` function with the `behind_reverse_proxy` setting.

### Misconfiguration vs Attack Detection

The ban system distinguishes between misconfiguration and attacks by counting **unique** credential fingerprints per IP:

- **Same credential failing repeatedly** = misconfiguration. The user has a wrong password, an expired token, or the webhook secret is outdated. These failures are logged as errors but never count toward a ban.
- **Different credentials failing** = attack. The IP is trying different username/password combinations, different access tokens, or different webhook signatures. This triggers a ban when the unique count reaches the threshold.

This means an honest user who forgot their password and tries it 50 times will not be banned. An attacker who uses a list of 5 stolen credentials will be banned.

---

## Authentication and RBAC (ACL)

### Internal User Authentication

Users authenticate with username and password on the `/login` page. Passwords are stored as bcrypt hashes in the Raft store. Session tokens are HMAC-SHA256 signed cookies with 24-hour expiry, marked `HttpOnly` and `SameSite=Lax`; the `Secure` attribute is set when the deployment is served over TLS (see [Session Management](#session-management)).

### OIDC Authentication

OIDC providers can be configured via the Admin API. After successful OIDC login, users are matched to internal user records by OIDC subject claims.

For Helm deployments, OIDC client secrets are supplied via a Kubernetes Secret
reference (`client_secret_ref` name + key) and resolved by the server at first
boot; they are never inline in chart values. The chart grants the server
ServiceAccount `get` on the referenced Secret names only. Inline
`client_secret` remains supported in a direct `bootstrap.yaml` (non-Helm) and
via the Admin OIDC API, where the secret is stored in Raft.

OIDC login uses the authorization code flow with a state parameter (open-redirect protection) and a nonce. When the token endpoint returns an ID token, it is
cryptographically verified with `coreos/go-oidc`:

- signature verified against the provider's JWKS,
- `iss`, `aud` and `exp` claims validated,
- the `nonce` claim must match the nonce stored in the login nonce cookie.

A nonce mismatch or an unverifiable ID token is a hard reject (HTTP 400) — there is **no silent downgrade** to userinfo. The userinfo fallback is used only when the provider returns no ID token at all. Providers that return an ID token must produce a verifiable one; operators using providers without a JWKS endpoint must disable that provider.

### RBAC Model

There are three default roles:

| Role | Permissions |
|---|---|
| `admin` | `*` (wildcard — all permissions) |
| `project_admin` | `project:write`, `project:read` |
| `project_viewer` | `project:read` |

Custom roles can be created via the Admin API. Permission names follow the pattern: `global:read`, `global:write`, `users:read`, `users:write`, `rbac:read`, `rbac:write`, `project:read`, `project:write`, `project:view`.

Users can be scoped to specific projects. A user with the `*` (admin) role and project scope `["*"]` has universal access.

### Session Management

- HMAC-SHA256 signed cookies prevent forgery
- 24-hour session expiry
- `HttpOnly` / `SameSite=Lax` cookie attributes; the `Secure` attribute reflects the effective deployment (TLS certs, auto-cert, or an https public URL) so plain-HTTP development deployments keep working
- The session signing key is derived from `session_secret` with HKDF-SHA256 (domain-separated info string) — never the raw secret
- `session_secret` must be at least 32 characters: enforced at bootstrap (fatal for new deployments), with a startup warning only for pre-existing weaker secrets
- Session secret is stored in the Raft global config; configure via `bootstrap.yaml` or generate automatically on first leader boot
- `PUT /global` rejects client-sent `session_secret` values and never echoes the stored secret

> **Upgrade note:** upgrading from a version that derived the signing key with plain SHA-256 to this HKDF-based derivation changes the derived key. All sessions issued before the upgrade are invalidated once (sessions expire after 24h, so the impact is bounded to at most one re-login).

## Bootstrap Configuration Security

The `bootstrap.yaml` file is read once on first boot (when the Raft FSM is empty):

```yaml
global:
  server:
    session_secret: "your-32-byte-hex-secret"
    cors_origin: "https://dashboard.example.com"
    max_body_size: 26214400
    behind_reverse_proxy: true
  defaults:
    webhook_signatures: ["global-webhook-secret"]
    allowed_ips: ["192.30.252.0/22"]
    replay_token: "global-replay-token"
users:
  - username: admin
    password: "your-strong-password"
    roles: ["admin"]
    projects: ["*"]
projects:
  - id: my-project
    name: My Project
    webhook_signatures: ["project-specific-secret"]
    allowed_ips: ["10.0.0.0/8"]
```

- Bootstrap file is read once, never again after initial boot
- File should have permissions `0600` when it contains passwords/secrets
- Session secret and OIDC client secrets should be pre-configured in bootstrap
- Delete or archive the bootstrap file after initial cluster setup

The optional `auth` block configures the auth providers. The effective auth
configuration must have **at least one provider**: internal auth enabled, or at
least one OIDC provider. A bootstrap config that disables internal auth
(`auth.internal.enabled: false`) with zero OIDC providers is rejected at
bootstrap, at server startup, and by the runtime API (HTTP 400). The Helm chart
also fails the render for the same condition.

## Raft Cluster Security

Multi-node Raft now defaults to **mTLS** (`--raft-tls-enabled`): the internal
CA is minted by ordinal 0 and shared through a Kubernetes Secret, and every
node presents a leaf certificate signed by that CA. The Helm chart enables
this by default and grants the server ServiceAccount `create`/`get` on
Secrets.

- Enable `--raft-tls-enabled` on every node. Without it, Raft traffic
  (password hashes, the session secret, and encryption keys) is sent in
  cleartext (CWE-319/311) — a `WARN` is logged for multi-node cleartext.
- Run Raft transport on private network interfaces only
- Firewall the Raft port (`--raft-bind-addr`) to cluster nodes only
- The Raft data directory (`--raft-dir`) contains all configuration including secrets — protect with filesystem permissions (`0700`)
- In multi-node clusters, always set the full StatefulSet discovery tuple (`--raft-statefulset-name` / `--raft-headless-service` / `--raft-namespace`); live `spec.replicas` is authoritative. Static `--raft-peers` is only for non-StatefulSet deployments and is rejected together with StatefulSet discovery.
- The CA Secret (`--raft-tls-ca-secret`) contains the internal CA private key — restrict access with RBAC and do not export it
- Managed dual-trust migration is held by `--raft-tls-keyring-rotation-gate` (`off` default). `staged`/`active-dual`/`prune` only withhold a transition; they never bypass the local/remote installation gate. The gate is a StatefulSet argument, so changing it requires a rollout. Never force a phase by editing the managed Secret, keyring JSON, or digest. See [docs/raft-operations.md](docs/raft-operations.md).
- The migration KEK is not rotated. The new managed CA private key is sealed in `keyring.json`; from ACTIVE_DUAL onward the managed Secret also publishes the active CA key. Protect KEK and managed Secret backups as key material even when an early STAGED copy shows an empty `ca.key`.
- The adopted migration cluster ID is `sha256(legacy-ca.pem)[:32]` (lowercase hex), reproducible from the public legacy CA so it can be re-derived and audited. Never replace it with a random UUID.
- Prune is the point of no return for ordinary old-leaf rollback: before it, roll back only to the same go-raft v1.1.2-based build with dual trust retained; after it, roll forward on the managed CA or restore consistent pre-prune PVC/FSM snapshots plus the matching Secret/KEK.
- Managed dead-server reaping never removes a desired member and never acts on an unavailable/unknown desired read. The no-contact threshold is `--raft-desired-peer-reap-after` (0 = `2 × termination_grace_period`); values below `2 ×` grace are rejected, so a recent watch/API hiccup cannot shorten the safety window.

## NATS Cluster Security

NATS inter-node cluster routes use TCP (not TLS in the current implementation).

- The NATS client port (`--nats-port`, default `4222`) binds to `127.0.0.1` and is for in-process use only — do not expose it externally.
- The NATS cluster port (`--nats-cluster-port`, default `6222`) binds to `0.0.0.0` for inter-node communication. Firewall this port to cluster peers only.
- NATS cluster routes are unencrypted. In production HA deployments, use a secure overlay network (VPC, VXLAN, WireGuard) or configure NATS TLS.
- The NATS ring buffer is in-memory only — no persistence. Upon node restart, the buffer starts empty.
- Protected channels with end-to-end encryption are not supported when NATS mode is enabled.

## Setup Mode

On first boot with no users, gohookbridge enters a **5-minute setup window** during which the Admin API is accessible without authentication. This allows the initial admin user to be created (either via `bootstrap.yaml` or the first API call). After the setup window expires, all API requests require a valid session.

The operational endpoints `/api/send/{channel}`, `/api/channels/{channel}/events/{eventId}/replay` (channel write permission) and `/api/channels/{channel}/generate-encryption-key` (admin permission) are **never** reachable without an authenticated session — including in setup mode, where no session can exist yet. The login bootstrap endpoints (`/api/auth/*` and the OIDC login/callback routes) remain unauthenticated so the initial admin can always be created.

To re-enter setup mode, stop the server, delete the Raft data directory, and restart.

---

## Reporting Vulnerabilities

Please report security issues by opening a [GitHub issue](https://github.com/webcenter-fr/gohookbridge/issues). For sensitive disclosures, use GitHub's private vulnerability reporting feature on the Security tab. RBAC permission bypass bugs (such as context key type mismatches) are considered critical severity.

---

## Security remediation (2026-10-12): F01–F36

This section documents the controls added by the `fix/security-audit-remediation`
change set. It supersedes any conflicting statement above.

### Authorization and identity (F01, F02, F03, F34, F35)

- Authorization is **principal-based**: `RequireAuth` resolves the signed
  session to a stored user and stores it in the request context. Handlers never
  authorize on a display-only username.
- OIDC identity is bound to the exact `(provider, issuer, subject)` triple via
  `User.ExternalIdentities`. Email and legacy `oidc_subjects` are **never** used
  for authorization; there is no auto-linking. `email_verified: false` is
  rejected.
- Every admin route carries a per-operation permission gate and the channel ID
  is established (`channelCtx`) **before** any auth gate, closing the
  read→write and cross-channel object-access bypasses.
- Grant policy (`CanAssignRoles`): a role granting `*` requires the actor to
  hold `*`; every other requested role requires the actor to hold all of its
  permissions; a less-privileged user cannot reset a more-privileged user's
  password or self-promote. Denials return `403 forbidden: insufficient
  privileges`.
- The FSM returns mutation errors through Raft `Apply` (so `ErrAlreadyExists`
  survives) and multi-record writes are applied in a single Bolt transaction.

### Configuration and secret handling (F08, F09)

- Update endpoints use pointer-semantics DTOs: a missing field is preserved, an
  explicit zero clears it. Identity/provenance/token/mode fields are never read
  from the body.
- Read endpoints return safe projections (only `webhook_secret_configured` /
  `encryption_key_configured` booleans); secrets and token hashes are never
  emitted. One-time plaintext is returned only by the dedicated
  generate-secret / access-token / encryption-key endpoints.
- Policy reads are fail-closed: a missing/unreadable configuration is an error,
  not a silent default. `require_known_channels` turns unknown channels into
  404 and a missing signature secret into 503.

### Cryptography (F32)

- Server-side AES-256-GCM binds the channel as AAD
  (`gohookbridge.channel.<id>`); NaCl envelopes are version 2 and seal
  `context || 0x00 || plaintext`. Version 1 (context-free) envelopes remain
  accepted during the compatibility window and are deprecated.
- Forward secrecy note: NaCl `box` provides **no** forward secrecy — an
  ephemeral sender key protects the message, but compromise of the recipient
  static private key decrypts all past messages. Treat the client private key
  accordingly.
- At-rest encryption (F27): sensitive Raft-stored fields are sealed with
  AES-256-GCM under a KEK (`--at-rest-key-file`, mounted from
  `encryption.kek.existingSecret`); `migrate-at-rest` seals legacy plaintext and
  `rotate-at-rest-key` re-seals under a new primary key while retaining old keys
  for decryption. KMS/etcd-level encryption remains an operator/cloud item.

### Network and peer trust (F05, F06, F07, F13, F14, F18, F28)

- The chart renders a release-scoped `NetworkPolicy` (default-deny + explicit
  allow rules) when `networkPolicy.enabled=true`.
- Internal ingress is fail-closed: `server.ingress.private=true` requires an
  internal load balancer or a non-empty source allowlist, otherwise the render
  fails. `scripts/verify-ingress.sh` proves the public edge exposes only
  health/`POST /{channel}`.
- NATS cluster routes support TLS + username/password auth and can be disabled
  for single-node (`--nats-disable-cluster`).
- Leader forwarding uses mutual TLS (client cert + CA pool via `go-raft/transport`
  `FileWatcher` + `DynamicTLSProvider`); inbound `X-Gohookbridge-Leader-Forwarded`
  markers are stripped.
- Multi-node StatefulSets use a **managed in-band CA/keyring** by default
  (`mode=in-band`; new installs are self-signed, existing upgrades migrate
  through SharedCA). The managed bootstrap provider must create the Raft Secret
  on first bootstrap. Kubernetes RBAC cannot name-scope `create`, so the server
  ServiceAccount has namespace-scoped Secret `create` plus `get`/`update`
  restricted to `<fullname>-server-raft-keyring`; this is **not** a name-scoped
  create grant. By default `server.raft.secretCreateGuard.enabled=true`
  installs a per-release ValidatingAdmissionPolicy and binding. Only that
  ServiceAccount may create the exact expected Secret in the release namespace,
  with either upstream's absent labels or the exact chart labels; all other
  Secret creates by that account are denied and audited. There is no Secret
  `delete`, `list`, or wildcard verb. Deploying without the guard is not
  production-supported, and deleting/bypassing it reopens namespace-wide
  creation. See `docs/raft-operations.md` for the required API/capability check
  and audit alert.
  The CA private key and keyring are stored in that Secret; keyring private
  material is sealed with the shared at-rest KEK, and diagnostics/logs never
  expose Secret contents, PEM bodies, tokens, or keyring JSON. Manual
  pre-provisioned certificates remain a compatibility mode
  (`mode=manual`, `pkiMode=shared-ca`, `keyringRotation=false`); its node/CA
  Secrets are read-only. See `docs/raft-operations.md` for migration,
  rollback, and recovery boundaries.
- **Residual risk.** The server ServiceAccount retains namespace-wide Secret
  `create`, so deletion, bypass, or explicit disabling of the admission guard
  reopens arbitrary Secret creation in that namespace.
- Forwarded headers are honored only from configured `trusted_proxy_cidrs`,
  walking `X-Forwarded-For` right-to-left.
- All workloads run non-root with `allowPrivilegeEscalation:false`,
  `readOnlyRootFilesystem:true`, all capabilities dropped, and
  `seccompProfile: RuntimeDefault`.

### Certificate Renewal & Rotation Lifecycle

- **Safety margin / warning window.** Leaves are re-issued when their remaining
  TTL drops below the `7d` safety margin (`pki.DefaultSafetyMargin`). The
  `FileWatcher` logs `WARN "tls file watcher: certificate expires soon"` on every
  poll tick once `time.Until(NotAfter) < 7d`.
- **Managed CA/keyring (`--raft-tls-ca-secret`, in-band mode).** The
  `SecretBootstrapProvider` owns the CA and keyring; rotation is
  STAGED→ACTIVE_DUAL→prune and the provider publishes recovery bundles after
  commit. Single-node local development keeps the goca auto-CA path. At
  runtime `keyring.PhasedRotator` performs a Vault-style two-phase rotation of
  the active `shared-ca` and node leaf every `24h`; the CA private key is sealed
  in Raft via `storage.AESGCMKeeper`. A long-running pod therefore never expires.
- **Multi-node manual certs (F14).** In-band keyring rotation is disabled
  (`KeyringRotationEnabled=false`) so operator-mounted certs are never
  clobbered. `transport.FileWatcher` (`5s` poll) validates and hot-swaps
  replaced PEM files across Raft, NATS, leader forwarding, and internal HTTPS,
  rejecting corrupt/expired replacements while keeping the last good
  certificate. Operators rotate with the offline CA and
  `scripts/rotate-raft-certs.sh` (dual-trust `newCA || oldCA` bundle, then roll
  out new leaves and strip `oldCA`). Kubernetes `subPathExpr` Secret mounts are
  not updated in place by kubelet, so step 2 of the script
  (`kubectl rollout restart statefulset/<name>-server`) is required before
  expiry.

### Sessions, throttling, budgets (F11, F12, F19, F21, F24, F25, F26)

- Sessions carry a `sid` and `auth_epoch`; deleting a user, resetting a
  password, or changing roles bumps the epoch and revokes outstanding sessions.
- Per-account login throttling is always on (429 after a configurable number of
  failures) and keyed by a SHA-256 fingerprint.
- The in-memory ring buffer is bounded by entry count **and** bytes; per-entry
  channel TTLs are enforced without the previous interleaving early-break.
- Exec commands are bounded by `--exec-timeout` (default 30s) and 1 MiB of
  captured stdout/stderr; replay templates shell-quote URLs.
- The SSE event list is capped (500) in the browser; logout disconnects the
  stream and clears buffered events.
- Publish returns truthful errors (502/503) instead of an unconditional 202.
- OIDC HTTP calls are bounded (10s timeout, 5s response-header, 1 MiB body cap,
  no cross-origin redirects); issuers must be https (loopback/dev excepted) and
  may be restricted with `allowed_endpoints`.

### Supply chain and artifacts (F04, F15, F16, F17, F23, F27, F29, F30, F31, F33)

- `helm package` excludes secrets/local values/docs via `.helmignore`;
  `.dockerignore`/`.gitignore` exclude local-only configuration.
- Bootstrap passwords are hashed before replication; the Raft log and snapshots
  contain only bcrypt hashes.
- Browser responses carry `X-Frame-Options: DENY`, `nosniff`, `no-referrer`,
  a `frame-ancestors 'none'` CSP, `Cache-Control: no-store` on `/api/*`, and
  HSTS on HTTPS. Mutating API requests validate `Origin`/`Referer`.
- CI pins actions by SHA, verifies downloaded tool checksums, gates on
  `npm audit --audit-level=high` with an expiring allowlist, generates SBOM and
  SLSA provenance, and signs release artifacts with cosign
  (`.github/workflows/audit.yml`, `scripts/verify-*.sh`).
- Logs redact sensitive query parameters (`token`, `code`, `state`,
  `client_secret`, `secret`, `password`) and headers (`Authorization`, `Cookie`,
  `X-Api-Key`, signatures).
