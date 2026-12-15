# Sagax（中文说明）

Sagax 是面向多 Kubernetes 测试集群、多 Codex CLI Session / 多 Git Worktree 场景的
凭据自动发现与分发系统。集群侧 Agent 通过 **TLS 1.3 + 双向证书（mTLS）+ HTTP/2**
向 Broker 上报心跳与 `cluster-admin` 凭据（预置 kubeconfig 或集群内签发的短期
token）；本地 `sagax` CLI 自动发现健康集群，并把凭据写入当前 Session 专属的 `/tmp`
临时文件，**全程不读写 `~/.kube/config`**。

```text
    +---------------------------------------------------------------------------+
    | sagaxd broker (singleton)                                                 |
    | mTLS :8443 - TLS 1.3 - HTTP/2                                             |
    |                                                                           |
    | Cluster registry                                                          |
    |   - cluster_name -> record + kubeconfig                                   |
    |   - healthy / stale / offline                                             |
    |   - status sweeper every 10s                                              |
    |                                                                           |
    | Enrollment endpoint (optional)                                            |
    |   - POST /v1/enroll                                                       |
    |   - one-time token, TokenReview, or existing client cert (renewal)        |
    |   - signs CSR with the CA key -> short-lived client certificate           |
    +-----------------^-------------------------------------------^-------------+
                      | heartbeat                  TLS 1.3 / mTLS |
                      | every 15s        login / ls / use / exec  |
                      |                                           |
+---------------------+------------------+    +-------------------+--------------------+
| Target Kubernetes cluster              |    | CLI host (Codex session/worktree)      |
|                                        |    |                                        |
| sagax-agent (Deployment, 1 replica)    |    | sagax login                            |
|   - heartbeat every 15s:               |    |   one-time token -> CSR -> cert        |
|     metadata + kubeconfig              |    | sagax ls                               |
|   - source: pre-provisioned kubeconfig |    |   GET /v1/clusters (no kubeconfig)     |
|     or TokenRequest API (in-cluster)   |    | sagax use / exec                       |
|                                        |    |   GET /v1/clusters/{name}/credentials  |
| Kubernetes API server                  |    |   -> /tmp/sagax-<session>-<cluster>/   |
|   - TokenRequest (agent, optional)     |    |      kubeconfig (0600)                 |
|   - kubectl / helm from the CLI        |    | kubectl / helm: session KUBECONFIG     |
|     (data plane, direct)               |    |   never touches ~/.kube/config         |
+---------------------^------------------+    +-------------------+--------------------+
                      |                                           |
                      +-------------------------------------------+
             kubectl / helm (data plane, direct; never through sagaxd)
```

## 组件

| 二进制 | 包路径 | 作用 |
|--------|--------|------|
| `sagaxd` | `cmd/sagaxd` | mTLS Broker：接收心跳、维护集群/SSH 注册表、执行 healthy/stale/offline 状态判定、分发凭据、签发 SSH 证书 |
| `sagax-agent` | `cmd/sagax-agent` | 集群侧上报组件：读取预置 kubeconfig 或通过 TokenRequest 签发短期 token，默认每 15s 发送心跳，也可上报节点 SSH 目标 |
| `sagax` | `cmd/sagax` | AI 友好的本地 CLI：集群发现、`status`、Session 隔离的 `KUBECONFIG` 和 SSH 配置、`exec`/`ssh`、内嵌 Skill/规则、Codex 审批规则安装器 |

## 特性

- **自动注册**：部署在集群中的 Agent 自动上报元数据和凭据，无需手工维护
  kubeconfig。
- **集群内签发凭据**：使用 `--kubeconfig-source=tokenrequest` 时，Agent 通过
  Kubernetes TokenRequest API 为专用 ServiceAccount 签发短期 token，并自动轮换。
- **健康熔断**：根据心跳时间判定 `healthy`、`stale`、`offline` 三种状态。
  `GET /v1/clusters` 永远不返回 kubeconfig。
- **全链路 mTLS**：TLS 1.3、强制客户端证书、HTTP/2 连接复用。显式 `--insecure`
  可以为隔离的测试环境开启明文模式。
- **证书签发**：CLI 用户用一次性 token（或通过 TokenReview 校验的
  `kubectl create token` ServiceAccount token）执行 `sagax login`，获得一张
  自动续期的短期客户端证书（过期后只要在 broker 宽限期内也能自行续期），不再需要
  分发长期客户端证书。
- **Session 隔离**：每个 CLI session 拥有独立目录
  `/tmp/sagax-<session>-<cluster>/`（权限 `0700`），其中 kubeconfig 权限为
  `0600`。`~/.kube/config` 永远不会被触碰。
