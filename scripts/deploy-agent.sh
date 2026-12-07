#!/usr/bin/env bash
# Deploy sagax-agent into the test cluster. All kubectl calls use the explicit
# --kubeconfig source, so the global kubeconfig is never modified.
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

KC=(kubectl --kubeconfig "$KUBECONFIG_SOURCE")

for f in "$CERT_DIR/ca.crt" "$CERT_DIR/agent.crt" "$CERT_DIR/agent.key" "$ADMIN_KUBECONFIG"; do
  [[ -f "$f" ]] || { echo "missing file: $f" >&2; exit 1; }
done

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

"${KC[@]}" -n "$NAMESPACE" create secret generic sagax-agent-kubeconfig \
  --from-file=kubeconfig="$ADMIN_KUBECONFIG" \
  --dry-run=client -o yaml | "${KC[@]}" apply -f -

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
            - name: ADMIN_KUBECONFIG
              value: /etc/sagax/kubeconfig/kubeconfig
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
          volumeMounts:
            - name: tls
              mountPath: /etc/sagax/tls
              readOnly: true
            - name: kubeconfig
              mountPath: /etc/sagax/kubeconfig
              readOnly: true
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
            defaultMode: 0440
        - name: kubeconfig
          secret:
            secretName: sagax-agent-kubeconfig
            defaultMode: 0440
EOF

echo "Waiting for sagax-agent rollout..."
"${KC[@]}" -n "$NAMESPACE" rollout status deployment/sagax-agent --timeout=120s
"${KC[@]}" -n "$NAMESPACE" get pods -o wide
