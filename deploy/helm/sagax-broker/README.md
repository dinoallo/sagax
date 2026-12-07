# sagax-broker

Helm chart for `sagaxd`, the Sagax mTLS cluster credential broker.

The broker listens on TLS 1.3 with mandatory client certificates, accepts agent
heartbeats, keeps the cluster registry, and serves credentials to the `sagax`
CLI. A plaintext `insecure.enabled` mode exists for isolated test setups. It is
a singleton: the registry and optional state file are not replicated, so
`replicaCount` must stay `1`.

## Install

Generate certificates with `deploy/certs/gen-certs.sh` first. The broker
certificate SANs must match the address that agents and CLI clients use.

```bash
export CERT_DIR=$PWD/deploy/certs/out

helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/broker.crt" \
  --set-file tls.key="$CERT_DIR/broker.key" \
  --set persistence.enabled=true
```

If the image is in a private registry, also set `image.repository` and
`image.tag` (and optionally `imagePullSecrets`).

### TLS

The chart creates a `kubernetes.io/tls` Secret with `ca.crt`, `tls.crt` and
`tls.key`. Either provide the PEM values inline (as above) or set
`tls.existingSecret` to the name of a Secret that already contains those keys.
If the Secret already exists (for example because it was created outside
Helm), use `tls.existingSecret` so Helm does not try to own it.

The CA must be the same CA that signs the `agent.crt` and `cli.crt` client
certificates.

### Insecure mode (testing only)

`insecure.enabled=true` starts `sagaxd` with `--insecure`: plaintext HTTP, no
client authentication, and `tls.*` is ignored. Because the container listens
on every interface, the chart also requires `insecure.allowNonLoopback=true`
(which passes `--insecure-allow-non-loopback`); rendering fails otherwise.
Agents then use `broker.insecure=true` with an `http://` `broker.url`, and the
CLI needs `insecure: true` in its config file or `SAGAX_INSECURE=true`.
Plaintext carries cluster admin credentials in the clear: never enable it
outside an isolated test environment.

### Exposing the broker

Agents in other clusters need a reachable address:

```bash
--set service.type=NodePort --set service.nodePort=30443
```

```bash
--set service.type=LoadBalancer --set service.loadBalancerIP=192.168.128.50
```

Make sure the corresponding IP or hostname is present in the broker
certificate SANs. For in-cluster access, include
`<fullname>.<namespace>.svc` and `<fullname>.<namespace>.svc.cluster.local`
in the SANs as well.

`service.loadBalancerIP` is deprecated in Kubernetes 1.24+ but still supported
by many cloud providers. Prefer a load balancer class or a hostname in the
certificate when your provider supports it.

### State persistence

`persistence.enabled=true` creates a PVC mounted at `/state` and passes
`--state-file /state/state.json`. The state file contains cluster credentials:
use an encrypted, access-controlled storage class. Without persistence the
registry is kept in memory only and is rebuilt from agent heartbeats after a
restart.

The chart sets `fsGroup` and `fsGroupChangePolicy: OnRootMismatch` so the
non-root broker can write to the state volume. On storage classes that do not
support `fsGroup` (some NFS/CSI drivers), the state file may not be writable;
verify with your storage class or use an existing claim with the correct
ownership.

### Probes

