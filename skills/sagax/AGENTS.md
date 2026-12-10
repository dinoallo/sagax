## Kubernetes and SSH Environment Discovery and Isolation (sagax)

1. **Never depend on global configuration.** Do not read or modify
   `~/.kube/config`, `~/.ssh/config`, or `~/.ssh/known_hosts`. Do not guess
   cluster API server addresses, SSH hostnames, or credential paths.
2. **Discover before acting.** For any Kubernetes verification, deployment, or
   debugging task, run `sagax ls --json` first. Inspect every cluster's live
   `status` (`healthy`, `stale`, `offline`), `labels`, `namespace`, `summary`,
   and `capabilities`. For any SSH task, run `sagax ssh ls --json` first and
   inspect every target's `status`, `cluster_name`, `node_name`, `users`, and
   `host_key`.
3. **Circuit-break and self-select.**
   - Only use clusters whose `status` is `"healthy"`. If the user did not name
     a cluster, choose a healthy cluster whose `labels` and `summary` match the
     task.
   - If a named cluster returns exit code `3` (`stale` or `offline`), stop
     operating on that cluster immediately. Tell the user it may be destroyed
     or network-isolated, include `last_seen_at`, and list the available
     `healthy_clusters`. The same applies to `sagax ssh` with
     `ssh_target_unavailable` or `ssh_host_key_unavailable`; list the
     available `healthy_targets`. Exception, node recovery only: when the user
     is diagnosing or fixing that node and its own agent is down, rerun the
     `sagax ssh` command once with `--allow-stale`. `ssh_host_key_unavailable`
     has no override.
   - If a `sagax ssh` command exits with code `5` (`ssh_forbidden`), the user
     is authenticated but the broker policy denied the target or principal.
     Ask an operator to grant access; do not retry and do not switch to another
     user unless the task allows it.
4. **Check node health over SSH when the node OS is in question.** `kubectl
   get nodes` reporting `Ready` does not prove the node's OS is healthy. If
   pods are `Running` but exec or `kubectl debug node/<node>` hangs, run
   `sagax ssh <target> --user root --check`. Exit `0` means reachable with no
   critical finding (inspect `verdict`); exit `6` means unreachable or a
   critical finding (inspect `checks`). Never treat
   `kubectl debug node/<node>` as a recovery channel for such a node; use
   `sagax ssh <target> --user root -- <command>` instead. The check is
   read-only; any command that changes node state needs the user's approval.
5. **Use session-level isolation.**
   - For one-off commands prefer `sagax exec <cluster> -- kubectl ...`.
   - For several commands in one terminal, run
     `export KUBECONFIG="$(sagax use <cluster> --print-path)"`. This only
     affects the current session's temporary file and does not interfere with
     other worktrees or sessions.
   - For one-off SSH commands prefer `sagax ssh <target> --user root --
     <command>`. For several short commands on the same target, pass `--mux`
     (off by default; keeps an authenticated master alive for up to 5 minutes,
     during which certificate expiry does not apply). Alternatively run
     `export SAGAX_SSH_CONFIG="$(sagax ssh use <target> --user root)"` and
     `ssh -F "$SAGAX_SSH_CONFIG" <target>`. Never edit `~/.ssh/config` or
     `~/.ssh/known_hosts`.
6. **Keep credentials out of artifacts.** Never print a kubeconfig, an SSH
   private key, or an SSH certificate, never commit one, and never copy one
   into a repository or worktree. Sagax writes session files under
   `/tmp/sagax-<session>-<cluster>/kubeconfig` and
   `/tmp/sagax-<session>-ssh-<target>/` with mode `0600`.
7. **Stop on exit code 4.** A `sagax` command that exits `4` means this
   machine has no usable client identity. Ask the user for a one-time
   enrollment token and run `SAGAX_ENROLL_TOKEN=<token> sagax login
   <broker-url>`. Do not retry the command, do not guess credentials, and
   never print or log the token.
8. **Stop on exit code 5.** A `sagax ssh` command that exits `5` means the
   broker's SSH policy denied the target or principal. Ask an operator to
   grant the subject access; do not retry and do not guess another user.
