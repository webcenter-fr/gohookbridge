# Gohookbridge Quick Start

This guide covers two deployment modes:

- **Local** — run gohookbridge on your machine to relay webhooks to localhost
- **Kubernetes** — deploy gohookbridge server (public endpoint) and/or client inside a cluster

---

## Prerequisites

- Go 1.27+ (for local build)
- `make` (optional, used by the Makefile)
- `kubectl` and a cluster (for Kubernetes deployment)
- A webhook source (e.g., GitHub, GitLab) to send test events

---

## Local Quick Start

### 1. Build

```shell
git clone https://github.com/webcenter-fr/gohookbridge
cd gohookbridge

# Build the binary (requires Node.js 22+ for the Nuxt web build)
make build

# Verify
./bin/gohookbridge --help
```

`make build` runs `nuxt generate` for the admin UI, copies the static output into `internal/web/static/`, and embeds it into the Go binary. Node.js 22+ is required for this step.

Or install directly:

```shell
go install -v github.com/webcenter-fr/gohookbridge@latest
```

### 2. Run the client with smee.io

The simplest way to test gohookbridge locally is to use the free [smee.io](https://smee.io) relay service.

```shell
# 1. Get a smee.io channel URL
#    Visit https://smee.io/new in your browser, or use the gohookbridge client:
./bin/gohookbridge client --new-url

# 2. Start a local service to receive webhooks (example: a simple HTTP echo server)
python3 -m http.server 8080

# 3. In another terminal, start the gohookbridge client
./bin/gohookbridge client https://smee.io/YOUR_CHANNEL_ID http://localhost:8080
```

Webhooks sent to `https://smee.io/YOUR_CHANNEL_ID` will now be forwarded to `http://localhost:8080`.

### 3. Run your own gohookbridge server locally

Instead of relying on smee.io, you can run a local gohookbridge server:

```shell
# Start the server
./bin/gohookbridge server --address 0.0.0.0 --port 3333

# Generate a channel URL
curl http://localhost:3333/new
# → http://localhost:3333/NqybHcEi

# Start the client (in another terminal)
./bin/gohookbridge client http://localhost:3333/NqybHcEi http://localhost:8080

# Send a test webhook
curl -X POST http://localhost:3333/NqybHcEi \
  -H "Content-Type: application/json" \
  -d '{"test": "hello"}'
```

The client receives the webhook and forwards it to `http://localhost:8080`.

### 4. Save and replay payloads

```shell
./bin/gohookbridge client --saveDir /tmp/savedreplay \
  https://smee.io/YOUR_CHANNEL_ID http://localhost:8080

# Replayed payloads are saved as curl scripts in /tmp/savedreplay/
# Run a saved replay:
bash /tmp/savedreplay/1718123456.sh -t http://localhost:8080
```

### 5. Client with health endpoint (for containers/K8s)

```shell
./bin/gohookbridge client --health-port 8081 \
  https://smee.io/YOUR_CHANNEL_ID http://localhost:8080
```

Health check available at `http://localhost:8081/health`.

---

## Kubernetes Quick Start

### Kubernetes with Helm (recommended)

```shell
# Deploy the server
helm install gohookbridge oci://ghcr.io/webcenter-fr/charts/gohookbridge \
  --namespace gohookbridge --create-namespace \
  --set server.enabled=true \
  --set server.publicURL=https://webhook.example.com

# Deploy server + client
helm install gohookbridge oci://ghcr.io/webcenter-fr/charts/gohookbridge \
  --namespace gohookbridge --create-namespace \
  --set server.enabled=true \
  --set server.publicURL=https://webhook.example.com \
  --set client.enabled=true \
  --set client.channelURL=https://webhook.example.com/my-channel \
  --set client.targetURL=http://my-service:8080

# Verify
kubectl get pods -n gohookbridge
helm status gohookbridge -n gohookbridge
```

### Validate with Dagger

Build, push, and validate a release with the repository's Dagger module
(requires a Docker daemon). The pipeline builds and validates all three images
(server, client, proxy):

```shell
VERSION=$(git describe --tags --abbrev=0 2>/dev/null | sed 's/^v//'); \
[ -z "$VERSION" ] && VERSION=dev
dagger call -m dagger/gohookbridge ci --source . --version "$VERSION" \
  --registry-username "$GHCR_USERNAME" --registry-password env:GHCR_TOKEN \
  > tmp/dagger-validation-report.md
```

The validation runs on an ephemeral k3s cluster that is torn down
automatically when the call ends. The GHCR password is passed as a Dagger
Secret reference (`env:GHCR_TOKEN` or `file:path`) — never a plaintext
value. Pass `--skip-push` to skip the GHCR push (build + validation only,
no credentials needed).

### High Availability with Helm (3 replicas)

The chart defaults to `server.replicas: 3` and deploys the server as a StatefulSet with a headless Service and per-pod Raft PVCs. Each pod binds `0.0.0.0:6001`, advertises its pod FQDN (`--raft-advertise-addr`), and derives both Raft desired peers and NATS routes from live `StatefulSet.spec.replicas` (`--raft-statefulset-name` / `--raft-headless-service` / `--raft-namespace`). There are no replica-derived static `--raft-peers`/`--nats-routes` args. Raft TLS is mandatory (`server.raft.tls.enabled: true`) and new installs use managed self-signed TLS with one managed bootstrap/keyring Secret. For a home/lab cluster, keep the environment-specific values in a gitignored `helm/gohookbridge/values-home.yaml`:

```yaml
fullnameOverride: gohookbridge
server:
  replicas: 3
  publicURL: "https://gohookbridge-test.home.webcenter.fr"
  bootstrap:
    enabled: true
    config:
      global:
        server:
          behind_reverse_proxy: true
      users:
        - username: admin
          password: CHANGE_ME
          roles: [admin]
          channels: ["*"]
  ingress:
    enabled: true
    className: traefik
    hosts: ["gohookbridge-test.home.webcenter.fr"]
    tls:
      - hosts: ["gohookbridge-test.home.webcenter.fr"]
        secretName: gohookbridge-test-tls
```

```shell
helm upgrade --install gohookbridge ./helm/gohookbridge \
  --namespace gohookbridge --create-namespace \
  --values helm/gohookbridge/values-home.yaml

# Verify the rendered peer/route strings before applying. Offline rendering
# must advertise the admission API the default secretCreateGuard requires
# (a real cluster satisfies this through discovery automatically).
helm template gohookbridge ./helm/gohookbridge \
  --namespace gohookbridge \
  --api-versions admissionregistration.k8s.io/v1/ValidatingAdmissionPolicy \
  --values helm/gohookbridge/values-home.yaml \
  | grep -A1 'raft-advertise-addr\|raft-replicas\|raft-tls-ca-secret\|raft-tls-pki-mode\|raft-termination-grace-period\|path: /readyz\|path: /startup'
```

Each pod gets its own Raft data volume via `volumeClaimTemplates`. Scaling the StatefulSet up or down (for example 3→2, 3→1, or back) is reconciled by the leader's join loop against the live desired set. During a healthy scale-down every removed ordinal is undesired, so the desired leader commits each removal one at a time; a removed leader first transfers to a healthy desired survivor. The departing pod only observes its own committed removal (`go-raft v1.1.1`), so the survivor keeps its Pod, UID, cluster identity, and data, and no recovery restart occurs. A lagging removed follower is caught up by the leader's bounded final notification before it proves absence. Stepwise 3→2→1 remains supported as an additional case.

Single-node recovery is reserved for *pre-existing* quorum loss: if the survivor cannot contact a leader and `spec.replicas == 1` has been confirmed through the Kubernetes API for `--raft-leader-wait-timeout`, it restarts once and forces the configuration to itself with `RecoverCluster` (replicated config is preserved). A recovery bumps a cluster *generation* kept in the raft CA Secret; when the other pods return they notice the new generation, clear their now-stale configuration, and rejoin, so scaling back up re-adds them automatically. The chart grants the server ServiceAccount `get`/`update` on the CA Secret and `get` on its StatefulSet for these checks (`server.raft.tls.enabled`). If the cluster loses quorum while `spec.replicas > 1` (for example two PVCs are deleted at once), delete the PVCs and use `--set server.raft.recoveryMode=true` as described below. Dead **non-desired** servers are reaped after `server.raft.desiredPeerReapAfterSeconds` (0 = `2 × terminationGracePeriodSeconds`, 120s at 60s); a desired pod that is merely unreachable is never reaped.

A managed dual-trust CA migration must hold the automatic rotation at explicit
evidence points. Set `server.raft.tls.keyringRotationGate` to `staged`,
`active-dual`, or `prune` for those holds; the default `off` keeps ordinary
rotation. The gate is rendered as a StatefulSet argument, so a change is applied
by `helm upgrade` + rollout, never by editing the managed Secret. It only
withholds a transition and never bypasses the installation gate; prune is the
point of no return for ordinary old-leaf rollback. Manual TLS mode requires
`off`. The full runbook, cluster-ID derivation, KEK cautions, and read-only
verifier are in [docs/raft-operations.md](docs/raft-operations.md).

#### NetworkPolicy and server egress

The server calls the Kubernetes API at startup (live desired peers, managed
bootstrap Secret, generation store) and at runtime, so the server needs egress
to the API. With `networkPolicy.enabled=true` the chart renders the complete
server egress allow-list: DNS (UDP/TCP 53), every Kubernetes API
frontend/backend address on its own TCP port, and the same release's server
Pods on the Raft, NATS cluster, and internal HTTP ports. The API pairs come
from **both** the `default/kubernetes` Service ClusterIPs/ports and the
EndpointSlice addresses labelled `kubernetes.io/service-name=kubernetes`/ports,
because CNIs such as kube-router evaluate egress after DNAT. A normal
`helm install`/`upgrade` with permission to read the Service and list
EndpointSlices works with no extra values.

Offline renderers have no lookup result. If you use `helm template`, Argo CD,
or `helm install --dry-run=client` with NetworkPolicy enabled, supply the
complete frontend+backend list explicitly:

```shell
helm template gohookbridge ./helm/gohookbridge \
  --set networkPolicy.enabled=true \
  --set-json 'networkPolicy.kubernetesApiEndpoints=[{"address":"10.43.0.1","port":443},{"address":"192.168.0.1","port":6443}]'
```

Each entry is one literal host address and one TCP port; IPv4 renders `/32`,
IPv6 `/128`. A non-empty list is the complete rule set and disables lookup.
Without either source the render fails closed instead of widening egress to
`0.0.0.0/0` or a service-wide CIDR. `networkPolicy.kubernetesApiCIDR` is no
longer supported and fails with a migration message.

External integrations stay opt-in. Add the OIDC provider (discovery, JWKS,
token, userinfo) or any other outbound endpoint to
`networkPolicy.serverEgressCIDRs`:

```yaml
networkPolicy:
  enabled: true
  # Empty = lookup both the Service and the label-selected EndpointSlice.
  kubernetesApiEndpoints:
    - address: 10.43.0.1    # default/kubernetes ClusterIP (pre-DNAT)
      port: 443
    - address: 192.168.0.1  # real API endpoint (post-DNAT)
      port: 6443
  serverEgressCIDRs:
    - 203.0.113.0/24             # e.g. an OIDC provider or outbound API
```

With `networkPolicy.enabled=false` the chart renders no NetworkPolicy at all
and relies on the cluster default, which may allow all egress.

#### Migrating an existing cluster to DNS discovery

> **Do not scale to zero or delete PVCs to migrate.** That destroys at-rest data
> and is not a supported upgrade path. Current releases derive membership from
> live `StatefulSet.spec.replicas`, so pod restarts self-heal through DNS
> re-resolution and membership reconciliation without resetting storage.

Existing manual-certificate installs migrate one pod at a time through the
managed Secret, keeping the same CA, and only then optionally move to
self-signed. Follow the exact preconditions, import/rollback commands, and
verification steps in [docs/raft-operations.md](docs/raft-operations.md). Never
delete a PVC as a rollback shortcut.

### Server and client (Helm)

The server and client are deployed with the Helm chart (see the "Kubernetes
with Helm" and "High Availability with Helm" sections above). The chart renders
the server as a StatefulSet and exposes all configuration through values:

- `server.publicURL`, `server.ingress`, `server.publicIngress` — public endpoint +
  standard/internal Ingress/TLS + public (webhook-only) Ingress/TLS
- `imagePullSecrets` — docker-registry Secret names for private image registries
- `server.bootstrap.config` — admin user, projects, and global settings
  (bootstrap.yaml content, stored in a Secret)
- `client.channelURL` / `client.targetURL` — client forwarding source/target

See [`helm/gohookbridge/values.yaml`](./helm/gohookbridge/values.yaml) for the
full option list, and the [README](./README.md#bootstrap-configuration) for the
`bootstrap.yaml` format.

### High Availability Server (multi-instance with Raft + NATS)

For production deployments with multiple replicas:

```yaml
# ha-server.yaml
apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: gohookbridge-server
spec:
  serviceName: gohookbridge-server
  replicas: 3
  selector:
    matchLabels:
      app: gohookbridge-server
  template:
    metadata:
      labels:
        app: gohookbridge-server
    spec:
      containers:
      - image: ghcr.io/webcenter-fr/gohookbridge:main
        name: gohookbridge-server
        args:
        - server
        - --address=0.0.0.0
        - --port=3333
        - --public-url=https://webhook.example.com
        - --raft-dir=/data/raft
        - --raft-node-id=$(POD_NAME)
        # Bind on all interfaces; advertise the pod's stable DNS name.
        - --raft-bind-addr=0.0.0.0:6001
        - --raft-advertise-addr=$(POD_NAME).gohookbridge-server:6001
        - --raft-replicas=3
        - --raft-statefulset-name=gohookbridge-server
        - --raft-headless-service=gohookbridge-server
        - --raft-namespace=$(POD_NAMESPACE)
        - --raft-cluster-domain=cluster.local
        - --raft-leader-wait-timeout=60s
        - --raft-performance-multiplier=5.0
        - --raft-tls-enabled
        - --raft-tls-ca-secret=gohookbridge-server-raft-keyring
        - --raft-tls-pki-mode=self-signed
        - --raft-termination-grace-period=60s
        - --at-rest-key-file=/etc/gohookbridge/kek/key.json
        - --nats-port=4222
        - --nats-cluster-port=6222
        - --bootstrap-config-file=/etc/gohookbridge/bootstrap.yaml
        env:
        - name: POD_NAME
          valueFrom:
            fieldRef:
              fieldPath: metadata.name
        - name: POD_NAMESPACE
          valueFrom:
            fieldRef:
              fieldPath: metadata.namespace
        ports:
        - containerPort: 3333
          name: http
        - containerPort: 6001
          name: raft
        - containerPort: 4222
          name: nats
        - containerPort: 6222
          name: nats-cluster
        volumeMounts:
        - mountPath: /data/raft
          name: raft-data
        - mountPath: /etc/gohookbridge
          name: bootstrap
      volumes:
      - name: bootstrap
        configMap:
          name: gohookbridge-bootstrap
  volumeClaimTemplates:
  - metadata:
      name: raft-data
    spec:
      accessModes: ["ReadWriteOnce"]
      resources:
        requests:
          storage: 1Gi
---
apiVersion: v1
kind: Service
metadata:
  name: gohookbridge-server
spec:
  clusterIP: None
  # Required so each pod's DNS name resolves before its readiness probe passes
  # (Raft binds/advertises that name at startup).
  publishNotReadyAddresses: true
  ports:
  - name: raft
    port: 6001
  - name: nats-cluster
    port: 6222
  selector:
    app: gohookbridge-server
---
apiVersion: v1
kind: Service
metadata:
  name: gohookbridge-server-public
spec:
  ports:
  - name: http
    port: 80
    targetPort: 3333
  selector:
    app: gohookbridge-server
  type: ClusterIP
```

Apply the HA deployment:

```shell
kubectl apply -f ha-server.yaml
```

> The raw manifest above enables Raft mTLS, so the pod's ServiceAccount needs
> namespace-scoped Secret `create` plus `get`/`update` on the one managed
> bootstrap Secret (the Helm chart creates this Role/RoleBinding
> automatically). Kubernetes RBAC cannot name-scope `create`; the Helm chart
> also installs a default-on ValidatingAdmissionPolicy/binding that limits that
> grant to the exact managed Secret; a raw manifest deployment must install an
> equivalent policy or is not production-supported. Without the RBAC, ordinal 0
> cannot create and share the internal CA and the cluster will not form.

**Port layout for HA deployments:**

| Port | Protocol | Purpose |
|------|----------|---------|
| 3333 | HTTP | Webhook ingestion + SSE + Admin UI |
| 6001 | TCP (Raft) | Configuration consensus |
| 4222 | TCP (NATS client) | In-process NATS client (localhost only) |
| 6222 | TCP (NATS cluster) | Inter-node NATS routes |

---

## Next Steps

- **Full documentation**: [README.md](./README.md)
- **Architecture**: [design.md](./design.md)
- **Security reference**: [SECURITY.md](./SECURITY.md)
- **System services**: [misc/README.md](./misc/README.md)
