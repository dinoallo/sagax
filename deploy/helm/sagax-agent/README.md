# sagax-agent

Helm chart for the Sagax cluster-side agent. The agent reports cluster
heartbeats and admin credentials to `sagaxd` over mTLS. Install it once per
managed cluster; the deployment uses `strategy: Recreate` and a single replica
so a `cluster_uid` change cannot race with the old record.

## Install

```bash
export KUBECONFIG_SOURCE=/path/to/cluster-a-kubeconfig
export CERT_DIR=$PWD/deploy/certs/out

CLUSTER_UID="$(kubectl --kubeconfig "$KUBECONFIG_SOURCE" \
  get namespace kube-system -o jsonpath='{.metadata.uid}')"

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig "$KUBECONFIG_SOURCE" \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key"
```

If the image is in a private registry, also set `image.repository` and
`image.tag` (and optionally `imagePullSecrets`).

## Credential modes

### `tokenrequest` (default)

The agent calls the Kubernetes TokenRequest API with its own projected service
account token and builds a short-lived kubeconfig for a dedicated credential
ServiceAccount. The chart creates:

- the agent ServiceAccount used by the pod;
- `<fullname>-credential` ServiceAccount bound to `credentials.clusterRole`
  (`cluster-admin` by default);
- a Role/RoleBinding that only allows the agent identity to create tokens for
  that credential ServiceAccount.

`cluster.apiServer` must be an externally reachable `https` address; the
generated kubeconfig points at it. The external API server certificate must
chain to the cluster CA mounted inside the pod.

Treat the agent pod as a privileged workload: anyone who can run code in it
can mint cluster-admin tokens.

### `file`

Mount a pre-provisioned cluster-admin kubeconfig. Either pass it inline or
reference an existing Secret with a `kubeconfig` key:

```bash
--set credentials.mode=file \
--set-file credentials.kubeconfig=/tmp/sagax-runtime/admin-kubeconfig-a
```

```bash
--set credentials.mode=file \
--set credentials.kubeconfigExistingSecret=sagax-agent-kubeconfig
```

`credentials.kubeconfig` and `credentials.kubeconfigExistingSecret` are
mutually exclusive; set only one.

When `cluster.apiServer` is set, the agent rewrites the kubeconfig `server`
field to that address. If `cluster.apiServer` is empty and the inline
kubeconfig uses `kubernetes.default.svc`, the chart fails because the broker
rejects that address; set `cluster.apiServer` to an externally reachable
`https` address.

## TLS

The chart creates a `kubernetes.io/tls` Secret with `ca.crt`, `tls.crt` and
`tls.key`. `ca.crt` must be the broker CA, and `tls.crt`/`tls.key` must be an
**agent client certificate** signed by that CA. Either provide PEM values
inline or set `tls.existingSecret` to a Secret that already contains those
keys. If the Secret already exists, use `tls.existingSecret` so Helm does not
try to own it.

`broker.url` must use an address covered by the broker certificate SANs.

### Insecure mode (testing only)

`broker.insecure=true` allows an `http://` `broker.url` against a broker that
runs with `--insecure`. `tls.*` is then ignored and no client certificate is
sent; the chart passes `INSECURE=true` to the agent. Plaintext carries the
heartbeat payload, including the admin kubeconfig or minted token, in the
clear: never enable it outside an isolated test environment. An `https://`
`broker.url` still requires full mTLS material even when `insecure` is set.

## Values

