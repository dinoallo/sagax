# Using sagax in Codex sessions

Part of the Sagax documentation: see the [README](../README.md) for the quick
start and the [deployment guide](deployment.md) for the platform side.

*Audience: users who run Codex sessions or plain shells against clusters that
are registered in sagax.*

The `sagax` CLI authenticates to the broker with a short-lived client
certificate that it obtains itself through `sagax login` (or with static
certificate files handed out by the operator). It asks the broker for healthy
clusters and writes a **session-scoped** `KUBECONFIG` under `/tmp`; it never
reads or writes `~/.kube/config`. Every Codex session or worktree gets its
own file.

## Install the CLI

Prebuilt `sagax` CLI binaries for Linux, macOS, and Windows are published to
[GitHub Releases](https://github.com/dinoallo/sagax/releases) when a `v*` tag
is pushed. Each release includes `SHA256SUMS`. You can also install the CLI
with Go:

```bash
go install github.com/dinoallo/sagax/cmd/sagax@latest
```

Or build it from a repository checkout (Go 1.23+, standard library only):

```bash
make build-cli   # writes bin/sagax; add EXT=.exe on Windows
```

Check the installation with `sagax version`, then log in (next section).

## Log in

Ask the broker operator for the broker URL and a one-time enrollment token
(the broker must run with enrollment enabled, see
[Certificate enrollment](deployment.md#certificate-enrollment)). The token is
read from the environment so it never reaches argv or shell history:

```bash
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login https://192.168.128.103:8443
unset SAGAX_ENROLL_TOKEN
```

If the token came from `kubectl create token`, also pass `--ca ca.crt`:
ServiceAccount tokens do not embed a CA pin. Tokens minted with
`sagax token new --ca ca.crt` embed one and need no extra flag. See
[Choosing an enrollment method](deployment.md#choosing-an-enrollment-method)
for the trade-offs.

`sagax login` generates a private key locally, sends a certificate signing
request to `POST /v1/enroll`, verifies the issued identity against the
broker, and stores:

- `~/.config/sagax/identity/client.key`, `client.crt` and `ca.crt`
  (mode `0600`);
- `~/.config/sagax/config.json` with `broker_url`, `identity_dir`, `ca_file`,
  `cert_file` and `key_file`, so every later command works with no flags.

The certificate is renewed automatically when a command runs in the last
third of its lifetime, using the certificate itself and no token. If the
certificate has already expired, any command still renews it without a token
as long as the broker's renewal grace period has not elapsed: the CLI sends
the expired certificate and proves possession of the private key with a CSR.
After the grace period, a one-time enrollment token is required. `sagax
logout` deletes the stored identity; `sagax login` without a token only
verifies an existing one.

The issued common name comes from the enrollment credential, not from the
CSR: the token's `--subject` with a token file, or the ServiceAccount username
with TokenReview. `--name` / `SAGAX_IDENTITY_NAME` only affects the CSR when
the credential does not specify a subject; renewal cannot change the CN.

**Static certificates (break-glass).** If the operator hands out `ca.crt`,
`cli.crt` and `cli.key` instead, point `~/.config/sagax/config.json` at them
(`ca_file`, `cert_file`, `key_file`) or export `SAGAX_CA_FILE`,
`SAGAX_CERT_FILE` and `SAGAX_KEY_FILE`; see
[Configuration file](#configuration-file) and
[Environment variables](#environment-variables). Static certificates keep
working unchanged; enrollment only adds another way to obtain a client
identity.

## Use sagax in a session

1. **Discover.** `sagax ls --json` returns every registered cluster with its
   `status`, `labels`, `summary`, `namespace`, and `capabilities`. Only
   `status == "healthy"` is usable.
2. **Select a cluster** by name.
3. **Run commands.** `sagax exec <cluster> -- <command>` injects the
   session `KUBECONFIG` into one child process. Pass `--stdin-file` and
   `--stdout-file` when you need file input/output without shell `<` or `>`
   redirection. In Codex sessions, stay on `sagax exec`; in an interactive
   terminal, you can also export the path printed by
   `sagax use <cluster> --print-path`.

```bash
sagax ls --json
sagax exec a -- kubectl get nodes
sagax exec a --stdin-file /tmp/manifest.yaml -- kubectl apply -f -
sagax exec a --stdout-file /tmp/pods.json -- kubectl get pods -A -o json

# Interactive terminal only (avoid in Codex; breaks prefix-rule matching):
export KUBECONFIG="$(sagax use a --print-path)"
kubectl get pods -A
```

If the cluster is `stale` or `offline`, `use` and `exec` exit with code `3`
and print a JSON error that lists the healthy clusters. Do not retry; pick
another cluster. Exit code `4` means this machine has no usable client
identity: ask the operator for an enrollment token and run `sagax login`
instead of retrying (see [Exit codes](#exit-codes)).

`sagax status --json` is a one-call alternative when you also want the broker
URL, config path, identity expiry, and a cluster health summary. It reports the
local identity even when the broker is unreachable.

## SSH into a node

If the operator enabled SSH target reporting, the same identity can reach the
Kubernetes nodes over SSH. The CLI never writes `~/.ssh/config` or
`~/.ssh/known_hosts`; it generates a per-session ed25519 key under
`/tmp/sagax-<session>-ssh-<target>/` and asks the broker to sign only the
public key with a short-lived OpenSSH user certificate.

```bash
# Discover node targets and their live status.
sagax ssh ls --json

# Run one command on a node.
sagax ssh a/node-1 --user root -- hostname

# Stream a local file to remote stdin or capture remote stdout without `<` / `>`.
sagax ssh a/node-1 --user root --stdin-file /tmp/image.tar -- ctr -n k8s.io images import -
sagax ssh a/node-1 --user root --stdout-file /tmp/kubelet.log -- journalctl -u kubelet -n 200

# Copy files or directories to/from a node.
sagax ssh cp --user root /tmp/app.tar a/node-1:/tmp/app.tar
sagax ssh cp --user root -r a/node-1:/var/log/app /tmp/app-logs

# Probe a node's OS-level health without changing anything on it.
sagax ssh a/node-1 --user root --check

# Interactive terminal only (avoid in Codex; breaks prefix-rule matching):
export SAGAX_SSH_CONFIG="$(sagax ssh use a/node-1 --user root)"
ssh -F "$SAGAX_SSH_CONFIG" a/node-1
```

### Connection multiplexing (opt-in)

By default every `sagax ssh` invocation opens a new SSH connection. When you
run several short commands against the same target, pass `--mux` to let
OpenSSH reuse one authenticated connection:

```bash
sagax ssh a/node-1 --user root --mux -- systemctl status kubelet
```

Multiplexing is **off by default** and is chosen per invocation. An idle
master stays alive for `--mux-persist` (default `60s`, maximum `5m`); while it
is alive, the short-lived certificate's expiry does not affect new channels
over that master. The generated config sets `ServerAliveInterval 15` and
`ServerAliveCountMax 3`, so a master whose network path disappears exits
within about 45 seconds, and `sagax ssh` removes a stale control socket before
connecting. Use `--mux` only for repeated short commands on the same target;
leave it off for one-off commands, sensitive targets, and long-lived sessions.
`--force` also exits an existing mux master so the new certificate is used.

`sagax ssh ls` returns the same `healthy` / `stale` / `offline` states as
cluster discovery. `sagax ssh` exits with code `3` when the target is
unavailable or has no host key (`--allow-stale` overrides this for `stale` and
`offline`; see below), and with code `5` when the broker's SSH policy denies
the requested target or principal; in that case ask an operator for access
instead of retrying. The target must offer the requested login user (for
example `root`), and the broker policy must allow your certificate subject for
that target and principal.

The SSH config pins the host key reported by the node agent
(`StrictHostKeyChecking yes`, `UserKnownHostsFile` inside the session
directory), uses `IdentitiesOnly yes`, and disables password and keyboard-
interactive authentication. The private key and certificate are mode `0600`
and never leave the machine.

### Node health check

`kubectl get nodes` reporting `Ready` does not prove that a node's operating
system is healthy. Pods can stay `Running` while PID 1 is frozen, a coredump
or storage stall drives the load up, or the root filesystem fills, and
`kubectl debug node/<node>` is not a way out: creating the debug sandbox can
need PID 1 and hang. When you suspect a node-level problem, or before you rely
on a node for recovery, run the read-only probe over SSH:

```bash
sagax ssh a/node-1 --user root --check
sagax ssh a/node-1 --user root --check --json   # the default when stdout is not a TTY
```

The probe asks PID 1 for its state under a timeout and reads load, memory,
root filesystem usage, and process counts. It uploads nothing and changes
nothing on the node.

| Check | `critical` | `warning` |
|-------|------------|-----------|
| `systemd` | PID 1 does not answer `systemctl is-system-running` within 10s, or reports `maintenance` or `offline` | `degraded`, or a transient state such as `starting` |
| `memory` | less than 100 MiB available | less than 5% available |
| `disk` | root filesystem 95% full or more | 85% full or more |
| `load` | never | load average above the CPU count |

A check the node cannot answer is `unknown` and does not change the verdict.

| Exit | Verdict | Meaning |
|------|---------|---------|
| `0` | `ok`, `degraded` | The node is reachable. `degraded` means at least one warning; read `checks`. |
| `6` | `critical`, `unreachable` | The session could not be opened, the probe did not finish, or a check is critical. This is a health verdict, not a circuit-break: read `checks` and `error`. |

`--check-timeout` (default `60s`) bounds the whole probe. A node whose PID 1
is frozen can still accept a login, but PAM may hold the session for tens of
seconds first, so the default is well above a normal login time.

### Copying files (`sagax ssh cp`)

`sagax ssh cp` copies files between the local machine and a registered SSH
target using the same session key, short-lived certificate, pinned host key,
and optional `--mux` master:

```bash
sagax ssh cp --user root /tmp/image.tar a/node-1:/tmp/image.tar
sagax ssh cp --user root -r a/node-1:/var/log/app /tmp/app-logs
```

Exactly one side must be a remote target (`<target>:<remote-path>`), and the
other side must be a local path (prefix relative local names containing `:`
with `./`). Pass `-r` (or `--recursive`) for directories, and `-O` if a
minimal node lacks `sftp-server` and needs the legacy SCP protocol. Because
`cp` is a subcommand of `sagax ssh`, it is already covered by the bundled
Codex `ssh` prefix rule.

### Reaching a stale target

`sagax ssh` refuses a target whose heartbeat is `stale` or `offline`, because
the node may have been destroyed. During node recovery the opposite can be
true: the node's agent is down while `sshd` still answers. Add `--allow-stale`
to `ssh use`, `ssh cp`, `ssh <target>`, or `--check` to try anyway:

```bash
sagax ssh a/node-1 --user root --allow-stale -- systemctl status kubelet
```

The broker then signs for the stale target and logs `allow_stale=true`. The
host key pin and the SSH policy still apply, and a target without a host key
is still refused. A target stays registered for `--ssh-target-retention`
after its last heartbeat (24 hours by default; Helm
`status.sshTargetRetention`), so a node whose agent has been down for hours
is still listed as `offline` rather than forgotten. `--allow-stale` cannot
reach a target that is no longer registered.

## CLI contract

Standard output is machine-readable. Human diagnostics go to stderr.

| Command | Behavior |
|---------|----------|
| `sagax login [url] [--token T]` | Exchanges a one-time token for a client certificate, writes the identity directory and `config.json` |
| `sagax logout` | Deletes the stored client identity |
| `sagax token new [--ttl T] [--max-uses N] [--subject NAME] [--ca F] [--out F]` | Operator only: mints a one-time enrollment token without contacting the broker |
| `sagax ls [--json]` | `GET /v1/clusters`; non-TTY defaults to compact JSON |
| `sagax discover [--json]` | Alias for `ls` |
| `sagax status [--json]` | Broker URL, config path, identity expiry, cluster list, and health summary in one call |
| `sagax use <cluster> [--print-path]` | Validates `healthy`, writes `/tmp/sagax-<session>-<cluster>/kubeconfig` (`0600`), prints the path |
| `sagax exec <cluster> [--stdin-file F] [--stdout-file F] -- <cmd...>` | Health check, temporary kubeconfig, `KUBECONFIG` injection, optional local stdio file redirection, child exit-code passthrough |
| `sagax ssh ls [--json]` | `GET /v1/ssh/targets`; non-TTY defaults to compact JSON |
| `sagax ssh use <target> [--user USER] [--allow-stale] [--mux]` | Health check, session key + short-lived certificate, writes `/tmp/sagax-<session>-ssh-<target>/config`, prints the path |
| `sagax ssh cp [--user USER] [--allow-stale] [--mux] [-r] [-O] <src> <dst>` | Same as `ssh use`, then runs `scp -F <config>` between a local path and `<target>:<remote-path>`; child exit-code passthrough |
| `sagax ssh <target> [--user USER] [--allow-stale] [--mux] [--stdin-file F] [--stdout-file F] [-- <cmd...>]` | Same as `ssh use`, then runs `ssh -F <config> <target>` with optional local stdio file redirection; child exit-code passthrough |
| `sagax ssh <target> --check [--json] [--check-timeout DUR]` | Read-only node health probe over SSH; non-TTY defaults to compact JSON; exits `6` when the node is unreachable or a check is critical |
| `sagax skill install [--scope user\|project]` | Writes embedded `SKILL.md` |
| `sagax skill print` | Prints embedded `SKILL.md` |
| `sagax instructions [--scope user\|project] [--write]` | Prints or writes the embedded `AGENTS.md` contract |
| `sagax rules print [--decision allow\|prompt] [--subcommands LIST]` | Prints the bundled Codex `prefix_rule` |
| `sagax rules install [--scope user\|project] [--decision allow\|prompt] [--subcommands LIST]` | Writes the rule to `$CODEX_HOME/rules/sagax.rules` or `.codex/rules/sagax.rules` |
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
`sagax login` writes all four fields. With static certificates, point
`ca_file`, `cert_file` and `key_file` at the files the operator handed out
instead.

Precedence: **flags > environment variables > config file > built-in defaults**.
`SAGAX_SESSION_ID` and `SAGAX_CACHE_TTL` are environment-only and are not read
from the file. The file holds paths and URLs, not key material; keep
`client.key` (or a static `cli.key`) outside the repository with mode `0600`.
An `http://` `broker_url` is only accepted together with `"insecure": true`;
see
[Insecure plaintext mode](deployment.md#insecure-plaintext-mode-testing-only).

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
| `SAGAX_IDENTITY_NAME` | CSR common name for `sagax login` when the credential has no subject (default `user@hostname`); token/TokenReview subject wins |
| `SAGAX_TOKEN_TTL` | Default lifetime for `sagax token new` (operator only; default `24h`) |
| `SAGAX_BROKER_URL` | Broker base URL (`https://...`) |
| `SAGAX_CA_FILE` | CA bundle |
| `SAGAX_CERT_FILE` | CLI client certificate |
| `SAGAX_KEY_FILE` | CLI client key |
| `SAGAX_TLS_SERVER_NAME` | Optional TLS server name override |
| `SAGAX_TIMEOUT` | Request timeout (default `10s`) |
| `SAGAX_SESSION_ID` | Optional explicit session identifier |
| `SAGAX_CACHE_TTL` | Reuse window for an unchanged session kubeconfig (default `5m`) |
| `SAGAX_SSH_CONFIG` | Convenience shell variable for `ssh -F`; set it from `sagax ssh use`, not read by the CLI |
| `SAGAX_SSH_MUX` | Default for `--mux` (opt-in; set to `true` to enable it by default) |
| `SAGAX_SSH_MUX_PERSIST` | Default idle lifetime of the mux master (default `60s`, max `5m`) |

```bash
export SAGAX_BROKER_URL=https://192.168.128.103:8443
export SAGAX_CA_FILE=~/.sagax/ca.crt
export SAGAX_CERT_FILE=~/.sagax/cli.crt
export SAGAX_KEY_FILE=~/.sagax/cli.key

sagax ls --json   # compact JSON in a pipe, human table in a TTY
```

If `SAGAX_SESSION_ID` is not set, the CLI uses `CODEX_SESSION_ID` (or
`CODEX_THREAD_ID`) when running under Codex, so the session directory, the
certificate cache, and SSH mux reuse stay stable across tool calls. Outside
Codex it derives a stable identifier from the terminal device, parent PID, and
working directory; two worktrees therefore get independent paths even when
launched by the same tool.

### Exit codes

| Code | Meaning | Action |
|------|---------|--------|
| `0` | Success (cluster healthy, credentials ready, or subcommand succeeded) | Continue |
| `1` | General runtime error (invalid arguments, mTLS/network failure, broker error, local failure) | Inspect stderr; check certificates and broker connectivity |
| `2` | Target cluster not found (HTTP 404) | Read `healthy_clusters` from the error JSON and check the name |
| `3` | Target cluster unavailable (`stale` / `offline`, HTTP 409) | Circuit-break; do not retry; report `last_seen_at` and `healthy_clusters` |
| `3` | Credentials not reported yet (`credentials_unavailable`, HTTP 409) | The cluster is healthy; the agent re-sends the kubeconfig within its resend interval, so retry later or restart that cluster's agent |
| `4` | Not authenticated (no identity, expired certificate, or HTTP 401) | Ask the operator for an enrollment token and run `sagax login`; do not retry |
| `5` | SSH forbidden (authenticated, but the broker policy denied the target or principal) | Ask an operator to grant access in the SSH policy; do not retry |
| `6` | `sagax ssh <target> --check` found the node unreachable or a check critical | Health verdict, not a circuit-break; read `checks` in the JSON output |

`sagax exec` and `sagax ssh` pass the child's exit code through unchanged.
`sagax ssh <target> --check` runs no child command, so its `6` is sagax's own.
A missing or expired client identity is reported on stderr together with a
ready-to-run `sagax login` command.

## Codex skill and rules

The CLI embeds a skill and an `AGENTS.md` contract that teach Codex the
workflow above: discover first, only use `healthy` clusters and SSH targets,
stop on exit code `3` (unavailable), `4` (no client identity: ask for an
enrollment token, never retry), and `5` (SSH policy denial), probe node health
with `sagax ssh <target> --check` when the node OS is in question, and never
touch `~/.kube/config`, `~/.ssh/config`, or `~/.ssh/known_hosts`.

```bash
sagax skill print                           # show the embedded SKILL.md
sagax skill install --scope project         # default: .agents/skills/sagax/SKILL.md
sagax skill install --scope user            # ~/.codex/skills/sagax/SKILL.md

sagax instructions                          # print the AGENTS.md contract
sagax instructions --write --scope project  # AGENTS.md block in the current directory
sagax instructions --write --scope user     # ~/.codex/AGENTS.md
```

- `--scope project` (the default) writes into the current directory, so run it
  in the repository where you start Codex. The instructions are wrapped in
  `<!-- sagax:begin -->` / `<!-- sagax:end -->` markers, and re-running the
  command replaces only that block in an existing `AGENTS.md`.
- `--scope user` writes under `~/.codex` and applies to every Codex session of
  that user. Use it only if you are fine modifying `~/.codex`.

Connection settings come from `~/.config/sagax/config.json` or `SAGAX_*`
environment variables, so Codex sessions need no per-session setup once the
file is in place. Review what will be written with `sagax skill print` and
`sagax instructions` before installing.

**Without the `sagax` binary.** The same two files live in
[`skills/sagax`](../skills/sagax) in the repository, so Codex can install the
skill straight from there (ask it to install `dinoallo/sagax`, path
`skills/sagax`; tools that follow the `skills/<name>/SKILL.md` convention,
such as `npx skills add dinoallo/sagax`, work too). `skills/sagax/AGENTS.md`
is a block to paste into your own `AGENTS.md` yourself. Prefer
`sagax skill install` when the binary is available, because it always ships
the version that matches the CLI.

### Persistent Codex approval rule

Codex runs `sagax` outside the sandbox because it needs network access to the
broker. With a `network_access = false` profile, every call prompts for
approval. The CLI can install a persistent `prefix_rule` for the routine
subcommands:

```bash
sagax rules print                    # review the exact rule first
sagax rules install --scope user     # default: $CODEX_HOME/rules/sagax.rules
# or, for a repository with a trusted .codex layer:
sagax rules install --scope project  # ./.codex/rules/sagax.rules
```

The default rule covers `ls`, `discover`, `status`, `use`, `exec`, and `ssh`:

```python
prefix_rule(
    pattern = ["sagax", ["discover", "exec", "ls", "ssh", "status", "use"]],
    decision = "allow",
    justification = "Allow sagax commands outside the sandbox without prompting: discover, exec, ls, ssh, status, use",
)
```

Restart Codex after installing, then verify the match:

```bash
codex execpolicy check --pretty \
  --rules ~/.codex/rules/sagax.rules \
  -- sagax status --json
```

- `--scope user` writes under `~/.codex/rules/` (or `$CODEX_HOME/rules/`) and
  applies to every Codex session of that user.
- `--scope project` writes `.codex/rules/sagax.rules` in the current directory.
  Codex loads project rules only when the project `.codex` layer is trusted.
- `allow` means matching commands run outside the sandbox without prompting.
  `sagax exec` runs arbitrary `kubectl` commands with cluster-admin credentials,
  and `sagax ssh` runs commands on cluster nodes, so review the rule first. Use
  `--decision prompt` to keep a per-call confirmation, or `--subcommands` to
  narrow the prefix.
- The rule matches a single simple command prefix as invoked. Keep global flags
  after the subcommand (`sagax ls --json`, not `sagax --config ... ls`) and
  avoid shell redirection (`<`, `>`), pipes (`|`), command substitution
  (`$(...)`), inline env vars, and wildcards (`*`, `?`). Inside Codex:
  - Prefer `sagax exec <cluster> -- ...`, `sagax ssh <target> [--mux] -- ...`,
    and `sagax ssh cp ...` over `export KUBECONFIG="$(sagax use ...)"` or
    `ssh -F "$SAGAX_SSH_CONFIG"`.
  - Use `--stdin-file` / `--stdout-file` instead of `<` / `>`. To filter large
    output with `rg`, `jq`, or `python3`, write it with `--stdout-file
    /tmp/out.json` first and inspect the file inside the sandbox rather than
    piping or running an analysis script outside the sandbox via `sagax exec`.
  - For cluster-internal HTTP probes without redirection, run
    `sagax ssh <target> --user root -- curl -fsS http://...` (with
    `--stdin-file` / `--stdout-file` if needed) or
    `sagax exec <cluster> -- kubectl get --raw /api/v1/namespaces/<ns>/services/<svc>:<port>/proxy/<path>`.
- Re-running `sagax rules install` replaces only the marked block; other rules
  in the same file are preserved. Delete the block to remove the rule.

## Session isolation

- Without `SAGAX_SESSION_ID`, the CLI uses `CODEX_SESSION_ID` (or
  `CODEX_THREAD_ID`) under Codex, so cache and mux reuse stay stable across
  tool calls. Outside Codex it derives a stable identifier from the terminal
  device, parent PID, and working directory, so two worktrees get independent
  files even when they are launched by the same tool.
- The kubeconfig lives at `/tmp/sagax-<session>-<cluster>/kubeconfig`
  (directory `0700`, file `0600`). `~/.kube/config` is never read or written.
- SSH session files live at `/tmp/sagax-<session>-ssh-<target>/` (directory
  `0700`, files `0600`). `~/.ssh/config` and `~/.ssh/known_hosts` are never
  read or written.
- `SAGAX_CACHE_TTL` (default `5m`) keeps an unchanged session kubeconfig file
  in place instead of rewriting it on every `sagax use`; the broker is still
  asked for the cluster status each time.
- `sagax exec` strips `KUBECONFIG`, `SAGAX_CLUSTER`, `SAGAX_ENROLL_TOKEN`, and
  Helm kube connection overrides (`HELM_KUBE*`) before injecting the
  session-scoped `KUBECONFIG`.
- Never copy the session kubeconfig into a repository or print it to logs.
