# Raft operations

This document is the operator contract for the gohookbridge Raft StatefulSet:
supported lifecycle operations, TLS/KEK ownership, migration, recovery
boundaries, and diagnostics.

## Ownership and invariants

- **Live `StatefulSet.spec.replicas` is the only post-start membership
  authority.** Helm `server.replicas` and `--raft-replicas` are the initial
  fallback; the server derives Raft desired peers and NATS routes from the same
  live read. There is no HPA support.
- **Exactly one managed Secret writer.** `SecretBootstrapProvider` owns
  `ca.crt`, `ca.key`, `ca-bundle.crt`, `keyring.json`, cluster identity,
  bootstrap state/token, and keyring metadata in the managed bootstrap Secret
  (`<fullname>-server-raft-keyring` by default). The generation store may update
  only the `generation` key. The server's RBAC is `get`/`update` scoped to that
  name plus a namespace-scoped `create` for the one-time first bootstrap
  (Kubernetes RBAC cannot restrict `create` by resource name, and an
  existing-but-empty Secret is a fatal recovery-source error upstream, so the
  bootstrap node must create the Secret itself). This is **not** a name-scoped
  create grant: the default-on
  `server.raft.secretCreateGuard` ValidatingAdmissionPolicy/binding limits that
  account to the exact expected Secret with absent-or-exact labels; everything
  else is denied and audited. No rotation callback performs blocking Kubernetes
  or Raft work.
- **The admission guard is required.** Rendering with
  `secretCreateGuard.enabled=true` requires
  `admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy`; the chart fails
  closed before rendering workloads when the capability is absent or the
  deployer cannot install cluster-scoped admission resources. A real
  `helm install`/`upgrade` satisfies the check through API discovery; offline
  `helm template` must advertise it explicitly with
  `--api-versions admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy`
  (every CI/release invocation of `helm template` in this repository passes
  that flag). With
  `serviceAccount.create=false`, the chart renders neither the Role nor the
  policy: the operator must supply an equivalent Role and a policy matching the
  external ServiceAccount. `secretCreateGuard.enabled=false` is a
  non-production opt-out and leaves namespace-wide Secret creation exposed.
- **Residual risk.** The server ServiceAccount retains namespace-wide Secret
  `create`; deletion, bypass, or explicit disabling of the admission guard
  reopens arbitrary Secret creation in that namespace.
- **One shared KEK.** Every StatefulSet replica, including the initial replica
  1, mounts the same at-rest key file. The chart generates the
  `<fullname>-at-rest` Secret and preserves it across upgrades; an
  `encryption.kek.existingSecret` wins when set.
- **TLS is mandatory for the StatefulSet lifecycle.** Plaintext StatefulSets
  are rejected by the chart and the server.
- **Exactly one cluster identity.** Empty or replaced PVCs must rejoin the
  existing cluster/CA; they must never bootstrap a second cluster.
- **preStop sends `SIGTERM` only by default.** There is no fixed sleep,
  `LeaveCluster`, or second membership operation. The process performs a bounded
  drain. The H4 branch below adds a bounded wait before the signal; it is
  disabled by default and has not been selected by D8 yet.
- **Parallel pod management is required.** OrderedReady can deadlock when all
  three Pod objects are deleted at once (node eviction, VM replacement,
  namespace restore, or StatefulSet recreation): ordinal 0 keeps a three-voter
  configuration with absent peers, stays Candidate/not Ready, and the
  controller never creates ordinal 1. A plain container restart inside an
  existing Pod object is a different, unaffected case.

## Termination budget

`server.terminationGracePeriodSeconds` (default 60s) is rendered both as the
kubelet grace period and as `--raft-termination-grace-period`. The application
reserves 10 seconds for HTTP/process cleanup and drains Raft within the
remainder (`drainBudget = grace - preStopWait - 10s`):

- 60s grace, no wait → at most 50s drain + 10s cleanup (default).
- 15s minimum grace → 5s drain + 10s cleanup.
- 120s grace, no wait → 110s drain + 10s cleanup (H1 eliminated by D8; not default).
- 180s grace, 100s wait → 70s drain + 10s cleanup (H4 not selected; not default).

A non-zero preStop wait is accepted only as exactly 100s with exactly 180s of
grace and must satisfy `preStopWait >= drainBudgetOfHigherOrdinal + 10s`
(`100 >= 70 + 10`). The highest ordinal performs no polling but keeps the same
70s drain budget; the wait is never recomputed as zero for it.

An ordinary restart transfers leadership best-effort and keeps the voter set
unchanged. A scale-down is observation-only: the draining ordinal never removes
itself, a desired leader commits the removal, and the drain returns
`scale-down` only after its own retained log proves committed absence. It then
persists a `removed.json` tombstone; a retained PVC rejoins cleanly.

### Managed dead-server reaping

`CleanupDeadServers` stays enabled for `DesiredPeers` deployments (go-raft
v1.1.0 behaviour change). Reaping is desired-aware, committed,
highest-ordinal-only, and one-at-a-time: only a committed server that is absent
from the live desired set and has had no contact for the threshold can be
removed. A desired pod that is temporarily unreachable is therefore never
reaped, and a failed desired read skips reaping.

