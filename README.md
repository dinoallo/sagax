# Sagax

Sagax is a credential discovery and distribution broker for multiple
Kubernetes test clusters and many concurrent Codex CLI sessions or Git
worktrees.

A cluster-side agent reports heartbeats and `cluster-admin` credentials to a
central broker over **TLS 1.3 with mutual TLS and HTTP/2**. The credentials are
either a pre-provisioned kubeconfig or a short-lived token minted in-cluster.
The local `sagax` CLI discovers healthy clusters and materializes a
**session-scoped** `KUBECONFIG` under `/tmp`; it never reads or writes
`~/.kube/config`.

```text
    +---------------------------------------------------------------------------+
    | sagaxd broker (singleton)                                                 |
    | mTLS :8443 - TLS 1.3 - HTTP/2                                             |
    |                                                                           |
    | Cluster registry                                                          |
    |   - cluster_name -> record + kubeconfig                                   |
    |   - healthy / stale / offline                                             |
    |   - status sweeper every 10s                                              |
    |                                                                           |
    | Enrollment endpoint (optional)                                            |
    |   - POST /v1/enroll                                                       |
    |   - one-time token, TokenReview, or existing client cert (renewal)        |
    |   - signs CSR with the CA key -> short-lived client certificate           |
    +-----------------^-------------------------------------------^-------------+
                      | heartbeat                  TLS 1.3 / mTLS |
                      | every 15s        login / ls / use / exec  |
                      |                                           |
+---------------------+------------------+    +-------------------+--------------------+
| Target Kubernetes cluster              |    | CLI host (Codex session/worktree)      |
|                                        |    |                                        |
| sagax-agent (Deployment, 1 replica)    |    | sagax login                            |
|   - heartbeat every 15s:               |    |   one-time token -> CSR -> cert        |
|     metadata + kubeconfig              |    | sagax ls                               |
|   - source: pre-provisioned kubeconfig |    |   GET /v1/clusters (no kubeconfig)     |
|     or TokenRequest API (in-cluster)   |    | sagax use / exec                       |
|                                        |    |   GET /v1/clusters/{name}/credentials  |
| Kubernetes API server                  |    |   -> /tmp/sagax-<session>-<cluster>/   |
|   - TokenRequest (agent, optional)     |    |      kubeconfig (0600)                 |
|   - kubectl / helm from the CLI        |    | kubectl / helm: session KUBECONFIG     |
|     (data plane, direct)               |    |   never touches ~/.kube/config         |
+---------------------^------------------+    +-------------------+--------------------+
                      |                                           |
                      +-------------------------------------------+
             kubectl / helm (data plane, direct; never through sagaxd)
```

## Components

| Binary | Package | Purpose |
|--------|---------|---------|
| `sagaxd` | `cmd/sagaxd` | mTLS broker: heartbeat ingestion, cluster/SSH registries, status sweeper, credential distribution, SSH certificate signing |
| `sagax-agent` | `cmd/sagax-agent` | Cluster-side reporter: reads a pre-provisioned kubeconfig or mints a short-lived service account token, sends heartbeats every 15s, and can report node SSH targets |
| `sagax` | `cmd/sagax` | AI-friendly CLI: discovery, `status`, session-isolated `KUBECONFIG` and SSH config, `exec`/`ssh`, embedded skill/rules and Codex approval-rule installer |

## Features

- **Automatic registration**: an agent deployed in a cluster reports metadata
  and credentials without manual kubeconfig maintenance.
- **In-cluster credential minting**: with `--kubeconfig-source=tokenrequest`,
  the agent calls the Kubernetes TokenRequest API for a dedicated service
  account and rotates the short-lived token automatically.
- **Health circuit breaker**: heartbeat age drives `healthy`, `stale`, and
  `offline` states. `GET /v1/clusters` never returns the kubeconfig.
- **mTLS everywhere**: TLS 1.3, client certificates required, HTTP/2
  connection reuse. An explicit `--insecure` opt-in enables plaintext for
  isolated test setups.
- **Certificate enrollment**: CLI users run `sagax login` with a one-time
  token (or a `kubectl create token` ServiceAccount token validated through
  TokenReview) and receive a short-lived client certificate that is renewed
  automatically, including after expiry within the broker's grace period. No
  long-lived client certificate has to be distributed.
