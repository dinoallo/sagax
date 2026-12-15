# sagax-broker

`sagaxd`（Sagax mTLS 集群凭据 Broker）的 Helm Chart。

Broker 默认监听 TLS 1.3 并强制要求客户端证书，接收 Agent 心跳、维护集群注册表，
并向 `sagax` CLI 分发凭据；另有仅供隔离测试环境使用的 `insecure.enabled` 明文
模式。Broker 是单实例组件：注册表和可选状态文件不做多副本复制，因此
`replicaCount` 必须保持为 `1`。

## 安装

先使用 `deploy/certs/gen-certs.sh` 生成证书。Broker 证书的 SAN 必须匹配
Agent 和 CLI 客户端使用的地址。

```bash
export CERT_DIR=$PWD/deploy/certs/out

helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/broker.crt" \
  --set-file tls.key="$CERT_DIR/broker.key" \
  --set persistence.enabled=true
```

如果镜像在私有仓库中，请同时设置 `image.repository` 和 `image.tag`
（可选 `imagePullSecrets`）。

### 证书签发（推荐）

不开启签发时，每个 CLI 用户都需要 `ca.crt`、`cli.crt` 和 `cli.key`。开启后，
用户拿到一次性 token，只需一条命令就能换取短期客户端证书：

```bash
helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.caKey="$CERT_DIR/ca.key" \
  --set-file tls.cert="$CERT_DIR/broker.crt" \
  --set-file tls.key="$CERT_DIR/broker.key" \
  --set enrollment.enabled=true \
  --set enrollment.kubernetes.enabled=true \
  --set persistence.enabled=true
```

`tls.caKey` 是必填的，因为 `sagaxd` 用 CA 私钥签发 CLI 客户端证书。使用
`tls.existingSecret` 时，该 Secret 也必须包含 `ca.key`。

开启 Kubernetes 签发后，签发一个 15 分钟的 token 交给用户：

```bash
kubectl -n sagax-system create token sagax-enroller \
  --audience sagax-enroll --duration 15m
```

用户随后执行：

```bash
SAGAX_ENROLL_TOKEN=<token> sagax login --ca ca.crt https://<broker-address>:8443
```

用 `--ca` 传入 Broker 的 CA 公钥证书：ServiceAccount token 不内嵌 CA 指纹。
Broker 通过 TokenReview API 校验 token，集群内不保存长期秘密。
`enrollment.kubernetes.issuerGroups` 可以把签发 token 的权限委派给团队，
而无需授予 cluster-admin。

也可以用 `enrollment.tokenSecret` 挂载由 `sagax token new` 生成的 token 记录
Secret。这种方式同样适用于 Kubernetes 之外的 Broker：

```bash
sagax token new --ttl 1h --subject alice --ca ca.crt --out tokens.json
kubectl -n sagax-system create secret generic sagax-enroll-tokens \
  --from-file=tokens.json=tokens.json \
  --dry-run=client -o yaml | kubectl apply -f -
```

```bash
--set enrollment.enabled=true \
--set enrollment.tokenSecret=sagax-enroll-tokens
```

#### 选择签发方式

两种方式最终都会签发同样的短期客户端证书，区别在于 Broker 如何认证签发
请求，以及各自需要哪些条件：

- `enrollment.tokenSecret`（`sagax token new`）：每个 token 有自己的
  `--subject`，支持一次性使用（`--max-uses`），用 `--ca` 生成时内嵌 CA pin。它需要
  挂载 Secret，并用 `--enroll-state-file` 保存使用计数；Broker 可以在
  Kubernetes 之外运行。
- `enrollment.kubernetes.enabled`（`kubectl create token`）：不需要维护 token
  文件，但 token 在过期前可以重复使用，而且同一个 ServiceAccount 的所有用户
  共享同一个证书身份。CLI 首次登录需要 `--ca ca.crt`，Broker 必须能访问
  Kubernetes API server 并具有 `create tokenreviews` 权限。

