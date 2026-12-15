# Deploying the sagax broker and agent

Part of the Sagax documentation: see the [README](../README.md) for the quick
start and the [user guide](user-guide.md) for the CLI side. Run all commands
from the repository root unless noted otherwise.

*Audience: platform operators who run the broker and register clusters with
it.*

## Deployment overview

One broker serves many clusters and many users; every managed cluster runs one
agent that registers it. The charts are independent because the broker and the
agents usually run in different clusters.

| Component | Runs where | Replicas | Needs |
|-----------|------------|----------|-------|
| `sagaxd` (broker) | A management cluster, or a host that every managed cluster can reach | exactly 1 | `ca.crt`, `broker.crt`, `broker.key`, an address covered by the certificate SANs; `ca.key` when enrollment is enabled |
| `sagax-agent` | Every managed cluster | exactly 1 | Broker URL, `ca.crt`, `agent.crt`, `agent.key`, cluster name and UID, an externally reachable API server address |
| `sagax` CLI | Each user's machine ([Part 1](user-guide.md)) | - | Broker URL and a one-time enrollment token (`sagax login`), or static `ca.crt`, `cli.crt`, `cli.key` |

All certificates are signed by the same CA. `deploy/certs/gen-certs.sh`
creates a test CA and the three certificate pairs; CLI certificates are
normally issued by the broker through enrollment, and `cli.crt`/`cli.key`
from the script are the static fallback. You can also use your own CA. Both
charts are linted and rendered by `make helm-lint` and `make helm-test` from
the repository root; the full chart guide is
[`deploy/helm/README.md`](../deploy/helm/README.md).

## Prerequisites

- Helm 3.8+ (recommended), or Docker to run the broker on a host
- `kubectl` with a `cluster-admin` kubeconfig for the broker cluster and for
  every managed cluster
- OpenSSL for the test CA (`deploy/certs/gen-certs.sh`)
- Container images for `sagaxd` and `sagax-agent` in a registry that the
  target clusters can reach (built from `deploy/docker/*.Dockerfile`)