- **节点 SSH 访问**：DaemonSet Agent 上报每个节点的 SSH host key、端口和登录
  用户；Broker 签发短期 OpenSSH 用户证书，CLI 在
  `/tmp/sagax-<session>-ssh-<target>/` 下保存 session 级密钥，不碰
  `~/.ssh/config` 和 `~/.ssh/known_hosts`。`sagax ssh <target> --check` 探测
  PID 1 是否响应以及负载、内存和磁盘状况，因此可以把“OS 已经异常的节点”和
  “只是显示 `Ready` 的节点”区分开。
- **集群重建处理**：同一 `cluster_name` 下出现新的 `cluster_uid` 时，旧记录和
  凭据会被替换。
- **可执行的错误信息**：`stale`/`offline` 和未找到的响应都附带当前的
  `healthy_clusters`（SSH 则是 `healthy_targets`），AI 可以直接切换目标或询问
  用户，而不必重试。
- **Codex 集成**：`sagax skill install` 和 `sagax instructions` 内嵌了使用约定
  和 Kubernetes 集群发现规则；`sagax rules install` 写入一条持久化的 Codex
  `prefix_rule`，让日常 `sagax` 调用不再每次申请沙箱审批。

## 快速开始

Sagax 有两类使用者，详细内容分成两份指南：

| 你是 | 需要准备 | 阅读 |
|------|----------|------|
| **Codex session 用户**：在已注册的集群上运行 `kubectl`、Helm 等工具 | `sagax` CLI，以及 Broker 运维方提供的一次性签发 token | [用户指南](docs/user-guide.zh-CN.md) |
| **平台运维**：运行 Broker 并接入集群 | Helm（或 Docker）、证书，以及每个被管理集群的 `cluster-admin` kubeconfig | [部署指南](docs/deployment.zh-CN.md) |

最常见的路径是：Broker 已经存在，用户用一次性 token 登录一次；每接入一个
新集群，就在该集群里安装一个 Agent。

### 1. 在 Codex session 中使用 sagax

向 Broker 运维方获取 Broker URL 和一次性签发 token（enrollment token），
安装 `sagax` CLI，然后为当前用户登录一次。token 从环境变量读取，不会进入
argv 或 shell history：

```bash
# 安装：从 https://github.com/dinoallo/sagax/releases 下载，或者
go install github.com/dinoallo/sagax/cmd/sagax@latest

# 按提示粘贴 token（输入不回显），然后回车。
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login https://192.168.128.103:8443
unset SAGAX_ENROLL_TOKEN

sagax ls --json
```

`sagax login` 在本地生成私钥、提交证书签名请求，并把短期证书存到
`~/.config/sagax/identity/`（权限 `0600`）。它同时会生成
`~/.config/sagax/config.json`，之后所有命令都不需要任何参数，同一用户的所有
Codex session 也都能读到这份配置。证书会自动续期；过期后只要在 broker 宽限期内，
也能自行续期。

在启动 Codex 的仓库里安装一次内嵌的 Skill 和规则。之后从这里启动的每个
Codex session 都会自动发现集群，并使用 session 隔离的凭据：

```bash
sagax skill install --scope project
sagax instructions --write --scope project
sagax rules install   # 可选：让日常 sagax 调用不再逐次审批
```

在普通 shell 里（或直接在 Codex 中）执行同样的命令：

```bash
sagax status --json                              # 一次查看 Broker、身份和全部集群
sagax exec a -- kubectl get nodes                 # 执行命令（Codex 推荐）
sagax exec a --stdin-file /tmp/app.yaml -- kubectl apply -f -
sagax exec a --stdout-file /tmp/pods.json -- kubectl get pods -A -o json
# 仅限普通交互终端（Codex 中请避免，会破坏 prefix-rule 匹配）：
export KUBECONFIG="$(sagax use a --print-path)"
kubectl get pods -A
```

