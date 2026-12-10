# Sagax Helm charts

Sagax ships two independent charts because the broker and the agents normally
run in different clusters:

| Chart | Purpose | Install where |
|-------|---------|---------------|
| [`sagax-broker`](./sagax-broker) | Deploys `sagaxd` with mTLS, an optional state volume and a Service | Central management cluster |
| [`sagax-agent`](./sagax-agent) | Deploys the heartbeat agent, TokenRequest RBAC and mTLS material | Every managed cluster |

## Prerequisites

- Helm 3.8 or newer
- Kubernetes 1.22 or newer (the agent's `tokenrequest` mode uses the stable
  TokenRequest API)
- Container images built from `deploy/docker/*.Dockerfile` and pushed to a
  registry reachable by the target clusters
- A certificate bundle from `deploy/certs/gen-certs.sh` (or your own CA)

The charts default to `sagax-broker` and `sagax-agent` with the chart
`appVersion`. Override them when your images live in a registry:

```bash
--set image.repository=registry.example.com/sagax/broker \
--set image.tag=0.1.0
```

## Container images

The charts do not build images. Build and push both images to a registry that
each target cluster can reach, then override `image.repository` and
`image.tag` when installing:

```bash
make build
docker build -f deploy/docker/broker.Dockerfile -t registry.example.com/sagax/broker:0.1.0 .
docker push registry.example.com/sagax/broker:0.1.0
docker build -f deploy/docker/agent.Dockerfile -t registry.example.com/sagax/agent:0.1.0 .
docker push registry.example.com/sagax/agent:0.1.0
```

## 1. Generate certificates

The broker certificate must contain every address that agents and CLI clients
use. Set `BROKER_IP` to the address that agents can reach (for example a node
IP when using NodePort, or a load balancer IP).

```bash
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
  ./deploy/certs/gen-certs.sh deploy/certs/out
```

`gen-certs.sh` also accepts `BROKER_SANS` for extra comma-separated openssl
SAN entries. For example, to allow in-cluster access through the Service DNS
name:

```bash
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
BROKER_SANS='DNS:sagax-broker.sagax-system.svc,DNS:sagax-broker.sagax-system.svc.cluster.local' \
  ./deploy/certs/gen-certs.sh deploy/certs/out
```

`gen-certs.sh` creates:

| File | Consumers |
|------|-----------|
| `ca.crt`, `ca.key` | Broker trust anchor and agent roots; `ca.key` signs enrolled CLI certificates |
| `broker.crt`, `broker.key` | `sagax-broker` chart |
| `agent.crt`, `agent.key` | `sagax-agent` chart; `agent.crt` carries `OU=agent` so it may report SSH targets |
| `cli.crt`, `cli.key` | Static `sagax` CLI identity (optional; enrollment is recommended) |
| `ssh_user_ca`, `ssh_user_ca.pub` | OpenSSH user CA for the broker and node `sshd` (optional; only when SSH signing is enabled) |

## 2. Install the broker

Install into the cluster that hosts the broker. Use `--kubeconfig` if your
current context points somewhere else.

```bash
export CERT_DIR=$PWD/deploy/certs/out

helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.caKey="$CERT_DIR/ca.key" \
  --set-file tls.cert="$CERT_DIR/broker.crt" \
  --set-file tls.key="$CERT_DIR/broker.key" \
  --set enrollment.enabled=true \
  --set enrollment.kubernetes.enabled=true \
  --set persistence.enabled=true
```

`enrollment.enabled` lets CLI users run `sagax login` with a one-time token
instead of receiving `cli.crt` and `cli.key`. See the chart README for the
ServiceAccount and token-file methods. Omit `--enrollment.*` to keep the
static-certificate workflow.

The default Service is `ClusterIP`. If agents run in other clusters, expose it
and make sure the certificate SANs match the address they use:

```bash
  --set service.type=NodePort \
  --set service.nodePort=30443
```

or use `service.type=LoadBalancer` with `service.loadBalancerIP` or a hostname
in the certificate.

To use an existing Secret instead of inline PEM values, set
`tls.existingSecret` to a Secret containing `ca.crt`, `tls.crt` and `tls.key`
(plus `ca.key` when enrollment is enabled).

## 3. Install an agent

