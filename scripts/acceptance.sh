#!/usr/bin/env bash
# Run the acceptance checks against a live sagax environment.
#
# Assumptions:
#   - sagaxd is running and reachable at SAGAX_BROKER_URL.
#   - sagax-agent is deployed for CLUSTER_NAME in the sagax-system namespace.
#   - KUBECONFIG_SOURCE is a cluster-admin kubeconfig for the test cluster.
#   - ADMIN_KUBECONFIG is the agent's admin kubeconfig.
#   - The agent runs in file mode: the rebuild check inspects the kubeconfig, so
#     every deploy-agent.sh call below pins CREDENTIAL_MODE=file.
#   - The agent image is already pushed to the cluster registry.
#
# The script never modifies ~/.kube/config or ~/.codex.
set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
KUBECONFIG_SOURCE=${KUBECONFIG_SOURCE:-/tmp/sagax-kubeconfig-source}
CERT_DIR=${CERT_DIR:-$ROOT/deploy/certs/out}
ADMIN_KUBECONFIG=${ADMIN_KUBECONFIG:-/tmp/sagax-runtime/admin-kubeconfig-a}
BROKER_URL=${BROKER_URL:-https://192.168.128.103:8443}
API_SERVER=${API_SERVER:-https://192.168.129.28:6443}
CLUSTER_NAME=${CLUSTER_NAME:-a}
CLUSTER_UID=${CLUSTER_UID:-43a1efd0-8030-4343-a9d7-73da253e87cb}
NAMESPACE=${NAMESPACE:-sagax-system}
IMAGE=${IMAGE:-registry.dev-1.internal:5000/sagax/agent:dev}
SAGAX_BIN=${SAGAX_BIN:-$ROOT/bin/sagax}
SKIP_SLOW=${SKIP_SLOW:-0}
OUT=${OUT:-$(mktemp -d /tmp/sagax-acceptance-XXXXXX)}
export SAGAX_BROKER_URL="$BROKER_URL"
export SAGAX_CA_FILE="$CERT_DIR/ca.crt"
export SAGAX_CERT_FILE="$CERT_DIR/cli.crt"
export SAGAX_KEY_FILE="$CERT_DIR/cli.key"

KC=(kubectl --kubeconfig "$KUBECONFIG_SOURCE")
PASS=0
FAIL=0
SKIPPED=0

pass() { echo "PASS: $1"; PASS=$((PASS + 1)); }
fail() { echo "FAIL: $1" >&2; FAIL=$((FAIL + 1)); }
skip() { echo "SKIP: $1"; SKIPPED=$((SKIPPED + 1)); }

python_json() {
  python3 - "$@" <<'PY'
import json, sys
path = sys.argv[1]
key = sys.argv[2] if len(sys.argv) > 2 else ""
with open(path, encoding="utf-8") as f:
    data = json.load(f)
if key == "status":
    name = sys.argv[3]
    print(next((c.get("status") for c in data if c.get("cluster_name") == name), "missing"))
elif key == "uid":
    name = sys.argv[3]
    print(next((c.get("cluster_uid") for c in data if c.get("cluster_name") == name), "missing"))
elif key == "error_status":
    print(data.get("status", ""))
elif key == "error_code":
    print(data.get("error", ""))
elif key == "context":
    print(data.get("current-context", ""))
PY
}

echo "sagax acceptance"
echo "  broker:        $BROKER_URL"
echo "  cluster:       $CLUSTER_NAME"
echo "  kubeconfig:    $KUBECONFIG_SOURCE"
echo "  artifacts:     $OUT"
echo

[[ -x "$SAGAX_BIN" ]] || { echo "missing $SAGAX_BIN; run make build" >&2; exit 2; }
[[ -f "$KUBECONFIG_SOURCE" ]] || { echo "missing $KUBECONFIG_SOURCE" >&2; exit 2; }
[[ -f "$ADMIN_KUBECONFIG" ]] || { echo "missing $ADMIN_KUBECONFIG" >&2; exit 2; }
[[ -f "$CERT_DIR/ca.crt" ]] || { echo "missing $CERT_DIR/ca.crt" >&2; exit 2; }

GLOBAL_KC_HASH_BEFORE=$(sha256sum "$HOME/.kube/config" | awk '{print $1}')
CODEX_AGENTS="$HOME/.codex/AGENTS.md"
CODEX_AGENTS_BEFORE="absent"
[[ -f "$CODEX_AGENTS" ]] && CODEX_AGENTS_BEFORE=$(sha256sum "$CODEX_AGENTS" | awk '{print $1}')
CODEX_SKILL_BEFORE="absent"
[[ -e "$HOME/.codex/skills/sagax" ]] && CODEX_SKILL_BEFORE="present"

echo "== 1. automatic discovery and credential pull =="
if "$SAGAX_BIN" ls --json > "$OUT/1-list.json" 2> "$OUT/1-list.err"; then
  status=$(python_json "$OUT/1-list.json" status "$CLUSTER_NAME")
  if [[ "$status" == "healthy" ]]; then
    pass "GET /v1/clusters shows $CLUSTER_NAME as healthy"
  else
    fail "GET /v1/clusters status is '$status', expected healthy"
  fi
else
  fail "sagax ls failed: $(cat "$OUT/1-list.err")"
fi

KC1=$(SAGAX_SESSION_ID=accept-discovery "$SAGAX_BIN" use "$CLUSTER_NAME" --print-path 2> "$OUT/1-use.err" || true)
if [[ -n "$KC1" && -f "$KC1" && "$KC1" == /tmp/sagax-* ]]; then
  pass "sagax use wrote a session-scoped kubeconfig: $KC1"
  if kubectl --kubeconfig "$KC1" get nodes > "$OUT/1-nodes.out" 2> "$OUT/1-nodes.err"; then
    pass "kubectl get nodes succeeded with the temporary KUBECONFIG"
  else
    fail "kubectl get nodes failed: $(cat "$OUT/1-nodes.err")"
  fi
else
  fail "sagax use did not return a temporary kubeconfig path: $(cat "$OUT/1-use.err")"
fi

echo
echo "== 2. multi-worktree concurrency isolation =="
WT_ROOT=$(mktemp -d /tmp/sagax-acceptance-wt-XXXXXX)
WT1="$WT_ROOT/wt1"
WT2="$WT_ROOT/wt2"
if git -C "$ROOT" worktree add --detach "$WT1" HEAD > "$OUT/2-wt1.out" 2>&1 && \
   git -C "$ROOT" worktree add --detach "$WT2" HEAD > "$OUT/2-wt2.out" 2>&1; then
  pass "created two temporary worktrees"
else
  fail "could not create temporary worktrees: $(cat "$OUT/2-wt1.out" "$OUT/2-wt2.out" 2>/dev/null)"
fi

(cd "$WT1" && env -u SAGAX_SESSION_ID "$SAGAX_BIN" use "$CLUSTER_NAME" --print-path > "$OUT/2-path1" 2> "$OUT/2-err1") & p1=$!
(cd "$WT2" && env -u SAGAX_SESSION_ID "$SAGAX_BIN" use "$CLUSTER_NAME" --print-path > "$OUT/2-path2" 2> "$OUT/2-err2") & p2=$!
wait "$p1"; r1=$?
wait "$p2"; r2=$?
KC_WT1=$(cat "$OUT/2-path1" 2>/dev/null || true)
KC_WT2=$(cat "$OUT/2-path2" 2>/dev/null || true)
if [[ "$r1" -eq 0 && "$r2" -eq 0 && -n "$KC_WT1" && -n "$KC_WT2" && "$KC_WT1" != "$KC_WT2" ]]; then
  pass "two worktrees produced independent KUBECONFIG paths"
else
  fail "worktree isolation failed: r1=$r1 r2=$r2 p1=$KC_WT1 p2=$KC_WT2 err1=$(cat "$OUT/2-err1") err2=$(cat "$OUT/2-err2")"
fi

if [[ -n "$KC_WT1" && -n "$KC_WT2" ]]; then
  kubectl --kubeconfig "$KC_WT1" config set-context --current --namespace=kube-system > "$OUT/2-ctx1.out" 2>&1 || true
  kubectl --kubeconfig "$KC_WT2" config set-context --current --namespace=default > "$OUT/2-ctx2.out" 2>&1 || true
  (kubectl --kubeconfig "$KC_WT1" get nodes > "$OUT/2-nodes1.out" 2> "$OUT/2-nodes1.err") & q1=$!
  (kubectl --kubeconfig "$KC_WT2" get nodes > "$OUT/2-nodes2.out" 2> "$OUT/2-nodes2.err") & q2=$!
  wait "$q1"; s1=$?
  wait "$q2"; s2=$?
  if [[ "$s1" -eq 0 && "$s2" -eq 0 ]]; then
    pass "concurrent kubectl get nodes succeeded in both worktrees"
  else
    fail "concurrent kubectl failed: s1=$s1 s2=$s2 $(cat "$OUT/2-nodes1.err" "$OUT/2-nodes2.err" 2>/dev/null)"
  fi
  ns1=$(kubectl --kubeconfig "$KC_WT1" config view --minify -o jsonpath='{.contexts[0].context.namespace}' 2>/dev/null || true)
  ns2=$(kubectl --kubeconfig "$KC_WT2" config view --minify -o jsonpath='{.contexts[0].context.namespace}' 2>/dev/null || true)
  if [[ "$ns1" == "kube-system" && "$ns2" == "default" ]]; then
    pass "contexts remained isolated (kube-system vs default)"
  else
    fail "contexts were overwritten: ns1=$ns1 ns2=$ns2"
  fi
fi

GLOBAL_KC_HASH_AFTER_2=$(sha256sum "$HOME/.kube/config" | awk '{print $1}')
if [[ "$GLOBAL_KC_HASH_AFTER_2" == "$GLOBAL_KC_HASH_BEFORE" ]]; then
  pass "~/.kube/config hash is unchanged"
else
  fail "~/.kube/config was modified"
fi

echo
echo "== 3. failure and isolation detection =="
if [[ "$SKIP_SLOW" == "1" ]]; then
  skip "slow failure test (SKIP_SLOW=1)"
else
  "${KC[@]}" -n "$NAMESPACE" scale deployment/sagax-agent --replicas=0 > "$OUT/3-scale0.out" 2>&1 || true
  for _ in $(seq 1 30); do
    pods=$("${KC[@]}" -n "$NAMESPACE" get pods -l app.kubernetes.io/name=sagax,app.kubernetes.io/component=agent --no-headers 2>/dev/null | wc -l || true)
    [[ "$pods" -eq 0 ]] && break
    sleep 1
  done

  stale_seen=0
  deadline=$((SECONDS + 120))
  while (( SECONDS < deadline )); do
    if "$SAGAX_BIN" ls --json > "$OUT/3-list.json" 2>/dev/null; then
      st=$(python_json "$OUT/3-list.json" status "$CLUSTER_NAME")
      if [[ "$st" == "stale" ]]; then stale_seen=1; break; fi
    fi
    sleep 5
  done
  if [[ "$stale_seen" -eq 1 ]]; then
    pass "cluster transitioned to stale after the agent stopped"
  else
    fail "cluster did not become stale within 120s"
  fi
  SAGAX_SESSION_ID=accept-stale "$SAGAX_BIN" use "$CLUSTER_NAME" --print-path > "$OUT/3-stale.out" 2> "$OUT/3-stale.err"
  stale_rc=$?
  if [[ "$stale_rc" -eq 3 && "$(python_json "$OUT/3-stale.out" error_status)" == "stale" && "$(python_json "$OUT/3-stale.out" error_code)" == "cluster_unavailable" ]]; then
    pass "stale credential request returned exit 3 with cluster_unavailable/stale"
  else
    fail "stale request: rc=$stale_rc out=$(cat "$OUT/3-stale.out")"
  fi

  offline_seen=0
  deadline=$((SECONDS + 360))
  while (( SECONDS < deadline )); do
    if "$SAGAX_BIN" ls --json > "$OUT/3-list.json" 2>/dev/null; then
      st=$(python_json "$OUT/3-list.json" status "$CLUSTER_NAME")
      if [[ "$st" == "offline" ]]; then offline_seen=1; break; fi
    fi
    sleep 5
  done
  if [[ "$offline_seen" -eq 1 ]]; then
    pass "cluster transitioned to offline after the agent stopped"
  else
    fail "cluster did not become offline within 360s"
  fi
  SAGAX_SESSION_ID=accept-offline "$SAGAX_BIN" use "$CLUSTER_NAME" --print-path > "$OUT/3-offline.out" 2> "$OUT/3-offline.err"
  offline_rc=$?
  if [[ "$offline_rc" -eq 3 && "$(python_json "$OUT/3-offline.out" error_status)" == "offline" && "$(python_json "$OUT/3-offline.out" error_code)" == "cluster_unavailable" ]]; then
    pass "offline credential request returned exit 3 with cluster_unavailable/offline"
  else
    fail "offline request: rc=$offline_rc out=$(cat "$OUT/3-offline.out")"
  fi

  "${KC[@]}" -n "$NAMESPACE" scale deployment/sagax-agent --replicas=1 > "$OUT/3-scale1.out" 2>&1
  "${KC[@]}" -n "$NAMESPACE" rollout status deployment/sagax-agent --timeout=120s > "$OUT/3-rollout.out" 2>&1
  healthy_seen=0
  deadline=$((SECONDS + 60))
  while (( SECONDS < deadline )); do
    if "$SAGAX_BIN" ls --json > "$OUT/3-list.json" 2>/dev/null; then
      st=$(python_json "$OUT/3-list.json" status "$CLUSTER_NAME")
      if [[ "$st" == "healthy" ]]; then healthy_seen=1; break; fi
    fi
    sleep 3
  done
  if [[ "$healthy_seen" -eq 1 ]]; then
    pass "agent restored and cluster is healthy again"
  else
    fail "cluster did not recover after the agent was restored"
  fi
fi

echo
echo "== 4. cluster rebuild with a new cluster_uid =="
OLDKC=$(SAGAX_SESSION_ID=accept-before-rebuild "$SAGAX_BIN" use "$CLUSTER_NAME" --print-path 2> "$OUT/4-old.err" || true)
OLD_CTX=""
OLD_HASH=""
if [[ -n "$OLDKC" && -f "$OLDKC" ]]; then
  OLD_CTX=$(python_json "$OLDKC" context)
  OLD_HASH=$(sha256sum "$OLDKC" | awk '{print $1}')
  pass "captured pre-rebuild credentials (context=$OLD_CTX)"
else
  fail "could not capture pre-rebuild credentials: $(cat "$OUT/4-old.err")"
fi

python3 "$ROOT/scripts/make-admin-kubeconfig.py" \
  --source "$KUBECONFIG_SOURCE" \
  --out "$OUT/4-admin-kubeconfig-v2" \
  --cluster-name "$CLUSTER_NAME" \
  --server "$API_SERVER" \
  --user-name cluster-admin-rebuilt \
  --context-name sagax-admin-rebuilt \
  --marker uid-a-002 > "$OUT/4-make.out" 2> "$OUT/4-make.err" || true
if [[ -f "$OUT/4-admin-kubeconfig-v2" ]]; then
  pass "generated a new kubeconfig for the rebuilt cluster"
else
  fail "could not generate rebuilt kubeconfig: $(cat "$OUT/4-make.err")"
fi

CREDENTIAL_MODE=file CLUSTER_UID=uid-a-002 ADMIN_KUBECONFIG="$OUT/4-admin-kubeconfig-v2" "$ROOT/scripts/deploy-agent.sh" > "$OUT/4-deploy.out" 2>&1
rebuild_seen=0
deadline=$((SECONDS + 90))
while (( SECONDS < deadline )); do
  if "$SAGAX_BIN" ls --json > "$OUT/4-list.json" 2>/dev/null; then
    uid=$(python_json "$OUT/4-list.json" uid "$CLUSTER_NAME")
    st=$(python_json "$OUT/4-list.json" status "$CLUSTER_NAME")
    if [[ "$uid" == "uid-a-002" && "$st" == "healthy" ]]; then rebuild_seen=1; break; fi
  fi
  sleep 3
done
if [[ "$rebuild_seen" -eq 1 ]]; then
  pass "broker accepted the new cluster_uid and reports healthy"
else
  fail "broker did not switch to uid-a-002; last list: $(cat "$OUT/4-list.json" 2>/dev/null)"
fi

NEWKC=$(SAGAX_SESSION_ID=accept-after-rebuild "$SAGAX_BIN" use "$CLUSTER_NAME" --print-path 2> "$OUT/4-new.err" || true)
if [[ -n "$NEWKC" && -f "$NEWKC" ]]; then
  NEW_CTX=$(python_json "$NEWKC" context)
  NEW_HASH=$(sha256sum "$NEWKC" | awk '{print $1}')
  if [[ "$NEW_CTX" == "sagax-admin-rebuilt" && "$NEW_HASH" != "$OLD_HASH" ]]; then
    pass "new session received the rebuilt credentials (context=$NEW_CTX)"
  else
    fail "new credentials are wrong: context=$NEW_CTX old_hash=$OLD_HASH new_hash=$NEW_HASH"
  fi
  if kubectl --kubeconfig "$NEWKC" get nodes > "$OUT/4-nodes.out" 2> "$OUT/4-nodes.err"; then
    pass "kubectl works with the rebuilt credentials"
  else
    fail "kubectl with rebuilt credentials failed: $(cat "$OUT/4-nodes.err")"
  fi
else
  fail "could not pull rebuilt credentials: $(cat "$OUT/4-new.err")"
fi

# Restore the original UID and kubeconfig so the environment is left stable.
CREDENTIAL_MODE=file CLUSTER_UID="$CLUSTER_UID" ADMIN_KUBECONFIG="$ADMIN_KUBECONFIG" "$ROOT/scripts/deploy-agent.sh" > "$OUT/4-restore.out" 2>&1
restore_seen=0
deadline=$((SECONDS + 90))
while (( SECONDS < deadline )); do
  if "$SAGAX_BIN" ls --json > "$OUT/4-restore-list.json" 2>/dev/null; then
    uid=$(python_json "$OUT/4-restore-list.json" uid "$CLUSTER_NAME")
    st=$(python_json "$OUT/4-restore-list.json" status "$CLUSTER_NAME")
    if [[ "$uid" == "$CLUSTER_UID" && "$st" == "healthy" ]]; then restore_seen=1; break; fi
  fi
  sleep 3
done
if [[ "$restore_seen" -eq 1 ]]; then
  pass "restored the original cluster_uid and credentials"
else
  fail "could not restore the original agent; last list: $(cat "$OUT/4-restore-list.json" 2>/dev/null)"
fi

echo
echo "== global safety checks =="
GLOBAL_KC_HASH_AFTER=$(sha256sum "$HOME/.kube/config" | awk '{print $1}')
if [[ "$GLOBAL_KC_HASH_AFTER" == "$GLOBAL_KC_HASH_BEFORE" ]]; then
  pass "~/.kube/config hash is unchanged after the full run"
else
  fail "~/.kube/config was modified during the run"
fi
CODEX_AGENTS_AFTER="absent"
[[ -f "$CODEX_AGENTS" ]] && CODEX_AGENTS_AFTER=$(sha256sum "$CODEX_AGENTS" | awk '{print $1}')
if [[ "$CODEX_AGENTS_AFTER" == "$CODEX_AGENTS_BEFORE" ]]; then
  pass "~/.codex/AGENTS.md is unchanged"
else
  fail "~/.codex/AGENTS.md was modified"
fi
CODEX_SKILL_AFTER="absent"
[[ -e "$HOME/.codex/skills/sagax" ]] && CODEX_SKILL_AFTER="present"
if [[ "$CODEX_SKILL_AFTER" == "$CODEX_SKILL_BEFORE" ]]; then
  pass "~/.codex/skills/sagax is unchanged ($CODEX_SKILL_AFTER)"
else
  fail "~/.codex/skills/sagax changed from $CODEX_SKILL_BEFORE to $CODEX_SKILL_AFTER"
fi

# Remove only the ephemeral worktrees created by this script.
git -C "$ROOT" worktree remove --force "$WT1" >/dev/null 2>&1 || true
git -C "$ROOT" worktree remove --force "$WT2" >/dev/null 2>&1 || true
rmdir "$WT_ROOT" >/dev/null 2>&1 || true

echo
echo "========================================"
echo "acceptance summary: PASS=$PASS FAIL=$FAIL SKIP=$SKIPPED"
echo "artifacts: $OUT"
echo "========================================"
if [[ "$FAIL" -gt 0 ]]; then
  exit 1
fi
exit 0