如果集群同时上报了 SSH 目标（见[节点 SSH 访问](docs/deployment.zh-CN.md#节点-ssh-访问)），
同一份身份也可以登录节点和传输文件：

```bash
sagax ssh ls --json                              # 列出节点 SSH 目标
sagax ssh a/node-1 --user root -- hostname       # 执行命令（Codex 推荐）
sagax ssh a/node-1 --user root --stdin-file /tmp/image.tar -- ctr -n k8s.io images import -
sagax ssh cp --user root /tmp/app.tar a/node-1:/tmp/app.tar
sagax ssh a/node-1 --user root --check           # 探测节点健康
# 仅限普通交互终端（Codex 中请避免，会破坏 prefix-rule 匹配）：
export SAGAX_SSH_CONFIG="$(sagax ssh use a/node-1 --user root)"
ssh -F "$SAGAX_SSH_CONFIG" a/node-1
```

加 `--mux` 可以为多条短命令复用一条已认证连接（默认关闭；空闲 master 最多存活
5 分钟，期间证书过期不生效）。

如果运维方分发的是证书文件（`ca.crt`、`cli.crt`、`cli.key`）而不是 token，
在 `~/.config/sagax/config.json` 里指向它们即可，见[配置文件](docs/user-guide.zh-CN.md#配置文件)。
没有证书的测试 Broker 见[明文模式（仅用于测试）](docs/deployment.zh-CN.md#明文模式仅用于测试)。详细
说明见[用户指南](docs/user-guide.zh-CN.md)。

**Broker 运维方：签发 token。** Broker 需要先开启证书签发（`--enroll`，Helm 用
`enrollment.enabled=true`）。然后用下面任一方式签发，并把打印出的值交给用户；详见
[证书签发](docs/deployment.zh-CN.md#证书签发)：

```bash
# 任何 Broker：生成一次性 token，并合并进 Broker 读取的 token 文件
# （--enroll-token-file，文件变化自动重载；Helm：enrollment.tokenSecret）。
# token 只打印一次，落盘的只有它的 SHA-256。
sagax token new --ttl 1h --subject alice --ca ca.crt --out tokens.json

# Broker 运行在 Kubernetes 且开启 --enroll-kubernetes
# （Helm：enrollment.kubernetes.enabled=true）：由 API server 签发，
# 通过 TokenReview 校验；集群内不落任何长期秘密。
kubectl -n sagax-system create token sagax-enroller \
  --audience sagax-enroll --duration 15m
```

两种方式各有取舍；对比和限制见[选择证书签发方式](docs/deployment.zh-CN.md#选择证书签发方式)。

### 2. 用 sagax-agent 接入一个集群

这一步假设 Broker 已经在运行；否则请先看[部署 Broker](docs/deployment.zh-CN.md#部署-broker)。向
Broker 运维方获取 Broker URL、`ca.crt` 和 Agent 客户端证书（`agent.crt`、
`agent.key`），然后让 kubectl 指向要接入的集群，并安装一次 Agent chart。chart
默认使用 `tokenrequest` 模式，不需要 admin kubeconfig。如果 Agent 镜像放在
registry 里，在命令中追加
`--set image.repository=... --set image.tag=...`：

```bash
export CERT_DIR=/path/to/certs   # 包含 ca.crt、agent.crt、agent.key

CLUSTER_UID="$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')"

helm upgrade --install sagax-agent deploy/helm/sagax-agent \
  --namespace sagax-system --create-namespace \
  --set broker.url=https://192.168.128.103:8443 \
  --set cluster.name=a \
  --set cluster.uid="$CLUSTER_UID" \
  --set cluster.apiServer=https://192.168.129.28:6443 \
  --set-file tls.ca="$CERT_DIR/ca.crt" \
  --set-file tls.cert="$CERT_DIR/agent.crt" \
  --set-file tls.key="$CERT_DIR/agent.key"
```

如果当前 kubectl context 指向别的集群，给 `kubectl` 和 `helm` 都传
`--kubeconfig /path/to/cluster-a-kubeconfig`，不必切换 context。
`cluster.apiServer` 必须是 CLI 主机能够访问的地址，Agent 镜像必须能被集群拉取
（见[构建并推送 Agent 镜像](docs/deployment.zh-CN.md#构建并推送-agent-镜像)）。

在任何装了 CLI 的机器上验证：

```bash
sagax ls --json                     # "a" 应当是 "healthy"
sagax exec a -- kubectl get nodes
```

详细说明：[部署 Agent](docs/deployment.zh-CN.md#部署-agent)、
[Agent 凭据模式](docs/deployment.zh-CN.md#agent-凭据模式)以及
[`deploy/helm/README.zh-CN.md`](deploy/helm/README.zh-CN.md)。

## 仓库结构

```text
cmd/                 sagaxd, sagax-agent, and sagax binaries
internal/api/        shared JSON contracts
internal/broker/     registry, status machine, mTLS HTTP server, enrollment endpoint
internal/agent/      heartbeat reporter, kubeconfig rewriting, TokenRequest minting
internal/client/     shared mTLS HTTP/2 client
internal/cli/        CLI, session isolation, login/logout, skill/instructions writers
internal/identity/   enrollment tokens, TokenReview, CSR validation, certificate issuance
internal/testutil/   test certificate generation
deploy/certs/        certificate generation script
deploy/docker/       broker and agent Dockerfiles
deploy/helm/         Helm charts for sagax-broker and sagax-agent
deploy/k8s/          reserved for static manifests
docs/                user guide, deployment guide, acceptance report
skills/sagax/        Codex skill and AGENTS.md contract, embedded into the CLI
.agents/skills/      symlink to skills/sagax, picked up by Codex sessions in this repo
scripts/             deployment and acceptance helpers
```

## 开发

```bash
make test
make vet
```

集成测试会在 loopback 地址上启动一个真实的 mTLS Broker。请在允许本地 socket
的环境中运行（或者在沙箱里申请提权）。
