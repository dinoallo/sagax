---
name: sagax
description: Discover healthy Kubernetes clusters and SSH targets through the sagax credential broker, run kubectl with session-isolated KUBECONFIG files, SSH with short-lived user certificates, and check node health over SSH. Use for Kubernetes deployment, verification, debugging, node SSH, or node-health checks when sagax is available.
---

# Sagax Kubernetes and SSH Environment Skill

Sagax is a credential broker for multiple test Kubernetes clusters. Agents in
each cluster report heartbeats and `cluster-admin` credentials (a
pre-provisioned kubeconfig or an in-cluster minted short-lived token) to the
broker.
The `sagax` CLI discovers healthy clusters and writes a per-session temporary
`KUBECONFIG`; it never reads or writes `~/.kube/config`. Node agents can also
report SSH targets, and the broker signs short-lived OpenSSH user certificates
for them; the CLI generates a per-session key pair and never writes
`~/.ssh/config` or `~/.ssh/known_hosts`.

## When to use

Use this skill for any task that touches Kubernetes, including `kubectl`,
Helm, Kustomize, or cluster verification. Run discovery first even when the
user names a cluster, because the named cluster may be stale or offline.

## Command contract

```bash
# Discover every registered cluster. In a non-TTY pipe this is compact JSON.
sagax ls --json

# Equivalent alias.
sagax discover --json

# Write a session-scoped kubeconfig and print only its path.
sagax use <cluster> --print-path

# Run one command with KUBECONFIG injected automatically (preferred).
sagax exec <cluster> -- kubectl get nodes

# Keep the same isolated file for several commands in one shell.
export KUBECONFIG="$(sagax use <cluster> --print-path)"
kubectl get pods -A

# Discover SSH targets (nodes) and their live status.
sagax ssh ls --json

# Run one command on a node with a short-lived certificate.
sagax ssh <target> --user root -- hostname

# Probe a node's OS-level health. Read-only; exit 6 means unreachable or critical.
sagax ssh <target> --user root --check

# Reach a stale or offline target while recovering that node (user-approved).
sagax ssh <target> --user root --allow-stale -- <command>

# Reuse one authenticated connection for several short commands (opt-in).
sagax ssh <target> --user root --mux -- <command>

# Keep the same isolated SSH config for several commands in one shell.
export SAGAX_SSH_CONFIG="$(sagax ssh use <target> --user root)"
ssh -F "$SAGAX_SSH_CONFIG" <target>

# Inspect the embedded skill and Codex rules.
sagax skill print
sagax instructions
```

Standard output is machine-readable: JSON for `ls`, a file path for `use
--print-path`, embedded text for `skill print`/`instructions`, or the child's
output for `exec`. Human-readable diagnostics go to stderr. Do not parse stderr
for machine state.

`sagax status --json` returns the broker URL, config path, local identity
expiry, and every cluster's status in one call. It also reports the local
identity when the broker is unreachable. An expired certificate renews itself
automatically on the next command while it is inside the broker's renewal
grace period.

## Mandatory workflow

1. **Discover first.** Run `sagax ls --json` before any Kubernetes operation.
   Read `status`, `labels`, `summary`, `namespace`, and `capabilities` from
   each record. For SSH, run `sagax ssh ls --json` and read each target's
   `status`, `cluster_name`, `node_name`, `users`, and `host_key`.
2. **Select a healthy cluster.** Only `status == "healthy"` is usable. If the
   user did not name a cluster, choose a healthy cluster whose `labels` and
   `summary` match the task.
3. **Circuit-break on unavailable clusters or targets.** If `sagax use` or
   `sagax exec` exits with code `3` with error `cluster_unavailable`, the
   cluster is `stale` or `offline`. If `sagax ssh` exits with code `3` with
   error `ssh_target_unavailable` or `ssh_host_key_unavailable`, the SSH
   target is stale, offline, or has not reported a host key. Stop immediately;
   do not retry. Tell the user that the target may be destroyed or
   network-isolated, include `last_seen_at`, and list `healthy_clusters` or
   `healthy_targets` from the JSON error. If the cluster error is
   `credentials_unavailable` instead, the cluster is healthy but the broker
   has no kubeconfig for it yet (for example after a broker restart without
   persistence); the agent re-sends it within its resend interval, so tell the
   user to retry in a few minutes or restart that cluster's agent.
   Exception, node recovery only: when the user is diagnosing or fixing that
   node and its own agent is down, rerun the `sagax ssh` command once with
   `--allow-stale`. Never add it on your own initiative just to make a command
   succeed. `ssh_host_key_unavailable` has no override.
