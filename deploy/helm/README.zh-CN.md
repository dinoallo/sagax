# Sagax Helm Chart

Sagax 提供两个独立的 Chart，因为 Broker 和 Agent 通常部署在不同的集群中：

| Chart | 作用 | 安装位置 |
|-------|------|----------|
| [`sagax-broker`](./sagax-broker) | 部署 `sagaxd`，包含 mTLS、可选状态卷和 Service | 中央管理集群 |
| [`sagax-agent`](./sagax-agent) | 部署心跳 Agent、TokenRequest RBAC 和 mTLS 材料 | 每个被管理集群 |

## 前置条件

- Helm 3.8 及以上
- Kubernetes 1.22 及以上（Agent 的 `tokenrequest` 模式使用稳定的
  TokenRequest API）
- 使用 `deploy/docker/*.Dockerfile` 构建并推送到目标集群可访问的镜像仓库
- 由 `deploy/certs/gen-certs.sh` 生成的证书包（或你自己的 CA）

Chart 默认使用 `sagax-broker` 和 `sagax-agent`，标签取 Chart 的
`appVersion`。如果镜像在私有仓库中，请覆盖：

```bash
--set image.repository=registry.example.com/sagax/broker \
--set image.tag=0.1.0
```

## 容器镜像

Chart 不负责构建镜像。请构建并推送两个镜像到每个目标集群都能访问的仓库，
然后在安装时覆盖 `image.repository` 和 `image.tag`：

```bash
make build
docker build -f deploy/docker/broker.Dockerfile -t registry.example.com/sagax/broker:0.1.0 .
docker push registry.example.com/sagax/broker:0.1.0
docker build -f deploy/docker/agent.Dockerfile -t registry.example.com/sagax/agent:0.1.0 .
docker push registry.example.com/sagax/agent:0.1.0
```

## 1. 生成证书

Broker 证书必须包含 Agent 和 CLI 客户端使用的所有地址。将 `BROKER_IP`
设置为 Agent 可访问的地址（例如 NodePort 对应的节点 IP，或负载均衡 IP）。

```bash
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
  ./deploy/certs/gen-certs.sh deploy/certs/out
```

`gen-certs.sh` 还支持通过 `BROKER_SANS` 追加逗号分隔的 openssl SAN 条目。
例如，允许通过 Service DNS 名称在集群内访问：

```bash
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
BROKER_SANS='DNS:sagax-broker.sagax-system.svc,DNS:sagax-broker.sagax-system.svc.cluster.local' \
  ./deploy/certs/gen-certs.sh deploy/certs/out
```

`gen-certs.sh` 生成：

| 文件 | 使用方 |
|------|--------|
| `ca.crt`、`ca.key` | Broker 信任锚、Agent 根证书；`ca.key` 用于签发 CLI 证书 |
| `broker.crt`、`broker.key` | `sagax-broker` Chart |
| `agent.crt`、`agent.key` | `sagax-agent` Chart；`agent.crt` 带 `OU=agent`，可上报 SSH 目标 |
| `cli.crt`、`cli.key` | 静态 `sagax` CLI 身份（可选，推荐改用证书签发） |
| `ssh_user_ca`、`ssh_user_ca.pub` | Broker 和节点 `sshd` 使用的 OpenSSH 用户 CA（可选，仅在启用 SSH 签名时需要） |

## 2. 安装 Broker

安装到承载 Broker 的集群。如果当前 context 指向其他集群，请使用
`--kubeconfig`。

```bash
export CERT_DIR=$PWD/deploy/certs/out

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

`enrollment.enabled` 让 CLI 用户用一次性 token 执行 `sagax login`，不再需要
分发 `cli.crt` 和 `cli.key`。ServiceAccount 和 token 文件两种方式见 Chart
README；不设置 `--enrollment.*` 则保持静态证书流程。

默认 Service 类型为 `ClusterIP`。如果 Agent 在其他集群中，请暴露 Service，
并确保证书 SAN 与 Agent 使用的地址匹配：

```bash
  --set service.type=NodePort \
  --set service.nodePort=30443
