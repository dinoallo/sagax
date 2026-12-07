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
| `ca.crt` | Broker trust anchor, agent and CLI roots |
| `broker.crt`, `broker.key` | `sagax-broker` chart |
| `agent.crt`, `agent.key` | `sagax-agent` chart |
| `cli.crt`, `cli.key` | `sagax` CLI |

## 2. Install the broker

Install into the cluster that hosts the broker. Use `--kubeconfig` if your
current context points somewhere else.

```bash
export CERT_DIR=$PWD/deploy/certs/out

helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/broker.crt" \
  --set-file tls.key="$CERT_DIR/broker.key" \
  --set persistence.enabled=true
```

The default Service is `ClusterIP`. If agents run in other clusters, expose it
and make sure the certificate SANs match the address they use:

```bash
  --set service.type=NodePort \
  --set service.nodePort=30443
```

or use `service.type=LoadBalancer` with `service.loadBalancerIP` or a hostname
in the certificate.

To use an existing Secret instead of inline PEM values, set
`tls.existingSecret` to a Secret containing `ca.crt`, `tls.crt` and `tls.key`.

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
`make helm-test` renders them with scheduling and file-mode overrides and
asserts the output.

## Values

- [`sagax-broker` values](./sagax-broker/README.md#values)
- [`sagax-agent` values](./sagax-agent/README.md#values)

## Roadmap

- [ ] Ingress support for the broker. mTLS requires TCP/TLS passthrough; a
  standard HTTP Ingress cannot forward client certificates. Until then, use
  NodePort or LoadBalancer.

## Security notes

- The broker and agents only speak TLS 1.3 with client certificates; there is
  no plaintext listener.
- In `tokenrequest` mode the agent pod can mint cluster-admin tokens. Treat it
  as a privileged workload and restrict who can exec into or modify it.
- The broker state file (when `persistence.enabled=true`) contains cluster
  credentials. Use an encrypted, access-controlled volume and avoid enabling
  persistence unless you need it.
- The TLS Secrets contain private keys. Limit `get` access to them.
