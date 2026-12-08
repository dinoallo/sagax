# Sagax（中文说明）

Sagax 是面向多 Kubernetes 测试集群、多 Codex CLI Session / 多 Git Worktree 场景的
凭据自动发现与分发系统。集群侧 Agent 通过 **TLS 1.3 + 双向证书（mTLS）+ HTTP/2**
向 Broker 上报心跳与 `cluster-admin` 凭据（预置 kubeconfig 或集群内签发的短期
token）；本地 `sagax` CLI 自动发现健康集群，并把凭据写入当前 Session 专属的 `/tmp`
临时文件，**全程不读写 `~/.kube/config`**。

## 组件

| 二进制 | 作用 |
|--------|------|
| `sagaxd` | mTLS Broker：接收心跳、维护集群注册表、执行 healthy/stale/offline 状态判定、分发凭据 |
| `sagax-agent` | 集群侧上报组件：读取预置 kubeconfig 或通过 TokenRequest 签发短期 token，默认每 15s 发送心跳 |
| `sagax` | AI 友好的本地 CLI：集群发现、Session 隔离的 `KUBECONFIG`、`exec`、内嵌 Skill/规则 |

## 快速开始

```bash
# 1. 构建（仅依赖 Go 标准库）
make build

# 也可以直接从 GitHub Releases 下载预编译 CLI：
# https://github.com/dinoallo/sagax/releases（推送 v* tag 自动发布，附 SHA256SUMS）
# 或用 Go 直接安装：
# go install github.com/dinoallo/sagax/cmd/sagax@latest

# 2. 生成测试证书（BROKER_IP 必须是集群可访问的地址）
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
  ./deploy/certs/gen-certs.sh deploy/certs/out
# 可通过 BROKER_SANS 追加逗号分隔的 openssl SAN，例如 Helm 部署使用的 Service DNS 名称

# 3. 运行 Broker（推荐 Docker host 网络）
#    不想准备证书的测试环境可以用 --insecure 明文模式，见下文「明文模式」
docker build -f deploy/docker/broker.Dockerfile -t sagax-broker:dev .
mkdir -p deploy/runtime
docker run -d --name sagax-broker --network host \
  -v "$PWD/deploy/certs/out:/certs:ro" \
  -v "$PWD/deploy/runtime:/state" \
  sagax-broker:dev \
  --listen 192.168.128.103:8443 \
  --ca /certs/ca.crt --cert /certs/broker.crt --key /certs/broker.key \
  --state-file /state/state.json \
  --stale-after 60s --offline-after 300s

# 4. 从现有 kubeconfig 的只读副本生成 Agent 用的 cluster-admin 凭据（file 模式）
#    使用下面的 tokenrequest 模式时跳过本步
cp ~/.kube/config /tmp/sagax-kubeconfig-source
python3 scripts/make-admin-kubeconfig.py \
  --source /tmp/sagax-kubeconfig-source \
  --out /tmp/sagax-runtime/admin-kubeconfig-a \
  --cluster-name a \
  --server https://192.168.129.28:6443

# 5. 构建并推送 Agent 镜像
docker build -f deploy/docker/agent.Dockerfile \
  -t registry.dev-1.internal:5000/sagax/agent:dev .
docker push registry.dev-1.internal:5000/sagax/agent:dev

# 6. 部署 Agent（file 模式）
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

### 集群内签发凭据（推荐）

设置 `CREDENTIAL_MODE=tokenrequest` 后，无需预置 admin kubeconfig（要求 Kubernetes
版本支持稳定的 TokenRequest API，v1.22+）。部署脚本会创建：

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

## 使用 Helm 部署

`deploy/helm/` 提供两个独立的 Chart：

- `sagax-broker`：部署 `sagaxd`，包含 mTLS、可选状态卷和 Service。
- `sagax-agent`：部署心跳 Agent、TokenRequest RBAC 和 mTLS 材料。

两个 Chart 相互独立，因为 Broker 和 Agent 通常运行在不同集群。完整说明见
[`deploy/helm/README.zh-CN.md`](deploy/helm/README.zh-CN.md)，其中也包含
`file` 凭据模式的用法。

```bash
# Broker（管理集群）
helm upgrade --install sagax-broker deploy/helm/sagax-broker \
  --namespace sagax-system --create-namespace \
  --set-file tls.ca=deploy/certs/out/ca.crt \
  --set-file tls.caKey=deploy/certs/out/ca.key \
  --set-file tls.cert=deploy/certs/out/broker.crt \
  --set-file tls.key=deploy/certs/out/broker.key \
  --set enrollment.enabled=true \
  --set enrollment.kubernetes.enabled=true \
  --set persistence.enabled=true