```

或使用 `service.type=LoadBalancer`，并让证书包含
`service.loadBalancerIP` 或对应主机名。

如果不想内联 PEM，可以将 `tls.existingSecret` 指向一个包含 `ca.crt`、
`tls.crt` 和 `tls.key` 的已有 Secret（启用证书签发时还需要 `ca.key`）。

## 3. 安装 Agent

每个被管理集群安装一次，使用该集群的 kubeconfig。默认的
`tokenrequest` 模式不需要预置 admin kubeconfig。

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

Agent Chart 会创建：

- Agent Pod 使用的 ServiceAccount；
- 绑定 `cluster-admin` 的 `sagax-agent-credential` ServiceAccount
  （可通过 `credentials.clusterRole` 配置）；
- Role/RoleBinding，仅允许 Agent 身份为该凭据 ServiceAccount 创建 token。

### file 模式

如果无法使用 TokenRequest，可以挂载预置的 cluster-admin kubeconfig：

```bash
helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig "$KUBECONFIG_SOURCE" \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set credentials.mode=file \
  --set-file credentials.kubeconfig=/tmp/sagax-runtime/admin-kubeconfig-a \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key"
```

使用 `credentials.kubeconfigExistingSecret` 可以引用一个包含
`kubeconfig` 键的已有 Secret，而不是内联 kubeconfig。

## 4. 验证

```bash
kubectl -n sagax-system rollout status deployment/sagax-broker
kubectl -n sagax-system rollout status deployment/sagax-agent

export SAGAX_BROKER_URL=https://192.168.128.103:8443
export SAGAX_CA_FILE=$CERT_DIR/ca.crt
export SAGAX_CERT_FILE=$CERT_DIR/cli.crt
export SAGAX_KEY_FILE=$CERT_DIR/cli.key
sagax ls --json
```

本地渲染 Chart（不访问集群）：

```bash
helm template sagax-agent deploy/helm/sagax-agent \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid=uid-a \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set tls.ca=dummy --set tls.cert=dummy --set tls.key=dummy
```

在仓库根目录运行 `make helm-lint` 检查两个 Chart，运行 `make helm-test`
用调度、file 模式和明文模式参数渲染并断言输出。

## 不使用 TLS 的测试方式（明文模式）

两个 Chart 默认都拒绝明文。在隔离的测试集群里如果嫌证书麻烦，需要在两侧显式开启：

```bash
helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set insecure.enabled=true --set insecure.allowNonLoopback=true \
  --set service.type=NodePort --set service.nodePort=30443

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig "$KUBECONFIG_SOURCE" \
  --set broker.url=http://192.168.128.103:30443 \
  --set broker.insecure=true \
  --set cluster.name=a --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443
```

不需要任何 `tls.*` 参数。CLI 所在机器把
`{"broker_url": "http://192.168.128.103:30443", "insecure": true}` 写入
`~/.config/sagax/config.json`，或者直接运行
`SAGAX_INSECURE=true SAGAX_BROKER_URL=http://192.168.128.103:30443 sagax ls --json`。

护栏：`insecure` 只放开 `http://`，`https://` 的 Broker 地址仍然需要完整的 mTLS
材料。Broker Chart 的监听地址绑定所有网卡，所以 `insecure.enabled=true` 时必须同时
设置 `insecure.allowNonLoopback=true`，否则渲染直接报错。Agent 访问 Kubernetes API
的 TokenRequest 连接仍然强制 `https://`。明文模式会以明文传输集群管理员凭据，
切勿在隔离的测试环境之外开启。

## Values

- [`sagax-broker` values](./sagax-broker/README.zh-CN.md#values)
- [`sagax-agent` values](./sagax-agent/README.zh-CN.md#values)

## 后续计划

- [ ] 支持 Ingress 暴露 Broker。mTLS 需要 TCP/TLS passthrough，普通
  HTTP Ingress 无法转发客户端证书。在实现之前，请使用 NodePort 或
  LoadBalancer。

## 安全说明

- Broker 和 Agent 默认仅使用 TLS 1.3 + 客户端证书通信。明文只存在于上文
  `insecure.enabled` / `broker.insecure` 显式开启之后，且只能用于隔离的测试环境。
- `tokenrequest` 模式下，Agent Pod 可以签发 cluster-admin token。请将其视为
  特权工作负载，限制 exec 和修改权限。
- Broker 状态文件（`persistence.enabled=true` 时）包含集群凭据。请使用加密、
  受控的存储卷，非必要不要开启持久化。
- TLS Secret 包含私钥，请限制对其的 `get` 权限。
