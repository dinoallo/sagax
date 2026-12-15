# 部署 sagax broker 与 agent

本文是 Sagax 文档的一部分：快速开始见 [README](../README.zh-CN.md)，CLI 使用
见[用户指南](user-guide.zh-CN.md)。除非特别说明，所有命令都在仓库根目录执行。

*读者：运行 Broker 并把集群接入进来的平台运维。*

## 部署概览

一个 Broker 服务多个集群和多个用户；每个被管理的集群运行一个 Agent 负责注册。
两个 chart 相互独立，因为 Broker 和 Agent 通常运行在不同的集群里。

| 组件 | 运行位置 | 副本数 | 需要 |
|------|----------|--------|------|
| `sagaxd`（Broker） | 管理集群，或者所有被管理集群都能访问的主机 | 固定为 1 | `ca.crt`、`broker.crt`、`broker.key`，以及一个包含在证书 SAN 中的地址；开启证书签发时还需要 `ca.key` |
| `sagax-agent` | 每个被管理的集群 | 固定为 1 | Broker URL、`ca.crt`、`agent.crt`、`agent.key`、集群名称和 UID、一个外部可达的 API server 地址 |
| `sagax` CLI | 每个用户的机器（见[第一部分](user-guide.zh-CN.md)） | - | Broker URL 和一次性签发 token（`sagax login`），或者静态的 `ca.crt`、`cli.crt`、`cli.key` |

所有证书都由同一个 CA 签发。`deploy/certs/gen-certs.sh` 会生成一个测试 CA 和
三对证书；CLI 证书通常由 Broker 通过证书签发颁发，脚本生成的
`cli.crt`/`cli.key` 作为静态备用。你也可以使用自己的 CA。在仓库根目录运行 `make helm-lint` 和
`make helm-test` 可以对两个 chart 做 lint 和渲染校验；完整的 chart 指南见
[`deploy/helm/README.zh-CN.md`](../deploy/helm/README.zh-CN.md)。

## 前置条件

- Helm 3.8+（推荐），或者用 Docker 在主机上运行 Broker
- `kubectl`，以及 Broker 所在集群和每个被管理集群的 `cluster-admin` kubeconfig
- OpenSSL，用于生成测试 CA（`deploy/certs/gen-certs.sh`）
- `sagaxd` 和 `sagax-agent` 的容器镜像放在目标集群能访问的 registry 中（由
  `deploy/docker/*.Dockerfile` 构建）
