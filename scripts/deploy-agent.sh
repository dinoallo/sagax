#!/usr/bin/env bash
# Deploy sagax-agent into the test cluster. All kubectl calls use the explicit
# --kubeconfig source, so the global kubeconfig is never modified.
#
# CREDENTIAL_MODE=tokenrequest  let the agent mint a short-lived token through
#                               the Kubernetes TokenRequest API (default, recommended)
# CREDENTIAL_MODE=file          mount a pre-provisioned cluster-admin kubeconfig
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
KUBECONFIG_SOURCE=${KUBECONFIG_SOURCE:-/tmp/sagax-kubeconfig-source}
CERT_DIR=${CERT_DIR:-$ROOT/deploy/certs/out}
ADMIN_KUBECONFIG=${ADMIN_KUBECONFIG:-/tmp/sagax-runtime/admin-kubeconfig-a}
NAMESPACE=${NAMESPACE:-sagax-system}
CLUSTER_NAME=${CLUSTER_NAME:-a}
CLUSTER_UID=${CLUSTER_UID:-43a1efd0-8030-4343-a9d7-73da253e87cb}
IMAGE=${IMAGE:-registry.dev-1.internal:5000/sagax/agent:dev}
BROKER_URL=${BROKER_URL:-https://192.168.128.103:8443}
API_SERVER=${API_SERVER:-https://192.168.129.28:6443}
DEFAULT_NAMESPACE=${DEFAULT_NAMESPACE:-default}
LABELS=${LABELS:-env=e2e,arch=amd64}
SUMMARY=${SUMMARY:-General E2E test cluster with two amd64 nodes}
CAPABILITIES=${CAPABILITIES:-k8s-admin}
INTERVAL=${INTERVAL:-15s}

CREDENTIAL_MODE=${CREDENTIAL_MODE:-tokenrequest}
AGENT_SERVICE_ACCOUNT=${AGENT_SERVICE_ACCOUNT:-sagax-agent}
TOKEN_SERVICE_ACCOUNT=${TOKEN_SERVICE_ACCOUNT:-sagax-agent-credential}
CREDENTIAL_CLUSTER_ROLE=${CREDENTIAL_CLUSTER_ROLE:-cluster-admin}
TOKEN_EXPIRATION=${TOKEN_EXPIRATION:-1h}
TOKEN_AUDIENCES=${TOKEN_AUDIENCES:-}
TOKEN_REFRESH_BEFORE=${TOKEN_REFRESH_BEFORE:-}
IN_CLUSTER_API_SERVER=${IN_CLUSTER_API_SERVER:-}

case "$CREDENTIAL_MODE" in
  file|tokenrequest) ;;
  *)
    echo "CREDENTIAL_MODE must be 'file' or 'tokenrequest', got '$CREDENTIAL_MODE'" >&2
    exit 2
    ;;