4. **Check node health when the node OS is in question.** `kubectl get nodes`
   reporting `Ready` does not prove the node's OS is healthy. If pods are
   `Running` but exec or `kubectl debug node/<node>` hangs, or the user
   reports systemd, coredump, or storage trouble, run
   `sagax ssh <target> --user root --check` and read `verdict` and `checks`.
   Exit `0` means reachable with no critical finding (read `verdict` for
   warnings); exit `6` means unreachable or critical and is not a
   circuit-break. Do not treat `kubectl debug node/<node>` as a recovery
   channel for such a node; use `sagax ssh <target> -- <command>` instead.
   The check is read-only. Any command that changes node state (restarting a
   unit, rebooting, sysrq) needs the user's explicit approval first.
5. **Isolate every session.** Use `sagax exec` for one-off commands. For
   several commands, export `KUBECONFIG` from `sagax use --print-path` in that
   shell only. Use `sagax ssh <target>` for one-off SSH commands, or export
   `SAGAX_SSH_CONFIG` from `sagax ssh use <target> --user root` and run
   `ssh -F "$SAGAX_SSH_CONFIG" <target>`. Pass `--mux` only for several short
   commands against the same target: it keeps an authenticated master alive for
   up to 5 minutes, during which certificate expiry does not apply. Never edit
   `~/.kube/config`, `~/.ssh/config`, or `~/.ssh/known_hosts`, and never copy
   credentials into the repository or a worktree.
6. **Clean up only what you created.** Do not delete broker state or agent
   deployments unless the task explicitly asks for it.

## Exit codes

| Code | Meaning | Action |
|------|---------|--------|
| 0 | Success (cluster healthy, credentials ready, or subcommand succeeded) | Continue. |
| 1 | General runtime error (invalid arguments, mTLS/network failure, broker error, local failure) | Inspect stderr; check certificates and broker connectivity. |
| 2 | Target cluster not found (HTTP 404) | Read `healthy_clusters` from the error JSON and check the name. |
| 3 | Target cluster unavailable (`stale` / `offline`, HTTP 409) | Circuit-break. Do not retry. Report `last_seen_at` and `healthy_clusters`. |
| 4 | Not authenticated (no client identity, certificate expired beyond the renewal grace period, or HTTP 401) | Ask the user for an enrollment token and run `sagax login`. Do not retry. |
| 5 | SSH forbidden (authenticated, but the broker policy denied this target or principal) | Ask an operator to grant the subject access in the SSH policy. Do not retry. |
| 6 | `sagax ssh <target> --check` found the node unreachable or a check critical | Health verdict, not a circuit-break. Read `checks` and `error` in the JSON. |
| 3 | Credentials not reported yet (`credentials_unavailable`, HTTP 409) | The cluster is healthy; the agent re-sends the kubeconfig within its resend interval. Retry later or restart the agent. |

`sagax exec` passes through the child process exit code. A child that returns
`3` is not necessarily a sagax circuit-break; inspect stderr for the `sagax:`
prefix. `sagax ssh <target> --check` runs no child command, so its `6` is
sagax's own.

## Status and errors

A discovery record looks like:

```json
{
  "cluster_name": "a",
  "cluster_uid": "uid-a-001",
  "status": "healthy",
  "status_reason": "last heartbeat 2s ago (healthy threshold 60s)",
  "last_seen_at": "2026-12-06T20:05:00Z",
  "api_server": "https://10.20.0.10:6443",
  "namespace": "default",
  "labels": {"env": "e2e", "arch": "amd64"},
  "summary": "General E2E cluster with multi-node and network policy support",
  "capabilities": ["k8s-admin"]
}
```

An unavailable cluster returns JSON on stdout with an actionable error:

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