- Go 1.23+ only when building from source (see
  [Build from source](#build-from-source))

## Build from source

Only needed when you build the images or run the binaries yourself.

```bash
make build
# If the default Go cache is read-only in your sandbox:
GOCACHE=/tmp/go-build GOPATH=/tmp/gopath make build
```

Binaries are written to `bin/` (`sagaxd`, `sagax-agent`, `sagax`). The
Dockerfiles under `deploy/docker/` package these binaries, so run `make build`
before `docker build`.

## Deploy the broker

The broker is a singleton: one instance per environment, reachable from every
agent pod and every CLI host.

### Generate certificates

Set `BROKER_IP` to an address the cluster can reach. The broker certificate
must contain that IP in its SAN.

```bash
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
  ./deploy/certs/gen-certs.sh deploy/certs/out
```

Set `BROKER_SANS` to add extra comma-separated openssl SAN entries, for
example Service DNS names used by in-cluster Helm deployments.

Generated files:

| File | Used by | Mode |
|------|---------|------|
| `ca.crt`, `ca.key` | broker trust anchor, agent roots; `ca.key` also signs enrolled CLI certificates | `0644`, `0600` |
| `broker.crt`, `broker.key` | `sagaxd` server certificate | `0644`, `0600` |
| `agent.crt`, `agent.key` | `sagax-agent` client certificate | `0644`, `0600` |
| `cli.crt`, `cli.key` | static `sagax` CLI client certificate (optional; enrollment is recommended) | `0644`, `0600` |

### Install the broker with Helm

Install into the cluster that hosts the broker. If the image lives in a
registry, add `--set image.repository=... --set image.tag=...` to the
command:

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
instead of receiving `cli.crt` and `cli.key`; `tls.caKey` is required because
the broker signs those certificates. See
[Certificate enrollment](#certificate-enrollment) and the chart README for
the ServiceAccount and token-file methods. Omit `--enrollment.*` and
`tls.caKey` to keep the static-certificate workflow.

Agents in other clusters cannot reach the default `ClusterIP` Service. Expose
it as `NodePort` or `LoadBalancer` and make sure the address they use is in
the broker certificate SANs:

```bash
  --set service.type=NodePort \
  --set service.nodePort=30443
```

With `tls.existingSecret`, the Secret must contain `ca.key` as well when
enrollment is enabled. Probes, state persistence and all values:
[`sagax-broker/README.md`](../deploy/helm/sagax-broker/README.md).

### Run on a host with Docker or a bare binary

The Dockerfile packages the prebuilt binary, so run `make build` first
(see [Build from source](#build-from-source)).

The broker must listen on an address reachable by the agent pods. The
examples use `192.168.128.103:8443`. For a certificate-free test setup see
[Insecure plaintext mode](#insecure-plaintext-mode-testing-only). The
commands below also enable enrollment with a token file on the state volume;
drop the `--enroll*` flags to serve static certificates only (see
[Certificate enrollment](#certificate-enrollment)).

Docker with host networking is the most reliable way to keep the broker alive:

```bash
docker build -f deploy/docker/broker.Dockerfile -t sagax-broker:dev .
mkdir -p deploy/runtime
docker run -d --name sagax-broker --network host \
  -v "$PWD/deploy/certs/out:/certs:ro" \
  -v "$PWD/deploy/runtime:/state" \
  sagax-broker:dev \
  --listen 192.168.128.103:8443 \
  --ca /certs/ca.crt --cert /certs/broker.crt --key /certs/broker.key \
  --state-file /state/state.json \
  --enroll --ca-key /certs/ca.key \
  --enroll-token-file /state/tokens.json --enroll-state-file /state/enroll-state.json \
  --stale-after 60s --offline-after 300s
```

For SSH signing, add `--ssh --ssh-user-ca-key /certs/ssh_user_ca
--ssh-policy-file /state/ssh-policy.json` and put the OpenSSH user CA in
`deploy/certs/out` and the policy in `deploy/runtime`. `scripts/run-broker.sh`
enables this with `SSH_ENABLED=true`.

Or run the binary directly:

```bash
./bin/sagaxd \
  --listen 192.168.128.103:8443 \
  --ca deploy/certs/out/ca.crt \
  --cert deploy/certs/out/broker.crt \
  --key deploy/certs/out/broker.key \
  --state-file deploy/runtime/state.json \
  --enroll --ca-key deploy/certs/out/ca.key \
  --enroll-token-file deploy/runtime/tokens.json \
  --enroll-state-file deploy/runtime/enroll-state.json \
  --stale-after 60s --offline-after 300s
```

`deploy/runtime/` is gitignored because the optional state file contains
credentials. Omit `--state-file` for in-memory-only operation.

### Issue CLI identities

Preferred: mint a one-time enrollment token and hand it to the user, who runs
`sagax login` (see [Certificate enrollment](#certificate-enrollment)). The
token is short-lived and single-use, so no long-lived secret is distributed:

```bash
./bin/sagax token new --ttl 1h --subject alice \
  --ca deploy/certs/out/ca.crt --out deploy/runtime/tokens.json
```

Static alternative (break-glass): give users the broker URL together with
`ca.crt`, `cli.crt`, and `cli.key`; they only need the `sagax` CLI (see
[Part 1](user-guide.md)). Keep `ca.key`,
`broker.key`, and `agent.key` with the platform.

## Deploy the agent

Install one agent in each managed cluster. It sends a heartbeat every 15s and
reports the cluster's `cluster-admin` credential. The default `tokenrequest`
mode lets the agent mint short-lived tokens in-cluster through the TokenRequest
API, so no admin kubeconfig has to be copied around. `file` mode, which mounts
a pre-provisioned kubeconfig, is only the fallback for clusters where
TokenRequest is not an option (see
[Agent credential modes](#agent-credential-modes)).

### Build and push the agent image

Run `make build` first (see [Build from source](#build-from-source)).
The cluster's containerd must be able to pull the image. The examples use the
internal registry already configured in the test cluster.

```bash
docker build -f deploy/docker/agent.Dockerfile \
  -t registry.dev-1.internal:5000/sagax/agent:dev .
docker push registry.dev-1.internal:5000/sagax/agent:dev
```

### Install the agent with Helm

Install once per managed cluster. The commands use `KUBECONFIG_SOURCE` only to
target that cluster without touching the global kubeconfig or switching your
current context; if your context already points at it, drop the variable and
the `--kubeconfig` flags. The chart defaults to `credentials.mode=tokenrequest`
and creates the RBAC for it, so no admin kubeconfig is involved. If the image
lives in a registry, add `--set image.repository=... --set image.tag=...` to
the command:

```bash
export KUBECONFIG_SOURCE=/tmp/sagax-kubeconfig-source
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

The chart creates:

- a `sagax-agent` ServiceAccount used by the agent pod;
- a `sagax-agent-credential` ServiceAccount bound to `cluster-admin` (override
  with `credentials.clusterRole`);
- a Role/RoleBinding that only allows the agent identity to create tokens for
  `sagax-agent-credential`.

For `file` mode set `credentials.mode=file` together with
`credentials.kubeconfig` or `credentials.kubeconfigExistingSecret`. Scheduling
overrides, insecure mode and the full value reference: see
[`deploy/helm/README.md`](../deploy/helm/README.md) and
[`sagax-agent/README.md`](../deploy/helm/sagax-agent/README.md).

### Deploy with the script: tokenrequest mode (recommended)

`scripts/deploy-agent.sh` applies the namespace, the TLS Secret, the RBAC and
the agent Deployment with `kubectl` directly, without Helm. All `kubectl`
calls use the explicit `--kubeconfig` source, so the global kubeconfig is
never modified. Every setting is an environment variable; the defaults are
listed at the top of the script.

`CREDENTIAL_MODE` defaults to `tokenrequest` in the script; the line is shown
below for clarity. The bare agent binary still defaults to `file`, but the
Deployment always sets `KUBECONFIG_SOURCE` explicitly. The mode requires a
Kubernetes version with the stable TokenRequest API (v1.22+) and creates:

- a `sagax-agent` ServiceAccount used by the agent pod;
- a `sagax-agent-credential` ServiceAccount bound to `cluster-admin` (override
  with `CREDENTIAL_CLUSTER_ROLE`);
- a Role/RoleBinding that only allows the agent identity to create tokens for
  `sagax-agent-credential`.

The agent calls the TokenRequest API with its own projected token, builds a
kubeconfig pointing at `API_SERVER`, sets `DEFAULT_NAMESPACE` as the context
namespace, and rotates the token before it expires. The external API server
certificate must be signed by the cluster CA mounted at
`/var/run/secrets/kubernetes.io/serviceaccount/ca.crt`.

```bash
CREDENTIAL_MODE=tokenrequest \
KUBECONFIG_SOURCE=/tmp/sagax-kubeconfig-source \
CERT_DIR=$PWD/deploy/certs/out \
CLUSTER_NAME=a \
CLUSTER_UID=$(kubectl --kubeconfig /tmp/sagax-kubeconfig-source \
  get namespace kube-system -o jsonpath='{.metadata.uid}') \
BROKER_URL=https://192.168.128.103:8443 \
API_SERVER=https://192.168.129.28:6443 \
./scripts/deploy-agent.sh
```

Optional settings: `TOKEN_EXPIRATION` (default `1h`, Kubernetes minimum
`10m`), `TOKEN_REFRESH_BEFORE` (default half the lifetime),
`TOKEN_AUDIENCES`, and `TOKEN_SERVICE_ACCOUNT`.

The agent runs as a single-replica Deployment in `sagax-system` with
`strategy: Recreate`, so a `cluster_uid` change cannot race with the old
record.

### Deploy with the script: file mode (alternative)

Only for clusters where the agent cannot call the TokenRequest API. Select it
with `CREDENTIAL_MODE=file`; it is not the script's default. First create the
admin kubeconfig from a copy of your own kubeconfig. The script reads the
source through `kubectl --kubeconfig` and does not modify it; the `server`
field is rewritten to the externally reachable API server (never
`kubernetes.default.svc`).

```bash
cp ~/.kube/config /tmp/sagax-kubeconfig-source
python3 scripts/make-admin-kubeconfig.py \
  --source /tmp/sagax-kubeconfig-source \
  --out /tmp/sagax-runtime/admin-kubeconfig-a \
  --cluster-name a \
  --server https://192.168.129.28:6443
```

```bash
CREDENTIAL_MODE=file \
KUBECONFIG_SOURCE=/tmp/sagax-kubeconfig-source \
CERT_DIR=$PWD/deploy/certs/out \
ADMIN_KUBECONFIG=/tmp/sagax-runtime/admin-kubeconfig-a \
CLUSTER_NAME=a \
CLUSTER_UID=$(kubectl --kubeconfig /tmp/sagax-kubeconfig-source \
  get namespace kube-system -o jsonpath='{.metadata.uid}') \
BROKER_URL=https://192.168.128.103:8443 \
API_SERVER=https://192.168.129.28:6443 \
./scripts/deploy-agent.sh
```

### Verify

```bash
kubectl -n sagax-system rollout status deployment/sagax-agent
sagax ls --json                     # the cluster must report "healthy"
sagax exec a -- kubectl get nodes
```

If the cluster stays `offline`, check that the agent pod can reach
`broker.url` and that the address matches a certificate SAN:
`kubectl -n sagax-system logs deployment/sagax-agent`.

## Certificate enrollment

Every `https://` connection still requires mTLS. Enrollment only changes how
a CLI user obtains the client certificate, replacing three operator-issued
files with a one-time credential.

```text
operator                             user / sagax CLI                sagaxd
   |                                        |                          |
   | sagax token new --ca ca.crt            |                          |
   |   -> sagax1.<id>.<secret>.<ca-pin>     |                          |
   |---------------------------------------->|                          |
   |                                        | POST /v1/enroll          |
   |                                        |   X-Sagax-Enroll-Token   |
   |                                        |   csr_pem                |
   |                                        |------------------------->|
   |                                        |                          | sha256(secret) == hash
   |                                        |                          | sign with ca.key
   |                                        |<-- certificate_pem, ca ---|
   |                                        | write ~/.config/sagax    |
   |                                        | verify GET /v1/clusters  |
```

### Choosing an enrollment method

Both methods end the same way: `sagaxd` signs a short-lived client certificate
and the CLI stores it under `~/.config/sagax/identity/`. They differ in how
the broker authenticates the enrollment request and in what they require
operationally.

| | One-time token file (`sagax1`) | Kubernetes ServiceAccount token (TokenReview) |
|---|---|---|
| Minted by | `sagax token new`, offline | `kubectl create token`, by the API server |
| Broker state | JSON file of SHA-256 records; hot-reloaded | None; TokenReview on every enrollment |
| One-time use | `--max-uses` (default `1`) | Reusable until the token expires |
| Certificate identity | Per-token `--subject` | Shared ServiceAccount username |
| First-login trust | CA pin embedded when minted with `--ca`; otherwise `--ca ca.crt` | `--ca ca.crt` required |
| Broker requirements | CA key + token file; no Kubernetes API access | CA key + API access + `create tokenreviews` |
| Works outside Kubernetes | Yes | Only with Kubernetes API access |
| Best for | Per-user enrollment, standalone brokers | Kubernetes-native, RBAC-controlled minting |

When both methods are enabled, the broker tries them in this order: an
existing client certificate (renewal), the `X-Sagax-Enroll-Token` header
(token file), then the `Authorization: Bearer` header (Kubernetes). The CLI's
`--auth-method auto` detects a `sagax1` token and uses the token method;
otherwise it uses Kubernetes.

#### Token file limitations

- The token file is a static artifact: the operator must generate it, mount or
  copy it to the broker, and rotate it. The broker hot-reloads it, but a
  replacement with the same size and modification time is not detected.
- `--enroll-state-file` is required for `max_uses` to survive a restart.
  Without it the counters reset and a token can be reused until it expires.
- The state file is written synchronously on every successful enrollment; a
  slow volume delays enrollment.
- Expired token records are not garbage-collected. The file grows until the
  operator prunes it.
- Revoking a token stops new enrollments but does not revoke certificates
  already issued. They stay valid until the certificate TTL expires and,
  within `--enroll-renewal-grace` (default `24h`), can still renew
  themselves; set the grace to `0` for a smaller window.
- Anyone who can write the token file can add a token record. Keep it
  read-only to the broker and control writes to the Secret or host path.
- The token is a bearer credential: anyone who sees it can enroll within its
  TTL and `max_uses`.

#### Kubernetes TokenReview limitations

- A ServiceAccount token is reusable until it expires. There is no
  `max_uses` and no replay cache, so a leaked token can enroll multiple
  certificates within its TTL (for example 15 minutes).
- Every user of the same ServiceAccount gets the same certificate CN. The
  broker cannot distinguish them in audit logs or subject-based
  authorization. Use a separate ServiceAccount per user if you need per-user
  identity.
- The token cannot embed a CA pin. `sagax login` must pass `--ca ca.crt` on
  the first login; it has no `--ca-pin` flag yet (only `sagax-agent` does,
  see [proposal 0001](proposals/0001-enrollment-ca-trust.md)).
- The broker must reach the Kubernetes API server and hold a ServiceAccount
  token with `create tokenreviews`. This adds a credential and an
  availability dependency to the broker.
- The broker's own ServiceAccount token is mounted into the pod. It is
  rotated by kubelet, but it is still a credential to protect.
- `kubectl create token` needs permission to create
  `serviceaccounts/token` for the enroller ServiceAccount.
  `enrollment.kubernetes.issuerGroups` can delegate that permission, but it
  is still a privileged operation.
- Revocation is the same as the token file: stopping the token stops new
  enrollments, but issued certificates remain valid until their TTL plus
  the renewal grace window.

### Enable enrollment on the broker

`sagaxd --enroll` requires `--ca-key`, because the broker signs the CLI
certificates with the CA key, and at least one authentication method:
`--enroll-token-file` and/or `--enroll-kubernetes`. `--enroll-cert-ttl`
(default `24h`) sets the lifetime of issued certificates;
`--enroll-renewal-grace` (default `24h`, `0` disables) sets how long after
expiry a certificate may renew itself without a token; and
`--enroll-state-file` persists the per-token use counters across restarts.
With Helm, use `enrollment.enabled=true` together with
`enrollment.kubernetes.enabled=true` and/or `enrollment.tokenSecret`.

The enrollment credential determines the issued common name: a token's
`--subject`, or the ServiceAccount username returned by TokenReview. The CSR
common name is not trusted, so a token minted for `alice` cannot issue a
certificate for another CN.

### One-time tokens (token file)

`sagax token new` prints the token once and writes only its SHA-256 to the
token file. Tokens have a TTL and a `--max-uses` limit (default `1`). When
minted with `--ca ca.crt`, the token also carries the SHA-256 of the CA
certificate, so the first connection pins the broker without a separate CA
file. The token file is reloaded when it changes, which makes a mounted
Kubernetes Secret work without a restart.
This method also works for brokers outside Kubernetes:

```bash
sagax token new --ttl 1h --subject alice --ca ca.crt --out tokens.json
kubectl -n sagax-system create secret generic sagax-enroll-tokens \
  --from-file=tokens.json=tokens.json \
  --dry-run=client -o yaml | kubectl apply -f -
```

```bash
--set enrollment.enabled=true --set enrollment.tokenSecret=sagax-enroll-tokens
```

### Kubernetes ServiceAccount tokens (TokenReview)

For a broker running in Kubernetes, enable `--enroll-kubernetes` (Helm:
`enrollment.kubernetes.enabled=true`) and mint tokens with the API server
itself:

```bash
kubectl -n sagax-system create token sagax-enroller \
  --audience sagax-enroll --duration 15m
```

The user passes that token to `sagax login` together with the public broker
CA certificate. ServiceAccount tokens do not embed a CA pin, so the CLI needs
`--ca ca.crt` to verify the broker (tokens from `sagax token new --ca` embed
the pin and need no flag). The broker validates the token through the
TokenReview API and checks the ServiceAccount name and audience. No
long-lived secret exists in the cluster, and
`enrollment.kubernetes.issuerGroups` can delegate token minting to a team
without granting cluster-admin.

### The user side

```bash
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login --ca ca.crt https://192.168.128.103:8443
unset SAGAX_ENROLL_TOKEN
```

`--ca` is only needed when the token does not carry a CA pin, which is the
case for `kubectl create token`. The token is read from the environment so it
never reaches argv or shell history. `sagax login` generates a private key
locally, sends a certificate signing request, and stores the issued certificate
under
`~/.config/sagax/identity/` (mode `0600`). It also writes
`~/.config/sagax/config.json`, so every later command works with no flags
(see [Log in](user-guide.md#log-in) in Part 1).

### Renewal, revocation and exit code 4

**Renewal.** When a certificate enters the last third of its lifetime, the
CLI renews it through `POST /v1/enroll` using the certificate itself. If the
certificate has already expired, the CLI can still renew it without a token
by sending the expired certificate in the request body and proving possession
of the private key with a CSR signed by the same key. The broker accepts this
only inside `--enroll-renewal-grace` (default `24h`). The broker only accepts
certificates that carry the enrollment marker, refuses subject changes, and
rejects agent certificates, so a valid identity cannot mint a certificate for
somebody else.

**Revocation.** Stop the token, or let the certificate expire. With a 24h
TTL a revoked certificate lives at most 24h plus the renewal grace period
(default 24h); shorten `--enroll-cert-ttl` or set
`--enroll-renewal-grace=0` for a smaller window.

**Exit code 4 (`not authenticated`).** No usable identity, an expired
certificate beyond the renewal grace period, or a broker `401`. The CLI
prints a `sagax login` command with the broker URL; agents should ask the
operator for a token instead of retrying.

## SSH access to nodes

Sagax can also distribute short-lived **OpenSSH user certificates** for the
Kubernetes nodes themselves. The flow is the same as for kubeconfigs: a
node-side agent reports the target and its host key, the broker signs a
per-session public key, and the CLI keeps the private key locally. No private
key or `authorized_keys` entry is distributed to the nodes.

### 1. Create an SSH user CA

`deploy/certs/gen-certs.sh` now generates an ed25519 OpenSSH user CA as
`ssh_user_ca` / `ssh_user_ca.pub` when `ssh-keygen` is available. The private
key belongs to the broker; the public key belongs in `sshd` on every node:

```text
# /etc/ssh/sshd_config.d/sagax.conf on every node
TrustedUserCAKeys /etc/ssh/sagax_user_ca.pub

# Optional defense in depth: restrict which certificate principals may log
# in as each OS user. Without it, the certificate principal must equal the
# login user (for example root).
AuthorizedPrincipalsFile /etc/ssh/sagax_principals/%u
```

```bash
sudo install -m 0644 ssh_user_ca.pub /etc/ssh/sagax_user_ca.pub
sudo systemctl restart sshd
```

`PermitRootLogin prohibit-password` (the usual default) is enough for
certificate authentication; `yes` also works. If `sshd` runs with `UsePAM no`,
make sure the target account is not password-locked, because sshd rejects a
locked account before it evaluates the certificate. With the common
`UsePAM yes` setup, certificate login works even when the account password is
locked.

The agent certificate that reports SSH targets must carry `OU=agent`.
`gen-certs.sh` now generates it that way; if you use existing `agent.crt`
files without that marker, regenerate them before enabling SSH, because the
broker rejects SSH target heartbeats from user certificates.

### 2. Configure the broker

Enable SSH signing and mount the user CA plus an authorization policy. The
policy is deny by default: a rule must match the certificate subject, the
target name, and the login principal. Subjects are the `CN` of the enrolled
client certificate (for example `alice`), or the ServiceAccount username when
enrollment uses Kubernetes TokenReview. If you keep a static break-glass
certificate, add its CN as its own subject rule; do not share one CN between
people.

```json
{
  "rules": [
    { "subjects": ["alice"], "targets": ["a/*"], "principals": ["root"] },
    { "subjects": ["system:serviceaccount:sagax-system:ops"], "targets": ["*"], "principals": ["root"] }
  ]
}
```

```bash
helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/broker.crt" \
  --set-file tls.key="$CERT_DIR/broker.key" \
  --set ssh.enabled=true \
  --set-file ssh.userCA="$CERT_DIR/ssh_user_ca" \
  --set-file ssh.policy=ssh-policy.json
```

`ssh.userCAKeySecret` and `ssh.policyConfigMap` can point at existing
Secret/ConfigMap objects instead of inline values. SSH signing requires mTLS
and is rejected in `--insecure` mode. The broker state file now also stores
SSH targets; state files from version 1 are still accepted.

### 3. Enable the node agent DaemonSet

Install the agent chart with `ssh.enabled=true`. In addition to the cluster
agent Deployment, the chart renders a DaemonSet that runs `sagax-agent
--ssh-only` on every node, mounts `/etc/ssh/ssh_host_ed25519_key.pub`
read-only, and reports the node name, `status.hostIP`, SSH port, and login
users. It does not mount a service account token and does not mint a
kubeconfig.

```bash
helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key" \
  --set ssh.enabled=true
```

The DaemonSet defaults to the chart-wide scheduling settings. To run on
control-plane nodes with a taint, add `--set 'ssh.tolerations[0].key=...'` or
set `ssh.tolerations` in a values file.

### 4. Use it

```bash
sagax ssh ls --json
sagax ssh a/node-1 --user root -- hostname
sagax ssh a/node-1 --user root --check   # read-only node health probe
export SAGAX_SSH_CONFIG="$(sagax ssh use a/node-1 --user root)"
ssh -F "$SAGAX_SSH_CONFIG" a/node-1
```

Connection multiplexing is opt-in: `sagax ssh <target> --mux` reuses one
authenticated connection for repeated commands. It keeps an idle master for at
most 5 minutes (`--mux-persist`), and while that master is alive certificate
expiry does not affect new channels; the config also uses `ServerAliveInterval`
so a broken network path tears the master down.

The CLI writes `/tmp/sagax-<session>-ssh-<target>/` with a per-session
ed25519 key, the signed `-cert.pub`, a `known_hosts` entry pinned to the
reported host key, and an `ssh_config` that disables password authentication.
`sagax ssh` exits with code `3` when the target is stale/offline or has no
host key, and with code `5` when the broker policy denies the request. For node
recovery, `--allow-stale` opts out of the stale/offline gate, and
`sagax ssh <target> --check` runs a read-only health probe that exits `6` when
the node is unreachable or a check is critical (see the user guide's
[Node health check](user-guide.md#node-health-check)).

### SSH API

- `GET /v1/ssh/targets` returns discovery records without private material.
  Each target has its own `status`, `last_seen_at`, `host`, `port`, `users`,
  and `host_key`.
- `POST /v1/ssh/sign` takes `{target, public_key, principals}` and returns an
  OpenSSH user certificate, the CA public key, the allowed principals, and the
  expiry. Only ed25519 public keys are accepted; the server never receives a
  private key. Principals are intersected with the target's `users` list and
  the policy, so a client cannot request arbitrary users.
  A `stale` or `offline` target is refused with `409 ssh_target_unavailable`
  unless the request carries `allow_stale: true` (node recovery). The broker
  then logs the issuance with `allow_stale=true`; the policy and the host key
  requirement are unchanged. A target is dropped `--ssh-target-retention`
  after its last heartbeat (24 hours with defaults), so it stays available
  to `allow_stale` while its node agent is down.

## Standalone VMs and Linux hosts (Proxmox VE)

`sagax-agent --ssh-only` can also run directly on standalone Linux hosts or
Proxmox VE VMs without Kubernetes. Standalone hosts report to the broker's
host registry without creating entries in `GET /v1/clusters` (`sagax ls`), and
can enroll their own short-lived `OU=agent` mTLS certificates automatically.

### 1. Mint an agent enrollment token

**On a Kubernetes-deployed broker (recommended, no `tokens.json` needed):**

When `enrollment.enabled=true` and `enrollment.kubernetes.enabled=true`, the
`sagax-broker` Helm chart creates a dedicated `sagax-agent-enroller`
ServiceAccount (`--enroll-kubernetes-agent-sa`). Mint a short-lived token with
`kubectl` and grab the broker CA SHA-256 fingerprint (or `ca.crt`):

```bash
ENROLL_TOKEN=$(kubectl -n sagax-system create token sagax-agent-enroller \
  --audience sagax-enroll --duration 15m)
CA_PIN=$(kubectl -n sagax-system get secret sagax-broker-tls \
  -o jsonpath='{.data.ca\.crt}' | base64 -d | openssl x509 -outform DER | sha256sum | awk '{print $1}')
```

**On a broker outside Kubernetes (optional `tokens.json` mode):**

```bash
sagax token new \
  --role agent \
  --subject 'pve/*' \
  --max-uses 20 \
  --ttl 168h \
  --ca "$CERT_DIR/ca.crt" \
  --out tokens.json
```

Ensure `ssh-policy.json` allows the target pattern:

```json
{
  "rules": [
    { "subjects": ["alice"], "targets": ["pve/*"], "principals": ["root", "ubuntu"] }
  ]
}
```

### 2. Install on a VM or via cloud-init

`POST /v1/enroll` returns the broker's SSH user CA public key
(`ssh_user_ca_public_key`), and `sagax-agent` auto-detects whether
`ENROLL_TOKEN` is a Kubernetes ServiceAccount JWT or a `sagax1` token:

```bash
sudo BROKER_URL=https://192.168.128.103:8443 \
  CA_PIN="$CA_PIN" \
  ENROLL_TOKEN="$ENROLL_TOKEN" \
  HOST_GROUP=pve \
  SSH_USERS=root,ubuntu \
  AGENT_BIN=./bin/sagax-agent \
  ./deploy/vm/install.sh
```

*(With a `sagax1` token that embeds the CA pin, `CA_PIN` / `CA_FILE` can be omitted.)*

What `sagax-agent` does in standalone mode:

- Generates a local key pair under `--identity-dir` (`/var/lib/sagax-agent`),
  enrolls for a short-lived `OU=enrolled, OU=agent` certificate, and renews it
  automatically before expiry (or inside `--enroll-renewal-grace` after VM
  suspend/resume).
- Writes the broker's SSH user CA public key to `--ssh-user-ca-out`
  (`/etc/ssh/sagax_user_ca.pub`) for `sshd`'s `TrustedUserCAKeys`.
- Auto-detects the outbound IP address toward `BROKER_URL` when `SSH_HOST` is
  unset (or pin a NIC with `SSH_INTERFACE=eth0`).
- Reports `<host-group>/<hostname>` (or `<hostname>` if `HOST_GROUP` is empty)
  to `GET /v1/ssh/targets` without polluting `GET /v1/clusters`.
- Enrolled agent certificates are least-privilege: the broker forbids them from
  signing SSH user certificates or downloading Kubernetes cluster credentials.

For automated Proxmox VE templates, see `deploy/vm/cloud-init.yaml.example` and
`deploy/vm/sagax-agent.service`.

## Agent credential modes

| Mode | Setting | Requirements | Credential |
|------|---------|--------------|------------|
| `tokenrequest` (recommended; Helm chart and deploy script default) | `--kubeconfig-source=tokenrequest`, `KUBECONFIG_SOURCE=tokenrequest`, or `CREDENTIAL_MODE=tokenrequest` with the script | Pod service account token plus the TokenRequest RBAC (Kubernetes v1.22+) | Short-lived token for `sagax-agent-credential`, rotated automatically |
| `file` (agent binary default) | `--kubeconfig-source=file` or `KUBECONFIG_SOURCE=file` | `ADMIN_KUBECONFIG` file or Secret | Existing kubeconfig; `server` rewritten to `EXTERNAL_API_SERVER` |

The agent sends the full kubeconfig on its first heartbeat, whenever its
content changes, and at least every `KUBECONFIG_RESEND_INTERVAL` (default
`5m`). The broker keeps the last kubeconfig it saw, but a restart without
persistence forgets it; the periodic resend makes that recover without an
agent restart. Until then `sagax use` fails with `credentials_unavailable`.

### Agent environment variables

| Variable | Purpose |
|----------|---------|
| `BROKER_URL` | sagaxd base URL |
| `CLUSTER_NAME` / `CLUSTER_UID` | Cluster identity |
| `EXTERNAL_API_SERVER` | API server written into the kubeconfig; must be externally reachable over https |
| `DEFAULT_NAMESPACE` | Default namespace reported to the broker |
| `KUBECONFIG_SOURCE` | `file` (binary default) or `tokenrequest` (Helm chart and deploy script default) |
| `KUBECONFIG_RESEND_INTERVAL` | Re-send the full kubeconfig at least this often even when unchanged (default `5m`) |
| `ADMIN_KUBECONFIG` | Kubeconfig path (file mode) |
| `CA_FILE`, `CERT_FILE`, `KEY_FILE` | Broker mTLS material |
| `TLS_SERVER_NAME` | Optional broker TLS server name override |
| `INSECURE` | Allow a plaintext `http://` `BROKER_URL` without client certificates (testing only) |
| `TOKEN_SERVICE_ACCOUNT` | Service account to mint tokens for (default `sagax-agent-credential`) |
| `TOKEN_NAMESPACE` | Namespace of that service account (default: pod namespace) |
| `TOKEN_EXPIRATION` | Requested token lifetime (default `1h`, minimum `10m`) |
| `TOKEN_REFRESH_BEFORE` | Refresh threshold (default half the lifetime) |
| `TOKEN_AUDIENCES` | Comma-separated TokenRequest audiences |
| `IN_CLUSTER_API_SERVER` | API server used for TokenRequest (default: `KUBERNETES_SERVICE_HOST`/`PORT`) |
| `SA_TOKEN_FILE`, `SA_CA_FILE`, `SA_NAMESPACE_FILE` | Projected service account files |

## Insecure plaintext mode (testing only)

Every component refuses `http://` by default. When provisioning certificates
is in the way of a test, opt in explicitly on each side:

```bash
# 1. Broker: plaintext, no client certificates. The listener must be loopback
#    unless --insecure-allow-non-loopback is also passed.
sagaxd --insecure --listen 127.0.0.1:8443

# 2. CLI: one-time config, no certificates.
cat > ~/.config/sagax/config.json <<'EOF'
{
  "broker_url": "http://127.0.0.1:8443",
  "insecure": true
}
EOF
sagax ls --json

# 3. Agent (file mode): --insecure, or INSECURE=true.
sagax-agent --broker-url http://127.0.0.1:8443 --insecure \
  --cluster-name a --cluster-uid uid-a --kubeconfig /path/to/kubeconfig --once
```

With Helm, set `insecure.enabled=true` and `insecure.allowNonLoopback=true` on
the broker chart, and `broker.insecure=true` with an `http://` `broker.url` on
the agent chart; see [deploy/helm](../deploy/helm/README.md).

Guardrails:

- `insecure` only unlocks `http://`. An `https://` broker URL still requires
  the full mTLS material, and certificate verification is never skipped.
- `sagaxd --insecure` refuses to start on a non-loopback address without
  `--insecure-allow-non-loopback`, and logs a warning on every start.
- The agent's connection to the Kubernetes API (TokenRequest) stays on
  `https://`; a plaintext API server is still rejected.
- Plaintext mode carries cluster admin credentials in the clear. Never enable
  it outside an isolated test environment.

## Status thresholds

The broker uses the **server receive time** (`last_seen_at`) to avoid agent
clock drift. With the default thresholds:

| Elapsed since last heartbeat | Status |
|-------------------------------|--------|
| `<= 60s` | `healthy` |
| `> 60s` and `<= 300s` | `stale` |
| `> 300s` | `offline` |

The sweeper runs every `10s`, and status is also recomputed on every read. All
three intervals are configurable with `--stale-after`, `--offline-after`, and
`--sweep-interval`. The same sweeper forgets an SSH target
`--ssh-target-retention` after its last heartbeat (`24h` by default, Helm
`status.sshTargetRetention`), independently of the thresholds above.

## HTTP API

All endpoints except `POST /v1/enroll` require a client certificate signed by
the broker CA. TLS 1.3 is the minimum version. JSON is used for requests and
responses. The only exception is the explicit `sagaxd --insecure` test mode,
which serves the same API over plaintext without client authentication.

### `POST /v1/enroll`

Only present when `sagaxd --enroll` is enabled. Exchanges an enrollment
credential for a short-lived client certificate. The request body is a PEM
certificate signing request:

```json
{
  "csr_pem": "-----BEGIN CERTIFICATE REQUEST-----\n...\n-----END CERTIFICATE REQUEST-----\n"
}
```

The enrollment credential determines the subject: a token's `--subject`, or
the ServiceAccount username from TokenReview. The CSR common name is not
trusted, so a token minted for `alice` cannot issue a certificate for another
CN.

Authentication, tried in this order:

1. **Existing client certificate** (renewal): the TLS peer certificate must
   carry the `OU=enrolled` marker and be inside the last third of its
   lifetime. The subject cannot change.
2. **Expired certificate in the request body** (`renewal_certificate_pem`):
   the certificate must carry the `OU=enrolled` marker, be expired for at
   most `--enroll-renewal-grace`, and the CSR must be signed by the same
   private key. The subject cannot change.
3. `X-Sagax-Enroll-Token: <token>`: a one-time token from
   `sagax token new`.
4. `Authorization: Bearer <jwt>`: a Kubernetes ServiceAccount token validated
   through the TokenReview API (requires `--enroll-kubernetes`).

Responses:

```json
{
  "certificate_pem": "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n",
  "ca_pem": "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n",
  "subject": "alice",
  "expires_at": "2026-12-09T20:05:00Z"
}
```

`401 Unauthorized` with `{"error":"unauthorized","message":"..."}` when the
credential is missing, expired, already used, or the certificate is outside
its renewal window. `400 Bad Request` with `error: "invalid_csr"` when the CSR
is malformed, uses an unsupported key, or fails signature verification.

### `POST /v1/agents/heartbeat`

```json
{
  "cluster_name": "a",
  "cluster_uid": "uid-a-001",
  "api_server": "https://192.168.129.28:6443",
  "namespace": "default",
  "labels": {"env": "e2e", "arch": "amd64"},
  "summary": "General E2E test cluster",
  "capabilities": ["k8s-admin"],
  "kubeconfig": "apiVersion: v1\nkind: Config\n...",
  "reported_at": "2026-12-06T20:05:00Z"
}
```

`kubeconfig` is optional after the first report: if omitted, the broker keeps
the previously stored credentials. If `cluster_uid` changes, the record is
replaced and the new record starts as `healthy`. A kubeconfig or API server
containing `kubernetes.default.svc` is rejected with `400`.

Responses: `204 No Content`, `400 Bad Request`.

### `GET /v1/clusters`

Returns a JSON array of discovery records without kubeconfig contents:

```json
[
  {
    "cluster_name": "a",
    "cluster_uid": "uid-a-001",
    "status": "healthy",
    "status_reason": "last heartbeat 2s ago (healthy threshold 60s)",
    "last_seen_at": "2026-12-06T20:05:00Z",
    "api_server": "https://192.168.129.28:6443",
    "namespace": "default",
    "labels": {"env": "e2e", "arch": "amd64"},
    "summary": "General E2E test cluster",
    "capabilities": ["k8s-admin"]
  }
]
```

### `GET /v1/clusters/{name}/credentials`

- `200 OK` for a healthy cluster: cluster metadata, `role: cluster-admin`, and
  the kubeconfig.
- `404 Not Found`:

```json
{
  "error": "cluster_not_found",
  "cluster_name": "x",
  "message": "cluster 'x' is not registered in sagaxd",
  "healthy_clusters": ["a"]
}
```

- `409 Conflict` for `stale` or `offline`:

```json
{
  "error": "cluster_unavailable",
  "cluster_name": "a",
  "status": "stale",
  "last_seen_at": "2026-12-06T19:58:00Z",
  "message": "cluster heartbeat stale; cluster may be destroyed or network-isolated",
  "healthy_clusters": ["b"]
}
```

## Security notes

- Private keys are written with mode `0600`; certificates are `0644`.
- The optional broker state file is `0600` and gitignored.
- The CLI never reads or writes `~/.kube/config`. It only sets `KUBECONFIG`
  for the child process or prints a path for the current shell.
- In `tokenrequest` mode the agent identity is granted `create
  serviceaccounts/token` for the dedicated credential ServiceAccount, which is
  bound to `cluster-admin`. Treat the agent pod as a privileged workload:
  anyone who can run code in it can mint cluster-admin tokens. Tokens default
  to `1h` and are rotated at half-life.
- A tokenrequest kubeconfig embeds the cluster CA. The external API server
  certificate must chain to that CA.
- Enrollment is disabled unless `sagaxd --enroll` is set. Enabling it makes
  `ca.key` available to the broker process, so the pod is effectively the CA:
  keep the existing non-root, read-only-rootfs, no-capabilities security
  context and protect the `tls` Secret. A dedicated enrollment CA is a
  possible hardening step.
- Enrollment tokens are stored as SHA-256 only, expire, and default to one
  use. Use `--enroll-state-file` with a PVC so the use counter survives a
  broker restart. The token may embed the CA fingerprint; treat it as a
  bearer credential for its short lifetime.
- Issued client certificates are client-auth-only, non-CA, carry the
  `OU=enrolled` marker, and a valid certificate can be renewed only inside
  the last third of its lifetime. An expired certificate can renew itself
  for at most `--enroll-renewal-grace` after expiry, and only with a CSR
  signed by the same private key. Renewal cannot change the subject.
- SSH user certificates are signed by a dedicated OpenSSH user CA (the
  `--ssh-user-ca-key` Secret). Anyone with that key can mint any principal, so
  protect it like `ca.key`; keep it in a Secret, never in a values file in
  git, and rotate it by overlapping the old and new public keys in
  `TrustedUserCAKeys`.
- SSH certificates default to a one-hour lifetime and grant only `permit-pty`.
  The broker policy is deny by default and is evaluated per principal. The
  private key is generated client-side and never leaves the session directory.
- SSH connection multiplexing is opt-in (`sagax ssh --mux`). While a master is
  alive, certificate expiry does not affect that authenticated connection.
  `--mux-persist` is capped at 5 minutes and the generated config uses
  `ServerAliveInterval`/`ServerAliveCountMax`, so a broken network path tears
  the master down instead of leaving a stale socket.
- Only certificates with `OU=agent` may report SSH targets, and target names
  must start with `<cluster_name>/`. This prevents an enrolled user from
  hijacking another cluster's host key.
- The CLI pins the host key reported by the agent. A changed host key is
  rejected by `StrictHostKeyChecking yes`; investigate it instead of bypassing
  the check.
- `sagax skill install --scope user` writes to `~/.codex/skills/sagax/`; use
  `--scope project` (the default) if you do not want to modify `~/.codex`.
- `sagax instructions --write --scope user` writes to `~/.codex/AGENTS.md`;
  use `--scope project` for a repository-local `AGENTS.md`.
- `sagax rules install --scope user` writes `~/.codex/rules/sagax.rules` and
  allows the listed `sagax` subcommands (default: `ls`, `discover`, `status`,
  `use`, `exec`, `ssh`) to run outside the sandbox without prompting. Review
  the rule with `sagax rules print`; use `--scope project` for a
  repository-local rule or `--decision prompt` to keep a per-call confirmation.

## Acceptance

The acceptance checks are automated in `scripts/acceptance.sh`. They assume:

- the broker is running on `192.168.128.103:8443`;
- the agent is deployed for cluster `a` in `sagax-system` in `file` mode; the
  script pins `CREDENTIAL_MODE=file` for its redeploy step so the rebuild check
  can inspect the kubeconfig;
- `/tmp/sagax-kubeconfig-source` is a `cluster-admin` kubeconfig for the test
  cluster;
- `/tmp/sagax-runtime/admin-kubeconfig-a` is the agent's admin kubeconfig.

```bash
./scripts/acceptance.sh
```

The script verifies:

1. **Discovery and pull**: `GET /v1/clusters` shows `a` as `healthy`; the
   session kubeconfig runs `kubectl get nodes`.
2. **Multi-worktree isolation**: two worktrees concurrently pull `a`; paths
   differ; both run `kubectl get nodes`; contexts do not overwrite each other;
   `~/.kube/config` hash is unchanged.
3. **Failure/isolation detection**: scaling the agent to zero transitions the
   cluster to `stale` and then `offline`; credential requests return exit code
   `3` with an actionable JSON error.
4. **Cluster rebuild**: redeploying with the same `cluster_name` and a new
   `cluster_uid`/kubeconfig updates the UID and credentials; a new session gets
   the new kubeconfig.

When SSH is enabled, also check `sagax ssh ls --json` and run one command on a
node as `root`; a policy denial should exit with code `5`, and a stopped node
agent should produce `ssh_target_unavailable` with exit code `3`.

## Roadmap

- [ ] Ingress support for the broker. The broker requires mTLS client
  certificates, so a standard HTTP Ingress cannot terminate TLS; this needs a
  TCP/TLS passthrough Ingress (for example Traefik TLSRoute or Istio TCP
  routing) and certificate SANs for the Ingress hostname. Until then, use
  NodePort or LoadBalancer.
