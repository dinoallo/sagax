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
+------------------------------+          +--------------------------------------+
| Target Kubernetes cluster a  |          | sagaxd (mTLS :8443, TLS 1.3, HTTP/2) |
|                              |          |                                      |
|  +------------------------+  | heartbeat|  Cluster registry                    |
|  | sagax-agent            |---------->|  - cluster_name -> record + kubeconfig|
|  | (Deployment)           |  |  15s     |  - healthy / stale / offline        |
|  +------------------------+  |          |  - 10s status sweeper                |
+------------------------------+          +---------------+----------------------+
                                                          ^
                                                          | mTLS
                                          +---------------+----------------------+
                                          | sagax CLI (Codex sessions/worktrees) |
                                          |  /tmp/sagax-<session>-<cluster>/kc    |
                                          +--------------------------------------+
```

## Components

| Binary | Package | Purpose |
|--------|---------|---------|
| `sagaxd` | `cmd/sagaxd` | mTLS broker: heartbeat ingestion, cluster registry, status sweeper, credential distribution |
| `sagax-agent` | `cmd/sagax-agent` | Cluster-side reporter: reads a pre-provisioned kubeconfig or mints a short-lived service account token, and sends heartbeats every 15s |
| `sagax` | `cmd/sagax` | AI-friendly CLI: discovery, session-isolated `KUBECONFIG`, `exec`, embedded skill/rules |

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
  automatically. No long-lived client certificate has to be distributed.
- **Session isolation**: every CLI session gets its own directory
  `/tmp/sagax-<session>-<cluster>/` with mode `0700` and a `0600` kubeconfig.
  `~/.kube/config` is never touched.
- **Cluster rebuild handling**: a new `cluster_uid` under the same
  `cluster_name` replaces the old record and credentials.
- **Actionable errors**: stale/offline and not-found responses include the
  current `healthy_clusters`, so an AI can switch or ask without retrying.
- **Codex integration**: `sagax skill install` and `sagax instructions` embed
  the usage contract and Kubernetes discovery rules.

## Prerequisites

- Go 1.23+ (stdlib only; no external Go dependencies)
- `kubectl` with a `cluster-admin` kubeconfig for the test cluster
- OpenSSL for the test CA
- Docker (optional, recommended for running the broker on a host that is
  reachable from the cluster)
- Helm 3.8+ (optional, for the charts in `deploy/helm/`)
- A cluster that can reach the broker address (for example the host IP on the
  same L2/L3 network)

## Quick start

### 1. Build

```bash
make build
# If the default Go cache is read-only in your sandbox:
GOCACHE=/tmp/go-build GOPATH=/tmp/gopath make build
```

Binaries are written to `bin/`.

Prebuilt `sagax` CLI binaries for Linux, macOS, and Windows are published to
[GitHub Releases](https://github.com/dinoallo/sagax/releases) when a `v*` tag
is pushed. Each release includes `SHA256SUMS`. You can also install the CLI
with Go:

```bash
go install github.com/dinoallo/sagax/cmd/sagax@latest
```

### 2. Generate certificates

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

### 3. Run the broker

The broker must listen on an address reachable by the agent pods. The
examples use `192.168.128.103:8443`. For a certificate-free test setup see
[Insecure plaintext mode](#insecure-plaintext-mode-testing-only).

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

### 4. Create the agent's admin kubeconfig (file mode)

Skip this section if you deploy the agent with `CREDENTIAL_MODE=tokenrequest`
(see the alternative in step 6).

The script reads the source kubeconfig through `kubectl --kubeconfig`; it does
not modify it. The `server` field is rewritten to the externally reachable API
server (never `kubernetes.default.svc`).

```bash
cp ~/.kube/config /tmp/sagax-kubeconfig-source
python3 scripts/make-admin-kubeconfig.py \
  --source /tmp/sagax-kubeconfig-source \
  --out /tmp/sagax-runtime/admin-kubeconfig-a \
  --cluster-name a \
  --server https://192.168.129.28:6443
```

### 5. Build and push the agent image

The cluster's containerd must be able to pull the image. The examples use the
internal registry already configured in the test cluster.

```bash
docker build -f deploy/docker/agent.Dockerfile \
  -t registry.dev-1.internal:5000/sagax/agent:dev .
docker push registry.dev-1.internal:5000/sagax/agent:dev
```

### 6. Deploy the agent (file mode)

```bash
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

The agent runs as a single-replica Deployment in `sagax-system` with
`strategy: Recreate`, so a `cluster_uid` change cannot race with the old
record.

#### Alternative: deploy with in-cluster credentials (recommended)

`CREDENTIAL_MODE=tokenrequest` removes the need to pre-provision an admin
kubeconfig. It requires a Kubernetes version with the stable TokenRequest API
(v1.22+). The deployment script creates:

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

