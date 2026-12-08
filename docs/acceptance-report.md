# Sagax Acceptance Report

- **Date:** 2026-12-07 UTC
- **Result:** PASS (22/22 automated checks, 0 failures, 0 skipped)
- **Broker:** `sagax-broker` Docker container, host network, listening on
  `192.168.128.103:8443`, TLS 1.3 + mTLS + HTTP/2
- **Cluster:** Kubernetes v1.28.15, `py-test-master-1` (`192.168.129.28`) and
  `py-test-node-1` (`192.168.129.29`), cluster UID
  `43a1efd0-8030-4343-a9d7-73da253e87cb`
- **Agent:** `sagax-system/sagax-agent`, image
  `registry.dev-1.internal:5000/sagax/agent:0.1.0-20261207t045222z`
- **CLI:** `bin/sagax` 0.1.0
- **Acceptance artifacts:** `/tmp/sagax-acceptance-Ky2fPU` (latest run with 60s/300s thresholds and exit codes 0-3; earlier runs also passed)

## Automated checks

```text
$ ./scripts/acceptance.sh

== 1. automatic discovery and credential pull ==
PASS: GET /v1/clusters shows a as healthy
PASS: sagax use wrote a session-scoped kubeconfig: /tmp/sagax-accept-discovery-a/kubeconfig
PASS: kubectl get nodes succeeded with the temporary KUBECONFIG

== 2. multi-worktree concurrency isolation ==
PASS: created two temporary worktrees
PASS: two worktrees produced independent KUBECONFIG paths
PASS: concurrent kubectl get nodes succeeded in both worktrees
PASS: contexts remained isolated (kube-system vs default)
PASS: ~/.kube/config hash is unchanged

== 3. failure and isolation detection ==
PASS: cluster transitioned to stale after the agent stopped
PASS: stale credential request returned exit 3 with cluster_unavailable/stale
PASS: cluster transitioned to offline after the agent stopped
PASS: offline credential request returned exit 3 with cluster_unavailable/offline
PASS: agent restored and cluster is healthy again

== 4. cluster rebuild with a new cluster_uid ==
PASS: captured pre-rebuild credentials (context=sagax-admin)
PASS: generated a new kubeconfig for the rebuilt cluster
PASS: broker accepted the new cluster_uid and reports healthy
PASS: new session received the rebuilt credentials (context=sagax-admin-rebuilt)
PASS: kubectl works with the rebuilt credentials
PASS: restored the original cluster_uid and credentials

== global safety checks ==
PASS: ~/.kube/config hash is unchanged after the full run
PASS: ~/.codex/AGENTS.md is unchanged
PASS: ~/.codex/skills/sagax is unchanged (absent)

acceptance summary: PASS=22 FAIL=0 SKIP=0
```

## Acceptance requirement mapping

| Requirement | Evidence | Status |
|-------------|----------|--------|
| **Automatic discovery and pull**: `GET /v1/clusters` shows `a` as `healthy`; pulled credentials run `kubectl get nodes` | `sagax ls --json` returned `status: healthy`; `sagax use a --print-path` returned `/tmp/sagax-accept-discovery-a/kubeconfig`; `kubectl get nodes` returned both nodes | PASS |
| **Multi-worktree concurrency isolation**: two worktrees target `a`, independent `KUBECONFIG` paths, concurrent execution does not overwrite contexts, `~/.kube/config` unchanged | Two temporary worktrees produced distinct `/tmp/sagax-<session>-a/kubeconfig` paths; concurrent `kubectl get nodes` succeeded in both; context namespaces stayed `kube-system` vs `default`; global kubeconfig SHA-256 stayed `f180f85f8e29828651fc89b93e57cced9d7db4a8a4e9d9c68a72b8e3d2f6b942` | PASS |
| **Failure/isolation detection**: stop the agent, status becomes `stale`/`offline`, credentials request returns a clear error | Scaling the agent to zero produced `stale` at the 60s threshold and `offline` at the 300s threshold; `sagax use a` exited `3` with `{"error":"cluster_unavailable","status":"stale"}` / `"offline"` | PASS |
| **Cluster rebuild override**: same `cluster_name` with a new `cluster_uid` updates credentials and UID; a new session gets the new credentials | Redeployed with `uid-a-002` and a kubeconfig whose context is `sagax-admin-rebuilt`; `sagax ls --json` showed `uid-a-002`; a new session received a different kubeconfig and `kubectl get nodes` succeeded; the original UID was restored afterward | PASS |

## Additional verification

```text
$ go test ./... -count=1
Go test: 13 passed in 11 packages

$ go vet ./...
VET_OK
```

Manual CLI checks:

```text
$ sagax exec a -- kubectl get nodes -o name
node/py-test-master-1
node/py-test-node-1
exec_rc=0

$ sagax exec a -- /bin/sh -c 'exit 42'
passthrough_rc=42

$ sagax use missing --print-path
404_rc=2
{"error":"cluster_not_found","cluster_name":"missing","message":"cluster 'missing' is not registered in sagaxd","healthy_clusters":["a"]}
```

`skill install --scope project`, `instructions --scope project --write`, and
`skill install --scope user` were also exercised in temporary directories
(temp `HOME` for the user scope); the real `~/.codex` was not modified.

## Safety evidence

| Check | Before | After |
|-------|--------|-------|
| `~/.kube/config` SHA-256 | `f180f85f8e29828651fc89b93e57cced9d7db4a8a4e9d9c68a72b8e3d2f6b942` | `f180f85f8e29828651fc89b93e57cced9d7db4a8a4e9d9c68a72b8e3d2f6b942` |
| `~/.codex/skills/sagax` | absent | absent |
| `~/.codex/AGENTS.md` SHA-256 | `45333f0c067a48900c190122629c6788e049fff89e76fc28a5bec647aa057e8e` | `45333f0c067a48900c190122629c6788e049fff89e76fc28a5bec647aa057e8e` |

All `kubectl` commands in the deployment and acceptance scripts pass
`--kubeconfig /tmp/sagax-kubeconfig-source` (a read-only copy), so the global
kubeconfig is never mutated.

## Assumptions and configuration

- The design document's embedded spreadsheet was read after the user granted
  the Feishu `sheets:spreadsheet:read` scope. The implementation matches it:
  `healthy` for `elapsed <= 60s`, `stale` for `60s < elapsed <= 300s`, and
  `offline` for `elapsed > 300s`.
- Exit codes match the embedded table: `0` success, `1` general runtime error
  (invalid arguments, mTLS/network failure, broker error, local failure),
  `2` target cluster not found (HTTP 404), and `3` target cluster unavailable
  (`stale` / `offline`, HTTP 409). `sagax exec` passes the child exit code
  through.
- The broker runs in Docker with host networking so it survives shell sessions.
  The state file is optional and stored in gitignored `deploy/runtime/`.
- The acceptance run used the pre-provisioned kubeconfig (`file`) credential
  mode. The `tokenrequest` mode is covered by unit and end-to-end tests with a
  fake TokenRequest API but was not exercised against the real cluster in this
  report.

## Reproduce

```bash
./scripts/run-broker.sh
./scripts/build-agent-image.sh
CREDENTIAL_MODE=file ./scripts/deploy-agent.sh
./scripts/acceptance.sh
```