- **Session isolation**: every CLI session gets its own directory
  `/tmp/sagax-<session>-<cluster>/` with mode `0700` and a `0600` kubeconfig.
  `~/.kube/config` is never touched.
- **SSH node access**: a DaemonSet agent reports each node's SSH host key,
  port, and login users; the broker signs short-lived OpenSSH user
  certificates, and the CLI keeps a per-session key pair under
  `/tmp/sagax-<session>-ssh-<target>/`. `~/.ssh/config` and
  `~/.ssh/known_hosts` are never touched. `sagax ssh <target> --check` probes
  whether PID 1 answers plus load, memory, and disk, so a node whose OS is
  degraded is distinguishable from one that merely reports `Ready`.
- **Cluster rebuild handling**: a new `cluster_uid` under the same
  `cluster_name` replaces the old record and credentials.
- **Actionable errors**: stale/offline and not-found responses include the
  current `healthy_clusters` (or `healthy_targets` for SSH), so an AI can
  switch or ask without retrying.
- **Codex integration**: `sagax skill install` and `sagax instructions` embed
  the usage contract and Kubernetes discovery rules; `sagax rules install`
  writes a persistent Codex `prefix_rule` so routine `sagax` calls stop
  prompting for sandbox approval.

## Quick start

Sagax has two audiences, so the details live in two guides:

| You are... | What you need | Read |
|------------|---------------|------|
| A **Codex session user** who runs `kubectl`, Helm, or other tools against registered clusters | The `sagax` CLI and a one-time enrollment token from the broker operator | [User guide](docs/user-guide.md) |
| A **platform operator** who runs the broker and registers clusters | Helm (or Docker), certificates, and a `cluster-admin` kubeconfig for every managed cluster | [Deployment guide](docs/deployment.md) |

The usual path is: a broker already exists, users log in to it once with a
one-time token, and every new cluster is registered by installing an agent
in it.

### 1. Use sagax in a Codex session

Get the broker URL and a one-time enrollment token from the broker operator,
install the `sagax` CLI, and log in once for your user. The token is read
from the environment so it never reaches argv or shell history:

```bash
# Install: download from https://github.com/dinoallo/sagax/releases, or
go install github.com/dinoallo/sagax/cmd/sagax@latest

# Paste the token when prompted (input is not echoed), then press Enter.
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login https://192.168.128.103:8443
unset SAGAX_ENROLL_TOKEN

sagax ls --json
```

`sagax login` generates a private key locally, sends a certificate signing
request, and stores the short-lived certificate under
`~/.config/sagax/identity/` (mode `0600`). It also writes
`~/.config/sagax/config.json`, so every later command works with no flags,
and every Codex session of the same user picks the file up. The certificate
is renewed automatically; an expired certificate can still renew itself
within the broker's grace period.

In the repository where you start Codex, install the embedded skill and rules
once. Every Codex session started there then discovers clusters and uses
session-scoped credentials on its own:

```bash
sagax skill install --scope project
sagax instructions --write --scope project
sagax rules install   # optional: stop per-call approval prompts for sagax
```

In a plain shell (or directly in Codex) you run the same commands:

```bash
sagax status --json                              # broker, identity, and clusters in one call
sagax exec a -- kubectl get nodes                 # run one command (preferred in Codex)
sagax exec a --stdin-file /tmp/app.yaml -- kubectl apply -f -
sagax exec a --stdout-file /tmp/pods.json -- kubectl get pods -A -o json
# Interactive shell only (avoid in Codex; breaks prefix-rule matching):
export KUBECONFIG="$(sagax use a --print-path)"
kubectl get pods -A
```