The no-contact threshold is
`--raft-desired-peer-reap-after` / `server.raft.desiredPeerReapAfterSeconds`
(seconds in Helm). `0` derives `2 × terminationGracePeriodSeconds` — 120s at
the default 60s grace — and is the default. Positive values below `2 ×` grace
are rejected by the server and by the chart render. This chart does not expose
a disable switch; a deployment that must never reap dead peers needs a custom
go-raft embedding with `autopilot.cleanup_dead_servers: false`. Reaping is a
steady-state repair, not part of a desired scale-down: scaling 3→1 already
removes both undesired ordinals through committed reconciliation.

### Healthy shrink versus induced recovery

A healthy scale-down does not restart a surviving Ready Pod and does not trigger
single-node recovery. Direct 3→1 is a supported commit path: the desired leader
removes the undesired ordinals one at a time, a removed leader first transfers
to a healthy desired survivor, and each departing process returns only after its
own log proves the removal committed. A recovery restart is expected only after
genuine pre-existing quorum loss (or the documented `spec.replicas == 1`
collapse), never after a healthy desired shrink.

**Single process-wide signal owner.** `internal/server.Server.Run` owns
`SIGTERM` and `SIGINT` through one `signal.NotifyContext`. After the handler
fires, the drain goroutine runs `DrainForShutdown` within the bounded budget and
only then shuts the HTTP listeners down. The embedded NATS server is started
with `NoSigs: true` (`pkg/nats/broker.go`), so nats-server does not install its
own handler and cannot call `os.Exit(0)` ahead of the drain. The route-reload
path clones these options, and a unit test pins that `NoSigs` survives the
clone. `terminateSelf()` (Unix) sends `SIGTERM` to the process and therefore
re-enters the same owner; the single-node recovery watcher depends on that
path. Windows has no `SIGTERM`; `terminateSelf()` keeps its documented
`os.Exit(1)` exception and relies on the container restart.

The pre-v1.1.0 D8 experiment (60s and 120s grace, three repetitions each) found
the process-exit race below:

- **Direct 3→1: 3/3 failed.** Both removed Pods were gone ~5ms after SIGTERM,
  the survivor stayed leaderless for the full 60s
  `--raft-leader-wait-timeout`, restarted, and only then observed a one-voter
  configuration.
- **Stepwise 3→2→1: 3/3 succeeded** in the experiment but the same step failed
  later in the canonical gate, because the termination race is timing
  dependent.

The decisive finding was that the Raft drain **never ran** in the removed Pods:

```text
shutdown observed; draining raft before HTTP shutdown
[1] [INF] Trapped "terminated" signal
[1] [INF] Initiating Shutdown...
[1] [INF] Server Exiting..
```

That was 0.7ms from drain entry to process exit. No `RAFT_DRAIN_STATE phase=exit`
and no `raft drain completed (mode=...)` line appeared; the first authenticated
status poll at +100ms was refused (`connection refused`) in every repetition.
The embedded NATS server was started without `NoSigs`, and nats-server's SIGTERM
handler called `os.Exit(0)` (`nats-server v2.11.15 server/signal.go`). A local
SIGTERM reproduction of the same binary completed the drain in only 3 of 10
runs; all 10 exited with code 0 within 3–5ms after the NATS trap.

With `NoSigs: true`, only `Server.Run` handles the signal. The canonical
lifecycle test now asserts both assertions at once:

- **Direct 3→1 is the primary scale-down case**, with a removed (non-survivor)
  leader selected during setup. It requires exact member IDs, the unchanged
  cluster identity, no survivor restart or recovery marker, retained replicated
  data, and the Raft drain markers from every removed Pod.
- **Stepwise 3→2→1 remains an additional case** with the same assertions.
- The harness follows each removed Pod's log stream across the scale and fails
  if `RAFT_DRAIN_STATE phase=enter`, `RAFT_DRAIN_STATE phase=exit`, or
  `raft drain completed` is missing. This is what turns a termination race into
  a direct test failure instead of a 60-second recovery restart.

