# sagax-agent

Sagax 集群侧 Agent 的 Helm Chart。Agent 通过 mTLS 向 `sagaxd` 上报集群心跳
和管理员凭据。每个被管理集群安装一次；Deployment 使用
`strategy: Recreate` 和单副本，避免 `cluster_uid` 变更时与旧记录竞争。

## 安装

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

如果镜像在私有仓库中，请同时设置 `image.repository` 和 `image.tag`
（可选 `imagePullSecrets`）。

## 凭据模式

### `tokenrequest`（默认）

Agent 使用自身的 projected ServiceAccount token 调用 Kubernetes
TokenRequest API，为专用凭据 ServiceAccount 构建短期 kubeconfig。Chart 会
创建：

- Agent Pod 使用的 ServiceAccount；
- 绑定到 `credentials.clusterRole`（默认 `cluster-admin`）的
  `<fullname>-credential` ServiceAccount；
- Role/RoleBinding，仅允许 Agent 身份为该凭据 ServiceAccount 创建 token。

`cluster.apiServer` 必须是外部可达的 `https` 地址；生成的 kubeconfig
指向它。外部 API server 证书必须能由 Pod 内挂载的集群 CA 验证。

请将 Agent Pod 视为特权工作负载：任何能在其中执行代码的人都可以签发
cluster-admin token。

### `file`

挂载预置的 cluster-admin kubeconfig。可以内联，也可以引用包含
`kubeconfig` 键的已有 Secret：

```bash
--set credentials.mode=file \
--set-file credentials.kubeconfig=/tmp/sagax-runtime/admin-kubeconfig-a
```

```bash
--set credentials.mode=file \
--set credentials.kubeconfigExistingSecret=sagax-agent-kubeconfig
```

`credentials.kubeconfig` 和 `credentials.kubeconfigExistingSecret` 互斥，
只能设置其中一个。

设置 `cluster.apiServer` 时，Agent 会将 kubeconfig 的 `server` 字段改写为
该地址。如果 `cluster.apiServer` 为空且内联 kubeconfig 使用了
`kubernetes.default.svc`，Chart 会报错，因为 Broker 会拒绝该地址；请将
`cluster.apiServer` 设置为外部可达的 `https` 地址。

## TLS

Chart 会创建一个包含 `ca.crt`、`tls.crt` 和 `tls.key` 的
`kubernetes.io/tls` Secret。`ca.crt` 必须是 Broker 的 CA，
`tls.crt`/`tls.key` 必须是由该 CA 签发的 **Agent 客户端证书**。可以内联
PEM，也可以将 `tls.existingSecret` 指向已包含这些键的 Secret。如果
Secret 已经存在，请使用 `tls.existingSecret`，避免 Helm 尝试接管它。

`broker.url` 必须使用 Broker 证书 SAN 覆盖的地址。

### 明文模式（仅用于测试）

`broker.insecure=true` 允许用 `http://` 的 `broker.url` 连接以 `--insecure`
运行的 Broker。此时 `tls.*` 被忽略，不会发送客户端证书，Chart 会给 Agent 传入
`INSECURE=true`。心跳内容（包括 admin kubeconfig 或签发的 token）会以明文传输，
切勿在隔离的测试环境之外开启。即使设置了 `insecure`，`https://` 的 `broker.url`
仍然需要完整的 mTLS 材料。

## Values

