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
unchanged. A scale-down waits for the committed removal and persists a
`removed.json` tombstone; a retained PVC then rejoins cleanly.

### Healthy shrink versus induced recovery (D8: the process-exit race is fixed)

A healthy scale-down does not restart a surviving Ready Pod and does not trigger
single-node recovery. Exactly one authorized recovery restart is expected only
in the explicitly induced quorum-loss test and in the documented
`spec.replicas == 1` collapse.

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

The earlier D8 experiment (60s and 120s grace, three repetitions each) found the
opposite behaviour:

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

The upstream `GetConfiguration()`-based `IsRemoved()` and removed-checker remain
a code-level hazard (`go-raft@v1.0.1 node.go:968-979`,
`node_membership.go:376-393`, `node_shutdown.go:100-113`; hashicorp/raft
documents `GetConfiguration` as possibly uncommitted). They are documented in
`.opencode/plans/upstream-go-raft-drain-defect.md`; no downstream workaround is
added here. The D8 experiment is re-run after the signal fix to see whether the
hazard becomes observable.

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

1. **Import the CA into the managed Secret** (once, offline):

   ```shell
   scripts/import-raft-bootstrap-secret.sh \
     --namespace gohookbridge \
     --secret gohookbridge-server-raft-keyring \
     --ca-cert ./offline/ca.crt --ca-key ./offline/ca.key
   ```

   The tool refuses to overwrite an existing managed Secret and prints no key
   material. `mode=manual` now fails closed at startup if this Secret is absent
   or has no `ca.crt`/`ca.key`, so this step is mandatory. Do not delete or
   repurpose the manual node-set Secret yet.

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

## Downgrade / rollback

- Roll back only from Ready, converged, single-key SharedCA with current
  Secrets/snapshots.
- If self-signed is active, first return to SharedCA and wait for the final
  prune/settled publication.
- Never roll back during STAGED/ACTIVE_DUAL, after an identity change, or while
  desired/current membership differs.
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
replicas-only stepwise scale-up/down, retained-PVC rejoin, and three-phase TLS
rotation. Multi-ordinal shrink with a removed leader (direct 3→1/5→1) is
**unsupported** under the D8-selected H2 contract until an upstream
leader-self-removal fix is consumed. Stepwise 3→2→1 with ordinal 0 leading is
the supported boundary; it converged 3/3 in the post-fix 120s experiment, but is
not claimed while the direct case keeps the canonical gate red.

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
each view is the allowlisted signal used to tell whether a draining pod
observed its own removal before that removal committed.

`GET /api/raft/metrics` (internal listener, `global:read`) serves the per-server
Prometheus registry, including the upstream Raft lifecycle metrics plus
`gohookbridge_raft_identity_info` and
`gohookbridge_raft_cluster_identity_changes_total`. Neither route is mounted on
the public webhook listener.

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
- alert: RaftMultiOrdinalShrinkUnsupported
  # H5 contract only. Pending D8: this metric is not emitted until H5 is
  # selected.
  expr: increase(gohookbridge_raft_multi_ordinal_shrink_total[5m]) > 0
```

### D8 discriminating experiment (run; H2 selected)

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
to the downstream SIGTERM race diagnosis. The post-fix re-run at 120s (see the
"Healthy shrink" section) is different: the drain now runs, and direct 3→1
classifies as `H2-leader-self-removal` in 3/3 repetitions. The stepwise 3→2→1
steps converged 3/3, but the printed classifier is secondary to the pre-opened
stream/probe evidence because the survivor's historical recovery log can still
be read as this shrink's recovery; the raw drain markers and configuration
samples are the record.

The same real-cluster gate proves the two independent regressions:

- **Parallel cold start:** deleting all three Pod objects in one API call with
  PVCs retained recreates three new UIDs, reforms quorum, keeps the exact
  original member IDs and cluster identity, and serves a replicated write.
- **Existing-Pod container restart:** killing PID 1 in one follower restarts the
  container in place, keeps the Pod UID and exact membership, and preserves the
  cluster identity.

The lifecycle gate no longer fails on the SIGTERM race: every removed Pod now
logs the drain entry and exit lines. Direct 3→1 with a removed leader still
fails, on a distinct upstream leader-handoff defect described in
`.opencode/plans/upstream-go-raft-drain-defect.md` (the removed follower becomes
leader after the removed leader exits but its membership loop is disabled while
draining, so it cannot remove itself). The gate stays red on that path; cold
start and plain container restarts pass.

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