| Key | Type | Default | Description |
|-----|------|---------|-------------|
| `nameOverride` | string | `""` | Override the chart name |
| `fullnameOverride` | string | `""` | Override the fully qualified app name |
| `replicaCount` | int | `1` | Must remain `1` per cluster |
| `image.repository` | string | `sagax-agent` | Agent image repository |
| `image.tag` | string | `""` | Image tag; defaults to `appVersion` |
| `image.pullPolicy` | string | `IfNotPresent` | Image pull policy |
| `imagePullSecrets` | list | `[]` | Pod image pull secrets |
| `podAnnotations` | map | `{}` | Extra pod annotations |
| `podLabels` | map | `{}` | Extra pod labels |
| `hostAliases` | list | `[]` | Extra `/etc/hosts` entries for the broker hostname |
| `serviceAccount.create` | bool | `true` | Create the agent ServiceAccount |
| `serviceAccount.name` | string | `""` | ServiceAccount name; defaults to the chart fullname |
| `serviceAccount.annotations` | map | `{}` | ServiceAccount annotations |
| `serviceAccount.automount` | bool | `true` | Must be `true` in `tokenrequest` mode |
| `serviceAccount.automountFileMode` | bool | `false` | Whether to mount a service account token in `file` mode; the agent does not call the Kubernetes API |
| `podSecurityContext` | map | non-root, `1000:1000` | Pod security context |
| `securityContext` | map | drop `ALL`, read-only root FS | Container security context |
| `broker.url` | string | `""` | Required broker base URL (`https://...`) |
| `broker.serverName` | string | `""` | TLS server name override |
| `broker.timeout` | string | `10s` | Heartbeat and TokenRequest timeout |
| `broker.insecure` | bool | `false` | Allow a plaintext `http://` broker without client certificates (testing only; ignores `tls.*`) |
| `cluster.name` | string | `""` | Required cluster name |
| `cluster.uid` | string | `""` | Required globally unique cluster UID |
| `cluster.apiServer` | string | `""` | Required in `tokenrequest` mode |
| `cluster.namespace` | string | `default` | Default kubeconfig namespace |
| `cluster.labels` | map | `{}` | Cluster labels reported to the broker |
| `cluster.summary` | string | `""` | Cluster summary |
| `cluster.capabilities` | list | `[k8s-admin]` | Capabilities reported to the broker |
| `credentials.mode` | string | `tokenrequest` | `file` or `tokenrequest` |
| `credentials.kubeconfig` | string | `""` | Inline kubeconfig (file mode; mutually exclusive with `kubeconfigExistingSecret`) |
| `credentials.kubeconfigExistingSecret` | string | `""` | Existing kubeconfig Secret (mutually exclusive with `kubeconfig`) |
| `credentials.kubeconfigResendInterval` | string | `5m` | Both modes: re-send the full kubeconfig at least this often even when unchanged, so a broker that lost its state recovers without an agent restart |
| `credentials.tokenServiceAccount` | string | `""` | Credential SA; defaults to `<fullname>-credential` |
| `credentials.clusterRole` | string | `cluster-admin` | ClusterRole bound to the credential SA |
| `credentials.tokenNamespace` | string | `""` | Credential SA namespace; defaults to the release namespace. The Role/RoleBinding are created there, and the namespace must already exist. The agent ServiceAccount is always referenced in the release namespace; if `serviceAccount.create=false`, that ServiceAccount must exist there |
| `credentials.tokenExpiration` | string | `1h` | Requested token lifetime (minimum `10m`) |
| `credentials.tokenRefreshBefore` | string | `""` | Refresh threshold; defaults to half the lifetime |
| `credentials.tokenAudiences` | string | `""` | Comma-separated TokenRequest audiences |
| `credentials.inClusterAPIServer` | string | `""` | API server used for TokenRequest |
| `tls.existingSecret` | string | `""` | Existing Secret with `ca.crt`, `tls.crt`, `tls.key` |
| `tls.ca` | string | `""` | Inline broker CA PEM |
| `tls.cert` | string | `""` | Inline agent client certificate PEM |
| `tls.key` | string | `""` | Inline agent client key PEM |
| `heartbeat.interval` | string | `15s` | Heartbeat interval |
| `ssh.enabled` | bool | `false` | Also render a DaemonSet that reports node SSH targets |
| `ssh.hostPath` | string | `/etc/ssh/ssh_host_ed25519_key.pub` | Node host public key file mounted read-only |
| `ssh.users` | list | `[root]` | Login users offered for the node certificate |
| `ssh.port` | int | `22` | SSH port |
| `ssh.nodeSelector` | map | `{}` | Optional DaemonSet node selector; falls back to `nodeSelector` |
| `ssh.tolerations` | list | `[]` | Optional DaemonSet tolerations; falls back to `tolerations` |
| `ssh.affinity` | map | `{}` | Optional DaemonSet affinity; falls back to `affinity` |
| `resources` | map | `10m/16Mi` requests | Container resources |
| `nodeSelector` | map | `{}` | Pod node selector |
| `tolerations` | list | `[]` | Pod tolerations |
| `affinity` | map | `{}` | Pod affinity |
| `priorityClassName` | string | `""` | Pod priority class |
| `terminationGracePeriodSeconds` | int | `5` | Pod termination grace period |
| `extraArgs` | list | `[]` | Extra `sagax-agent` arguments |
| `extraEnv` | list | `[]` | Extra container environment variables |
| `extraVolumes` | list | `[]` | Extra pod volumes |
| `extraVolumeMounts` | list | `[]` | Extra container volume mounts |

## SSH target reporting

Set `ssh.enabled=true` to add a DaemonSet that runs `sagax-agent --ssh-only`
on every node. It mounts the node host key read-only, reports `spec.nodeName`,
`status.hostIP`, the configured port, and login users, and never mounts a
service account token or kubeconfig. The broker must run with SSH signing
enabled, and the node's `sshd` must trust the broker SSH user CA.

```bash
--set ssh.enabled=true --set ssh.users[0]=root
```

## Security notes

- The chart runs the agent as a non-root user with a read-only root filesystem
  and drops all capabilities.
- In `tokenrequest` mode the credential ServiceAccount is bound to
  `cluster-admin` by default. Restrict access to the agent namespace and pod.
- Installing the chart in `tokenrequest` mode requires cluster-admin
  privileges because it creates a ClusterRoleBinding and RBAC resources.
- The TLS Secret holds the agent client private key. Restrict access to it.
- `broker.insecure=true` sends heartbeats, including admin credentials, to the
  broker in plaintext. Testing only.