When the cluster also reports SSH targets (see
[SSH access to nodes](docs/deployment.md#ssh-access-to-nodes)), the same
identity works for node access and file transfer:

```bash
sagax ssh ls --json                              # list node SSH targets
sagax ssh a/node-1 --user root -- hostname       # run one command (preferred in Codex)
sagax ssh a/node-1 --user root --stdin-file /tmp/image.tar -- ctr -n k8s.io images import -
sagax ssh cp --user root /tmp/app.tar a/node-1:/tmp/app.tar
sagax ssh a/node-1 --user root --check           # probe node health
# Interactive shell only (avoid in Codex; breaks prefix-rule matching):
export SAGAX_SSH_CONFIG="$(sagax ssh use a/node-1 --user root)"
ssh -F "$SAGAX_SSH_CONFIG" a/node-1
```

Pass `--mux` to reuse one authenticated connection for several short commands
(off by default; the idle master lives at most 5 minutes, during which
certificate expiry does not apply).

If the operator hands out certificate files (`ca.crt`, `cli.crt`, `cli.key`)
instead of a token, point `~/.config/sagax/config.json` at them; see
[Configuration file](docs/user-guide.md#configuration-file). For a test
broker without certificates see
[Insecure plaintext mode](docs/deployment.md#insecure-plaintext-mode-testing-only).
Details: [User guide](docs/user-guide.md).

**Broker operator: minting the token.** Enrollment has to be enabled on the
broker (`--enroll`, or `enrollment.enabled=true` with Helm). Then issue a token
with either method and hand the printed value to the user; details in
[Certificate enrollment](docs/deployment.md#certificate-enrollment):

```bash
# Any broker: a one-time token merged into the token file the broker reads
# (--enroll-token-file, hot-reloaded; Helm: enrollment.tokenSecret).
# The token is printed once; only its SHA-256 is written to the file.
sagax token new --ttl 1h --subject alice --ca ca.crt --out tokens.json

# Broker in Kubernetes with --enroll-kubernetes
# (Helm: enrollment.kubernetes.enabled=true): minted by the API server and
# validated through TokenReview; nothing long-lived is stored in the cluster.
kubectl -n sagax-system create token sagax-enroller \
  --audience sagax-enroll --duration 15m
```

Both methods have trade-offs; see [Choosing an enrollment method](docs/deployment.md#choosing-an-enrollment-method) for the comparison and limitations.

### 2. Connect a cluster with sagax-agent

This assumes a broker is already running; otherwise see
[Deploy the broker](docs/deployment.md#deploy-the-broker) first. Ask its
operator for the broker URL, `ca.crt`, and the agent client certificate
(`agent.crt`, `agent.key`).
Then point kubectl at the cluster you want to register and install the agent
chart once. The chart defaults to `tokenrequest` mode, so no admin kubeconfig
is needed. If the agent image lives in a registry, add
`--set image.repository=... --set image.tag=...` to the command:

```bash
export CERT_DIR=/path/to/certs   # contains ca.crt, agent.crt, agent.key

CLUSTER_UID="$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')"

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key"
```

If your current kubectl context points at another cluster, pass
`--kubeconfig /path/to/cluster-a-kubeconfig` to both `kubectl` and `helm`
instead of switching contexts. `cluster.apiServer` must be an address that
the CLI hosts can reach, and the agent image must be pullable from the
cluster (see
[Build and push the agent image](docs/deployment.md#build-and-push-the-agent-image)).
The chart defaults to `tokenrequest` mode, so the agent mints short-lived
`cluster-admin` tokens itself and no admin kubeconfig has to be copied
around.

Verify from any machine that has the CLI:

```bash
sagax ls --json                     # "a" should be "healthy"
sagax exec a -- kubectl get nodes
```

Details: [Deploy the agent](docs/deployment.md#deploy-the-agent),
[Agent credential modes](docs/deployment.md#agent-credential-modes), and the
[`deploy/helm/README.md`](deploy/helm/README.md).

## Repository layout

```text
cmd/                 sagaxd, sagax-agent, and sagax binaries
internal/api/        shared JSON contracts
internal/broker/     registry, status machine, mTLS HTTP server, enrollment endpoint
internal/agent/      heartbeat reporter, kubeconfig rewriting, TokenRequest minting
internal/client/     shared mTLS HTTP/2 client
internal/sshca/      OpenSSH user-certificate signing and SSH policy
internal/cli/        CLI, session isolation, login/logout, SSH, skill/instructions writers
internal/identity/   enrollment tokens, TokenReview, CSR validation, certificate issuance
internal/testutil/   test certificate generation
deploy/certs/        certificate generation script
deploy/docker/       broker and agent Dockerfiles
deploy/helm/         Helm charts for sagax-broker and sagax-agent
deploy/k8s/          reserved for static manifests
docs/                user guide, deployment guide, acceptance report
skills/sagax/        Codex skill and AGENTS.md contract, embedded into the CLI
.agents/skills/      symlink to skills/sagax, picked up by Codex sessions in this repo
scripts/             deployment and acceptance helpers
```

## Development

```bash
make test
make vet
```

The integration tests start a real mTLS broker on a loopback listener. Run
them in an environment that allows local sockets (or with escalation in a
sandbox).