Install once per managed cluster, using that cluster's kubeconfig. The
`tokenrequest` mode is the default and does not need a pre-provisioned admin
kubeconfig.

```bash
export KUBECONFIG_SOURCE=/path/to/cluster-a-kubeconfig
export CERT_DIR=$PWD/deploy/certs/out

CLUSTER_UID="$(kubectl --kubeconfig "$KUBECONFIG_SOURCE" \
  get namespace kube-system -o jsonpath='{.metadata.uid}')"

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig "$KUBECONFIG_SOURCE" \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key"
```

The agent chart creates:

- a ServiceAccount for the agent pod;
- a `sagax-agent-credential` ServiceAccount bound to `cluster-admin`
  (configurable with `credentials.clusterRole`);
- a Role/RoleBinding that only allows the agent identity to create tokens for
  that credential ServiceAccount.

### File mode alternative

If you cannot use TokenRequest, mount a pre-provisioned cluster-admin
kubeconfig instead:

```bash
helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig "$KUBECONFIG_SOURCE" \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set credentials.mode=file \
  --set-file credentials.kubeconfig=/tmp/sagax-runtime/admin-kubeconfig-a \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key"
```

Use `credentials.kubeconfigExistingSecret` to reference a Secret with a
`kubeconfig` key instead of passing the kubeconfig inline.

## 4. Verify

```bash
kubectl -n sagax-system rollout status deployment/sagax-broker
kubectl -n sagax-system rollout status deployment/sagax-agent

export SAGAX_BROKER_URL=https://192.168.128.103:8443
export SAGAX_CA_FILE=$CERT_DIR/ca.crt
export SAGAX_CERT_FILE=$CERT_DIR/cli.crt
export SAGAX_KEY_FILE=$CERT_DIR/cli.key
sagax ls --json
```

Render a chart locally without touching a cluster:

```bash
helm template sagax-agent deploy/helm/sagax-agent \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid=uid-a \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy
```

From the repository root, `make helm-lint` lints both charts and
`make helm-test` renders them with scheduling, file-mode and insecure overrides
and asserts the output.

## Testing without TLS (insecure)

Every chart refuses plaintext by default. For an isolated test cluster where
certificates are in the way, opt in explicitly on both sides:

```bash
helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set insecure.enabled=true --set insecure.allowNonLoopback=true \
  --set service.type=NodePort --set service.nodePort=30443

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig "$KUBECONFIG_SOURCE" \
  --set broker.url=http://192.168.128.103:30443 \
  --set broker.insecure=true \
  --set cluster.name=a --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443
```

No `tls.*` values are needed. On the CLI host, write
`{"broker_url": "http://192.168.128.103:30443", "insecure": true}` to
`~/.config/sagax/config.json`, or run
`SAGAX_INSECURE=true SAGAX_BROKER_URL=http://192.168.128.103:30443 sagax ls --json`.

Guardrails: `insecure` only unlocks `http://`; `https://` broker URLs still
require full mTLS material. The broker chart refuses `insecure.enabled=true`
without `insecure.allowNonLoopback=true` because its listener binds every
interface. The agent's TokenRequest connection to the Kubernetes API stays on
`https://`. Plaintext mode carries cluster admin credentials in the clear, so
never enable it outside an isolated test environment.

## Values

- [`sagax-broker` values](./sagax-broker/README.md#values)
- [`sagax-agent` values](./sagax-agent/README.md#values)

## Roadmap

- [ ] Ingress support for the broker. mTLS requires TCP/TLS passthrough; a
  standard HTTP Ingress cannot forward client certificates. Until then, use
  NodePort or LoadBalancer.

## Security notes

- The broker and agents only speak TLS 1.3 with client certificates by
  default. Plaintext exists solely behind the explicit `insecure.enabled` /
  `broker.insecure` opt-in documented above, and must stay limited to isolated
  test environments.
- In `tokenrequest` mode the agent pod can mint cluster-admin tokens. Treat it
  as a privileged workload and restrict who can exec into or modify it.
- The broker state file (when `persistence.enabled=true`) contains cluster
  credentials. Use an encrypted, access-controlled volume and avoid enabling
  persistence unless you need it.
- The TLS Secrets contain private keys. Limit `get` access to them.