完整对比和限制见部署指南的[选择证书签发方式](../../../docs/deployment.zh-CN.md#选择证书签发方式)。

### TLS

Chart 会创建一个包含 `ca.crt`、`tls.crt` 和 `tls.key` 的
`kubernetes.io/tls` Secret。可以像上面那样内联 PEM，也可以将
`tls.existingSecret` 指向已包含这些键的 Secret。如果 Secret 已经存在
（例如在 Helm 之外创建），请使用 `tls.existingSecret`，避免 Helm 尝试
接管它。

CA 必须与签发 `agent.crt`、`cli.crt` 客户端证书的 CA 相同。

### 明文模式（仅用于测试）

`insecure.enabled=true` 会以 `--insecure` 启动 `sagaxd`：明文 HTTP、不校验
客户端身份，`tls.*` 被忽略。由于容器监听所有网卡，Chart 还要求同时设置
`insecure.allowNonLoopback=true`（它会传入 `--insecure-allow-non-loopback`），
否则渲染直接报错。Agent 侧对应设置 `broker.insecure=true` 和 `http://` 的
`broker.url`，CLI 在配置文件里写 `insecure: true` 或设置 `SAGAX_INSECURE=true`。
明文会以明文传输集群管理员凭据，切勿在隔离的测试环境之外开启。

### 暴露 Broker

其他集群中的 Agent 需要一个可访问的地址：

```bash
--set service.type=NodePort --set service.nodePort=30443
```

```bash
--set service.type=LoadBalancer --set service.loadBalancerIP=192.168.128.50
```

请确保对应的 IP 或主机名包含在 Broker 证书的 SAN 中。如果需要在集群内访问，
还需要在 SAN 中包含 `<fullname>.<namespace>.svc` 和
`<fullname>.<namespace>.svc.cluster.local`。

`service.loadBalancerIP` 在 Kubernetes 1.24+ 已废弃，但多数云厂商仍支持。
如果云厂商支持，优先使用 load balancer class 或证书中的主机名。

### 状态持久化

`persistence.enabled=true` 会创建一个挂载到 `/state` 的 PVC，并传入
`--state-file /state/state.json`。状态文件包含集群凭据，请使用加密、
受控的 StorageClass。不开启持久化时，注册表仅保存在内存中，重启后由
Agent 心跳重建。

Chart 会设置 `fsGroup` 和 `fsGroupChangePolicy: OnRootMismatch`，让非 root
的 Broker 可以写入状态卷。如果 StorageClass 不支持 `fsGroup`（部分
NFS/CSI 驱动），状态文件可能不可写；请先用实际 StorageClass 验证，或使用
属主正确的已有 PVC。

### 探针

Broker 要求客户端证书，kubelet 的 HTTP 探针无法完成 TLS 握手，因此
Chart 使用针对容器端口的 `tcpSocket` 探针。

## Values

| 键 | 类型 | 默认值 | 说明 |
|----|------|--------|------|
| `nameOverride` | string | `""` | 覆盖 Chart 名称 |
| `fullnameOverride` | string | `""` | 覆盖完整应用名称 |
| `replicaCount` | int | `1` | 必须保持为 `1` |
| `image.repository` | string | `sagax-broker` | Broker 镜像仓库 |
| `image.tag` | string | `""` | 镜像标签；默认取 `appVersion` |
| `image.pullPolicy` | string | `IfNotPresent` | 镜像拉取策略 |
| `imagePullSecrets` | list | `[]` | Pod 拉取镜像的 Secret |
| `podAnnotations` | map | `{}` | 额外 Pod 注解 |
| `podLabels` | map | `{}` | 额外 Pod 标签 |
| `serviceAccount.create` | bool | `true` | 是否创建 ServiceAccount |
| `serviceAccount.name` | string | `""` | ServiceAccount 名称；默认取 chart fullname |
| `serviceAccount.annotations` | map | `{}` | ServiceAccount 注解 |
| `enrollment.enabled` | bool | `false` | 启用 CLI 证书签发 |
| `enrollment.certTTL` | string | `24h` | 签发的客户端证书有效期 |
| `enrollment.renewalGrace` | string | `24h` | 证书过期后可无 token 自续期的时长；`0s` 表示关闭 |
| `enrollment.tokenSecret` | string | `""` | 包含一次性 token 记录 JSON 的 Secret |
| `enrollment.tokenKey` | string | `tokens.json` | token Secret 中的 key |
| `enrollment.kubernetes.enabled` | bool | `false` | 通过 TokenReview 校验 ServiceAccount token |
| `enrollment.kubernetes.serviceAccountName` | string | `sagax-enroller` | 用户呈现 token 的 ServiceAccount |
| `enrollment.kubernetes.audience` | string | `sagax-enroll` | TokenReview 要求的 audience |
| `enrollment.kubernetes.issuerGroups` | list | `[]` | 允许为该 ServiceAccount 签发 token 的组 |
| `enrollment.kubernetes.agentServiceAccountName` | string | `sagax-agent-enroller` | 其 token 用于签发 agent（OU=agent）证书的 ServiceAccount；留空则关闭 Kubernetes agent 签发 |
| `enrollment.kubernetes.agentSubjectPattern` | string | `"*"` | 限制 agent CSR common name 的 glob 模式 |
| `enrollment.kubernetes.agentIssuerGroups` | list | `[]` | 允许为 `agentServiceAccountName` 签发 agent token 的组 |
| `podSecurityContext` | map | 非 root，`65534:65534`，`fsGroupChangePolicy: OnRootMismatch` | Pod 安全上下文 |
| `securityContext` | map | 丢弃 `ALL`、只读根文件系统 | 容器安全上下文 |
| `service.type` | string | `ClusterIP` | `ClusterIP`、`NodePort` 或 `LoadBalancer` |
| `service.port` | int | `8443` | Service 端口 |
| `service.nodePort` | int | `null` | `service.type=NodePort` 时的节点端口 |
| `service.clusterIP` | string | `""` | 固定 ClusterIP |
| `service.loadBalancerIP` | string | `""` | 负载均衡 IP（Kubernetes 1.24+ 已废弃，多数云厂商仍支持） |
| `service.loadBalancerSourceRanges` | list | `[]` | 负载均衡来源范围 |
| `service.externalTrafficPolicy` | string | `""` | `Cluster` 或 `Local` |
| `service.annotations` | map | `{}` | Service 注解 |
| `service.labels` | map | `{}` | 额外 Service 标签 |
| `tls.existingSecret` | string | `""` | 包含 `ca.crt`、`tls.crt`、`tls.key` 的已有 Secret |
| `tls.ca` | string | `""` | 内联 CA PEM（未设置 `existingSecret` 时必填） |
| `tls.cert` | string | `""` | 内联服务端证书 PEM |
| `tls.key` | string | `""` | 内联服务端私钥 PEM |
| `ssh.enabled` | bool | `false` | 启用 SSH 目标发现和 OpenSSH 用户证书签名 |
| `ssh.userCAKeySecret` | string | `""` | 包含 OpenSSH 用户 CA 私钥的已有 Secret |
| `ssh.userCAKey` | string | `ssh_user_ca` | `ssh.userCAKeySecret` 或生成的 Secret 中的 key |
| `ssh.userCA` | string | `""` | 内联 OpenSSH 用户 CA 私钥 PEM |
| `ssh.certTTL` | string | `1h` | 签发的 SSH 用户证书有效期 |
| `ssh.policyConfigMap` | string | `""` | 包含 SSH 策略 JSON 的已有 ConfigMap |
| `ssh.policyKey` | string | `policy.json` | 策略 ConfigMap 中的 key |
| `ssh.policy` | string | `""` | 内联 SSH 策略 JSON |
| `insecure.enabled` | bool | `false` | 明文 HTTP，不使用 mTLS（仅用于测试；忽略 `tls.*`） |
| `insecure.allowNonLoopback` | bool | `false` | 监听绑定所有网卡，开启 `insecure.enabled` 时必须同时设置 |
| `listen` | string | `""` | 监听地址；默认为 `:containerPort` |
| `containerPort` | int | `8443` | 容器端口；必须与 `listen` 中的端口一致 |
| `persistence.enabled` | bool | `false` | 是否为状态文件创建 PVC |
| `persistence.existingClaim` | string | `""` | 使用已有 PVC |
| `persistence.storageClass` | string | `""` | StorageClass |
| `persistence.accessModes` | list | `[ReadWriteOnce]` | PVC 访问模式 |
| `persistence.size` | string | `1Gi` | PVC 大小 |
| `persistence.annotations` | map | `{}` | PVC 注解 |
| `persistence.selector` | map | `{}` | PVC 选择器 |
| `status.staleAfter` | string | `60s` | 心跳超过该时长变为 `stale` |
| `status.offlineAfter` | string | `300s` | 心跳超过该时长变为 `offline` |
| `status.sshTargetRetention` | string | `24h` | SSH 目标在最后一次心跳之后保留的时长 |
| `status.sweepInterval` | string | `10s` | 状态扫描间隔 |
| `maxBodyBytes` | int | `4194304` | 心跳请求体上限 |
| `livenessProbe` | map | tcp 探针，5s/10s | 存活探针配置 |
| `readinessProbe` | map | tcp 探针，5s/10s | 就绪探针配置 |
| `resources` | map | `10m/16Mi` requests | 容器资源 |
| `nodeSelector` | map | `{}` | Pod 节点选择器 |
| `tolerations` | list | `[]` | Pod 容忍 |
| `affinity` | map | `{}` | Pod 亲和性 |
| `priorityClassName` | string | `""` | Pod 优先级类 |
| `terminationGracePeriodSeconds` | int | `10` | Pod 终止宽限期 |
| `extraArgs` | list | `[]` | 额外 `sagaxd` 参数 |
| `extraEnv` | list | `[]` | 额外容器环境变量 |
| `extraVolumes` | list | `[]` | 额外 Pod 卷 |
| `extraVolumeMounts` | list | `[]` | 额外容器挂载 |

## SSH 证书签名

设置 `ssh.enabled=true`，并提供 OpenSSH 用户 CA 和默认拒绝的策略。CA 私钥必须是
OpenSSH 私钥（例如 `ssh-keygen -t ed25519 -f ssh_user_ca -N ''`），其公钥必须
放在每个节点的 `sshd` `TrustedUserCAKeys` 中。

```bash
helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/broker.crt" \
  --set-file tls.key="$CERT_DIR/broker.key" \
  --set ssh.enabled=true \
  --set-file ssh.userCA="$CERT_DIR/ssh_user_ca" \
  --set-file ssh.policy=ssh-policy.json
```

策略把已登录证书的 subject 映射到目标名和 principal：

```json
{
  "rules": [
    { "subjects": ["alice"], "targets": ["a/*"], "principals": ["root"] }
  ]
}
```

SSH 签名要求 mTLS，`insecure.enabled=true` 时会被拒绝。节点侧 `sshd` 配置见
[部署指南](../../docs/deployment.zh-CN.md#节点-ssh-访问)。

## 安全说明

- Chart 以非 root 用户运行 `sagaxd`，根文件系统只读，并丢弃全部能力。
- 未开启 `enrollment.kubernetes.enabled` 时，ServiceAccount 不挂载 API token，
  Broker 也不调用 Kubernetes API。开启后 Broker 会挂载自己的 token，并获得仅限
  创建 TokenReview 的 ClusterRole。
- TLS Secret 保存服务端私钥，请限制访问。
- `insecure.enabled` 会完全去掉 TLS 和客户端认证，任何能访问 Service 的人都能
  读取集群凭据。仅用于测试。
