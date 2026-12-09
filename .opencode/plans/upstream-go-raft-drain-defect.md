# go-raft drain defect: NATS SIGTERM race and leader-self-removal ordering

**Status: resolved upstream in `github.com/disaster37/go-raft v1.1.0`, with the
last observation gap closed in v1.1.1.** The
downstream SIGTERM race was fixed here first (`NoSigs: true`, single signal
owner in `Server.Run`). The remaining direct 3→1 leader-handoff defect (H2) and
the `IsRemoved`/uncommitted-`GetConfiguration` hazard were fixed in go-raft
v1.1.0 (upstream issue #4): a draining undesired node never removes itself, a
leader that becomes undesired mid-drain transfers to a desired survivor, and
`ShutdownScaleDown` requires committed absence via
`Node.CommittedConfiguration`/`Node.RemoveServerAt`. v1.1.1 (upstream issue #7)
adds the bounded removal catch-up that lets a lagging removed follower prove
absence. This branch now consumes v1.1.1; direct 3→1 is the primary
lifecycle-gate assertion. The sections below are retained as the pre-fix
evidence. No downstream workaround remains.

## Versions

- `github.com/disaster37/go-raft v1.1.1` (pre-fix evidence was collected on v1.0.1; the first lifecycle release was v1.1.0)
- `github.com/hashicorp/raft v1.7.3`
- `github.com/nats-io/nats-server/v2 v2.12.12` (embedded in the server process; the pre-fix evidence below was collected on v2.11.15)
- `rancher/k3s:v1.33.6-k3s1` (ephemeral Dagger gate)
- Chart: managed self-signed TLS, 3 replicas, `podManagementPolicy: Parallel`,
  `terminationGracePeriodSeconds: 120`

**Data locality:** every timeline is attributed to the Pod that produced it.
Status fields are allowlisted and non-sensitive (node ID, member IDs/addresses,
term, indexes, drain mode/error, tombstone presence); no keys, PEM, tokens, or
Secret contents are involved.

## 1. Leading hypothesis (c) and what it predicts

`Node.IsRemoved()` reads the latest configuration:

```go
// go-raft v1.0.1 node.go:968-979
func (n *Node) IsRemoved() bool {
    cfg, err := n.GetConfiguration()
    if err != nil {
        return false
    }
    for _, srv := range cfg.Servers {
        if string(srv.ID) == n.nodeID {
            return false
        }
    }
    return true
}
```

`GetConfiguration` is explicitly a latest, not committed, view:

```go
// hashicorp/raft v1.7.3 api.go:895-896
// GetConfiguration returns the latest configuration. This may not yet be
// committed.
```

The scale-down wait exits on that view:

```go
// go-raft v1.0.1 node_shutdown.go:100-113
ticker := time.NewTicker(100 * time.Millisecond)
defer ticker.Stop()
for !n.IsRemoved() {
    select {
    case <-ctx.Done():
        return "", fmt.Errorf("drain: wait for self removal: %w", ctx.Err())
    case <-ticker.C:
    }
}
if err := n.persistTombstone(); err != nil {
    return "", err
}
n.logger.Info("drained for scale-down", map[string]any{"node_id": n.nodeID})
return ShutdownScaleDown, nil
```

`startRemovedChecker` has the same flaw at `node_membership.go:376-393`
(`wasMember && IsRemoved()` → `persistTombstone()` and `RemovedCallback`).

If this were the active mechanism, a removed pod would answer
`/api/raft/status` during its drain with:

```text
drain.removed = true   AND   committed_config.self_present = true
```

(or `commit_index < last_index` with the removal as the trailing entry) before
it exits, and the drain would record mode `scale-down` (or an error).

## 2. Instrumentation added (observation only)

`GET /api/raft/status` now reports both configuration views:

| Field | Meaning |
|---|---|
| `latest_config.source` | `get_configuration` (possibly uncommitted) |
| `latest_config.self_present` | self in `GetConfiguration()`; `drain.removed` is the library's `IsRemoved()` |
| `committed_config.available` | whether a genuine committed view was reconstructed |
| `committed_config.source` | `log_store` |
| `committed_config.index` | newest `LogConfiguration` entry with index ≤ `commit_index` |
| `committed_config.self_present` | self in that committed configuration |
| `committed_config.error` | why the committed view is unavailable (e.g. compacted) |
| `commit_index`, `last_index`, `applied_index` | index relationship |

There is no committed-configuration accessor in hashicorp/raft v1.7.3. The
committed view is derived from the replicated log (newest configuration entry at
or below the commit index) and reports `available=false` rather than
substituting the latest configuration when the entry is no longer retained.

`RaftStore.DrainForShutdown` also writes one non-sensitive line at drain entry
and exit (`RAFT_DRAIN_STATE phase=enter|exit ...`) because the HTTP listeners
close as soon as the drain returns.

The experiment harness:

- opens a Pod watch and a followed log stream per Pod **before** scaling;
- polls the authenticated status of every Pod every 100ms from ~100ms after
  `kubectl scale`;
- records Pod UID, `deletionTimestamp`, container `finishedAt`, and every
  `GetLogs`/watch/list error verbatim;
- runs three direct 3→1 repetitions and three stepwise 3→2→1 repetitions at
  120s grace (ordinal 0 leading for the stepwise case).

## 3. Observed result: the drain never runs

No `RAFT_DRAIN_STATE phase=enter` line, no `RAFT_DRAIN_STATE phase=exit` line,
and no pre-existing `raft drain completed (mode=...)` line appears in **any**
removed Pod's captured logs. Instead, the last lines of every removed container
are:

```text
# direct 3→1, rep 1, Pod gohookbridge-server-1 (UID 8eac580c-…)
2026-12-07T14:13:07.574692661Z shutdown observed; draining raft before HTTP shutdown
2026-12-07T14:13:07.574713501Z [1] [INF] Trapped "terminated" signal
2026-12-07T14:13:07.574864274Z [1] [INF] Initiating Shutdown...
2026-12-07T14:13:07.575487755Z [1] [INF] Server Exiting..

# stepwise 2→1, rep 1, Pod gohookbridge-server-1 (UID cfc3556f-…)
2026-12-07T14:20:25.127775469Z shutdown observed; draining raft before HTTP shutdown
2026-12-07T14:20:25.127804219Z [1] [INF] Trapped "terminated" signal
2026-12-07T14:20:25.127925991Z [1] [INF] Initiating Shutdown...
2026-12-07T14:20:25.128440970Z [1] [INF] Server Exiting..
```

The process exits **0.7ms** after `shutdown observed`, before
`DrainForShutdown` can finish (or even begin). The first status poll, which is
sent ~100ms after the scale, is refused in every repetition:

| Run | Scale (UTC) | First status attempt | Delta | Result |
|---|---|---|---|---|
| direct 3→1 rep 1 | 14:13:07.489534 | 14:13:07.602796 | +113ms | `connect: connection refused` |
| direct 3→1 rep 2 | 14:15:46.532406 | 14:15:46.638160 | +106ms | `connect: connection refused` |
| direct 3→1 rep 3 | 14:18:37.530918 | 14:18:37.638953 | +108ms | `connect: connection refused` |
| stepwise 2→1 rep 1 | 14:20:25.050330 | 14:20:25.159766 | +109ms | `connect: connection refused` |
| stepwise 2→1 rep 2 | 14:21:04.817152 | 14:21:04.923768 | +107ms | `connect: connection refused` |
| stepwise 2→1 rep 3 | 14:21:49.514292 | 14:21:49.620614 | +106ms | `connect: connection refused` |

Therefore the decisive `IsRemoved()`-vs-committed signal could not be sampled:
the HTTP listener is closed long before the first 100ms poll. This is not a
logging gap. It is the finding.

### 3.1 Decisive local reproduction (same binary, no Kubernetes)

Build the server and send it SIGTERM ten times while it is ready:

```shell
go build -o /tmp/gohookbridge ./cmd/gohookbridge
for i in $(seq 1 10); do
  dir=$(mktemp -d); port=$((18000+RANDOM%1000))
  /tmp/gohookbridge server --address 127.0.0.1 --port "$port" \
    --raft-dir "$dir" --raft-bind-addr "127.0.0.1:$((port+1000))" \
    --nats-port $((19000+RANDOM%1000)) --nats-cluster-port $((20000+RANDOM%1000)) \
    >"$dir/out" 2>"$dir/err" &
  pid=$!
  until curl -fsS "http://127.0.0.1:$port/health" >/dev/null; do sleep 0.2; done
  sleep 1
  kill -TERM "$pid"; wait "$pid"
  echo "exit=$? enter=$(grep -c 'phase=enter' "$dir/err") exit=$(grep -c 'phase=exit' "$dir/err") completed=$(grep -c 'raft drain completed' "$dir/err") nats_trap=$(grep -c 'Trapped' "$dir/err")"
done
```

Result over 10 runs:

```text
TOTALS enter=9 exit=4 nats_trap=10 of 10
```

- every process exited with code 0 after **3–5ms**;
- `RAFT_DRAIN_STATE phase=enter` was the last drain line in 5 runs;
- `RAFT_DRAIN_STATE phase=exit` appeared in 4 of 10 runs and the drain fully
  completed (`phase=exit` **and** `raft drain completed`) in only 3 of 10;
- one run printed `phase=exit` but was killed before `raft drain completed`;
- NATS's own signal handler ran in **10 of 10** runs.

The cause is in the embedded NATS server, started by `pkg/nats/broker.go` with
an options literal that never sets `NoSigs` (`pkg/nats/broker.go:134-196`).
nats-server installs its own SIGTERM handler and exits the whole process:

```go
// nats-server v2.11.15 server/signal.go:37-67
case sig := <-c:
    s.Noticef("Trapped %q signal", sig)
    switch sig {
    case syscall.SIGTERM:
        ...
        if !ldm {
            s.Shutdown()
            s.WaitForShutdown()
            os.Exit(0)
        }
    }
```

`os.Exit(0)` does not run deferred functions or wait for
`internal/server.Server.Run`'s drain goroutine. The process-wide SIGTERM is
handled by two consumers in parallel: the server's `signal.NotifyContext` starts
the drain, and NATS kills the process a fraction of a millisecond later.

## 4. Per-repetition timelines (120s grace)

Direct 3→1, three repetitions. `Baseline` is the pre-scale committed snapshot
(taken from ordinal 0). `Removal observed` is when the survivor's **latest**
configuration first omitted the removed IDs; before recovery the survivor has no
leader, so this is also when the one-voter configuration became visible.

| Rep | Baseline leader / term / commit | Removed Pods and container exit | Survivor after | Survivor recovery | Removal observed |
|---|---|---|---|---|---|
| 1 | server-1 / 4 / 19 | server-1 at 14:13:07.5747, server-2 at 14:13:07.5861 | server-0, new UID, term 5, commit 29 | 14:14:17.376 (60s leaderless), restart | 14:14:30.96 (after recovery) |
| 2 | server-1 / 6 / 35 | server-1 at 14:15:46.5952, server-2 at 14:15:46.6087 | server-0, new UID, term 7, commit 45 | 14:17:05.110 (60s leaderless), restart | 14:17:19.00 (after recovery) |
| 3 | server-2 / 8 / 54 | server-1 at 14:18:37.6022, server-2 at 14:18:37.6148 | server-0, new UID, term 9, commit 61 | 14:19:49.705 (60s leaderless), restart | 14:20:03.97 (after recovery) |

Every direct repetition behaves identically: both removed Pods are gone ~5ms
after SIGTERM, the survivor loses leadership, waits the full 60s
`--raft-leader-wait-timeout`, restarts, and only then observes a one-voter
configuration. The removals could not commit while only one voter remained.

Stepwise 3→2→1, ordinal 0 leading, three repetitions:

| Rep | 3→2 converged | 2→1 elapsed | Removed Pod exit | Survivor committed config after exit | Final leader / term / commit | Survivor restarted |
|---|---|---|---|---|---|---|
| 1 | 6.59s | 17.63s | 14:20:25.1278 | index 68 at 14:20:25.266 (+138ms) | server-0 / 9 / 70 | no |
| 2 | 4.31s | 19.38s | 14:21:04.8923 | index 78 at 14:21:06.301 (+1.41s) | server-0 / 9 / 81 | no |
| 3 | 6.95s | 18.99s | 14:21:49.5827 | index 88 at 14:21:51.010 (+1.43s) | server-0 / 9 / 91 | no |

The 2→1 step succeeded 3/3 in this run: server-0 kept leadership, the term did
not change, the commit index advanced, and the survivor did not restart. The
survivor's own samples decide why. In rep 1 the removed Pod exited at
14:20:25.1278, and the survivor already reported
`committed_config_index=68 commit_index=68` at 14:20:25.266 (+138ms); reps 2
and 3 committed at +1.41s and +1.43s. Each follower had replicated and
acknowledged the removal entry before `os.Exit`, so the leader could commit it
afterwards (Raft commit needs a majority to have stored the entry, not to be
alive at commit time). The harness's `RemovalObserved` timestamp is the first
successful poll after the status endpoint became slow (300–900ms responses
during the change), which can be much later (up to +18s) than the commit.

The earlier documented 2→1 failure is therefore timing-dependent under the same
process-exit race: if the controller terminates the follower before it has
acknowledged the removal entry, the removal cannot commit. Direct 3→1 cannot win
that race for its second removal.

The canonical lifecycle gate (grace 60, no experiment) ran immediately after and
lost that race: 3→2 converged at 14:36:23.37, the 2→1 step left the survivor
leaderless for 60s, it restarted at 14:37:34, and the test failed with
`unexpected container restart for gohookbridge-server-0 during a no-churn
phase` (`tests/integration/raft_statefulset_e2e_test.go:132`). The cold-start
and existing-Pod container-restart tests in the same job passed. So the same
stepwise sequence can pass three times and fail the next, which is exactly the
signature of a termination race rather than a deterministic `IsRemoved` bug.

> The experiment's printed `H2-leader-self-removal` label for the stepwise rows
> is a harness artifact: `H2Evidence` treated the survivor's historical
> `lastState.terminated.finishedAt` (from an earlier direct-shrink recovery) as
> this shrink's exit. The classifier now ignores terminations before the shrink
> start (covered by `TestClassifyExperimentIgnoresHistoricalTermination`). The
> raw fields above are the record.

## 5. Branch classification

| Branch | Status | Deciding evidence |
|---|---|---|
| (a) `refreshDesiredPeers` error return (`node_shutdown.go:69-77`) | **Excluded** as the observed exit trigger | No `RAFT_DRAIN_STATE phase=exit`, no drain error, no `WARNING: raft drain` line. The drain call does not return; it is preempted by `os.Exit`. |
| (b) stale desired read returning `ShutdownRestart` (`node_shutdown.go:78-86`) | **Excluded** as the observed exit trigger | Same: no mode is recorded because the process exits 0.7ms after `shutdown observed`. In 6/10 local runs not even the entry line appears. |
| (c) premature `IsRemoved()` on an uncommitted configuration (`node_shutdown.go:100-113`, `node.go:968-979`) | **Refuted as the mechanism producing these timelines; still a code-level hazard** | `IsRemoved()` was never able to be the deciding call: the 100ms wait ticker cannot fire before the process is gone, and the drain entry line itself often does not print. The committed view was never sampled because the listener is closed at +106…113ms. |
| (d) downstream SIGTERM race: embedded NATS `os.Exit(0)` kills the process before the Raft drain | **Established** | NATS handler 10/10; process exit 3–5ms after SIGTERM; drain completed 4/10 locally and 0/6 in the cluster; exact log excerpts in section 3. |

What the data does **not** say: that the upstream `GetConfiguration()`-based
`IsRemoved()` / removed-checker are correct. They remain a real latent hazard
(citations in section 1). The data says this deployment never reaches them: the
process is destroyed before the drain logic executes. Once the signal handling is
corrected, the upstream defect must be re-tested; it may then become the next
observable failure.

## 6. Why the failure is not leader-transfer-specific

- Direct 3→1 removes the leader (server-1 or server-2) plus a follower. Both
  exit together, so no leader-transfer choice can preserve quorum: two of three
  voters are gone within milliseconds.
- Stepwise 2→1 removes only follower server-1 while server-0 keeps leadership;
  leadership transfer never runs on the removed pod. It succeeded here only
  because the removal committed before the Pod was terminated.
- The process-exit race applies identically to leader and follower, so a fix
  limited to "transfer leadership before self-removal" cannot help either case.

## 7. Fixes to propose (none applied in this cycle)

**Downstream prerequisite (this repository, not yet applied):**

1. Start the embedded NATS server with `NoSigs: true` (or coordinate a single
   process-wide signal owner) so `os.Exit(0)` cannot race `Server.Run`.
2. Shut the broker down from `Server.Run` after the drain completes, not from a
   second signal handler.
3. Re-run the gate; only then can the upstream drain be observed.

This is a behaviour change and was deliberately **not** made under the current
"evidence only, keep the gate red" instruction. It is listed so the next cycle
does not misattribute the (now unobservable) upstream defect.

**Upstream (go-raft) latent fix, still recommended but unverified here:**

1. Capture the index of the configuration entry that removed self, then wait
   until `CommittedIndex() >= that index` (or the applied index) before
   `persistTombstone()` and `return ShutdownScaleDown`.
2. Gate `startRemovedChecker` on the same committed index before invoking
   `RemovedCallback`.
3. Optionally expose `CommittedConfiguration()` derived from the log store, as
   this repository's diagnostics do.

## 8. Reproduction

```shell
# Ephemeral k3s gate (the repository's Dagger module):
printf 'grace=120\nmode=experiment-only\n' > tmp/d8-experiment.conf
dagger call -m dagger/gohookbridge raft-lifecycle --source . --version dev
rm tmp/d8-experiment.conf

# Or against an existing 120s install:
RAFT_K8S_E2E=1 RAFT_K8S_EXPERIMENT=1 RAFT_EXPERIMENT_GRACE=120 \
  go test -tags e2e -v -timeout 45m \
  -run 'TestRaft(ScaleDown|StepwiseScaleDown)ExperimentE2E' ./tests/integration

# Local process-exit race, no Kubernetes: section 3.1.
```

What to look for in the cluster logs:

1. `shutdown observed; draining raft before HTTP shutdown`.
2. `Trapped "terminated" signal` within ~0.1ms.
3. `Server Exiting..` within ~1ms.
4. No `RAFT_DRAIN_STATE phase=exit` and no `raft drain completed`.
5. The first `/api/raft/status` poll at +100ms: `connect: connection refused`.
6. For direct 3→1: survivor leaderless for 60s, then a recovery restart; the
   removed IDs are only absent from the latest configuration after recovery.

`GetLogs(previous=true)` was rejected for the removed Pods with
`the server could not find the requested resource (get pods …)` and
`the server rejected our request for an unknown reason (get pods …)` because the
StatefulSet controller had already deleted the Pod object by the time the
fallback ran. The followed stream opened before the scale is the only source of
termination output; it is also why the `Server Exiting..` lines are available.

## 9. Explicitly not claimed

- The upstream `IsRemoved` / removed-checker defect is **not** confirmed as the
  cause of any observed run.
- Any H1–H5 label printed by the experiment is secondary to the raw fields
  above; the stepwise rows carry a known historical-termination artifact.
- No secrets, cluster credentials, or internal hostnames are included.
- No product code, test assertion, or upstream module was changed to make the
  gate green.

## 10. Post-fix addendum: the SIGTERM race is gone, H2 is now observable

**Downstream change applied in this cycle:** the embedded nats-server is created
with `NoSigs: true` (`pkg/nats/broker.go`), so it no longer installs SIGTERM/
SIGINT/SIGHUP handlers. `internal/server.Server.Run` remains the single
process-wide owner; `terminateSelf()` still sends SIGTERM to the same process and
flows through it. A subprocess regression test starts the real embedded NATS
server and proves a SIGTERM (external or `terminateSelf`) does not exit the
process before the drain completes; a cluster harness assertion now requires
`RAFT_DRAIN_STATE phase=enter`, `phase=exit`, and `raft drain completed` in every
removed Pod's followed log stream.

### 10.1 Canonical gate: direct 3→1 fails after the drain runs

The post-fix canonical run (`dagger call ... raft-lifecycle --source . --version
dev`, grace 60, removed leader selected during setup) now shows the drain running
to completion in the removed leader and timing out in the removed follower:

```text
# removed follower gohookbridge-server-2
19:03:50.807575296Z RAFT_DRAIN_STATE phase=enter node_id=gohookbridge-server-2 mode="" drain_error="" is_removed=false latest_self=true committed_available=true committed_self=true committed_config_index=8 commit_index=17 last_index=17 applied_index=17 tombstone=false
...
19:04:40.807838090Z RAFT_DRAIN_STATE phase=exit node_id=gohookbridge-server-2 mode="" drain_error="drain: wait for self removal: context deadline exceeded" is_removed=false latest_self=true committed_available=true committed_self=true committed_config_index=18 commit_index=19 last_index=19 applied_index=19 tombstone=false
19:04:40.807887871Z WARNING: raft drain (): drain: wait for self removal: context deadline exceeded
19:04:40.808929967Z [1] [INF] Initiating Shutdown...
19:04:40.813516117Z [1] [INF] Server Exiting..
```

The follower waited the whole 50s drain budget and exited because its own
removal never committed; it was **not** a premature `IsRemoved()` read
(`is_removed=false`, `latest_self=true`, and the committed configuration still
contained self). The harness fails with:

```text
removed Pod gohookbridge-server-2 must log "raft drain completed" before termination
```

### 10.2 The decisive 120s experiment: H2 in 3/3 direct repetitions

The post-fix 120s D8 experiment (three direct 3→1 repetitions, removed leader
selected during setup) classifies `H2-leader-self-removal` in **3/3** runs. A
representative transition sequence (rep 2) is:

| Time (UTC) | Members | Leader | Term | Committed |
|---|---|---|---|---|
| 19:18:25.9 | 0,1,2 | server-1 | 6 | 36 |
| 19:18:26.1 | 0,2 | server-1 | 6 | 42 |
| 19:18:41.8 | 0,2 | (none) | 6 | 42 |
| 19:18:48.5 | 0,2 | **server-2** | 7 | 44 |
| 19:20:16 | server-2 container terminated | | | |
| 19:20:29–19:20:42 | 0,2 | (none) | 7 | 44 |
| 19:21:40 | survivor server-0 recovery restart | | | |
| 19:21:53.0 | 0 | server-0 | 8 | 48 |

That is: the removed leader (server-1) removes itself and exits; the remaining
removed follower (server-2) wins the next election, but never removes itself, so
the configuration stays `{0,2}` for ~90s until it exits. The survivor then has no
quorum and only recovers by the authorized single-node restart.

### 10.3 Code-level mechanism (upstream)

`DrainForShutdown` only calls `RemoveServer(self)` when the node is leader **at
drain entry**:

```go
// go-raft v1.0.1 node_shutdown.go:92-99
if n.IsLeader() {
    if err := n.RemoveServer(n.nodeID, timeout); err != nil {
        n.logger.Warn("drain: remove self while leader failed; waiting for leader", ...)
    }
}
```

The membership reconciliation loop is disabled while draining:

```go
// go-raft v1.0.1 node_membership.go:311
if !leader || n.draining.Load() {
    continue
}
```

A follower that becomes leader after the original leader self-removes therefore
cannot complete its own scale-down removal. This is the H2 leader-handoff defect,
distinct from the `IsRemoved()`/uncommitted-`GetConfiguration` hazard in sections
1 and 5. The latter is still latent: no run has observed `is_removed=true` while
the committed configuration still contained self.

### 10.4 Disposition

- The downstream signal fix is kept; it is required and independently tested.
- Direct 3→1 with a removed leader is **supported and passing** with
  go-raft v1.1.1. The harness assertion was never relaxed: exact member IDs,
  unchanged cluster identity, no survivor restart/recovery marker, retained
  data, and drain markers for every removed Pod.
- The upstream fixes transfer leadership to a desired survivor, commit the
  removal from the survivor, and catch a lagging removed follower up with the
  missing entry suffix. The old `IsRemoved`/uncommitted-`GetConfiguration` wait
  is replaced by the committed-absence proof, so no downstream workaround is
  introduced or needed.

## 11. v1.1.1 addendum: the lagging-follower observation gap

The v1.1.0 canonical gate still failed one case: a removed follower whose log
had not yet received the removal entry could not advance its commit index from
the leader's zero-entry final notification, so it waited out the drain budget
and exited with `drain: wait for self removal: context deadline exceeded`
(section 10.1). That was upstream issue #7, not a remaining leader-handoff
defect.

`go-raft v1.1.1` fixes it in `notifyRemovalCommit`: when the target's
`AppendEntriesResponse.LastLog < removalIndex`, the leader sends one bounded
catch-up `AppendEntries` with the missing entries from its own retained log
(maximum 1024), the leader's real `PrevLogTerm`, and its `LeaderCommitIndex`.
The removed follower then applies the removal and proves committed absence
before the drain deadline. A compacted prefix, a rejected catch-up, or a gap
above 1024 entries returns `ErrRemovalTargetNotCaughtUp` immediately; the
removal stays committed and the target is a dead-node case for desired-aware
reaping. Optional metrics `raft_removal_catchup_sent_total` and
`raft_removal_target_not_caught_up_total` are registered automatically by the
`observ.PrometheusMetrics` already wired in `internal/server`.

The E2E assertion is unchanged and remains strict: every removed Pod must log
`raft drain completed`. Section 10.1 is therefore a historical v1.1.0 result,
not the current contract.
