## Kubernetes Environment Discovery and Isolation (sagax)

1. **Never depend on global configuration.** Do not read or modify
   `~/.kube/config`. Do not guess cluster API server addresses or credential
   paths.
2. **Discover before acting.** For any Kubernetes verification, deployment, or
   debugging task, run `sagax ls --json` first. Inspect every cluster's live
   `status` (`healthy`, `stale`, `offline`), `labels`, `namespace`, `summary`,
   and `capabilities`.
3. **Circuit-break and self-select.**
   - Only use clusters whose `status` is `"healthy"`. If the user did not name
     a cluster, choose a healthy cluster whose `labels` and `summary` match the
     task.
   - If a named cluster returns exit code `3` (`stale` or `offline`), stop
     operating on that cluster immediately. Tell the user it may be destroyed
     or network-isolated, include `last_seen_at`, and list the available
     `healthy_clusters`.
4. **Use session-level isolation.**
   - For one-off commands prefer `sagax exec <cluster> -- kubectl ...`.
   - For several commands in one terminal, run
     `export KUBECONFIG="$(sagax use <cluster> --print-path)"`. This only
     affects the current session's temporary file and does not interfere with
     other worktrees or sessions.
5. **Keep credentials out of artifacts.** Never print a kubeconfig, never
   commit one, and never copy one into a repository or worktree. Sagax writes
   session files under `/tmp/sagax-<session>-<cluster>/kubeconfig` with mode
   `0600`.
6. **Stop on exit code 4.** A `sagax` command that exits `4` means this
   machine has no usable client identity. Ask the user for a one-time
   enrollment token and run `SAGAX_ENROLL_TOKEN=<token> sagax login
   <broker-url>`. Do not retry the command, do not guess credentials, and
   never print or log the token.