# Agent（每个被管理集群）
CLUSTER_UID="$(kubectl --kubeconfig /tmp/sagax-kubeconfig-source \
  get namespace kube-system -o jsonpath='{.metadata.uid}')"

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --kubeconfig /tmp/sagax-kubeconfig-source \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca=deploy/certs/out/ca.crt \
  --set-file tls.cert=deploy/certs/out/agent.crt \
  --set-file tls.key=deploy/certs/out/agent.key
```

运行 `make helm-lint` 检查两个 Chart，运行 `make helm-test` 用调度和 file 模式参数渲染并断言输出。

### 后续计划

- [ ] 支持 Ingress 暴露 Broker。Broker 要求 mTLS 客户端证书，普通 HTTP
  Ingress 会终止 TLS，因此需要 TCP/TLS passthrough 类 Ingress（例如
  Traefik TLSRoute、Istio TCP 路由），并为 Ingress 主机名配置证书 SAN。
  在实现之前，请使用 NodePort 或 LoadBalancer。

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
`broker.url` 换成 `http://`，见 [deploy/helm](deploy/helm/README.zh-CN.md)。

护栏：

- `insecure` 只放开 `http://`。`https://` 的 Broker 地址仍然需要完整的 mTLS
  材料，证书校验永远不会被跳过。
- `sagaxd --insecure` 监听非 loopback 地址时，没有
  `--insecure-allow-non-loopback` 会拒绝启动，每次启动都会打印告警。
- Agent 访问 Kubernetes API（TokenRequest）仍然强制 `https://`，明文 API
  server 依旧会被拒绝。
- 明文模式会以明文传输集群管理员凭据，切勿在隔离的测试环境之外开启。

## 证书签发（推荐）

`https://` 连接始终要求 mTLS。证书签发只改变 CLI 获取客户端证书的方式：把
「向运维讨三个文件」变成「一条一次性凭据 + 一条命令」。

```bash
# 运维：生成一次性 token，token 内嵌 ca.crt 的 SHA-256，因此 CLI 首次连接
# 不需要单独的 CA 文件。token 只打印一次，落盘的是它的 SHA-256。
./bin/sagax token new --ttl 1h --subject alice \
  --ca deploy/certs/out/ca.crt --out deploy/runtime/tokens.json
```

把打印的 `token:` 交给用户（Slack / 1Password 等）。token 从环境变量读取，
不会进入 argv 或 shell history：

```bash
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login https://192.168.128.103:8443
```

`sagax login` 在本地生成私钥，提交 CSR，把签发的证书写入
`~/.config/sagax/identity/`（权限 `0600`），同时生成
`~/.config/sagax/config.json`。之后所有命令都不需要任何参数：

```bash
sagax ls --json
export KUBECONFIG="$(sagax use a --print-path)"
kubectl get nodes
sagax exec a -- kubectl get pods -A
sagax skill print
sagax skill install --scope project
sagax instructions --scope project
```

证书在生命周期最后三分之一时自动续期，续期只使用现有证书，不需要 token。
证书已经过期时，命令返回退出码 `4` 并打印 `sagax login` 提示。

Broker 部署在 Kubernetes 时，推荐用 ServiceAccount token + TokenReview：集群
内不落任何长期秘密，且可以把「发入场券」的权限委派给团队负责人。

```bash
kubectl -n sagax-system create token sagax-enroller \
  --audience sagax-enroll --duration 15m
# 用户把输出交给：SAGAX_ENROLL_TOKEN=<token> sagax login <broker-url>
```

静态 `cli.crt`/`cli.key` 方式继续可用，可作为 break-glass 通道：

```bash
export SAGAX_BROKER_URL=https://192.168.128.103:8443
export SAGAX_CA_FILE=$PWD/deploy/certs/out/ca.crt
export SAGAX_CERT_FILE=$PWD/deploy/certs/out/cli.crt
export SAGAX_KEY_FILE=$PWD/deploy/certs/out/cli.key
```

### 配置文件

CLI 支持从可选的 JSON 配置文件读取连接参数，同一用户下的所有 shell 和 Codex
session 都会读到同一份配置：

- 默认路径：`$XDG_CONFIG_HOME/sagax/config.json`，未设置 `XDG_CONFIG_HOME`
  时为 `~/.config/sagax/config.json`。
- 使用 `--config <path>` 或 `SAGAX_CONFIG_FILE` 指定其他文件。
- 文件内的相对路径相对于配置文件所在目录解析，`~` 会展开为用户主目录。
- 未知字段会被拒绝，避免拼写错误被静默忽略。
- 默认文件不存在没有问题；显式指定的文件不存在则报错。

```json
{
  "broker_url": "https://broker.example.com:8443",
  "identity_dir": "~/.config/sagax/identity",
  "ca_file": "~/.config/sagax/identity/ca.crt",
  "cert_file": "~/.config/sagax/identity/client.crt",
  "key_file": "~/.config/sagax/identity/client.key",
  "server_name": "broker.example.com",
  "timeout": "10s"
}
```