A missing cluster returns `cluster_not_found` with `healthy_clusters`. Use the
healthy list to suggest a replacement instead of retrying the failed cluster.

An SSH target record looks like:

```json
{
  "name": "cluster-a/node-1",
  "cluster_name": "cluster-a",
  "node_name": "node-1",
  "status": "healthy",
  "last_seen_at": "2026-12-06T20:05:00Z",
  "host": "192.168.128.28",
  "port": 22,
  "users": ["root"],
  "host_key": "ssh-ed25519 AAAA...",
  "labels": {"node-role.kubernetes.io/worker": ""}
}
```

An unavailable SSH target returns `ssh_target_unavailable` (or
`ssh_host_key_unavailable`) with `healthy_targets`. An authenticated user who
is not allowed by policy gets `ssh_forbidden` and exit code `5`; do not retry,
ask an operator to grant access.

A node check (`sagax ssh <target> --check`, abbreviated) returns a verdict and
one entry per check:

```json
{
  "target": "cluster-a/node-1",
  "target_status": "healthy",
  "verdict": "critical",
  "reachable": true,
  "checks": [
    {"name": "ssh", "status": "ok", "value": "connected in 31s"},
    {"name": "systemd", "status": "critical", "detail": "PID 1 did not answer systemctl is-system-running within 10s"},
    {"name": "load", "status": "warning", "value": "184.20"}
  ],
  "facts": {"pid1_state": "S", "load1": 184.2, "cpus": 8}
}
```

`verdict` is `ok`, `degraded` (at least one warning), `critical`, or
`unreachable`. The exit code is `0` for the first two and `6` for the last two.
It is a health verdict, not a circuit-break: read `checks` before acting.

## Safety rules

- Never read, write, merge, or back up `~/.kube/config`, `~/.ssh/config`, or
  `~/.ssh/known_hosts`.
- Never write credentials under the repository or a worktree. The temporary
  path lives under `/tmp/sagax-<session>-<cluster>/kubeconfig` with mode
  `0600`.
- Do not print kubeconfig contents, SSH private keys, or certificate files to
  the user or to logs. The private key lives under
  `/tmp/sagax-<session>-ssh-<target>/` with mode `0600` and never leaves this
  machine; only the public key is sent to the broker.
- Do not run `kubectl config` against the global config. Session-local
  `kubectl config set-context` is safe only when `KUBECONFIG` points at the
  sagax temporary file.
- Connection settings may come from `SAGAX_*` environment variables or from
  `~/.config/sagax/config.json`, so run `sagax ls --json` before concluding that
  `sagax` is not configured. If it reports `broker URL is required`, `broker URL
  must use https`, or a missing certificate file, report the missing
  `SAGAX_BROKER_URL`, `SAGAX_CA_FILE`, `SAGAX_CERT_FILE`, or `SAGAX_KEY_FILE`
  setting instead of guessing API server addresses. A plaintext `http://` broker
  is only valid when the user opted in with `insecure` or `SAGAX_INSECURE=true`;
  never enable that opt-in yourself.
- Exit code `4` means this machine has no usable client identity after
  automatic renewal: either no identity is configured, or the certificate
  expired beyond the broker's renewal grace period. Ask the user for a one-time
  enrollment token and run `SAGAX_ENROLL_TOKEN=<token> sagax login <broker-url>`.
  Never retry a `4`, and never print or log the token.

## Codex approval rules

If Codex prompts for every `sagax` command because the sandbox blocks network
access, review and install the bundled rule once:

```bash
sagax rules print
sagax rules install --scope user
```

Restart Codex after installing. The default rule covers `ls`, `discover`,
`status`, `use`, `exec`, and `ssh`; it does not cover `login`. The rule matches
the `sagax` executable only, so a plain `ssh -F "$SAGAX_SSH_CONFIG"` call still
needs its own approval; prefer `sagax ssh <target>` in a Codex session. Use
`sagax rules install --scope project` only when the project `.codex` layer is
trusted, and review the rule first because `allow` also covers `sagax exec`
(arbitrary `kubectl`) and `sagax ssh` (a shell on cluster nodes).
