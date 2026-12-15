# 在 Codex session 中使用 sagax

本文是 Sagax 文档的一部分：快速开始见 [README](../README.zh-CN.md)，平台侧
见[部署指南](deployment.zh-CN.md)。

*读者：在已接入 sagax 的集群上运行 Codex session 或普通 shell 的用户。*

`sagax` CLI 用一张短期客户端证书向 Broker 认证，这张证书由它自己通过
`sagax login` 获取（或者使用运维方分发的静态证书文件）。它向 Broker 查询健康
集群，并把凭据写入 `/tmp` 下**当前 session 专属**的 `KUBECONFIG`；它从不读写
`~/.kube/config`。每个 Codex session 或 worktree 都有自己的文件。

## 安装 CLI

推送 `v*` tag 后，Linux、macOS、Windows 的预编译 `sagax` CLI 会发布到
[GitHub Releases](https://github.com/dinoallo/sagax/releases)，每个版本附带
`SHA256SUMS`。也可以用 Go 直接安装：

```bash
go install github.com/dinoallo/sagax/cmd/sagax@latest
```

或者从仓库源码构建（Go 1.23+，仅依赖标准库）：

```bash
make build-cli   # 输出 bin/sagax；Windows 加 EXT=.exe
```

用 `sagax version` 确认安装成功，然后登录（下一节）。

## 登录

向 Broker 运维方索取 Broker URL 和一次性签发 token（Broker 必须开启证书签发，
见[证书签发](deployment.zh-CN.md#证书签发)）。token 从环境变量读取，不会进入 argv 或 shell
history：

```bash
read -rs SAGAX_ENROLL_TOKEN && export SAGAX_ENROLL_TOKEN
sagax login https://192.168.128.103:8443
unset SAGAX_ENROLL_TOKEN
```

如果 token 来自 `kubectl create token`，还需要加上 `--ca ca.crt`：ServiceAccount
token 不内嵌 CA 指纹。`sagax token new --ca ca.crt` 生成的 token 内嵌了指纹，
不需要额外参数。两种方式的取舍见[选择证书签发方式](deployment.zh-CN.md#选择证书签发方式)。

`sagax login` 在本地生成私钥，向 `POST /v1/enroll` 提交证书签名请求，用签发
出来的身份向 Broker 验证一次，然后保存：

- `~/.config/sagax/identity/client.key`、`client.crt` 和 `ca.crt`（权限
  `0600`）；
- `~/.config/sagax/config.json`，包含 `broker_url`、`identity_dir`、`ca_file`、
  `cert_file` 和 `key_file`，之后所有命令都不需要任何参数。

证书在进入生命周期最后三分之一时，任意 `sagax` 命令都会自动续期，续期只使用
证书本身，不需要 token。如果证书已经过期，只要没有超过 broker 的续期宽限期，
任意命令仍然可以无 token 续期：CLI 会发送过期证书，并用同一私钥签名的 CSR 证明
持有私钥。超过宽限期后，才需要一次性 enrollment token。`sagax logout` 删除保存的
身份；不带 token 的 `sagax login` 只校验已有身份。

签发证书的 CN 来自 enrollment 凭据，而不是 CSR：token 文件模式用 token 的
`--subject`，TokenReview 模式用 ServiceAccount 用户名。`--name` /
`SAGAX_IDENTITY_NAME` 只在凭据没有指定 subject 时影响 CSR；续期不能更改 CN。

**静态证书（break-glass）。** 如果运维方分发的是 `ca.crt`、`cli.crt` 和
`cli.key`，在 `~/.config/sagax/config.json` 里指向它们（`ca_file`、`cert_file`、
`key_file`），或者 export `SAGAX_CA_FILE`、`SAGAX_CERT_FILE` 和
`SAGAX_KEY_FILE`；见[配置文件](#配置文件)和[环境变量](#环境变量)。静态证书
方式继续可用；证书签发只是多了一种获取客户端身份的方式。

## 在 session 中使用

1. **发现。** `sagax ls --json` 返回所有已注册集群及其 `status`、`labels`、
   `summary`、`namespace`、`capabilities`。只有 `status == "healthy"` 的集群
   可用。
2. **按名称选择集群。**
3. **执行命令。** `sagax exec <cluster> -- <command>` 会把 session 的
   `KUBECONFIG` 注入到一个子进程。需要本地文件输入或输出时，用 `--stdin-file`
   和 `--stdout-file` 替代 shell 的 `<` / `>` 重定向。在 Codex session 中请始终
   使用 `sagax exec`；在普通交互终端里，也可以 export
   `sagax use <cluster> --print-path` 打印的路径。

```bash
sagax ls --json
sagax exec a -- kubectl get nodes
sagax exec a --stdin-file /tmp/manifest.yaml -- kubectl apply -f -
sagax exec a --stdout-file /tmp/pods.json -- kubectl get pods -A -o json

# 仅限普通交互终端（在 Codex 中请避免，会破坏 prefix-rule 匹配）：
export KUBECONFIG="$(sagax use a --print-path)"
kubectl get pods -A
```

如果集群处于 `stale` 或 `offline` 状态，`use` 和 `exec` 会以退出码 `3` 退出，
并打印一个列出健康集群的 JSON 错误。不要重试，直接换一个集群。退出码 `4`
表示这台机器没有可用的客户端身份：向运维方索取一次性 token 并执行
`sagax login`，不要重试（见[退出码](#退出码)）。

如果还想同时查看 Broker URL、配置路径、身份证书有效期和集群健康汇总，
可以用 `sagax status --json` 一次获取。即使 Broker 不可达，它也会报告本地身份
信息。

## SSH 登录节点

如果运维方开启了 SSH 目标上报，同一份身份也可以通过 SSH 登录 Kubernetes
节点。CLI 不会写 `~/.ssh/config` 或 `~/.ssh/known_hosts`；它会在
`/tmp/sagax-<session>-ssh-<target>/` 下生成一把 session 级 ed25519 密钥，并且
只把公钥交给 Broker 签发短期 OpenSSH 用户证书。

```bash
# 发现节点目标及其实时状态。
sagax ssh ls --json

# 在节点上执行一条命令。
sagax ssh a/node-1 --user root -- hostname

# 不使用 `<` / `>` 重定向，直接向远端命令喂入本地文件或保存远端 stdout。
sagax ssh a/node-1 --user root --stdin-file /tmp/image.tar -- ctr -n k8s.io images import -
sagax ssh a/node-1 --user root --stdout-file /tmp/kubelet.log -- journalctl -u kubelet -n 200

# 在本机与节点之间复制文件或目录。
sagax ssh cp --user root /tmp/app.tar a/node-1:/tmp/app.tar
sagax ssh cp --user root -r a/node-1:/var/log/app /tmp/app-logs

# 探测节点的 OS 级健康状况，不改动节点上的任何东西。
sagax ssh a/node-1 --user root --check

# 仅限普通交互终端（在 Codex 中请避免，会破坏 prefix-rule 匹配）：
export SAGAX_SSH_CONFIG="$(sagax ssh use a/node-1 --user root)"
ssh -F "$SAGAX_SSH_CONFIG" a/node-1
```

### 连接复用（可选）

默认每次调用 `sagax ssh` 都会新建一条 SSH 连接。如果要对同一个目标连续执行
多条短命令，可以加 `--mux`，让 OpenSSH 复用一条已认证的连接：

```bash
sagax ssh a/node-1 --user root --mux -- systemctl status kubelet
```

复用**默认关闭**，按每次调用显式开启。空闲的 master 会存活
`--mux-persist`（默认 `60s`，最大 `5m`）；在它存活期间，短期证书过期不会影响
通过它新建的 channel。生成的配置会设置 `ServerAliveInterval 15` 和
`ServerAliveCountMax 3`，因此网络路径消失时 master 会在约 45 秒内退出；
`sagax ssh` 在连接前也会清理残留的 control socket。只在对同一目标连续执行短
命令时使用 `--mux`；一次性命令、敏感目标和长时间会话请保持关闭。`--force` 会
同时退出已有 mux master，确保新签发的证书真正被使用。

`sagax ssh ls` 返回与集群发现相同的 `healthy` / `stale` / `offline` 状态。
目标不可用或尚未上报 host key 时，`sagax ssh` 以退出码 `3` 退出（`--allow-stale`
可以覆盖 `stale`/`offline` 的情况，见下文）；Broker 的 SSH 策略拒绝目标或
principal 时以退出码 `5` 退出，此时应联系运维方授权，不要重试。目标必须提供所
请求的登录用户（例如 `root`），并且策略必须允许你的证书 subject 访问该目标和
principal。

SSH 配置会固定 Agent 上报的 host key（`StrictHostKeyChecking yes`，
`UserKnownHostsFile` 位于 session 目录内），使用 `IdentitiesOnly yes`，并禁用
密码和键盘交互认证。私钥和证书权限为 `0600`，永远不会离开本机。

### 节点健康检查

`kubectl get nodes` 显示 `Ready` 并不代表节点的操作系统是健康的。PID 1 冻结时
Pod 仍然可以是 `Running`，coredump 风暴或存储卡顿会把负载拉高，根分区也可能被
写满；`kubectl debug node/<node>` 在这种情况下也帮不上忙：创建 debug sandbox
可能依赖 PID 1，从而卡住。怀疑节点层面有问题，或者准备依赖某个节点做恢复时，
先通过 SSH 执行一次只读探测：

```bash
sagax ssh a/node-1 --user root --check
sagax ssh a/node-1 --user root --check --json   # stdout 不是 TTY 时的默认输出
```

探测会带超时地向 PID 1 询问状态，并读取负载、内存、根分区使用率和进程数量。
它不上传任何文件，也不改动节点上的任何东西。

| 检查项 | `critical` | `warning` |
|--------|-----------|-----------|
| `systemd` | PID 1 在 10 秒内没有响应 `systemctl is-system-running`，或状态为 `maintenance`、`offline` | `degraded`，或 `starting` 这类过渡状态 |
| `memory` | 可用内存低于 100 MiB | 可用内存低于 5% |
| `disk` | 根分区使用率达到 95% 及以上 | 达到 85% 及以上 |
| `load` | 不会判为 critical | 负载超过 CPU 数量 |

节点无法回答的检查项记为 `unknown`，不影响 verdict。

| 退出码 | Verdict | 含义 |
|--------|---------|------|
| `0` | `ok`、`degraded` | 节点可达。`degraded` 表示至少有一项 warning，请阅读 `checks`。 |
| `6` | `critical`、`unreachable` | 会话没能建立、探测没有完成，或者有检查项为 critical。这是健康结论，不是熔断：请阅读 `checks` 和 `error`。 |

`--check-timeout`（默认 `60s`）限制整个探测的时间。PID 1 冻结的节点仍然可能
接受登录，但 PAM 可能先卡住几十秒，所以默认值远高于正常的登录时间。

### 复制文件（`sagax ssh cp`）

`sagax ssh cp` 复用同一份 session 密钥、短期证书、固定 host key 和可选的
`--mux` 连接，在本机和已注册的 SSH 目标之间复制文件：

```bash
sagax ssh cp --user root /tmp/image.tar a/node-1:/tmp/image.tar
sagax ssh cp --user root -r a/node-1:/var/log/app /tmp/app-logs
```

源路径和目标路径中必须有且仅有一侧是远端目标（`<target>:<remote-path>`），
另一侧是本地路径（如果相对本地文件名包含 `:`，请加 `./` 前缀）。复制目录加
`-r`（或 `--recursive`）；如果精简节点缺少 `sftp-server`，可以加 `-O` 使用
传统 SCP 协议。由于 `cp` 是 `sagax ssh` 的子命令，它天然命中内置的 Codex
`ssh` 前缀规则。

### 访问 stale 的目标

目标的心跳是 `stale` 或 `offline` 时，`sagax ssh` 会拒绝连接，因为节点可能已经
被销毁。节点恢复场景下情况可能相反：节点上的 Agent 已经挂了，而 `sshd` 仍然在
响应。这时在 `ssh use`、`ssh cp`、`ssh <target>` 或 `--check` 后加上
`--allow-stale` 强制尝试：

```bash
sagax ssh a/node-1 --user root --allow-stale -- systemctl status kubelet
```

Broker 会为 stale 的目标签发证书，并在日志里记录 `allow_stale=true`。host key
固定和 SSH 策略照常生效，没有 host key 的目标仍然会被拒绝。目标在最后一次心跳
之后还会保留 `--ssh-target-retention` 这么久（默认 24 小时；Helm 为
`status.sshTargetRetention`），因此节点 Agent 已经挂了几个小时，目标仍会以
`offline` 状态留在列表里，而不是被遗忘。已经被 Broker 遗忘的目标则无法用
`--allow-stale` 访问。

## CLI 约定

标准输出是机器可读的；供人阅读的诊断信息走 stderr。

| 命令 | 行为 |
|------|------|
| `sagax login [url] [--token T]` | 用一次性 token 换取客户端证书，写入身份目录和 `config.json` |
| `sagax logout` | 删除保存的客户端身份 |
| `sagax token new [--ttl T] [--max-uses N] [--subject NAME] [--ca F] [--out F]` | 仅运维：离线生成一次性签发 token，不访问 Broker |
| `sagax ls [--json]` | `GET /v1/clusters`；非 TTY 默认输出紧凑 JSON |
| `sagax discover [--json]` | `ls` 的别名 |
| `sagax status [--json]` | 一次输出 Broker URL、配置路径、身份有效期、集群列表和健康汇总 |
| `sagax use <cluster> [--print-path]` | 校验集群 `healthy`，写入 `/tmp/sagax-<session>-<cluster>/kubeconfig`（`0600`），打印路径 |
| `sagax exec <cluster> [--stdin-file F] [--stdout-file F] -- <cmd...>` | 健康检查、临时 kubeconfig、注入 `KUBECONFIG`、可选本地 stdio 文件重定向、透传子进程退出码 |
| `sagax ssh ls [--json]` | `GET /v1/ssh/targets`；非 TTY 默认输出紧凑 JSON |
| `sagax ssh use <target> [--user USER] [--allow-stale] [--mux]` | 健康检查、session 密钥 + 短期证书，写入 `/tmp/sagax-<session>-ssh-<target>/config`，打印路径 |
| `sagax ssh cp [--user USER] [--allow-stale] [--mux] [-r] [-O] <src> <dst>` | 同 `ssh use`，然后用 `scp -F <config>` 在本机与 `<target>:<remote-path>` 之间复制文件；透传子进程退出码 |
| `sagax ssh <target> [--user USER] [--allow-stale] [--mux] [--stdin-file F] [--stdout-file F] [-- <cmd...>]` | 同 `ssh use`，然后执行 `ssh -F <config> <target>`（支持本地 stdio 文件重定向）；透传子进程退出码 |
| `sagax ssh <target> --check [--json] [--check-timeout DUR]` | 通过 SSH 执行只读的节点健康探测；非 TTY 默认输出紧凑 JSON；节点不可达或存在 critical 项时退出码为 `6` |
| `sagax skill install [--scope user\|project]` | 写入内嵌的 `SKILL.md` |
| `sagax skill print` | 打印内嵌的 `SKILL.md` |
| `sagax instructions [--scope user\|project] [--write]` | 打印或写入内嵌的 `AGENTS.md` 约定 |
| `sagax rules print [--decision allow\|prompt] [--subcommands LIST]` | 打印内嵌的 Codex `prefix_rule` |
| `sagax rules install [--scope user\|project] [--decision allow\|prompt] [--subcommands LIST]` | 写入 `$CODEX_HOME/rules/sagax.rules` 或 `.codex/rules/sagax.rules` |
| `sagax version` | 打印版本号 |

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
如果使用静态证书，把 `ca_file`、`cert_file`、`key_file` 指向运维方分发的文件
即可。

优先级：**命令行参数 > 环境变量 > 配置文件 > 内置默认值**。`SAGAX_SESSION_ID`
和 `SAGAX_CACHE_TTL` 只支持环境变量，不从配置文件读取。配置文件只存放路径和
URL，不存放私钥内容；`client.key`（或静态的 `cli.key`）放在仓库之外并保持
`0600` 权限。`http://` 的
`broker_url` 只有配合 `"insecure": true` 才会被接受，见
[明文模式（仅用于测试）](deployment.zh-CN.md#明文模式仅用于测试)。

配置文件位于用户主目录下，因此同一用户启动的每个 Codex session（包括不同
worktree 中的 session）都能读到。如果 session 运行在容器里、`HOME` 或
`XDG_CONFIG_HOME` 与宿主机不同，就读不到宿主机上的文件，此时用
`SAGAX_CONFIG_FILE` 指向一个它能访问的路径。

### 环境变量

| 变量 | 作用 |
|------|------|
| `SAGAX_CONFIG_FILE` | CLI 配置文件（默认 `~/.config/sagax/config.json`） |
| `SAGAX_INSECURE` | 允许不带客户端证书访问明文 `http://` Broker（仅用于测试） |
| `SAGAX_ENROLL_TOKEN` | `sagax login` 读取的一次性签发 token（避免 token 进入 argv） |
| `SAGAX_IDENTITY_DIR` | 签发客户端身份的存放目录（默认 `~/.config/sagax/identity`） |
| `SAGAX_IDENTITY_NAME` | enrollment 凭据没有指定 subject 时使用的 CSR CN（默认 `user@hostname`）；token/TokenReview 的 subject 优先 |
| `SAGAX_TOKEN_TTL` | `sagax token new` 的默认有效期（仅运维；默认 `24h`） |
| `SAGAX_BROKER_URL` | Broker 基础 URL（`https://...`） |
| `SAGAX_CA_FILE` | CA 证书包 |
| `SAGAX_CERT_FILE` | CLI 客户端证书 |
| `SAGAX_KEY_FILE` | CLI 客户端私钥 |
| `SAGAX_TLS_SERVER_NAME` | 可选的 TLS server name 覆盖 |
| `SAGAX_TIMEOUT` | 请求超时（默认 `10s`） |
| `SAGAX_SESSION_ID` | 可选的显式 session 标识 |
| `SAGAX_CACHE_TTL` | 未变化的 session kubeconfig 复用窗口（默认 `5m`） |
| `SAGAX_SSH_CONFIG` | 给 `ssh -F` 用的 shell 变量；由 `sagax ssh use` 设置，CLI 不读取 |
| `SAGAX_SSH_MUX` | `--mux` 的默认值（可选；设为 `true` 则默认开启） |
| `SAGAX_SSH_MUX_PERSIST` | mux master 的默认空闲存活时间（默认 `60s`，最大 `5m`） |

```bash
export SAGAX_BROKER_URL=https://192.168.128.103:8443
export SAGAX_CA_FILE=~/.sagax/ca.crt
export SAGAX_CERT_FILE=~/.sagax/cli.crt
export SAGAX_KEY_FILE=~/.sagax/cli.key

sagax ls --json   # 管道中输出紧凑 JSON，TTY 中输出人类可读表格
```

如果未设置 `SAGAX_SESSION_ID`，在 Codex 中运行时 CLI 会使用 `CODEX_SESSION_ID`
（或 `CODEX_THREAD_ID`），因此 session 目录、证书缓存和 SSH mux 复用都能跨工具调用
保持稳定。在 Codex 之外，CLI 会根据终端设备、父进程 PID 和工作目录推导出一个稳定
的标识，因此即使由同一个工具启动，两个 worktree 也会得到各自独立的路径。

### 退出码

| 退出码 | 含义 | 建议动作 |
|--------|------|----------|
| `0` | 成功（集群 healthy、凭据就绪或子命令成功） | 继续 |
| `1` | 通用运行错误（参数非法、mTLS/网络失败、Broker 错误、本地错误） | 查看 stderr，检查证书和 Broker 连通性 |
| `2` | 目标集群不存在（HTTP 404） | 读取错误 JSON 中的 `healthy_clusters` 并核对名称 |
| `3` | 目标集群不可用（`stale` / `offline`，HTTP 409） | 熔断，禁止重试，提示 `last_seen_at` 和 `healthy_clusters` |
| `3` | 凭据尚未上报（`credentials_unavailable`，HTTP 409） | 集群是健康的；Agent 会在重发间隔内重新上报 kubeconfig，稍后重试或重启该集群的 Agent |
| `4` | 未认证（没有客户端身份、证书过期或 HTTP 401） | 向运维方索取一次性 token 并执行 `sagax login`，不要重试 |
| `5` | SSH 被拒绝（已认证，但 Broker 策略拒绝该目标或 principal） | 联系运维方在 SSH 策略中授权，不要重试 |
| `6` | `sagax ssh <target> --check` 判定节点不可达或存在 critical 项 | 健康结论而非熔断；阅读 JSON 输出里的 `checks` |

`sagax exec` 和 `sagax ssh` 会原样透传子进程退出码。`sagax ssh <target> --check`
不会执行子命令，所以它的 `6` 是 sagax 自己给出的。缺少或过期的客户端身份会在
stderr 中报告，并附带一条可直接执行的 `sagax login` 命令。

## Codex skill 与规则

CLI 内嵌了一份 Skill 和一份 `AGENTS.md` 约定，用来教会 Codex 上面的流程：先发现、
只用 `healthy` 集群和 SSH 目标、遇到退出码 `3`（不可用）、`4`（没有客户端身份：
索取一次性 token，不要重试）和 `5`（SSH 策略拒绝）就停止、怀疑节点 OS 有问题时用
`sagax ssh <target> --check` 检查节点健康、永远不碰 `~/.kube/config`、
`~/.ssh/config` 和 `~/.ssh/known_hosts`。

```bash
sagax skill print                           # 查看内嵌的 SKILL.md
sagax skill install --scope project         # 默认：.agents/skills/sagax/SKILL.md
sagax skill install --scope user            # ~/.codex/skills/sagax/SKILL.md

sagax instructions                          # 打印 AGENTS.md 约定
sagax instructions --write --scope project  # 写入当前目录的 AGENTS.md 块
sagax instructions --write --scope user     # ~/.codex/AGENTS.md
```

- `--scope project`（默认）写入当前目录，所以要在启动 Codex 的仓库里执行。写入
  的内容包裹在 `<!-- sagax:begin -->` / `<!-- sagax:end -->` 标记之间，重复执行
  只会替换已有 `AGENTS.md` 中的这一块。
- `--scope user` 写入 `~/.codex`，对该用户的所有 Codex session 生效。只有在你
  接受修改 `~/.codex` 时才使用它。

连接参数来自 `~/.config/sagax/config.json` 或 `SAGAX_*` 环境变量，因此配置文件
就位后，Codex session 不需要再做任何逐 session 的设置。安装前可以用
`sagax skill print` 和 `sagax instructions` 先检查将要写入的内容。

**不装 `sagax` 二进制。** 同样的两个文件就在仓库的
[`skills/sagax`](../skills/sagax) 目录里，可以直接让 Codex 从仓库安装（让它安装
`dinoallo/sagax` 的 `skills/sagax` 路径；遵循 `skills/<name>/SKILL.md` 约定的
工具，例如 `npx skills add dinoallo/sagax`，也可以）。`skills/sagax/AGENTS.md`
是一段需要自己粘贴进 `AGENTS.md` 的内容。有二进制时优先用
`sagax skill install`，它写出的版本总是和 CLI 一致。

### 持久化 Codex 审批规则

Codex 需要访问 Broker，因此 `sagax` 会在沙箱外运行。在默认的
`network_access = false` 配置下，每次调用都会弹出审批。CLI 可以为日常子命令
安装一条持久化的 `prefix_rule`：

```bash
sagax rules print                    # 先检查将要安装的规则
sagax rules install --scope user     # 默认：$CODEX_HOME/rules/sagax.rules
# 或者，在 .codex 层已被信任的仓库里：
sagax rules install --scope project  # ./.codex/rules/sagax.rules
```

默认规则覆盖 `ls`、`discover`、`status`、`use`、`exec` 和 `ssh`：

```python
prefix_rule(
    pattern = ["sagax", ["discover", "exec", "ls", "ssh", "status", "use"]],
    decision = "allow",
    justification = "Allow sagax commands outside the sandbox without prompting: discover, exec, ls, ssh, status, use",
)
```

安装后重启 Codex，然后用下面的命令验证匹配结果：

```bash
codex execpolicy check --pretty \
  --rules ~/.codex/rules/sagax.rules \
  -- sagax status --json
```

- `--scope user` 写入 `~/.codex/rules/`（或 `$CODEX_HOME/rules/`），对该用户的
  所有 Codex session 生效。
- `--scope project` 写入当前目录的 `.codex/rules/sagax.rules`。Codex 只在项目
  `.codex` 层被信任时才加载项目规则。
- `allow` 表示匹配的命令会在沙箱外运行且不再提示。`sagax exec` 会用
  cluster-admin 凭据执行任意 `kubectl` 命令，`sagax ssh` 会在集群节点上执行命令，
  所以安装前请先检查规则。可以用 `--decision prompt` 保留逐次确认，或用
  `--subcommands` 缩小前缀范围。
- 规则只匹配单条简单命令的前缀。请把全局 flag 放在子命令之后
  （`sagax ls --json`，而不是 `sagax --config ... ls`），并避免 shell
  重定向（`<`、`>`）、管道（`|`）、命令替换（`$(...)`）、行内环境变量和通配符
  （`*`、`?`）。在 Codex 中：
  - 优先使用 `sagax exec <cluster> -- ...`、`sagax ssh <target> [--mux] -- ...`
    和 `sagax ssh cp ...`，不要使用 `export KUBECONFIG="$(sagax use ...)"`
    或裸 `ssh -F "$SAGAX_SSH_CONFIG"`。
  - 用 `--stdin-file` / `--stdout-file` 替代 `<` / `>`。需要对大量输出运行
    `rg`、`jq` 或 `python3` 时，先用 `--stdout-file /tmp/out.json` 落盘，再在
    **沙箱内**检查该文件，不要拼管道，也不要通过 `sagax exec` 把过滤脚本放到
    沙箱外运行。
  - 做集群内部 HTTP 探测且不触发重定向审批时，可用
    `sagax ssh <target> --user root -- curl -fsS http://...`（按需加
    `--stdin-file` / `--stdout-file`），或经 Kubernetes API server service
    proxy 执行 `sagax exec <cluster> -- kubectl get --raw /api/v1/namespaces/<ns>/services/<svc>:<port>/proxy/<path>`。
- 重复执行 `sagax rules install` 只会替换标记块，同一文件里的其他规则会保留。
  删除标记块即可移除该规则。

## Session 隔离

- 未设置 `SAGAX_SESSION_ID` 时，在 Codex 中 CLI 使用 `CODEX_SESSION_ID`（或
  `CODEX_THREAD_ID`），因此缓存和 mux 复用可以跨工具调用保持稳定。在 Codex 之外，
  CLI 根据终端设备、父进程 PID 和工作目录推导稳定的标识，因此即使由同一个工具
  启动，两个 worktree 也会得到各自独立的文件。
- kubeconfig 位于 `/tmp/sagax-<session>-<cluster>/kubeconfig`（目录 `0700`，
  文件 `0600）。`~/.kube/config` 永远不会被读写。
- SSH session 文件位于 `/tmp/sagax-<session>-ssh-<target>/`（目录 `0700`，文件
  `0600`）。`~/.ssh/config` 和 `~/.ssh/known_hosts` 永远不会被读写。
- `SAGAX_CACHE_TTL`（默认 `5m`）：未变化的 session kubeconfig 会被原地保留，
  而不是每次 `sagax use` 都重写；但每次仍会向 Broker 查询集群状态。
- `sagax exec` 在注入当前 session 的 `KUBECONFIG` 之前，会清除外部
  `KUBECONFIG`、`SAGAX_CLUSTER`、`SAGAX_ENROLL_TOKEN` 以及 Helm 连接覆盖变量
  （`HELM_KUBE*`）。
- 不要把 session kubeconfig 复制进仓库，也不要打印到日志里。