### 7. Enroll the CLI (recommended)

Generate a one-time token. The token embeds the SHA-256 of `ca.crt`, so the
CLI does not need a CA file on its first connection.

```bash
./bin/sagax token new --ttl 1h --subject alice \
  --ca deploy/certs/out/ca.crt --out deploy/runtime/tokens.json
```

Hand the printed `token:` value to the user (Slack, 1Password, ...). The user
runs one command; the token is read from the environment so it never reaches
argv or shell history:

```bash
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login https://192.168.128.103:8443
```

`sagax login` generates a private key locally, sends a certificate signing
request, and stores the issued certificate under
`~/.config/sagax/identity/` (mode `0600`). It also writes
`~/.config/sagax/config.json`, so every later command works with no flags:

```bash
# Compact JSON in a pipe; human table in a TTY.
sagax ls --json

# Session-scoped kubeconfig.
export KUBECONFIG="$(sagax use a --print-path)"
kubectl get nodes

# Atomic execution with automatic KUBECONFIG injection.
sagax exec a -- kubectl get pods -A

# Embed the Codex skill and rules.
sagax skill print
sagax skill install --scope project
sagax instructions --scope project
```

The certificate is renewed automatically when it enters the last third of its
lifetime, using the existing certificate and no token. When it has already
expired, commands exit with code `4` and print the `sagax login` hint.
See [Certificate enrollment](#certificate-enrollment) for the Kubernetes
ServiceAccount method and the security properties.

<details>
<summary>Alternative: static CLI certificates (break-glass)</summary>

```bash
export SAGAX_BROKER_URL=https://192.168.128.103:8443
export SAGAX_CA_FILE=$PWD/deploy/certs/out/ca.crt
export SAGAX_CERT_FILE=$PWD/deploy/certs/out/cli.crt
export SAGAX_KEY_FILE=$PWD/deploy/certs/out/cli.key
```

Static certificates keep working unchanged; enrollment only adds another way
to obtain a client identity.

</details>

Connection settings can also live in `~/.config/sagax/config.json` instead of
environment variables; see [Configuration file](#configuration-file).

## Helm deployment

Both components ship as Helm charts under `deploy/helm/`:

- `sagax-broker` deploys `sagaxd` with mTLS, an optional state volume and a
  Service.
- `sagax-agent` deploys the heartbeat agent, TokenRequest RBAC and mTLS
  material.

The charts are independent because the broker and the agents usually run in
different clusters. See [`deploy/helm/README.md`](deploy/helm/README.md) for
the full guide, including the `file` credential mode.

```bash
# Broker (management cluster)
helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca=deploy/certs/out/ca.crt \
  --set-file tls.caKey=deploy/certs/out/ca.key \
  --set-file tls.cert=deploy/certs/out/broker.crt \
  --set-file tls.key=deploy/certs/out/broker.key \
  --set enrollment.enabled=true \
  --set enrollment.kubernetes.enabled=true \
  --set persistence.enabled=true

# Agent (each managed cluster)
CLUSTER_UID="$(kubectl --kubeconfig /tmp/sagax-kubeconfig-source \
  get namespace kube-system -o jsonpath='{.metadata.uid}')"

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig /tmp/sagax-kubeconfig-source \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca=deploy/certs/out/ca.crt \
  --set-file tls.cert=deploy/certs/out/agent.crt \
  --set-file tls.key=deploy/certs/out/agent.key
```

Run `make helm-lint` to lint both charts, and `make helm-test` to render them with scheduling and file-mode overrides and assert the output.

### Roadmap

- [ ] Ingress support for the broker. The broker requires mTLS client
  certificates, so a standard HTTP Ingress cannot terminate TLS; this needs a
  TCP/TLS passthrough Ingress (for example Traefik TLSRoute or Istio TCP
  routing) and certificate SANs for the Ingress hostname. Until then, use
  NodePort or LoadBalancer.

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

**Tokens.** `sagax token new` prints the token once and writes only its
SHA-256 to the token file. Tokens have a TTL and a `--max-uses` limit (default
`1`); use counters are persisted with `--enroll-state-file`. The token also
carries the SHA-256 of the CA certificate, so the first connection pins the
broker without a separate CA file. The token file is reloaded when it changes,
which makes a mounted Kubernetes Secret work without a restart.

**Kubernetes ServiceAccount tokens.** For a broker running in Kubernetes,
enable `--enroll-kubernetes` and mint tokens with the API server itself:

```bash
kubectl -n sagax-system create token sagax-enroller \
  --audience sagax-enroll --duration 15m
```

The user passes that token to `sagax login`. The broker validates it through
the TokenReview API and checks the ServiceAccount name and audience. No
long-lived secret exists in the cluster, and `enrollment.kubernetes.issuerGroups`
can delegate token minting to a team without granting cluster-admin.

**Renewal.** When a certificate enters the last third of its lifetime, the CLI
renews it through `POST /v1/enroll` using the certificate itself. The broker
only accepts certificates that carry the enrollment marker and are inside the
renewal window, and it refuses subject changes, so a valid identity cannot
mint a certificate for somebody else. Agent certificates are rejected.

**Exit code 4 (`not authenticated`).** No usable identity, an expired
certificate, or a broker `401`. The CLI prints a `sagax login` command with
the broker URL; agents should ask the operator for a token instead of
retrying.

**Revocation.** Stop the token, or let the certificate expire. With a 24h
TTL a revoked certificate lives at most 24h; shorten `--enroll-cert-ttl` for a
smaller window.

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
the agent chart; see [deploy/helm](deploy/helm/README.md).

Guardrails:

- `insecure` only unlocks `http://`. An `https://` broker URL still requires
  the full mTLS material, and certificate verification is never skipped.
- `sagaxd --insecure` refuses to start on a non-loopback address without
  `--insecure-allow-non-loopback`, and logs a warning on every start.
- The agent's connection to the Kubernetes API (TokenRequest) stays on
  `https://`; a plaintext API server is still rejected.
- Plaintext mode carries cluster admin credentials in the clear. Never enable
  it outside an isolated test environment.

## CLI contract

Standard output is machine-readable. Human diagnostics go to stderr.

| Command | Behavior |
|---------|----------|
| `sagax login [url] [--token T]` | Exchanges a one-time token for a client certificate, writes the identity directory and `config.json` |
| `sagax logout` | Deletes the stored client identity |
| `sagax token new [--ttl T] [--ca F] [--out F]` | Mints a one-time enrollment token without contacting the broker |
| `sagax ls [--json]` | `GET /v1/clusters`; non-TTY defaults to compact JSON |
| `sagax discover [--json]` | Alias for `ls` |
| `sagax use <cluster> [--print-path]` | Validates `healthy`, writes `/tmp/sagax-<session>-<cluster>/kubeconfig` (`0600`), prints the path |
| `sagax exec <cluster> -- <cmd...>` | Health check, temporary kubeconfig, `KUBECONFIG` injection, child exit-code passthrough |
| `sagax skill install [--scope user\|project]` | Writes embedded `SKILL.md` |
| `sagax skill print` | Prints embedded `SKILL.md` |
| `sagax instructions [--scope user\|project] [--write]` | Prints or writes the embedded `AGENTS.md` contract |
| `sagax version` | Prints version |

### Configuration file

The CLI reads an optional JSON file so that every shell and Codex session
running as the same user picks up the same connection settings.

- Default path: `$XDG_CONFIG_HOME/sagax/config.json`, or
  `~/.config/sagax/config.json` when `XDG_CONFIG_HOME` is unset.
- Select another file with `--config <path>` or `SAGAX_CONFIG_FILE`.
- Relative paths inside the file resolve against the file's directory; `~`
  expands to the home directory.
- Unknown fields are rejected so typos fail loudly.
- A missing default file is fine; a missing file named explicitly is an error.

```json
{
  "broker_url": "https://broker.example.com:8443",
  "identity_dir": "~/.config/sagax/identity",
  "ca_file": "~/.config/sagax/identity/ca.crt",
  "cert_file": "~/.config/sagax/identity/client.crt",
  "key_file": "~/.config/sagax/identity/client.key",
  "server_name": "broker.example.com",
  "timeout": "10s"
}
```

`identity_dir` is optional: when it is set, `ca_file`, `cert_file` and
`key_file` default to `ca.crt`, `client.crt` and `client.key` inside it.
`sagax login` writes all four fields.

Precedence: **flags > environment variables > config file > built-in defaults**.
`SAGAX_SESSION_ID` and `SAGAX_CACHE_TTL` are environment-only and are not read
from the file. The file holds paths and URLs, not key material; keep `cli.key`
outside the repository with mode `0600`. An `http://` `broker_url` is only
accepted together with `"insecure": true`; see
[Insecure plaintext mode](#insecure-plaintext-mode-testing-only).

Because the file lives under the user's home directory, every Codex session that
runs as the same user sees it, including sessions in different worktrees. A
session with a different `HOME` or `XDG_CONFIG_HOME` (for example inside a
container) will not; point `SAGAX_CONFIG_FILE` at a path it can read instead.

### Environment variables

| Variable | Purpose |
|----------|---------|
| `SAGAX_CONFIG_FILE` | CLI configuration file (default `~/.config/sagax/config.json`) |
| `SAGAX_INSECURE` | Allow a plaintext `http://` broker without client certificates (testing only) |
| `SAGAX_ENROLL_TOKEN` | One-time enrollment token read by `sagax login` (keeps the token out of argv) |
| `SAGAX_IDENTITY_DIR` | Directory for the enrolled client identity (default `~/.config/sagax/identity`) |
| `SAGAX_IDENTITY_NAME` | Certificate common name used by `sagax login` (default `user@hostname`) |
| `SAGAX_BROKER_URL` | Broker base URL (`https://...`) |
| `SAGAX_CA_FILE` | CA bundle |
| `SAGAX_CERT_FILE` | CLI client certificate |
| `SAGAX_KEY_FILE` | CLI client key |
| `SAGAX_TLS_SERVER_NAME` | Optional TLS server name override |
| `SAGAX_TIMEOUT` | Request timeout (default `10s`) |
| `SAGAX_SESSION_ID` | Optional explicit session identifier |
| `SAGAX_CACHE_TTL` | Reuse window for an unchanged session kubeconfig (default `5m`) |

If `SAGAX_SESSION_ID` is not set, the CLI derives a stable identifier from the
terminal device, parent PID, and working directory. Two worktrees therefore
get independent paths even when launched by the same tool.

### Exit codes

| Code | Meaning | Action |
|------|---------|--------|
| `0` | Success (cluster healthy, credentials ready, or subcommand succeeded) | Continue |
| `1` | General runtime error (invalid arguments, mTLS/network failure, broker error, local failure) | Inspect stderr; check certificates and broker connectivity |
| `2` | Target cluster not found (HTTP 404) | Read `healthy_clusters` from the error JSON and check the name |
| `3` | Target cluster unavailable (`stale` / `offline`, HTTP 409) | Circuit-break; do not retry; report `last_seen_at` and `healthy_clusters` |
| `4` | Not authenticated (no identity, expired certificate, or HTTP 401) | Ask the operator for an enrollment token and run `sagax login`; do not retry |

`sagax exec` passes the child's exit code through unchanged. A missing or
expired client identity is reported on stderr together with a ready-to-run
`sagax login` command.

## Agent credential modes

| Mode | Setting | Requirements | Credential |
|------|---------|--------------|------------|
| `file` (default) | `--kubeconfig-source=file` or `KUBECONFIG_SOURCE=file` | `ADMIN_KUBECONFIG` file or Secret | Existing kubeconfig; `server` rewritten to `EXTERNAL_API_SERVER` |
| `tokenrequest` | `--kubeconfig-source=tokenrequest` or `KUBECONFIG_SOURCE=tokenrequest` | Pod service account token plus RBAC from `CREDENTIAL_MODE=tokenrequest` | Short-lived token for `sagax-agent-credential`, rotated automatically |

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
| `KUBECONFIG_SOURCE` | `file` (default) or `tokenrequest` |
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
  "csr_pem": "-----BEGIN CERTIFICATE REQUEST-----\n...\n-----END CERTIFICATE REQUEST-----\n",
  "subject": "alice"
}
```

Authentication, tried in this order:

1. **Existing client certificate** (renewal): the TLS peer certificate must
   carry the `OU=enrolled` marker and be inside the last third of its
   lifetime. The subject cannot change.
2. `X-Sagax-Enroll-Token: <token>`: a one-time token from
   `sagax token new`.
3. `Authorization: Bearer <jwt>`: a Kubernetes ServiceAccount token validated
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
`--sweep-interval`.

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
  `OU=enrolled` marker, and cannot be used to renew outside the last third of
  their lifetime. Renewal cannot change the subject.
- `sagax skill install --scope user` writes to `~/.codex/skills/sagax/`; use
  `--scope project` (the default) if you do not want to modify `~/.codex`.
- `sagax instructions --write --scope user` writes to `~/.codex/AGENTS.md`;
  use `--scope project` for a repository-local `AGENTS.md`.

## Acceptance

The acceptance checks are automated in `scripts/acceptance.sh`. They assume:

- the broker is running on `192.168.128.103:8443`;
- the agent is deployed for cluster `a` in `sagax-system`;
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

## Repository layout

```text
cmd/                 sagaxd, sagax-agent, and sagax binaries
internal/api/        shared JSON contracts
internal/broker/     registry, status machine, mTLS HTTP server, enrollment endpoint
internal/agent/      heartbeat reporter, kubeconfig rewriting, TokenRequest minting
internal/client/     shared mTLS HTTP/2 client
internal/cli/        CLI, session isolation, login/logout, skill/instructions writers
internal/identity/   enrollment tokens, TokenReview, CSR validation, certificate issuance
internal/skill/      embedded SKILL.md and AGENTS.md
internal/testutil/   test certificate generation
deploy/certs/        certificate generation script
deploy/docker/       broker and agent Dockerfiles
deploy/helm/         Helm charts for sagax-broker and sagax-agent
deploy/k8s/          reserved for static manifests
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
