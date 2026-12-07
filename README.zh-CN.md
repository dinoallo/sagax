# Sagax（中文说明）

Sagax 是面向多 Kubernetes 测试集群、多 Codex CLI Session / 多 Git Worktree 场景的
凭据自动发现与分发系统。集群侧 Agent 通过 **TLS 1.3 + 双向证书（mTLS）+ HTTP/2**
向 Broker 上报心跳与 `cluster-admin` kubeconfig；本地 `sagax` CLI 自动发现健康集群，
并把凭据写入当前 Session 专属的 `/tmp` 临时文件，**全程不读写 `~/.kube/config`**。

## 组件

| 二进制 | 作用 |
|--------|------|
| `sagaxd` | mTLS Broker：接收心跳、维护集群注册表、执行 healthy/stale/offline 状态判定、分发凭据 |
| `sagax-agent` | 集群侧上报组件：读取 `cluster-admin` kubeconfig，默认每 15s 发送心跳 |
| `sagax` | AI 友好的本地 CLI：集群发现、Session 隔离的 `KUBECONFIG`、`exec`、内嵌 Skill/规则 |

## 快速开始

```bash
# 1. 构建（仅依赖 Go 标准库）
make build

# 2. 生成测试证书（BROKER_IP 必须是集群可访问的地址）
BROKER_IP=192.168.128.103 BROKER_DNS=broker.sagax.local \
  ./deploy/certs/gen-certs.sh deploy/certs/out

# 3. 运行 Broker（推荐 Docker host 网络）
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

# 4. 从现有 kubeconfig 的只读副本生成 Agent 用的 cluster-admin 凭据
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

# 6. 部署 Agent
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

## CLI 使用

```bash
export SAGAX_BROKER_URL=https://192.168.128.103:8443
export SAGAX_CA_FILE=$PWD/deploy/certs/out/ca.crt
export SAGAX_CERT_FILE=$PWD/deploy/certs/out/cli.crt
export SAGAX_KEY_FILE=$PWD/deploy/certs/out/cli.key

sagax ls --json
export KUBECONFIG="$(sagax use a --print-path)"
kubectl get nodes
sagax exec a -- kubectl get pods -A
sagax skill print
sagax skill install --scope project
sagax instructions --scope project
```

## 退出码

| 退出码 | 含义 | 建议动作 |
|--------|------|----------|
| `0` | 成功（集群 healthy、凭据就绪或子命令成功） | 继续 |
| `1` | 通用运行错误（参数非法、mTLS/网络失败、Broker 错误、本地错误） | 查看 stderr，检查证书和 Broker 连通性 |
| `2` | 目标集群不存在（HTTP 404） | 读取错误 JSON 中的 `healthy_clusters` 并核对名称 |
| `3` | 目标集群不可用（`stale` / `offline`，HTTP 409） | 熔断，禁止重试，提示 `last_seen_at` 和 `healthy_clusters` |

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