`identity_dir` 可选：设置后，`ca_file`、`cert_file`、`key_file` 默认指向该目录
下的 `ca.crt`、`client.crt`、`client.key`。`sagax login` 会写全部四个字段。

优先级：**命令行参数 > 环境变量 > 配置文件 > 内置默认值**。`SAGAX_SESSION_ID`
和 `SAGAX_CACHE_TTL` 只支持环境变量，不从配置文件读取。配置文件只存放路径和
URL，不存放私钥内容；`cli.key` 放在仓库之外并保持 `0600` 权限。`http://` 的
`broker_url` 只有配合 `"insecure": true` 才会被接受，见上文「明文模式」。

配置文件位于用户主目录下，因此同一用户启动的每个 Codex session（包括不同
worktree 中的 session）都能读到。如果 session 运行在容器里、`HOME` 或
`XDG_CONFIG_HOME` 与宿主机不同，就读不到宿主机上的文件，此时用
`SAGAX_CONFIG_FILE` 指向一个它能访问的路径。

## 退出码

| 退出码 | 含义 | 建议动作 |
|--------|------|----------|
| `0` | 成功（集群 healthy、凭据就绪或子命令成功） | 继续 |
| `1` | 通用运行错误（参数非法、mTLS/网络失败、Broker 错误、本地错误） | 查看 stderr，检查证书和 Broker 连通性 |
| `2` | 目标集群不存在（HTTP 404） | 读取错误 JSON 中的 `healthy_clusters` 并核对名称 |
| `3` | 目标集群不可用（`stale` / `offline`，HTTP 409） | 熔断，禁止重试，提示 `last_seen_at` 和 `healthy_clusters` |
| `4` | 未认证（无客户端身份、证书过期或 HTTP 401） | 向运维索取一次性 token 并执行 `sagax login`，不要重试 |

`sagax exec` 会原样透传子进程退出码。

## 状态阈值

Broker 以**服务端收到心跳的时间** `last_seen_at` 为基准，避免节点时钟漂移：

| 距最近心跳 | 状态 |
|------------|------|
| `<= 60s` | `healthy` |
| `> 60s` 且 `<= 300s` | `stale` |
| `> 300s` | `offline` |

后台每 `10s` 扫描一次，查询时也会实时重算。三个间隔均可通过
`--stale-after`、`--offline-after`、`--sweep-interval` 配置。

## 验收标准

`scripts/acceptance.sh` 自动覆盖以下四项：

1. **自动发现与拉取**：`GET /v1/clusters` 可见 `a` 为 `healthy`；用临时
   `KUBECONFIG` 执行 `kubectl get nodes` 成功。
2. **多 Worktree 并发隔离**：两个 worktree 同时拉取 `a`，路径独立；并发
   `kubectl` 互不覆盖上下文；`~/.kube/config` 哈希不变。
3. **失联/隔离识别**：停止 Agent 后状态依次变为 `stale`、`offline`；再次请求
   凭据返回退出码 `3` 和明确的 JSON 错误信息。
4. **集群重建覆盖**：同名集群更换 `cluster_uid` 与 kubeconfig 后，Broker
   更新 UID 与凭据，新 Session 拉取到新凭据。

## 安全说明

- 私钥文件权限 `0600`，证书 `0644`；Broker 状态文件 `0600` 并已加入 `.gitignore`。
- CLI 不读取、不修改 `~/.kube/config`，只通过进程级 `KUBECONFIG` 生效。
- `sagax skill install --scope user` 会写 `~/.codex/skills/sagax/`；如不希望
  修改 `~/.codex`，请使用默认的 `--scope project`。
- `sagax instructions --write --scope user` 会写 `~/.codex/AGENTS.md`；项目内
  使用请用 `--scope project`。
- `tokenrequest` 模式下，Agent 身份拥有为专用凭据 ServiceAccount 创建
  `serviceaccounts/token` 的权限，而该凭据 ServiceAccount 绑定了
  `cluster-admin`。应将 Agent Pod 视为特权工作负载：任何能在其中执行代码的人
  都可以签发 cluster-admin token。token 默认 `1h`，在生命周期过半时轮换。
- tokenrequest 生成的 kubeconfig 内嵌集群 CA；外部 API server 证书必须能由该 CA
  验证。
- 证书签发默认关闭，只有显式设置 `sagaxd --enroll` 才启用。启用后 Broker 进程
  持有 `ca.key`，相当于 CA 本身：请保持现有的非 root、只读 rootfs、drop 全部
  capabilities 的安全上下文，并保护 `tls` Secret。
- 一次性 token 只保存 SHA-256，带 TTL，默认只能使用一次。配合
  `--enroll-state-file`（PVC）可以让使用计数在 Broker 重启后保留。token 内嵌
  CA 指纹，应在其短暂有效期内视作 bearer 凭据。
- 签发的客户端证书仅用于 client auth、非 CA、带 `OU=enrolled` 标记，且只能在
  生命周期最后三分之一内续期，续期不能更改 subject。