esac
if [[ -z "$API_SERVER" || "$API_SERVER" == *kubernetes.default.svc* || "$API_SERVER" != https://* ]]; then
  echo "API_SERVER must be an externally reachable https API server address" >&2
  exit 2
fi

KC=(kubectl --kubeconfig "$KUBECONFIG_SOURCE")

for f in "$CERT_DIR/ca.crt" "$CERT_DIR/agent.crt" "$CERT_DIR/agent.key"; do
  [[ -f "$f" ]] || { echo "missing file: $f" >&2; exit 1; }
done
if [[ "$CREDENTIAL_MODE" == "file" && ! -f "$ADMIN_KUBECONFIG" ]]; then
  echo "missing file: $ADMIN_KUBECONFIG (required when CREDENTIAL_MODE=file)" >&2
  exit 1
fi

"${KC[@]}" apply -f - <<EOF
apiVersion: v1
kind: Namespace
metadata:
  name: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: sagax
EOF

"${KC[@]}" -n "$NAMESPACE" create secret generic sagax-agent-tls \
  --from-file=ca.crt="$CERT_DIR/ca.crt" \
  --from-file=tls.crt="$CERT_DIR/agent.crt" \
  --from-file=tls.key="$CERT_DIR/agent.key" \
  --dry-run=client -o yaml | "${KC[@]}" apply -f -

if [[ "$CREDENTIAL_MODE" == "file" ]]; then
  "${KC[@]}" -n "$NAMESPACE" create secret generic sagax-agent-kubeconfig \
    --from-file=kubeconfig="$ADMIN_KUBECONFIG" \
    --dry-run=client -o yaml | "${KC[@]}" apply -f -
fi

if [[ "$CREDENTIAL_MODE" == "tokenrequest" ]]; then
  # The agent's own identity may only create tokens for the dedicated
  # credential service account. That credential identity is bound to the
  # configured cluster role (cluster-admin by default).
  "${KC[@]}" apply -f - <<EOF
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ${AGENT_SERVICE_ACCOUNT}
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: sagax
    app.kubernetes.io/component: agent
---
apiVersion: v1
kind: ServiceAccount
metadata:
  name: ${TOKEN_SERVICE_ACCOUNT}
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: sagax
    app.kubernetes.io/component: credential
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: sagax-agent-credential
  labels:
    app.kubernetes.io/name: sagax
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: ${CREDENTIAL_CLUSTER_ROLE}
subjects:
  - kind: ServiceAccount
    name: ${TOKEN_SERVICE_ACCOUNT}
    namespace: ${NAMESPACE}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: sagax-agent-tokenrequest
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: sagax
rules:
  - apiGroups: [""]
    resources: ["serviceaccounts/token"]
    verbs: ["create"]
    resourceNames: ["${TOKEN_SERVICE_ACCOUNT}"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: sagax-agent-tokenrequest
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: sagax
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: sagax-agent-tokenrequest
subjects:
  - kind: ServiceAccount
    name: ${AGENT_SERVICE_ACCOUNT}
    namespace: ${NAMESPACE}
EOF
fi

# Common environment for the agent Deployment.
IFS= read -r -d '' COMMON_ENV <<EOF || true
            - name: BROKER_URL
              value: "${BROKER_URL}"
            - name: CLUSTER_NAME
              value: "${CLUSTER_NAME}"
            - name: CLUSTER_UID
              value: "${CLUSTER_UID}"
            - name: EXTERNAL_API_SERVER
              value: "${API_SERVER}"
            - name: DEFAULT_NAMESPACE
              value: "${DEFAULT_NAMESPACE}"
            - name: CA_FILE
              value: /etc/sagax/tls/ca.crt
            - name: CERT_FILE
              value: /etc/sagax/tls/tls.crt
            - name: KEY_FILE
              value: /etc/sagax/tls/tls.key
            - name: LABELS
              value: "${LABELS}"
            - name: SUMMARY
              value: "${SUMMARY}"
            - name: CAPABILITIES
              value: "${CAPABILITIES}"
EOF

if [[ "$CREDENTIAL_MODE" == "tokenrequest" ]]; then
  CREDENTIAL_ENV="            - name: KUBECONFIG_SOURCE
              value: tokenrequest
            - name: TOKEN_SERVICE_ACCOUNT
              value: \"${TOKEN_SERVICE_ACCOUNT}\"
            - name: TOKEN_NAMESPACE
              value: \"${NAMESPACE}\"
            - name: TOKEN_EXPIRATION
              value: \"${TOKEN_EXPIRATION}\"
            - name: TOKEN_AUDIENCES
              value: \"${TOKEN_AUDIENCES}\"
            - name: IN_CLUSTER_API_SERVER
              value: \"${IN_CLUSTER_API_SERVER}\""
  if [[ -n "$TOKEN_REFRESH_BEFORE" ]]; then
    CREDENTIAL_ENV+="
            - name: TOKEN_REFRESH_BEFORE
              value: \"${TOKEN_REFRESH_BEFORE}\""
  fi
  SERVICE_ACCOUNT_SPEC="      serviceAccountName: ${AGENT_SERVICE_ACCOUNT}
      automountServiceAccountToken: true"
  KUBECONFIG_MOUNTS=""
  KUBECONFIG_VOLUMES=""
else
  CREDENTIAL_ENV="            - name: KUBECONFIG_SOURCE
              value: file
            - name: ADMIN_KUBECONFIG
              value: /etc/sagax/kubeconfig/kubeconfig"
  SERVICE_ACCOUNT_SPEC=""
  KUBECONFIG_MOUNTS="
            - name: kubeconfig
              mountPath: /etc/sagax/kubeconfig
              readOnly: true"
  KUBECONFIG_VOLUMES="
        - name: kubeconfig
          secret:
            secretName: sagax-agent-kubeconfig
            defaultMode: 0440"
fi

"${KC[@]}" apply -f - <<EOF
apiVersion: apps/v1
kind: Deployment
metadata:
  name: sagax-agent
  namespace: ${NAMESPACE}
  labels:
    app.kubernetes.io/name: sagax
    app.kubernetes.io/component: agent
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app.kubernetes.io/name: sagax
      app.kubernetes.io/component: agent
  template:
    metadata:
      labels:
        app.kubernetes.io/name: sagax
        app.kubernetes.io/component: agent
    spec:
${SERVICE_ACCOUNT_SPEC}
      terminationGracePeriodSeconds: 5
      securityContext:
        runAsUser: 1000
        runAsGroup: 1000
        fsGroup: 1000
      containers:
        - name: sagax-agent
          image: ${IMAGE}
          imagePullPolicy: IfNotPresent
          args: ["--interval", "${INTERVAL}"]
          env:
${COMMON_ENV}
${CREDENTIAL_ENV}
          volumeMounts:
            - name: tls
              mountPath: /etc/sagax/tls
              readOnly: true${KUBECONFIG_MOUNTS}
          resources:
            requests:
              cpu: 10m
              memory: 16Mi
            limits:
              cpu: 100m
              memory: 64Mi
      volumes:
        - name: tls
          secret:
            secretName: sagax-agent-tls
            defaultMode: 0440${KUBECONFIG_VOLUMES}
EOF

echo "Waiting for sagax-agent rollout..."
"${KC[@]}" -n "$NAMESPACE" rollout status deployment/sagax-agent --timeout=120s
"${KC[@]}" -n "$NAMESPACE" get pods -o wide