`go-raft v1.1.0` fixes the remaining direct-shrink defect (upstream issue #4):
the bundled library no longer lets a draining undesired node remove itself, a
leader that becomes undesired mid-drain transfers to a healthy desired survivor,
and `ShutdownScaleDown` requires committed absence (`Node.CommittedConfiguration`,
`Node.RemoveServerAt`, `Node.TransferLeadershipTo`). The previous
`GetConfiguration()`-based `IsRemoved()` wait is replaced by that committed proof.
`go-raft v1.1.1` (upstream issue #7) closes the remaining observation gap: the
final commit notification catches a lagging removed follower up with the missing
entry suffix before it proves absence, so the drain no longer times out on a
follower that had simply not yet replicated the removal. No downstream
workaround is added or needed here.

No downstream preStop membership controller, larger grace, fixed sleep, or
retry is added to hide the race.

The `GET /api/raft/status` route exposes both configuration views
(`latest_config` from `GetConfiguration` and `committed_config` reconstructed
from the log store at or below `commit_index`) plus `last_index`, so the
decisive comparison is recorded by the drain probes.

The 180s/100s H4 helper remains implemented but disabled; it was not selected by
D8.

### H4 partial serialization (implemented, not selected)

When `server.raft.preStopWaitTimeoutSeconds=100`, `preStop` runs the
`server raft-prestop` helper: it lists same-release server Pods, returns
immediately when it is the highest ordinal, and otherwise waits (1s polling, 2s
per API request) for every higher-ordinal Pod object to disappear. On API
failure or timeout it writes `/tmp/gohookbridge-raft-prestop-expired`, signals
`SIGTERM`, and exits non-zero; the server consumes the marker, logs
`preStop wait expired; proceeding with partial serialization`, and increments
`gohookbridge_raft_prestop_wait_expired_total`. This is **partial
serialization, not a guarantee**, and remains disabled; D8 did not select H4.

## TLS modes

| Mode | Values | Behaviour |
|---|---|---|
| Managed self-signed (default for new installs) | `mode=in-band`, `pkiMode=self-signed` | Provider owns the keyring and certificates; in-band rotation enabled. |
| Managed SharedCA (recommended first migration target) | `mode=in-band`, `pkiMode=shared-ca` | Provider uses a goca shared CA; rotation enabled. |
| Manual certificates (compatibility) | `mode=manual`, `pkiMode=shared-ca`, `keyringRotation=false` | Pre-provisioned per-pod PEM files; rotation disabled. |

The managed bootstrap Secret supplies claim/identity/generation fencing even in
manual mode. Manual CA/node-set Secrets are read-only to the server.

## Existing manual SharedCA installs

Preconditions: healthy quorum, settled SharedCA, matching offline CA cert/key,
PVC and Secret backups, current Raft snapshots, a shared KEK, no plaintext
StatefulSet, and no active manual rotation.

### Dual-trust managed-CA import (go-raft v1.1.2)

When the legacy CA **private key is not available** but its certificate is,
import a provider-generated managed SharedCA instead of the raw pair. The
legacy CA becomes a certificate-only (`TrustOnly`) anchor; the provider mints
the new CA and its key is sealed in `keyring.json` with the shared KEK:

```shell
scripts/import-raft-bootstrap-secret.sh \
  --namespace gohookbridge \
  --secret gohookbridge-server-raft-keyring \
  --generate-managed-ca \
  --legacy-ca-cert ./offline/legacy-ca.pem \
  --legacy-ca-sha256 375718dc0020dab37d01ba61109a7b05451e20f474fc85af9d6945eee0893404 \
  --cluster-id "$CLUSTER_ID" --generation 3 \
  --at-rest-key-file ./offline/key.json
```

The generated path is mutually exclusive with `--ca-cert/--ca-key`. It verifies
the public legacy certificate fingerprint, refuses expired or non-CA
certificates, refuses any existing Secret (including an identity match),
requires a real KEK (no plaintext sealer), and prints only metadata and
fingerprints. The imported Secret is a two-key STAGED keyring with the legacy
key active and the new full key pending.

The ordering guarantees below are part of the library contract, not optional
operational advice:

- **No old binary may run once the managed STAGED keyring exists.** A v1.1.1
  or older reader does not understand `trust_only`; the digest format changes
  to version 2 so it fails closed instead of silently dropping the anchor.
  Roll the new build to every voter before the managed Secret is consumed.
- **After the STAGED FSM commit, rollback is only to a v1.1.2-based build**
  (for example the same build in `manual`/`shared-ca` with rotation false).
  Never roll back to v1.0.0/v1.1.1, restore a legacy-only bundle while a
  managed/new-leaf pod remains, or edit FSM/Secret digests.
- **The imported Secret starts at `(Term=1, index=0)`.** The first in-band
  publication normalizes and commits `(T1, I1, D1)`; from then on the FSM log
  index is authoritative, not the imported index. Do not treat the import as a
  committed FSM transition.
- **Resume reuses the same Secret, CA, generation, and KEK; never re-import.**
  The generated importer deliberately refuses to create a second Secret, and a
  parallel import would mint a second CA.
- **The legacy anchor must remain valid for the whole migration.** Prune the
  trust-only key before its certificate `NotAfter`; an expired anchor blocks
  the STAGED/ACTIVE_DUAL handshake gate. Check the expiry during P1.
- **During STAGED with a trust-only active key, `ca.key` is empty and the new
  private key exists only sealed in `keyring.json`.** From ACTIVE_DUAL onward
  the active key is the new full CA and publication exposes `ca.key`; protect
  every managed Secret backup (and the KEK) accordingly.

1. **Import the CA into the managed Secret** (once, offline):

   ```shell
   scripts/import-raft-bootstrap-secret.sh \
     --namespace gohookbridge \
     --secret gohookbridge-server-raft-keyring \
     --ca-cert ./offline/ca.crt --ca-key ./offline/ca.key
   ```

   The tool refuses to overwrite an existing managed Secret and prints no key
   material. `mode=manual` now fails closed at startup if this Secret is absent
   or contains neither an imported `ca.crt`/`ca.key` pair nor a structured
   `keyring.json` + `ca-bundle.crt`. Do not delete or repurpose the manual
   node-set Secret yet.

2. **First upgrade (manual ownership, managed fencing):** set
   `server.raft.tls.mode=manual`, `pkiMode=shared-ca`,
   `keyringRotation=false`; keep the existing manual Secrets/values. Roll one
   pod at a time and verify exact membership, stable cluster identity, Ready
   status, fresh writes, and NATS/SSE before continuing.

3. **Managed SharedCA:** switch to `mode=in-band`, keep `pkiMode=shared-ca`, and
   roll one pod at a time. Both modes use the same CA, so they interoperate
   during the rollout. Wait until every pod has persisted recovery state and the
   provider has published a settled keyring before restart/scale/rotation tests.

4. **Optional self-signed:** only after managed SharedCA is fully settled, roll
   `pkiMode=self-signed` one pod at a time and verify every rotation phase plus
   another scale-down/up cycle.

## Dual-trust migration phase gate

`go-raft v1.1.2` already holds the installation gate (`Node.KeyringInstalled`)
and the rotator runs `RotateOnce` + `CheckCommitted` on every
`--raft-tls-rotation-check-interval` tick (30s). With rotation enabled, STAGED →
ACTIVE_DUAL → prune would otherwise complete automatically within a tick or two.
The migration must stop at explicit evidence points, so the server adds a
durable operator phase gate on top of that installation gate.

| `server.raft.tls.keyringRotationGate` | `--raft-tls-keyring-rotation-gate` | Behaviour |
|---|---|---|
| `off` (default) | `off` | Normal automatic rotation; no wrapper is installed. Every existing deployment keeps today's behaviour. |
| `staged` | `staged` | Hold at STAGED: activation and prune are withheld. |
| `active-dual` | `active-dual` | Activation is allowed; prune is withheld. |
| `prune` | `prune` | Activation and prune are allowed. |

**Composition is an AND.** `NodeOptions.ConfigureRotator` wraps the upstream
`RotatorConfig.Gate` (the `Node` installation gate) instead of replacing it:
`allowed = phaseAllows(currentPhase) && installationGate.KeyringInstalled(kr, digest)`.
A withheld phase returns `false` without calling the delegate; an allowed phase
passes the exact keyring and digest to the delegate and returns its result
unchanged. Therefore the most permissive phase (`prune`) still cannot grant a
transition that is missing a local/remote install acknowledgement or echo. The
gate never fabricates, normalizes, or edits a keyring or digest.

`manual` TLS mode (`--raft-tls-ca-cert` / `--raft-tls-cert` / `--raft-tls-key`)
has no in-band keyring: the chart renders rotation `false` and the gate `off`,
and the server fails startup if manual TLS is combined with any other gate
value. `keyringRotation=false` means no FSM seed and no transition even when a
gate value is present. An unknown or empty gate value fails startup with an
actionable error; an unknown keyring phase is denied (fail closed).

### Persistence, change, and restart semantics

The phase is a StatefulSet container argument rendered from the Helm values. It
is stored in the Helm release Secret and in the StatefulSet/Pod spec, so it
survives individual Pod restarts, a full StatefulSet recreation, and node
replacement. It is not stored on a PVC and is not a ConfigMap/annotation; there
is exactly one source of truth per rollout.

Changing it is a normal `helm upgrade` with
`--set server.raft.tls.keyringRotationGate=<phase>` followed by the StatefulSet
rollout. It is **not** live-reloaded: a running process observes the value it
started with. During a rolling change, a leader still running the older value
can only hold (it cannot skip ahead to a later phase). All pods must run the same
value before a transition is expected; never edit the managed Secret, keyring
JSON, or digests to force a phase. The rendered argument is observable with:

```shell
kubectl -n gohookbridge get statefulset gohookbridge-server \
  -o jsonpath='{range .spec.template.spec.containers[?(@.name=="server")]}{.args}{"\n"}{end}' \
  | tr ' ' '\n' | grep -A1 raft-tls-keyring-rotation-gate
```

Per-node observed state is available read-only from `GET /api/raft/status`
(`keyring.phase`, `term`, `applied_index`, `digest`, `active_key_id`,
`presentation_key_id`, `key_count`, `install_error`).

### Hold points and required evidence

- **P4 `staged`:** commit/normalize the imported STAGED keyring `(T1,I1,D1)`,
  then hold. Every configured voter must report the same tuple with
  `phase=staged`, two keys, the legacy trust-only key active, the new full key
  presenting, no install/recovery error, and a positive legacy-leaf handshake.
- **P5 `active-dual`:** only after activation approval and exact `(T1,I1,D1)`,
  allow activation to `(T2,I2,D2)`, then hold. Require two keys, the new key
  active and presenting, both bundle anchors, converged tuples, and a positive
  legacy-leaf handshake.
- **P6 `prune`:** only after the explicit owner prune approval, exact
  `(T2,I2,D2)`, zero gate blockers, all voters reachable, and consistent
  backups, allow prune to `(T3,I3,D3)`. Require one new full key, a new-only
  bundle, and rejection of the preserved legacy leaf.
- **P7 `off`:** return to ordinary automatic rotation after the final
  validation.

**Prune is the point of no return for ordinary old-leaf rollback.** Before
prune, rollback is allowed only into the same v1.1.2-based build (for example
`manual` + `shared-ca` + rotation `false` + gate `off`), retaining dual trust and
the original leaf files. Never roll back to v1.0.0/v1.1.1, restore legacy-only
trust while a managed/new-leaf pod remains, edit FSM/Secret digests, or delete
PVCs.

### Cluster identity

Adopt the managed cluster ID deterministically from the legacy CA certificate:

```shell
CLUSTER_ID=$(sha256sum ./offline/legacy-ca.pem | cut -c1-32)
```

This is `sha256(legacy-ca.pem)[:32]` as lowercase hex. It is reproducible from
the public legacy certificate, so the adopted identity can be re-derived and
audited without reading a Secret or a random UUID. Record it once, reuse it for
the import and every resume, and never change it.

### KEK and backup cautions

Keep the shared KEK out of rotation for the whole migration and pin
`encryption.kek.existingSecret`. The new managed CA private key is sealed with
that KEK in `keyring.json`; during STAGED `ca.key` is empty, and from
ACTIVE_DUAL onward the published managed Secret contains the active CA key. A
managed Secret backup is therefore sensitive even when an early copy shows an
empty `ca.key`. Back up the KEK and the managed Secret separately, test unseal
before every rollout, and never print Secret data, keyring JSON, tokens, or KEK
material. A post-prune disaster recovery requires consistent pre-prune PVC/FSM
snapshots plus the matching Secret/KEK; restoring only Secret YAML is not
sufficient.

### Read-only phase verifier

`tests/integration/raft_dual_trust_e2e_test.go` reports and asserts the live
state without changing values, Secrets, membership, or Pods. It reads each
voter's authenticated status, asserts the keyring tuple and cross-node
convergence, then performs a fresh TLS handshake for every ordered
source→destination pair on Raft `:6001`, NATS cluster `:6222`, and internal
HTTPS `:3333` using the source Pod's current leaf. Client-certificate verdicts
are asserted only on the mTLS listeners `:6001` and `:6222`: `:3333` uses
`internalHTTPSConfig`, which requests no client certificate, so no trust
decision is possible there. A preserved legacy leaf must be accepted while the
anchor exists and rejected after prune. The probe caps the client-certificate
check at TLS 1.2, where the verdict is part of the handshake: TLS 1.3 verifies
the client certificate after the client `Finished`, so a `Dial` followed by an
immediate `Close` would report a rejected leaf as accepted. A refused
connection or an untrusted server certificate stays inconclusive and is never
counted as rejection. Run it where Pod IPs are routable (in-cluster Job or the
cluster node):

`RAFT_DUAL_TRUST_PHASE` is `report`, `staged`, `active-dual`, or `post-prune`
(`report` is the default). For example:

```shell
RAFT_K8S_E2E=1 \
RAFT_DUAL_TRUST_PHASE=staged \
RAFT_DUAL_TRUST_LEGACY_SECRET=gohookbridge-server-tls-nodes \
RAFT_E2E_ADMIN_PASSWORD=... \
  go test -tags e2e -v -timeout 20m \
  -run TestRaftDualTrustPhaseVerifierE2E ./tests/integration
```

`post-prune` requires the preserved legacy leaf so rejection is proven; retire
the old manual Secrets only after P7 and a separate owner approval. The
canonical `raft-lifecycle` gate runs the same verifier in `report` mode.

## Downgrade / rollback

- Roll back only from Ready, converged, single-key SharedCA with current
  Secrets/snapshots.
- If self-signed is active, first return to SharedCA and wait for the final
  prune/settled publication.
- Never roll back to v1.0.0/v1.1.1 or any build older than go-raft v1.1.2 while
  a trust-only/dual-trust keyring exists. A rollback from STAGED/ACTIVE_DUAL is
  allowed only into the same v1.1.2-based build (for example
  `mode=manual`/`shared-ca` with rotation false), retaining dual trust and the
  original leaf files. Never edit FSM/Secret digests or restore legacy-only
  trust while a managed/new-leaf pod remains. Never roll back after an identity
  change or while desired/current membership differs.
- Export the active CA offline:

  ```shell
  scripts/export-raft-shared-ca.sh \
    --namespace gohookbridge \
    --secret gohookbridge-server-raft-keyring \
    --out ./offline-export
  ```

  The tool refuses to export while two keys are present and writes mode-0600
  files.
- Generate matching per-pod leaves:

  ```shell
  scripts/generate-raft-certs.sh --out ./manual \
    --name gohookbridge --replicas 3 \
    --headless gohookbridge-server-headless --namespace gohookbridge \
    --ca-cert ./offline-export/ca.crt --ca-key ./offline-export/ca.key
  ```

- Restore the previous manual values/node Secret and roll one pod at a time.
- Restore the previous approved app/chart only after the supported downgrade
  fixture passes. Never delete PVCs as a rollback shortcut.

## Supported boundary and recovery

Supported normal operations: fresh bootstrap, ordered rolling restart, crash
recreation, empty follower/ordinal-0 PVC replacement while quorum survives,
replicas-only scale-up/down (including direct multi-ordinal shrink such as 3→1
and 5→1, with or without a removed leader), retained-PVC rejoin, and three-phase
TLS rotation. Direct 3→1 is the primary scale-down case exercised by the
canonical lifecycle gate; stepwise 3→2→1 is an additional case. Both rely on
committed removals performed by the live desired leader.

A removed ordinal's drain never mutates membership. If the desired leader
cannot commit the removal before the drain budget expires, the process exits
with a drain timeout; the leader continues reconciling the committed removal.
That is a bounded failure, not a reason to fall back to self-removal or a
downstream recovery restart.

A removed follower whose log has not yet received the removal entry is caught
up by the leader's final notification (`go-raft v1.1.1`, upstream issue #7).
When the target reports `LastLog < removalIndex`, the leader sends one bounded
`AppendEntries` carrying the missing suffix from its own retained log (at most
1024 entries) with the real `PrevLogTerm` and its `LeaderCommitIndex`, so the
departing process can still prove its own committed absence and log
`raft drain completed` well inside the drain budget. A compacted prefix, a
rejected catch-up, or a gap above 1024 entries returns
`ErrRemovalTargetNotCaughtUp` immediately; the removal stays committed and the
target becomes a dead-node case for desired-aware reaping. The leader never
spins until the drain deadline, and the departing node still performs no
membership operation.

Not normal lifecycle operations (recovery only, explicit approval required):

- scale-to-zero and HPA-driven membership;
- pre-existing quorum loss without a surviving desired set;
- arbitrary simultaneous pod/PVC deletion;
- persistent Kubernetes API, DNS, or disk failure.

Single-node collapse is authorized only by a successful live read of
`spec.replicas == 1`. A failed or forbidden read never triggers recovery,
membership removal, a config wipe, a recovery bump, or a new CA. Manual quorum
loss still uses `server.raft.recoveryMode=true`; never combine it with normal
scaling.

**Do not delete PVCs during an ordinary upgrade or rollback.** A retained PVC is
the supported rejoin path.

## NetworkPolicy and server egress

The server is a Kubernetes client at startup and at runtime. It reads the live
`StatefulSet.spec.replicas` before it can join Raft, owns the managed bootstrap
Secret, reads and bumps the cluster generation stored there, and exposes
diagnostics. The optional `raft-prestop` helper also lists Pods. Every one of
those calls targets the Kubernetes API on TCP 443.

With `networkPolicy.enabled=true` the chart is the complete egress allow-list
for the server pod: any destination not listed is denied, including the API.
The default rule therefore allows:

- DNS (UDP/TCP 53);
- every resolved Kubernetes API frontend/backend address on its own TCP port;
- the server Pods on the Raft transport (`server.raftPort`), the embedded NATS
  cluster route (`server.natsClusterPort`), and the internal HTTP port
  (`server.port`, used for leader forwarding).

Server policy selectors deliberately use the pre-existing
`app.kubernetes.io/name` + `app.kubernetes.io/component: server` pair, not
`app.kubernetes.io/instance`. Pods created by chart 0.1.0 predate the instance
template label, so an instance-scoped policy stops selecting them on the first
rollout and isolates the old generation: the new pod cannot reach the old peers
over Raft/NATS and crash-loops on `wait for raft leader` until the labels are
patched by hand. The stable pair selects both generations for the whole
rollout. This intentionally drops release scoping from the NetworkPolicy
contract: two releases of this chart in one namespace cross-allow their server
ingress/egress (each release's allow rules select both releases' server Pods),
so use one namespace per release when that isolation matters. The instance
label stays on the Pod template because the preStop helper lists same-release
Pods by it. The release-scoped default-deny is unchanged; during the rollout
the old Pods are selected by the server allow rules themselves, and
NetworkPolicy semantics restrict any selected Pod to the union of its allowing
rules, so both generations get the same effective allow-list.

The API is resolved at render time from **two** sources, because some CNIs
(for example `kube-router` on k3s) evaluate egress **after DNAT**:

- the `default/kubernetes` Service ClusterIPs crossed with every Service TCP
  port (for example `10.43.0.1/32:443` on `home`);
- the addresses of every `discovery.k8s.io/v1` EndpointSlice labelled
  `kubernetes.io/service-name=kubernetes`, crossed with that slice's TCP ports
  (for example `192.168.0.1/32:6443` on `home`).

Both lookups are mandatory. Every address becomes a host route (`/32` IPv4,
`/128` IPv6); pairs are deduplicated and sorted, so multiple endpoints and
dual-stack are stable. A missing Service frontend, a missing selected
EndpointSlice, a slice without a TCP port, or an `FQDN` slice fails the render:
the chart never renders a partial rule set, `0.0.0.0/0`, `::/0`, or a
service-wide CIDR.

Offline renderers (`helm template`, Argo CD, and
`helm install --dry-run=client`) have no lookup result. For those, set
`networkPolicy.kubernetesApiEndpoints` to the **complete** frontend+backend
list; a non-empty list is the whole rule set and disables both lookups:

```yaml
networkPolicy:
  enabled: true
  kubernetesApiEndpoints:
    - address: 10.43.0.1    # default/kubernetes Service ClusterIP (pre-DNAT)
      port: 443
    - address: 192.168.0.1  # real API endpoint (post-DNAT)
      port: 6443
```

Addresses are literal IPv4/IPv6 hosts, never CIDRs or bracketed IPv6.
`networkPolicy.kubernetesApiCIDR` is no longer supported: a ClusterIP alone
cannot express the post-DNAT endpoint, so setting it fails with a migration
message. Without either source the render fails closed with an actionable
message.

External endpoints remain opt-in through `networkPolicy.serverEgressCIDRs`.
That is required for OIDC discovery, JWKS refresh, token exchange, and
userinfo, and for any other outbound integration. Add the narrowest CIDR for
the provider; the rendered rule keeps the chart's all-port contract for
operator-supplied CIDRs. `0.0.0.0/0` and `::/0` are rejected.

`networkPolicy.enabled=false` renders no NetworkPolicy objects at all: the
chart then relies on the cluster's own default policy, which may be allow-all.
Enabling it is recommended for every CNI that enforces NetworkPolicy.

## Diagnostics

`GET /api/raft/status` (internal listener, `global:read`) returns only:
identity, generation, readiness, the latest Raft configuration (hashicorp/raft
`GetConfiguration`, documented as possibly uncommitted), the committed
configuration reconstructed from the local log store at or below
`commit_index`, `last_index`, desired replicas/generation, last successful
desired read and its error, leader, term, indexes, keyring metadata
(phase/term/digest/key IDs/count), install/recovery-read errors, and
drain/tombstone state. Private keys, CA keys, PEM bodies, keyring JSON,
bootstrap tokens, and Secret contents are never returned.

The two configuration views are deliberately separate. `latest_config.source`
is `get_configuration`; `committed_config.source` is `log_store` and its
`index` is the log index of the newest configuration entry at or below
`commit_index`. When that entry has been compacted into a snapshot,
`committed_config.available` is `false` with an `error`; the endpoint never
substitutes the latest configuration for a committed one. `self_present` in
the committed view is the allowlisted signal used to tell whether a draining
pod has observed its own committed removal; `drain.removed` reports the same
committed proof.

`GET /api/raft/metrics` (internal listener, `global:read`) serves the per-server
Prometheus registry, including the upstream Raft lifecycle metrics plus
`gohookbridge_raft_identity_info` and
`gohookbridge_raft_cluster_identity_changes_total`. go-raft v1.1.1 also exports
`raft_committed_configuration_available`,
`raft_committed_configuration_scan_errors_total`,
`raft_desired_reaper_threshold_seconds`,
`raft_desired_reaper_skipped_total{reason}`,
`raft_desired_reaper_removals_total`, `raft_removal_catchup_sent_total`, and
`raft_removal_target_not_caught_up_total`. The last two require no downstream
wiring: `internal/server` already registers go-raft's
`observ.PrometheusMetrics`, which implements `RemovalCatchUpMetricsCollector`.
Neither route is mounted on the public webhook listener.

The admin UI page `/admin/raft` refreshes this snapshot every 15 seconds.

### Alerts

```yaml
- alert: RaftNotReady
  expr: raft_ready == 0
  for: 2m
- alert: RaftNoLeader
  expr: raft_state == 0 and raft_num_peers > 0
  for: 5m
- alert: RaftDesiredMembershipDrift
  expr: abs(raft_desired_replicas - raft_num_peers) > 0
  for: 5m
- alert: RaftDrainTimeout
  expr: raft_drain_mode{mode="timeout"} > 0
- alert: RaftKeyringInstallFailures
  expr: increase(raft_tls_keyring_install_failures_total[5m]) > 0
- alert: RaftKeyringGateBlocked
  expr: raft_tls_keyring_gate_blockers > 0
  for: 10m
- alert: RaftKeyringRotationErrors
  expr: increase(raft_tls_keyring_rotations_total{status="error"}[5m]) > 0
- alert: RaftRepeatedCleanRejoins
  expr: increase(raft_clean_rejoins_total[15m]) > 0
- alert: RaftClusterIdentityChanged
  expr: increase(gohookbridge_raft_cluster_identity_changes_total[5m]) > 0
- alert: RaftUnexpectedSurvivorRestart
  # Container restart count of a Ready server Pod during a scenario that
  # claims a healthy shrink (requires kube-state-metrics). A recovery restart
  # must be an explicit, documented exception.
  expr: increase(kube_pod_container_status_restarts_total{namespace="gohookbridge",container="server"}[15m]) > 0
- alert: RaftRepeatedRecoveryRestarts
  expr: increase(kube_pod_container_status_restarts_total{namespace="gohookbridge",container="server"}[1h]) > 2
- alert: RaftPreStopWaitExpired
  # H4 partial serialization only; the metric exists but is only exercised
  # when D8 selects H4 and the wait is enabled.
  expr: increase(gohookbridge_raft_prestop_wait_expired_total[5m]) > 0
```

### D8 discriminating experiment (historical; direct 3→1 is now supported)

The harness ran three times at each grace value. See the result table below.
It remains runnable for re-validation:

```shell
# Against an existing cluster at the matching grace value
RAFT_K8S_E2E=1 RAFT_K8S_EXPERIMENT=1 RAFT_EXPERIMENT_GRACE=120 \
  go test -tags e2e -v -timeout 45m \
  -run 'TestRaft(ScaleDown|StepwiseScaleDown)ExperimentE2E' ./tests/integration

# Ephemeral k3s gate: the module runs in the engine, so configure it through a
# gitignored source file rather than a host environment variable.
printf 'grace=120\nmode=experiment-only\n' > tmp/d8-experiment.conf
dagger call -m dagger/gohookbridge raft-lifecycle --source . --version dev
rm tmp/d8-experiment.conf
```

Each invocation performs three measured `kubectl scale` 3→1 repetitions and
three stepwise 3→2→1 repetitions (ordinal 0 leading), selects a removed
(non-survivor) leader only during setup, opens a followed log stream and a Pod
watch before scaling, polls every Pod's authenticated status every 100ms, and
records exact old/new member IDs, leader, term, indexes, desired
generation/replicas, both configuration views, pod termination timestamps, and
every log-capture error.

| Grace | Reps failing | Survivor recovery | Terms (before→after) | Committed (before→after) | Printed classification |
|---|---:|---:|---|---|---|
| 60s | 3/3 | 3/3 | 3→4, 5→6, 7→8 | 27→34, 43→47, 56→57 | `H1-exit-before-commit-or-drain-timeout` ×3 (leaders: 1, 1, 2) |
| 120s | 3/3 | 3/3 | 3→4, 5→6, 7→8 | 30→34, 40→44, 53→58 | `H1-exit-before-commit-or-drain-timeout` ×3 (leader: 2) |

The identical failure at both budgets eliminated H1-as-grace-too-short and led
to the downstream SIGTERM race diagnosis. The post-signal-fix re-run at 120s
made the drain run on every removed Pod and exposed the remaining upstream
leader-handoff defect: direct 3→1 classified as `H2-leader-self-removal` in 3/3
repetitions. That is the defect fixed by `go-raft v1.1.0` (upstream issue #4).
The table above is retained only as the pre-fix evidence; it is not the current
contract. The stepwise 3→2→1 steps converged 3/3 in the same run.

The same real-cluster gate proves the two independent regressions:

- **Parallel cold start:** deleting all three Pod objects in one API call with
  PVCs retained recreates three new UIDs, reforms quorum, keeps the exact
  original member IDs and cluster identity, and serves a replicated write.
- **Existing-Pod container restart:** killing PID 1 in one follower restarts the
  container in place, keeps the Pod UID and exact membership, and preserves the
  cluster identity.

With `go-raft v1.1.1`, every removed Pod logs the drain entry and exit lines,
and the drain completes with committed absence even when the follower had not
yet replicated the removal entry: the leader's bounded catch-up delivers the
missing suffix before the observation deadline. Direct 3→1 does not depend on a
recovery restart: a removed leader transfers to the desired survivor, the
survivor commits both removals, and the surviving Pod keeps its UID, the cluster
identity, and the replicated data. The canonical lifecycle gate asserts that
direct path as its primary case plus the stepwise path, cold start, and
container restart.

### Admission guard audit and compliance

Enable Kubernetes API audit for `create` of `secrets` in the release namespace
and alert whenever the server ServiceAccount attempts a create whose
`objectRef.name` differs from `<fullname>-server-raft-keyring` (denied attempts
are the signal; the binding's `Audit` action records them). A preflight and
periodic compliance check must also prove that both the
`ValidatingAdmissionPolicy` and its binding still exist; a missing binding
reopens the residual namespace-wide RBAC grant. Example kubectl checks:

```shell
kubectl get validatingadmissionpolicy \
  gohookbridge-gohookbridge-gohookbridge-raft-secret-create
kubectl get validatingadmissionpolicybinding \
  gohookbridge-gohookbridge-gohookbridge-raft-secret-create
```

Alert on an allowed unexpected create, on either object disappearing, and on
`secretCreateGuard.enabled=false` in the deployed values.

**Enforcement proof status: NOT RUN.** The real-API admission test
(`tests/integration/helm_admission_test.go`, `TestRaftSecretAdmissionEnforcementE2E`)
is implemented and approval-gated behind `RAFT_K8S_ADMISSION=1` because it
temporarily deletes the binding in a live namespace. It has not been executed
on the ephemeral k3s gate; the checks above are the operational substitute
until an approved run records allowed/denied creates and the binding-removal
reopening. The decoded-YAML render tests prove only the policy's shape, never
its enforcement.

## Upgrade checklist

1. Back up PVCs, Secrets, and Raft snapshots.
2. Confirm settled single-key SharedCA when migrating; pin
   `mode`/`pkiMode`/`keyringRotation` explicitly in environment values.
3. Apply one pod at a time and verify membership, identity, readiness, writes,
   NATS/SSE, and TLS dials at every step.
4. Record the validated image/chart revisions and any infrastructure-only
   limitations in the local (uncommitted) `AGENTS.local.md`.

Upgrading to this chart revision changes the Pod template (args, probes,
lifecycle, and the added `app.kubernetes.io/instance` template label used by
the optional preStop helper's release-scoped pod listing), so every Pod is
recreated once by the rolling update. The StatefulSet **selector is
unchanged** — `app.kubernetes.io/name` + `app.kubernetes.io/component` —
which is what keeps the upgrade legal; selectors are immutable, and the
`TestServerStatefulSetSelectorLocked` render test locks it. Plan the one-time
roll for a maintenance window: N pods restart once, highest ordinal first.

The same pair is the NetworkPolicy server selector, so an upgrade from chart
0.1.0 needs no manual step: old and new Pods stay mutually reachable while the
StatefulSet rolls. If an operator hit the old instance-scoped policy mid-upgrade
(old pods invisible to the new chart's policy, new pods crash-looping on
`wait for raft leader`), the one-line recovery is:

```shell
kubectl label pods -n gohookbridge -l app.kubernetes.io/component=server \
  app.kubernetes.io/instance=gohookbridge --overwrite
```

That restores the old release-scoped contract for the current rollout;
upgrading to this chart revision then removes the need for it. Do not patch the
StatefulSet selector or the Pod template to work around it.