- 只有从源码构建时才需要 Go 1.23+（见[从源码构建](#从源码构建)）

## 从源码构建

只有在自己构建镜像或直接运行二进制时才需要。

```bash
make build
# 如果你的沙箱里默认 Go 缓存只读：
GOCACHE=/tmp/go-build GOPATH=/tmp/gopath make build
```

二进制输出到 `bin/`（`sagaxd`、`sagax-agent`、`sagax`）。`deploy/docker/` 下的
Dockerfile 只是打包这些二进制，因此在 `docker build` 之前先执行 `make build`。

## 部署 Broker

Broker 是单例：每个环境一个实例，所有 Agent Pod 和 CLI 主机都要能访问它。

### 生成证书

把 `BROKER_IP` 设为集群能够访问的地址。Broker 证书的 SAN 中必须包含这个 IP。

```bash
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
  ./deploy/certs/gen-certs.sh deploy/certs/out
```

可以通过 `BROKER_SANS` 追加逗号分隔的 openssl SAN，例如 Helm 部署使用的 Service
DNS 名称。

生成的文件：

| 文件 | 使用方 | 权限 |
|------|--------|------|
| `ca.crt`, `ca.key` | Broker 信任锚、Agent 根证书；`ca.key` 还用于签发 CLI 证书 | `0644`, `0600` |
| `broker.crt`, `broker.key` | `sagaxd` 服务端证书 | `0644`, `0600` |
| `agent.crt`, `agent.key` | `sagax-agent` 客户端证书 | `0644`, `0600` |
| `cli.crt`, `cli.key` | 静态 `sagax` CLI 客户端证书（可选；推荐使用证书签发） | `0644`, `0600` |

### 用 Helm 安装 Broker

安装到运行 Broker 的集群。如果镜像放在 registry 里，在命令中追加
`--set image.repository=... --set image.tag=...`：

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
分发 `cli.crt` 和 `cli.key`；`tls.caKey` 是必需的，因为这些证书由 Broker 签发。
ServiceAccount 和 token 文件两种方式见[证书签发](#证书签发)和 chart README。
不设置 `--enrollment.*` 和 `tls.caKey` 则保持静态证书流程。

其他集群里的 Agent 访问不到默认的 `ClusterIP` Service。把它暴露为 `NodePort`
或 `LoadBalancer`，并确保它们使用的地址包含在 Broker 证书的 SAN 中：

```bash
  --set service.type=NodePort \
  --set service.nodePort=30443
```

使用 `tls.existingSecret` 时，开启证书签发后该 Secret 还必须包含 `ca.key`。
探针、状态持久化以及全部 values 见
[`sagax-broker/README.md`](../deploy/helm/sagax-broker/README.md)。

### 在主机上用 Docker 或裸二进制运行

Dockerfile 只打包已构建好的二进制，因此先执行 `make build`（见
[从源码构建](#从源码构建)）。

Broker 必须监听一个 Agent Pod 能够访问的地址。示例使用
`192.168.128.103:8443`。不想准备证书的测试环境可以用
[明文模式（仅用于测试）](#明文模式仅用于测试)。下面的命令同时在状态卷上用一个
token 文件开启证书签发；去掉 `--enroll*` 参数则只提供静态证书（见
[证书签发](#证书签发)）。

Docker host 网络是让 Broker 持续存活最可靠的方式：

```bash
docker build -f deploy/docker/broker.Dockerfile -t sagax-broker:dev .
mkdir -p deploy/runtime
docker run -d --name sagax-broker --network host \
  -v "$PWD/deploy/certs/out:/certs:ro" \
  -v "$PWD/deploy/runtime:/state" \
  sagax-broker:dev \
  --listen 192.168.128.103:8443 \
  --ca /certs/ca.crt --cert /certs/broker.crt --key /certs/broker.key \
  --state-file /state/state.json \
  --enroll --ca-key /certs/ca.key \
  --enroll-token-file /state/tokens.json --enroll-state-file /state/enroll-state.json \
  --stale-after 60s --offline-after 300s
```

如需 SSH 签名，添加 `--ssh --ssh-user-ca-key /certs/ssh_user_ca
--ssh-policy-file /state/ssh-policy.json`，并把 OpenSSH 用户 CA 放到
`deploy/certs/out`、策略文件放到 `deploy/runtime`。`scripts/run-broker.sh`
可以通过 `SSH_ENABLED=true` 启用。

或者直接运行二进制：

```bash
./bin/sagaxd \
  --listen 192.168.128.103:8443 \
  --ca deploy/certs/out/ca.crt \
  --cert deploy/certs/out/broker.crt \
  --key deploy/certs/out/broker.key \
  --state-file deploy/runtime/state.json \
  --enroll --ca-key deploy/certs/out/ca.key \
  --enroll-token-file deploy/runtime/tokens.json \
  --enroll-state-file deploy/runtime/enroll-state.json \
  --stale-after 60s --offline-after 300s
```

`deploy/runtime/` 已加入 `.gitignore`，因为可选的状态文件包含凭据。省略
`--state-file` 则只保存在内存中。

### 签发 CLI 身份

推荐：生成一次性签发 token 交给用户，由用户执行 `sagax login`（见
[证书签发](#证书签发)）。token 短期且默认只能用一次，因此不需要分发任何长期
秘密：

```bash
./bin/sagax token new --ttl 1h --subject alice \
  --ca deploy/certs/out/ca.crt --out deploy/runtime/tokens.json
```

静态备用（break-glass）：把 Broker URL 连同 `ca.crt`、`cli.crt`、`cli.key`
交给用户；他们只需要 `sagax`
CLI（见[第一部分](user-guide.zh-CN.md)）。`ca.key`、
`broker.key` 和 `agent.key` 留在平台侧。

## 部署 Agent

在每个被管理的集群中安装一个 Agent。它每 15s 发送一次心跳，并上报该集群的
`cluster-admin` 凭据。默认的 `tokenrequest` 模式让 Agent 在集群内通过
TokenRequest API 签发短期 token，不需要到处复制 admin kubeconfig；`file`
模式（挂载预置的 kubeconfig）只是无法使用 TokenRequest 的集群的备选方案
（见[Agent 凭据模式](#agent-凭据模式)）。

### 构建并推送 Agent 镜像

先执行 `make build`（见[从源码构建](#从源码构建)）。集群的 containerd
必须能拉取该镜像。示例使用测试集群中已配置的内部 registry。

```bash
docker build -f deploy/docker/agent.Dockerfile \
  -t registry.dev-1.internal:5000/sagax/agent:dev .
docker push registry.dev-1.internal:5000/sagax/agent:dev
```

### 用 Helm 安装 Agent

每个被管理的集群安装一次。命令里的 `KUBECONFIG_SOURCE` 只是为了指向目标集群，
不碰全局 kubeconfig、也不切换当前 context；如果你的 context 已经指向它，可以去掉
这个变量和 `--kubeconfig` 参数。chart 默认 `credentials.mode=tokenrequest` 并自动
创建对应的 RBAC，不涉及 admin kubeconfig。如果镜像放在 registry 里，在命令中追加
`--set image.repository=... --set image.tag=...`：

```bash
export KUBECONFIG_SOURCE=/tmp/sagax-kubeconfig-source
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

chart 会创建：

- `sagax-agent` ServiceAccount：Agent Pod 的运行身份；
- `sagax-agent-credential` ServiceAccount：绑定 `cluster-admin`（可用
  `credentials.clusterRole` 覆盖）；
- Role/RoleBinding：只允许 `sagax-agent` 为 `sagax-agent-credential` 创建
  token。

使用 `file` 模式时设置 `credentials.mode=file`，配合 `credentials.kubeconfig` 或
`credentials.kubeconfigExistingSecret`。调度参数、明文模式以及完整的 values
说明，见 [`deploy/helm/README.zh-CN.md`](../deploy/helm/README.zh-CN.md) 和
[`sagax-agent/README.md`](../deploy/helm/sagax-agent/README.md)。

### 使用脚本部署：tokenrequest 模式（推荐）

`scripts/deploy-agent.sh` 不经过 Helm，直接用 `kubectl` 应用 Namespace、TLS
Secret、RBAC 和 Agent Deployment。所有 `kubectl` 调用都使用显式的
`--kubeconfig` 来源，不会修改全局 kubeconfig。所有设置都是环境变量，默认值列在
脚本开头。

脚本的 `CREDENTIAL_MODE` 默认就是 `tokenrequest`（下面的命令里显式写出只是为了
清楚）。裸的 Agent 二进制在不设置时仍默认 `file`，但 Deployment 总会显式设置
`KUBECONFIG_SOURCE`。该模式要求 Kubernetes 版本支持稳定的 TokenRequest API
（v1.22+），并会创建：

- `sagax-agent` ServiceAccount：Agent Pod 的运行身份；
- `sagax-agent-credential` ServiceAccount：绑定 `cluster-admin`（可用
  `CREDENTIAL_CLUSTER_ROLE` 覆盖）；
- Role/RoleBinding：只允许 `sagax-agent` 为 `sagax-agent-credential` 创建
  token。

Agent 使用自身的 projected token 调用 Kubernetes TokenRequest API，生成指向
`API_SERVER` 的 kubeconfig，将 `DEFAULT_NAMESPACE` 设为 context 的默认命名空间，
并在 token 过期前自动轮换。外部 API server 证书必须由 Pod 内挂载的集群 CA
（`/var/run/secrets/kubernetes.io/serviceaccount/ca.crt`）签发。

```bash
CREDENTIAL_MODE=tokenrequest \
KUBECONFIG_SOURCE=/tmp/sagax-kubeconfig-source \
CERT_DIR=$PWD/deploy/certs/out \
CLUSTER_NAME=a \
CLUSTER_UID=$(kubectl --kubeconfig /tmp/sagax-kubeconfig-source \
  get namespace kube-system -o jsonpath='{.metadata.uid}') \
BROKER_URL=https://192.168.128.103:8443 \
API_SERVER=https://192.168.129.28:6443 \
./scripts/deploy-agent.sh
```

可选参数：`TOKEN_EXPIRATION`（默认 `1h`，Kubernetes 最小 `10m`）、
`TOKEN_REFRESH_BEFORE`（默认为生命周期的一半）、`TOKEN_AUDIENCES`、
`TOKEN_SERVICE_ACCOUNT`。

Agent 以单副本 Deployment 运行在 `sagax-system` 中，`strategy: Recreate`，因此
`cluster_uid` 变更不会与旧记录产生竞争。

### 使用脚本部署：file 模式（备选）

仅用于 Agent 无法调用 TokenRequest API 的集群。用 `CREDENTIAL_MODE=file` 选择，
它不是脚本的默认值。先从你自己的 kubeconfig 副本生成 admin kubeconfig。脚本通过
`kubectl --kubeconfig` 读取来源，不会修改它；`server` 字段会被改写为外部可达的
API server 地址（绝不会是 `kubernetes.default.svc`）。

```bash
cp ~/.kube/config /tmp/sagax-kubeconfig-source
python3 scripts/make-admin-kubeconfig.py \
  --source /tmp/sagax-kubeconfig-source \
  --out /tmp/sagax-runtime/admin-kubeconfig-a \
  --cluster-name a \
  --server https://192.168.129.28:6443
```

```bash
CREDENTIAL_MODE=file \
KUBECONFIG_SOURCE=/tmp/sagax-kubeconfig-source \
CERT_DIR=$PWD/deploy/certs/out \
ADMIN_KUBECONFIG=/tmp/sagax-runtime/admin-kubeconfig-a \
CLUSTER_NAME=a \
CLUSTER_UID=$(kubectl --kubeconfig /tmp/sagax-kubeconfig-source \
  get namespace kube-system -o jsonpath='{.metadata.uid}') \
BROKER_URL=https://192.168.128.103:8443 \
API_SERVER=https://192.168.129.28:6443 \
./scripts/deploy-agent.sh
```

### 验证

```bash
kubectl -n sagax-system rollout status deployment/sagax-agent
sagax ls --json                     # 集群必须显示为 "healthy"
sagax exec a -- kubectl get nodes
```

如果集群一直是 `offline`，检查 Agent Pod 能否访问 `broker.url`，以及该地址是否
与证书 SAN 匹配：`kubectl -n sagax-system logs deployment/sagax-agent`。

## 证书签发

`https://` 连接始终要求 mTLS。证书签发只改变 CLI 用户获取客户端证书的方式：
把「向运维讨三个文件」变成「一条一次性凭据 + 一条命令」。

```text
operator                             user / sagax CLI                sagaxd
   |                                        |                          |
   | sagax token new --ca ca.crt            |                          |
   |   -> sagax1.<id>.<secret>.<ca-pin>     |                          |
   |---------------------------------------->|                          |
   |                                        | POST /v1/enroll          |
   |                                        |   X-Sagax-Enroll-Token   |
   |                                        |   csr_pem                |
   |                                        |------------------------->|
   |                                        |                          | sha256(secret) == hash
   |                                        |                          | sign with ca.key
   |                                        |<-- certificate_pem, ca ---|
   |                                        | write ~/.config/sagax    |
   |                                        | verify GET /v1/clusters  |
```

### 选择证书签发方式

两种方式的最终结果相同：`sagaxd` 签发一张短期客户端证书，CLI 把它保存到
`~/.config/sagax/identity/`。区别在于 Broker 如何认证签发请求，以及各自需要
哪些运维条件。

| | 一次性 token 文件（`sagax1`） | Kubernetes TokenReview |
|---|---|---|
| 签发方式 | `sagax token new` 离线生成 | `kubectl create token` 由 API server 签发 |
| Broker 侧状态 | JSON 文件保存 SHA-256 记录，支持热加载 | 无；每次签发调用 TokenReview |
| 一次性 | `--max-uses`（默认 `1`） | 过期前可重复使用 |
| 证书身份 | 每个 token 一个 `--subject` | 共享 ServiceAccount 用户名 |
| 首次登录信任 | 用 `--ca` 生成时内嵌 CA pin，否则需要 `--ca ca.crt` | 需要 `--ca ca.crt` |
| Broker 要求 | CA 私钥 + token 文件；不需要访问 Kubernetes API | CA 私钥 + API 访问 + `create tokenreviews` 权限 |
| Kubernetes 之外 | 可用 | 仅当 Broker 能访问 API server 时可用 |
| 适用场景 | 按用户签发、Broker 在 K8s 之外 | K8s 原生、用 RBAC 控制 token 签发 |

同时启用两种方式时，Broker 按以下顺序尝试：已有客户端证书（续期）、
`X-Sagax-Enroll-Token` 头（token 文件）、`Authorization: Bearer` 头
（Kubernetes）。CLI 的 `--auth-method auto` 会识别 `sagax1` token 并使用 token
方式，否则使用 Kubernetes 方式。

#### Token 文件的限制

- token 文件是静态产物：运维需要生成、挂载或复制到 Broker，并负责轮换。Broker
  会热加载，但「大小和修改时间都相同」的替换不会被检测到。
- `max_uses` 要在重启后保留，必须配置 `--enroll-state-file`；否则计数会重置，
  token 在过期前可以被重复使用。
- 每次成功签发都会同步写状态文件；磁盘慢会拖慢签发。
- 过期 token 记录不会自动清理，文件会一直增长，直到运维清理。
- 停用 token 只能阻止新的签发，不能吊销已经签发的证书；证书会一直有效到 TTL
  到期，并在 `--enroll-renewal-grace`（默认 `24h`）内仍可自续期。需要更小的窗口
  就把宽限期设为 `0`。
- 任何能写 token 文件的人都能添加一条 token 记录。请让 Broker 只读，并控制
  Secret 或主机路径的写权限。
- token 是 bearer 凭据：任何看到它的人都能在 TTL 和 `max_uses` 范围内签发。

#### Kubernetes TokenReview 的限制

- ServiceAccount token 在过期前可以重复使用，没有 `max_uses`，也没有 replay
  cache；泄露的 token 可以在 TTL（例如 15 分钟）内签发多张证书。
- 同一个 ServiceAccount 的所有用户拿到的证书 CN 相同，Broker 无法在审计日志
  或基于 subject 的授权策略中区分他们。需要按用户区分身份时，请为每个用户
  使用独立的 ServiceAccount。
- token 不能内嵌 CA pin。`sagax login` 首次登录必须传 `--ca ca.crt`；它目前
  没有 `--ca-pin` 参数（只有 `sagax-agent` 支持，见
  [提案 0001](proposals/0001-enrollment-ca-trust.zh-CN.md)）。
- Broker 必须能访问 Kubernetes API server，并持有一个具有
  `create tokenreviews` 权限的 ServiceAccount token；这给 Broker 增加了一个
  凭据和一个可用性依赖。
- Broker 自己的 ServiceAccount token 会挂载进 Pod。它由 kubelet 轮换，但仍然
  是需要保护的凭据。
- `kubectl create token` 需要为 enroller ServiceAccount 创建
  `serviceaccounts/token` 的权限。`enrollment.kubernetes.issuerGroups` 可以
  委派该权限，但它仍然是一项高权限操作。
- 吊销行为与 token 文件相同：停用 token 只能阻止新的签发，已签发的证书在 TTL
  加续期宽限期之内仍然有效。

### 在 Broker 上开启证书签发

`sagaxd --enroll` 要求提供 `--ca-key`（Broker 用 CA 私钥签发 CLI 证书），并且
至少启用一种认证方式：`--enroll-token-file` 和/或 `--enroll-kubernetes`。
`--enroll-cert-ttl`（默认 `24h`）设置签发证书的有效期；
`--enroll-renewal-grace`（默认 `24h`，`0` 表示关闭）设置证书过期后还能无 token
自续期的时长；`--enroll-state-file` 把每个 token 的使用计数持久化，重启后仍保留。
使用 Helm 时设置
`enrollment.enabled=true`，并配合 `enrollment.kubernetes.enabled=true` 和/或
`enrollment.tokenSecret`。

签发证书的 CN 由 enrollment 凭据决定：token 的 `--subject`，或 TokenReview 返回的
ServiceAccount 用户名。CSR 里的 CN 不会被信任，因此为 `alice` 签发的 token 不能
冒充其他 CN。

### 一次性 token（token 文件）

`sagax token new` 只打印一次 token，落盘的只有它的 SHA-256。token 有 TTL 和
`--max-uses` 次数限制（默认 `1`）。用 `--ca ca.crt` 生成时，token 内嵌 CA 证书的
SHA-256，因此首次连接无需单独的 CA 文件就能锁定 Broker。token 文件变化时会
自动重新加载，因此挂载 Kubernetes Secret 也不需要重启。这种方式同样适用于
Kubernetes 之外的 Broker：

```bash
sagax token new --ttl 1h --subject alice --ca ca.crt --out tokens.json
kubectl -n sagax-system create secret generic sagax-enroll-tokens \
  --from-file=tokens.json=tokens.json \
  --dry-run=client -o yaml | kubectl apply -f -
```

```bash
--set enrollment.enabled=true --set enrollment.tokenSecret=sagax-enroll-tokens
```

### Kubernetes ServiceAccount token（TokenReview）

Broker 运行在 Kubernetes 中时，开启 `--enroll-kubernetes`（Helm：
`enrollment.kubernetes.enabled=true`），直接用 API server 签发 token：

```bash
kubectl -n sagax-system create token sagax-enroller \
  --audience sagax-enroll --duration 15m
```

用户把这个 token 和 Broker 的 CA 公钥证书一起交给 `sagax login`。ServiceAccount
token 不内嵌 CA 指纹，因此 CLI 需要 `--ca ca.crt` 来校验 Broker（`sagax token new
--ca` 生成的 token 内嵌了指纹，不需要这个参数）。Broker 通过 TokenReview API
校验它，并检查 ServiceAccount 名称和 audience。集群内不落任何长期秘密，并且可以用
`enrollment.kubernetes.issuerGroups` 把「签发 token」的权限委派给团队负责人，
而无需授予 cluster-admin。

### 用户侧

```bash
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login --ca ca.crt https://192.168.128.103:8443
unset SAGAX_ENROLL_TOKEN
```

`--ca` 只在 token 不带 CA 指纹时需要，`kubectl create token` 签发的 token 就是
这种情况。token 从环境变量读取，不会进入 argv 或 shell history。`sagax login` 在本地生成
私钥、提交证书签名请求，并把签发的证书写入 `~/.config/sagax/identity/`
（权限 `0600`）。它同时会生成 `~/.config/sagax/config.json`，之后所有命令都
不需要任何参数（见第一部分的[登录](user-guide.zh-CN.md#登录)）。

### 续期、吊销与退出码 4

**续期。** 证书进入生命周期最后三分之一时，CLI 只用证书本身通过
`POST /v1/enroll` 续期。如果证书已经过期，CLI 仍然可以无 token 续期：把过期证书
放在请求体里，并用同一私钥签名的 CSR 证明持有私钥。Broker 只在
`--enroll-renewal-grace`（默认 `24h`）内接受这种方式。Broker 只接受带签发标记的
证书，拒绝更改 subject，并拒绝 Agent 证书，因此一个有效身份无法为别人签发证书。

**吊销。** 停用 token，或者等证书过期。24h TTL 下被吊销的证书最多再存活
24h 加续期宽限期（默认 24h）；需要更小的窗口就缩短 `--enroll-cert-ttl`，或把
`--enroll-renewal-grace` 设为 `0`。

**退出码 4（未认证）。** 没有可用身份、证书已超过续期宽限期，或 Broker 返回
`401`。CLI 会打印一条带 Broker URL 的 `sagax login` 命令；Agent 应向运维方索取
token，而不是重试。

## 节点 SSH 访问

Sagax 还可以为 Kubernetes 节点分发短期 **OpenSSH 用户证书**。流程和 kubeconfig
相同：节点侧 Agent 上报目标和 host key，Broker 为 session 级公钥签名，CLI 在
本地保存私钥。不会向节点分发私钥，也不需要维护 `authorized_keys`。

### 1. 创建 SSH 用户 CA

只要机器上有 `ssh-keygen`，`deploy/certs/gen-certs.sh` 现在会生成一把 ed25519
OpenSSH 用户 CA：`ssh_user_ca` / `ssh_user_ca.pub`。私钥属于 Broker；公钥需要
放进每个节点的 `sshd`：

```text
# 每个节点上的 /etc/ssh/sshd_config.d/sagax.conf
TrustedUserCAKeys /etc/ssh/sagax_user_ca.pub

# 可选的纵深防御：限制每个系统用户允许哪些证书 principal。不配置时，
# 证书 principal 必须等于登录用户（例如 root）。
AuthorizedPrincipalsFile /etc/ssh/sagax_principals/%u
```

```bash
sudo install -m 0644 ssh_user_ca.pub /etc/ssh/sagax_user_ca.pub
sudo systemctl restart sshd
```

`PermitRootLogin prohibit-password`（常见默认值）就足以支持证书认证，`yes` 也
可以。如果 sshd 使用 `UsePAM no`，请确保目标账号没有被密码锁定，因为 sshd
会在校验证书之前拒绝锁定账号。使用常见的 `UsePAM yes` 时，即使账号密码已锁定，
证书登录也能工作。

上报 SSH 目标的 Agent 证书必须带 `OU=agent`。`gen-certs.sh` 现在会这样生成；
如果你复用没有该标记的旧 `agent.crt`，请先重新生成，否则 Broker 会拒绝来自
用户证书的 SSH 目标心跳。

### 2. 配置 Broker

开启 SSH 签名，并挂载用户 CA 和授权策略。策略默认拒绝：一条规则必须同时匹配
证书 subject、目标名和登录 principal。subject 是已登录客户端证书的 `CN`（例如
`alice`）；使用 Kubernetes TokenReview 签发时则是 ServiceAccount 用户名。如果保留
静态 break-glass 证书，请为它的 CN 单独加一条 subject 规则；不要让多人共用同一个
CN。

```json
{
  "rules": [
    { "subjects": ["alice"], "targets": ["a/*"], "principals": ["root"] },
    { "subjects": ["system:serviceaccount:sagax-system:ops"], "targets": ["*"], "principals": ["root"] }
  ]
}
```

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

也可以用 `ssh.userCAKeySecret` 和 `ssh.policyConfigMap` 指向已有的
Secret/ConfigMap。SSH 签名要求 mTLS，不能和 `--insecure` 同时使用。Broker 状态
文件现在也会保存 SSH 目标；版本 1 的旧状态文件仍然可以读取。

### 3. 启用节点 Agent DaemonSet

安装 Agent chart 时设置 `ssh.enabled=true`。除了集群 Agent Deployment 之外，
chart 还会渲染一个 DaemonSet，在每个节点上运行 `sagax-agent --ssh-only`，
只读挂载 `/etc/ssh/ssh_host_ed25519_key.pub`，并上报节点名、`status.hostIP`、
SSH 端口和登录用户。它不挂载 ServiceAccount token，也不签发 kubeconfig。

```bash
helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key" \
  --set ssh.enabled=true
```

DaemonSet 默认使用 chart 级别的调度设置。如果要在带 taint 的控制平面节点上
运行，可以加 `--set 'ssh.tolerations[0].key=...'`，或在 values 文件中设置
`ssh.tolerations`。

### 4. 使用

```bash
sagax ssh ls --json
sagax ssh a/node-1 --user root -- hostname
sagax ssh a/node-1 --user root --check   # 只读的节点健康探测
export SAGAX_SSH_CONFIG="$(sagax ssh use a/node-1 --user root)"
ssh -F "$SAGAX_SSH_CONFIG" a/node-1
```

连接复用是可选的：`sagax ssh <target> --mux` 会为重复命令复用一条已认证的连接。
空闲 master 最多存活 5 分钟（`--mux-persist`），在它存活期间证书过期不会影响新建
channel；生成的配置还会使用 `ServerAliveInterval`，因此网络路径断开时 master 会
自行退出。

CLI 会在 `/tmp/sagax-<session>-ssh-<target>/` 下写入 session 级 ed25519 密钥、
签名后的 `-cert.pub`、固定了上报 host key 的 `known_hosts`，以及禁用密码认证的
`ssh_config`。目标 stale/offline 或缺少 host key 时，`sagax ssh` 以退出码 `3`
退出；Broker 策略拒绝时以退出码 `5` 退出。节点恢复时可以用 `--allow-stale`
跳过 stale/offline 检查；`sagax ssh <target> --check` 会执行一次只读的健康探测，
节点不可达或存在 critical 项时以退出码 `6` 退出（见用户指南的
[节点健康检查](user-guide.zh-CN.md#节点健康检查)）。

### SSH API

- `GET /v1/ssh/targets` 返回不包含私密信息的发现记录。每个目标有自己的
  `status`、`last_seen_at`、`host`、`port`、`users` 和 `host_key`。
- `POST /v1/ssh/sign` 接收 `{target, public_key, principals}`，返回 OpenSSH
  用户证书、CA 公钥、允许的 principal 和过期时间。只接受 ed25519 公钥；服务端
  永远不会收到私钥。principal 会与目标的 `users` 列表和策略取交集，因此客户端
  不能请求任意用户。
- 目标处于 `stale` 或 `offline` 时，签发请求返回 `409 ssh_target_unavailable`，
  除非请求里带 `allow_stale: true`（用于节点恢复）。此时 Broker 会在日志中记录
  `allow_stale=true`，但策略和 host key 要求不变。目标在最后一次心跳的
  `--ssh-target-retention`（默认 24 小时）之后会被删除，因此节点 Agent 宕机期间
  仍然可以用 `allow_stale` 访问它。

## 独立虚拟机与 Linux 主机（Proxmox VE）

`sagax-agent --ssh-only` 也可以直接部署在没有 Kubernetes 的独立 Linux 主机或
Proxmox VE 虚拟机上。独立主机上报到 Broker 的独立主机注册表，不会出现在
`GET /v1/clusters`（`sagax ls`）中，并且支持自动注册与续期独立的短期
`OU=agent` mTLS 证书。

### 1. 签发 Agent 注册 Token

**在 Kubernetes 部署的 Broker 上（推荐，无需维护 `tokens.json`）：**

开启 `enrollment.enabled=true` 和 `enrollment.kubernetes.enabled=true` 后，
`sagax-broker` Helm chart 会自动创建一个专用的 `sagax-agent-enroller`
ServiceAccount（对应 `--enroll-kubernetes-agent-sa`）。直接用 `kubectl` 签发
短期 token，并取出 Broker CA 的 SHA-256 指纹（或 `ca.crt`）：

```bash
ENROLL_TOKEN=$(kubectl -n sagax-system create token sagax-agent-enroller \
  --audience sagax-enroll --duration 15m)
CA_PIN=$(kubectl -n sagax-system get secret sagax-broker-tls \
  -o jsonpath='{.data.ca\.crt}' | base64 -d | openssl x509 -outform DER | sha256sum | awk '{print $1}')
```

**在非 Kubernetes 的 Broker 上（备选 `tokens.json` 模式）：**

```bash
sagax token new \
  --role agent \
  --subject 'pve/*' \
  --max-uses 20 \
  --ttl 168h \
  --ca "$CERT_DIR/ca.crt" \
  --out tokens.json
```

并确保 `ssh-policy.json` 放行了对应目标模式：

```json
{
  "rules": [
    { "subjects": ["alice"], "targets": ["pve/*"], "principals": ["root", "ubuntu"] }
  ]
}
```

### 2. 在 VM 上安装或通过 cloud-init 引导

`POST /v1/enroll` 会自动返回 Broker 的 SSH 用户 CA 公钥
（`ssh_user_ca_public_key`），且 `sagax-agent` 会自动识别 `ENROLL_TOKEN` 是
Kubernetes ServiceAccount JWT 还是 `sagax1` token：

```bash
sudo BROKER_URL=https://192.168.128.103:8443 \
  CA_PIN="$CA_PIN" \
  ENROLL_TOKEN="$ENROLL_TOKEN" \
  HOST_GROUP=pve \
  SSH_USERS=root,ubuntu \
  AGENT_BIN=./bin/sagax-agent \
  ./deploy/vm/install.sh
```

*（如果使用内嵌了 CA 指纹的 `sagax1` token，可省略 `CA_PIN` / `CA_FILE`。）*

独立模式下的 `sagax-agent` 行为：

- 在 `--identity-dir`（`/var/lib/sagax-agent`）下生成本地密钥，换取短期
  `OU=enrolled, OU=agent` 证书，并在到期前自动续期（VM 休眠/恢复后证书刚过期
  也可在 `--enroll-renewal-grace` 宽限期内自动无 token 续期）。
- 将 Broker 返回的 SSH 用户 CA 公钥写入 `--ssh-user-ca-out`
  （`/etc/ssh/sagax_user_ca.pub`），供 `sshd` 的 `TrustedUserCAKeys` 使用。
- 未显式设置 `SSH_HOST` 时，自动探测到 `BROKER_URL` 的出站本机 IP（也可用
  `SSH_INTERFACE=eth0` 指定网卡）。
- 以 `<host-group>/<hostname>`（未设 `HOST_GROUP` 时为 `<hostname>`）上报到
  `GET /v1/ssh/targets`，不会污染 `GET /v1/clusters`。
- 注册得到的 Agent 证书遵循最小权限原则：Broker 禁止其签发 SSH 用户证书，也
  禁止其读取 Kubernetes 集群凭据。

自动化 PVE 模板引导示例见 `deploy/vm/cloud-init.yaml.example` 和
`deploy/vm/sagax-agent.service`。

## Agent 凭据模式

| 模式 | 设置 | 要求 | 凭据 |
|------|------|------|------|
| `tokenrequest`（推荐；Helm chart 和部署脚本默认） | `--kubeconfig-source=tokenrequest`、`KUBECONFIG_SOURCE=tokenrequest`，或脚本中使用 `CREDENTIAL_MODE=tokenrequest` | Pod 的 ServiceAccount token，以及 TokenRequest 所需的 RBAC（Kubernetes v1.22+） | 为 `sagax-agent-credential` 签发的短期 token，自动轮换 |
| `file`（Agent 二进制默认值） | `--kubeconfig-source=file` 或 `KUBECONFIG_SOURCE=file` | `ADMIN_KUBECONFIG` 文件或 Secret | 现有 kubeconfig；`server` 改写为 `EXTERNAL_API_SERVER` |

Agent 在第一次心跳时发送完整 kubeconfig，之后在内容变化时发送，并且至少每隔
`KUBECONFIG_RESEND_INTERVAL`（默认 `5m`）发送一次。Broker 保留最后看到的
kubeconfig，但没有持久化时重启后会丢失；周期性重发让这种情况下无需重启 Agent
即可恢复。在那之前 `sagax use` 会以 `credentials_unavailable` 失败。

### Agent 环境变量

| 变量 | 作用 |
|------|------|
| `BROKER_URL` | sagaxd 基础 URL |
| `CLUSTER_NAME` / `CLUSTER_UID` | 集群标识 |
| `EXTERNAL_API_SERVER` | 写入 kubeconfig 的 API server 地址；必须外部可达且为 https |
| `DEFAULT_NAMESPACE` | 上报给 Broker 的默认命名空间 |
| `KUBECONFIG_SOURCE` | `file`（二进制默认）或 `tokenrequest`（Helm chart 和部署脚本默认） |
| `KUBECONFIG_RESEND_INTERVAL` | 即使未变化也至少按此间隔重发完整 kubeconfig（默认 `5m`） |
| `ADMIN_KUBECONFIG` | kubeconfig 路径（file 模式） |
| `CA_FILE`, `CERT_FILE`, `KEY_FILE` | Broker mTLS 材料 |
| `TLS_SERVER_NAME` | 可选的 Broker TLS server name 覆盖 |
| `INSECURE` | 允许不带客户端证书访问明文 `http://` `BROKER_URL`（仅用于测试） |
| `TOKEN_SERVICE_ACCOUNT` | 为其签发 token 的 ServiceAccount（默认 `sagax-agent-credential`） |
| `TOKEN_NAMESPACE` | 该 ServiceAccount 所在的命名空间（默认：Pod 命名空间） |
| `TOKEN_EXPIRATION` | 请求的 token 有效期（默认 `1h`，最小 `10m`） |
| `TOKEN_REFRESH_BEFORE` | 刷新阈值（默认为生命周期的一半） |
| `TOKEN_AUDIENCES` | 逗号分隔的 TokenRequest audience |
| `IN_CLUSTER_API_SERVER` | 用于 TokenRequest 的 API server（默认：`KUBERNETES_SERVICE_HOST`/`PORT`） |
| `SA_TOKEN_FILE`, `SA_CA_FILE`, `SA_NAMESPACE_FILE` | 投射的 ServiceAccount 文件 |

## 明文模式（仅用于测试）

默认所有组件都拒绝 `http://`。测试时如果嫌准备证书麻烦，需要在每一侧显式开启：

```bash
# 1. Broker：明文，不要求客户端证书。监听地址必须是 loopback，
#    除非同时传 --insecure-allow-non-loopback。
sagaxd --insecure --listen 127.0.0.1:8443

# 2. CLI：一次性配置，不需要证书。
cat > ~/.config/sagax/config.json <<'EOF'
{
  "broker_url": "http://127.0.0.1:8443",
  "insecure": true
}
EOF
sagax ls --json

# 3. Agent（file 模式）：--insecure 或 INSECURE=true。
sagax-agent --broker-url http://127.0.0.1:8443 --insecure \
  --cluster-name a --cluster-uid uid-a --kubeconfig /path/to/kubeconfig --once
```

Helm 部署时，Broker chart 设置 `insecure.enabled=true` 和
`insecure.allowNonLoopback=true`，Agent chart 设置 `broker.insecure=true` 并把
`broker.url` 换成 `http://`，见 [deploy/helm](../deploy/helm/README.zh-CN.md)。

护栏：

- `insecure` 只放开 `http://`。`https://` 的 Broker 地址仍然需要完整的 mTLS
  材料，证书校验永远不会被跳过。
- `sagaxd --insecure` 监听非 loopback 地址时，没有
  `--insecure-allow-non-loopback` 会拒绝启动，每次启动都会打印告警。
- Agent 访问 Kubernetes API（TokenRequest）仍然强制 `https://`，明文 API
  server 依旧会被拒绝。
- 明文模式会以明文传输集群管理员凭据，切勿在隔离的测试环境之外开启。

## 状态阈值

Broker 以**服务端收到心跳的时间** `last_seen_at` 为基准，避免节点时钟漂移。
默认阈值：

| 距最近心跳 | 状态 |
|------------|------|
| `<= 60s` | `healthy` |
| `> 60s` 且 `<= 300s` | `stale` |
| `> 300s` | `offline` |

后台每 `10s` 扫描一次，查询时也会实时重算。三个间隔均可通过
`--stale-after`、`--offline-after`、`--sweep-interval` 配置。同一个扫描任务会在
SSH 目标最后一次心跳的 `--ssh-target-retention`（默认 `24h`，Helm 为
`status.sshTargetRetention`）之后将其删除，与上面的阈值无关。

## HTTP API

除 `POST /v1/enroll` 外，所有接口都要求由 Broker CA 签发的客户端证书，最低
TLS 1.3。请求和响应均为 JSON。唯一的例外是显式的 `sagaxd --insecure` 测试
模式，它以明文提供同一套 API，且不要求客户端认证。

### `POST /v1/enroll`

仅在启用 `sagaxd --enroll` 时存在。用一份签发凭据换取一张短期客户端证书。
请求体是 PEM 编码的证书签名请求：

```json
{
  "csr_pem": "-----BEGIN CERTIFICATE REQUEST-----\n...\n-----END CERTIFICATE REQUEST-----\n"
}
```

证书 subject 由 enrollment 凭据决定：token 的 `--subject`，或 TokenReview 返回的
ServiceAccount 用户名。CSR 里的 CN 不会被信任，因此为 `alice` 签发的 token 不能
冒充其他 CN。

认证方式按以下顺序尝试：

1. **已有客户端证书**（续期）：TLS 对端证书必须带 `OU=enrolled` 标记，且处于
   生命周期的最后三分之一内。subject 不能更改。
2. **请求体中的过期证书**（`renewal_certificate_pem`）：证书必须带
   `OU=enrolled` 标记，过期时间不超过 `--enroll-renewal-grace`，且 CSR 必须由
   同一私钥签名。subject 不能更改。
3. `X-Sagax-Enroll-Token: <token>`：`sagax token new` 生成的一次性 token。
4. `Authorization: Bearer <jwt>`：通过 TokenReview API 校验的 Kubernetes
   ServiceAccount token（需要 `--enroll-kubernetes`）。

响应：

```json
{
  "certificate_pem": "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n",
  "ca_pem": "-----BEGIN CERTIFICATE-----\n...\n-----END CERTIFICATE-----\n",
  "subject": "alice",
  "expires_at": "2026-12-09T20:05:00Z"
}
```

凭据缺失、过期、已被使用，或证书不在续期窗口内时，返回 `401 Unauthorized`
和 `{"error":"unauthorized","message":"..."}`。CSR 格式错误、使用了不支持的
密钥或签名校验失败时，返回 `400 Bad Request` 和 `error: "invalid_csr"`。

### `POST /v1/agents/heartbeat`

```json
{
  "cluster_name": "a",
  "cluster_uid": "uid-a-001",
  "api_server": "https://192.168.129.28:6443",
  "namespace": "default",
  "labels": {"env": "e2e", "arch": "amd64"},
  "summary": "General E2E test cluster",
  "capabilities": ["k8s-admin"],
  "kubeconfig": "apiVersion: v1\nkind: Config\n...",
  "reported_at": "2026-12-06T20:05:00Z"
}
```

首次上报之后 `kubeconfig` 可以省略：省略时 Broker 保留之前存储的凭据。如果
`cluster_uid` 变化，记录会被替换，新记录以 `healthy` 状态开始。包含
`kubernetes.default.svc` 的 kubeconfig 或 API server 会被以 `400` 拒绝。

响应：`204 No Content`、`400 Bad Request`。

### `GET /v1/clusters`

返回不包含 kubeconfig 内容的发现记录 JSON 数组：

```json
[
  {
    "cluster_name": "a",
    "cluster_uid": "uid-a-001",
    "status": "healthy",
    "status_reason": "last heartbeat 2s ago (healthy threshold 60s)",
    "last_seen_at": "2026-12-06T20:05:00Z",
    "api_server": "https://192.168.129.28:6443",
    "namespace": "default",
    "labels": {"env": "e2e", "arch": "amd64"},
    "summary": "General E2E test cluster",
    "capabilities": ["k8s-admin"]
  }
]
```

### `GET /v1/clusters/{name}/credentials`

- 健康集群返回 `200 OK`：集群元数据、`role: cluster-admin` 和 kubeconfig。
- `404 Not Found`：

```json
{
  "error": "cluster_not_found",
  "cluster_name": "x",
  "message": "cluster 'x' is not registered in sagaxd",
  "healthy_clusters": ["a"]
}
```

- `stale` 或 `offline` 返回 `409 Conflict`：

```json
{
  "error": "cluster_unavailable",
  "cluster_name": "a",
  "status": "stale",
  "last_seen_at": "2026-12-06T19:58:00Z",
  "message": "cluster heartbeat stale; cluster may be destroyed or network-isolated",
  "healthy_clusters": ["b"]
}
```

## 安全说明

- 私钥文件权限 `0600`，证书 `0644`；Broker 状态文件 `0600` 并已加入 `.gitignore`。
- CLI 不读取、不修改 `~/.kube/config`，只为子进程设置 `KUBECONFIG`，或者为
  当前 shell 打印一个路径。
- `tokenrequest` 模式下，Agent 身份拥有为专用凭据 ServiceAccount 创建
  `serviceaccounts/token` 的权限，而该凭据 ServiceAccount 绑定了
  `cluster-admin`。应将 Agent Pod 视为特权工作负载：任何能在其中执行代码的人
  都可以签发 cluster-admin token。token 默认 `1h`，在生命周期过半时轮换。
- tokenrequest 生成的 kubeconfig 内嵌集群 CA；外部 API server 证书必须能由该 CA
  验证。
- 证书签发默认关闭，只有显式设置 `sagaxd --enroll` 才启用。启用后 Broker 进程
  持有 `ca.key`，相当于 CA 本身：请保持现有的非 root、只读 rootfs、drop 全部
  capabilities 的安全上下文，并保护 `tls` Secret。使用独立的签发 CA 是一种可
  行的加固手段。
- 一次性 token 只保存 SHA-256，带 TTL，默认只能使用一次。配合
  `--enroll-state-file`（PVC）可以让使用计数在 Broker 重启后保留。token 内嵌
  CA 指纹，应在其短暂有效期内视作 bearer 凭据。
- 签发的客户端证书仅用于 client auth、非 CA、带 `OU=enrolled` 标记，且有效证书
  只能在生命周期最后三分之一内续期。过期证书最多只能在过期后
  `--enroll-renewal-grace` 内自续期，且必须由同一私钥签名。续期不能更改 subject。
- SSH 用户证书由独立的 OpenSSH 用户 CA 签发（`--ssh-user-ca-key` Secret）。
  持有该私钥的人可以签发任意 principal，因此请像保护 `ca.key` 一样保护它：
  放在 Secret 中，不要提交到 git 的 values 文件里；轮换时让新旧公钥在
  `TrustedUserCAKeys` 中重叠一段时间。
- SSH 证书默认 1 小时有效，只授予 `permit-pty`。Broker 策略默认拒绝，并按
  principal 逐个判断。私钥由客户端生成，永远不会离开 session 目录。
- SSH 连接复用默认关闭，需要显式 `sagax ssh --mux`。master 存活期间，证书过期
  不会影响这条已认证的连接。`--mux-persist` 上限为 5 分钟，生成的配置会使用
  `ServerAliveInterval`/`ServerAliveCountMax`，网络路径断开时 master 会自行退出，
  不会留下僵尸 socket。
- 只有带 `OU=agent` 的证书才能上报 SSH 目标，且目标名必须以
  `<cluster_name>/` 开头。这可以防止已登录用户劫持其他集群的 host key。
- CLI 会固定 Agent 上报的 host key；host key 变化时 `StrictHostKeyChecking yes`
  会拒绝连接，请排查原因，不要绕过检查。
- `sagax skill install --scope user` 会写 `~/.codex/skills/sagax/`；如不希望
  修改 `~/.codex`，请使用默认的 `--scope project`。
- `sagax instructions --write --scope user` 会写 `~/.codex/AGENTS.md`；项目内
  使用请用 `--scope project`。
- `sagax rules install --scope user` 会写 `~/.codex/rules/sagax.rules`，允许列出的
  `sagax` 子命令（默认 `ls`、`discover`、`status`、`use`、`exec`、`ssh`）在沙箱外运行
  且不再提示。安装前用 `sagax rules print` 检查；项目内使用 `--scope project`，或用
  `--decision prompt` 保留逐次确认。

## 验收标准

验收检查已自动化在 `scripts/acceptance.sh` 中。它假设：

- Broker 运行在 `192.168.128.103:8443`；
- 集群 `a` 的 Agent 已以 `file` 模式部署在 `sagax-system`；脚本在重新部署步骤
  固定传 `CREDENTIAL_MODE=file`，以便重建检查能核对 kubeconfig；
- `/tmp/sagax-kubeconfig-source` 是测试集群的 `cluster-admin` kubeconfig；
- `/tmp/sagax-runtime/admin-kubeconfig-a` 是 Agent 使用的 admin kubeconfig。

```bash
./scripts/acceptance.sh
```

脚本验证：

1. **自动发现与拉取**：`GET /v1/clusters` 可见 `a` 为 `healthy`；用 session
   kubeconfig 执行 `kubectl get nodes` 成功。
2. **多 Worktree 并发隔离**：两个 worktree 同时拉取 `a`，路径独立；并发
   `kubectl` 互不覆盖上下文；`~/.kube/config` 哈希不变。
3. **失联/隔离识别**：把 Agent 缩容到 0 后，状态依次变为 `stale`、`offline`；
   再次请求凭据返回退出码 `3` 和明确的 JSON 错误信息。
4. **集群重建覆盖**：使用相同的 `cluster_name` 和新的 `cluster_uid`/kubeconfig
   重新部署后，UID 与凭据被更新；新的 session 拉取到新的 kubeconfig。

## 后续计划

- [ ] 支持 Ingress 暴露 Broker。Broker 要求 mTLS 客户端证书，普通 HTTP
  Ingress 会终止 TLS，因此需要 TCP/TLS passthrough 类 Ingress（例如
  Traefik TLSRoute、Istio TCP 路由），并为 Ingress 主机名配置证书 SAN。
  在实现之前，请使用 NodePort 或 LoadBalancer。