| 键 | 类型 | 默认值 | 说明 |
|----|------|--------|------|
| `nameOverride` | string | `""` | 覆盖 Chart 名称 |
| `fullnameOverride` | string | `""` | 覆盖完整应用名称 |
| `replicaCount` | int | `1` | 每个集群必须保持为 `1` |
| `image.repository` | string | `sagax-agent` | Agent 镜像仓库 |
| `image.tag` | string | `""` | 镜像标签；默认取 `appVersion` |
| `image.pullPolicy` | string | `IfNotPresent` | 镜像拉取策略 |
| `imagePullSecrets` | list | `[]` | Pod 拉取镜像的 Secret |
| `podAnnotations` | map | `{}` | 额外 Pod 注解 |
| `podLabels` | map | `{}` | 额外 Pod 标签 |
| `hostAliases` | list | `[]` | Broker 主机名所需的额外 `/etc/hosts` 条目 |
| `serviceAccount.create` | bool | `true` | 是否创建 Agent ServiceAccount |
| `serviceAccount.name` | string | `""` | ServiceAccount 名称；默认取 chart fullname |
| `serviceAccount.annotations` | map | `{}` | ServiceAccount 注解 |
| `serviceAccount.automount` | bool | `true` | `tokenrequest` 模式下必须为 `true` |
| `serviceAccount.automountFileMode` | bool | `false` | `file` 模式下是否挂载 ServiceAccount token；Agent 不调用 Kubernetes API |
| `podSecurityContext` | map | 非 root，`1000:1000` | Pod 安全上下文 |
| `securityContext` | map | 丢弃 `ALL`、只读根文件系统 | 容器安全上下文 |
| `broker.url` | string | `""` | 必填，Broker 基础 URL（`https://...`） |
| `broker.serverName` | string | `""` | TLS server name 覆盖 |
| `broker.timeout` | string | `10s` | 心跳和 TokenRequest 超时 |
| `broker.insecure` | bool | `false` | 允许明文 `http://` Broker，不需要客户端证书（仅用于测试；忽略 `tls.*`） |
| `cluster.name` | string | `""` | 必填，集群名称 |
| `cluster.uid` | string | `""` | 必填，全局唯一集群 UID |
| `cluster.apiServer` | string | `""` | `tokenrequest` 模式下必填 |
| `cluster.namespace` | string | `default` | kubeconfig 默认命名空间 |
| `cluster.labels` | map | `{}` | 上报给 Broker 的集群标签 |
| `cluster.summary` | string | `""` | 集群摘要 |
| `cluster.capabilities` | list | `[k8s-admin]` | 上报给 Broker 的能力 |
| `credentials.mode` | string | `tokenrequest` | `file` 或 `tokenrequest` |
| `credentials.kubeconfig` | string | `""` | 内联 kubeconfig（file 模式；与 `kubeconfigExistingSecret` 互斥） |
| `credentials.kubeconfigExistingSecret` | string | `""` | 已有 kubeconfig Secret（与 `kubeconfig` 互斥） |
| `credentials.kubeconfigResendInterval` | string | `5m` | 两种模式通用：至少每隔该时长重发一次完整 kubeconfig，即使内容未变，使丢失状态的 Broker 无需重启 Agent 即可恢复 |
| `credentials.tokenServiceAccount` | string | `""` | 凭据 SA；默认 `<fullname>-credential` |
| `credentials.clusterRole` | string | `cluster-admin` | 绑定到凭据 SA 的 ClusterRole |
| `credentials.tokenNamespace` | string | `""` | 凭据 SA 命名空间；默认 release 命名空间。Role/RoleBinding 会创建在该命名空间，命名空间必须已存在。Agent ServiceAccount 始终引用 release 命名空间；如果 `serviceAccount.create=false`，该 ServiceAccount 必须已存在于 release 命名空间 |
| `credentials.tokenExpiration` | string | `1h` | 请求的 token 生命周期（最小 `10m`） |
| `credentials.tokenRefreshBefore` | string | `""` | 刷新阈值；默认为生命周期的一半 |
| `credentials.tokenAudiences` | string | `""` | 逗号分隔的 TokenRequest audiences |
| `credentials.inClusterAPIServer` | string | `""` | TokenRequest 使用的 API server |
| `tls.existingSecret` | string | `""` | 包含 `ca.crt`、`tls.crt`、`tls.key` 的已有 Secret |
| `tls.ca` | string | `""` | 内联 Broker CA PEM |
| `tls.cert` | string | `""` | 内联 Agent 客户端证书 PEM |
| `tls.key` | string | `""` | 内联 Agent 客户端私钥 PEM |
| `heartbeat.interval` | string | `15s` | 心跳间隔 |
| `ssh.enabled` | bool | `false` | 额外渲染一个上报节点 SSH 目标的 DaemonSet |
| `ssh.hostPath` | string | `/etc/ssh/ssh_host_ed25519_key.pub` | 只读挂载的节点 host 公钥文件 |
| `ssh.users` | list | `[root]` | 节点证书允许的登录用户 |
| `ssh.port` | int | `22` | SSH 端口 |
| `ssh.nodeSelector` | map | `{}` | DaemonSet 的 node selector；为空时回退到 `nodeSelector` |
| `ssh.tolerations` | list | `[]` | DaemonSet 的 tolerations；为空时回退到 `tolerations` |
| `ssh.affinity` | map | `{}` | DaemonSet 的 affinity；为空时回退到 `affinity` |
| `resources` | map | `10m/16Mi` requests | 容器资源 |
| `nodeSelector` | map | `{}` | Pod 节点选择器 |
| `tolerations` | list | `[]` | Pod 容忍 |
| `affinity` | map | `{}` | Pod 亲和性 |
| `priorityClassName` | string | `""` | Pod 优先级类 |
| `terminationGracePeriodSeconds` | int | `5` | Pod 终止宽限期 |
| `extraArgs` | list | `[]` | 额外 `sagax-agent` 参数 |
| `extraEnv` | list | `[]` | 额外容器环境变量 |
| `extraVolumes` | list | `[]` | 额外 Pod 卷 |
| `extraVolumeMounts` | list | `[]` | 额外容器挂载 |

## SSH 目标上报

设置 `ssh.enabled=true` 会额外渲染一个 DaemonSet，在每个节点上运行
`sagax-agent --ssh-only`。它只读挂载节点 host key，上报 `spec.nodeName`、
`status.hostIP`、配置的端口和登录用户，不挂载 ServiceAccount token，也不签发
kubeconfig。Broker 必须开启 SSH 签名，节点 `sshd` 必须信任 Broker 的 SSH 用户 CA。

```bash
--set ssh.enabled=true --set ssh.users[0]=root
```

## 安全说明

- Chart 以非 root 用户运行 Agent，根文件系统只读，并丢弃全部能力。
- `tokenrequest` 模式下，凭据 ServiceAccount 默认绑定 `cluster-admin`。
  请限制对 Agent 命名空间和 Pod 的访问。
- 在 `tokenrequest` 模式下安装 Chart 需要 cluster-admin 权限，因为会创建
  ClusterRoleBinding 和 RBAC 资源。
- TLS Secret 保存 Agent 客户端私钥，请限制访问。
- `broker.insecure=true` 会以明文向 Broker 发送心跳（含管理员凭据）。仅用于测试。