The broker requires client certificates, so kubelet HTTP probes cannot
complete a TLS handshake. The chart uses `tcpSocket` probes against the
container port instead.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `nameOverride` | string | `""` | Override the chart name |
| `fullnameOverride` | string | `""` | Override the fully qualified app name |
| `replicaCount` | int | `1` | Must remain `1` |
| `image.repository` | string | `sagax-broker` | Broker image repository |
| `image.tag` | string | `""` | Image tag; defaults to `appVersion` |
| `image.pullPolicy` | string | `IfNotPresent` | Image pull policy |
| `imagePullSecrets` | list | `[]` | Pod image pull secrets |
| `podAnnotations` | map | `{}` | Extra pod annotations |
| `podLabels` | map | `{}` | Extra pod labels |
| `serviceAccount.create` | bool | `true` | Create a ServiceAccount |
| `serviceAccount.name` | string | `""` | ServiceAccount name; defaults to the chart fullname |
| `serviceAccount.annotations` | map | `{}` | ServiceAccount annotations |
| `podSecurityContext` | map | non-root, `65534:65534`, `fsGroupChangePolicy: OnRootMismatch` | Pod security context |
| `securityContext` | map | drop `ALL`, read-only root FS | Container security context |
| `service.type` | string | `ClusterIP` | `ClusterIP`, `NodePort` or `LoadBalancer` |
| `service.port` | int | `8443` | Service port |
| `service.nodePort` | int | `null` | NodePort when `service.type=NodePort` |
| `service.clusterIP` | string | `""` | Fixed ClusterIP |
| `service.loadBalancerIP` | string | `""` | Load balancer IP (deprecated in Kubernetes 1.24+, still supported by many providers) |
| `service.loadBalancerSourceRanges` | list | `[]` | Load balancer source ranges |
| `service.externalTrafficPolicy` | string | `""` | `Cluster` or `Local` |
| `service.annotations` | map | `{}` | Service annotations |
| `service.labels` | map | `{}` | Extra Service labels |
| `tls.existingSecret` | string | `""` | Existing Secret with `ca.crt`, `tls.crt`, `tls.key` |
| `tls.ca` | string | `""` | Inline CA PEM (required without `existingSecret`) |
| `tls.cert` | string | `""` | Inline server certificate PEM |
| `tls.key` | string | `""` | Inline server key PEM |
| `insecure.enabled` | bool | `false` | INSECURE: plaintext HTTP without mTLS (testing only; ignores `tls.*`) |
| `insecure.allowNonLoopback` | bool | `false` | Required with `insecure.enabled` because the listener binds every interface |
| `listen` | string | `""` | Listen address; defaults to `:containerPort` |
| `containerPort` | int | `8443` | Container port; must match the port in `listen` |
| `persistence.enabled` | bool | `false` | Create a PVC for the state file |
| `persistence.existingClaim` | string | `""` | Use an existing PVC |
| `persistence.storageClass` | string | `""` | Storage class |
| `persistence.accessModes` | list | `[ReadWriteOnce]` | PVC access modes |
| `persistence.size` | string | `1Gi` | PVC size |
| `persistence.annotations` | map | `{}` | PVC annotations |
| `persistence.selector` | map | `{}` | PVC selector |
| `status.staleAfter` | string | `60s` | Heartbeat age before `stale` |
| `status.offlineAfter` | string | `300s` | Heartbeat age before `offline` |
| `status.sweepInterval` | string | `10s` | Status sweeper interval |
| `maxBodyBytes` | int | `4194304` | Maximum heartbeat body size |
| `livenessProbe` | map | tcp probe, 5s/10s | Liveness probe settings |
| `readinessProbe` | map | tcp probe, 5s/10s | Readiness probe settings |
| `resources` | map | `10m/16Mi` requests | Container resources |
| `nodeSelector` | map | `{}` | Pod node selector |
| `tolerations` | list | `[]` | Pod tolerations |
| `affinity` | map | `{}` | Pod affinity |
| `priorityClassName` | string | `""` | Pod priority class |
| `terminationGracePeriodSeconds` | int | `10` | Pod termination grace period |
| `extraArgs` | list | `[]` | Extra `sagaxd` arguments |
| `extraEnv` | list | `[]` | Extra container environment variables |
| `extraVolumes` | list | `[]` | Extra pod volumes |
| `extraVolumeMounts` | list | `[]` | Extra container volume mounts |

## Security notes

- The chart runs `sagaxd` as a non-root user with a read-only root filesystem
  and drops all capabilities.
- The ServiceAccount does not mount an API token; the broker never calls the
  Kubernetes API.
- The TLS Secret holds the server private key. Restrict access to it.
- `insecure.enabled` removes TLS and client authentication entirely. Anyone
  who can reach the Service can then read cluster credentials. Testing only.
