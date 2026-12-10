# 提案 0001：Enrollment CA 信任方式

- 状态： Proposed
- 日期： 2026-12-10
- 范围： `sagax login`、`internal/client`、`internal/cli`、enrollment 文档
- 相关： `docs/user-guide.md`、`docs/deployment.md`、`deploy/helm/sagax-broker`

## 摘要

`sagax login` 在发送一次性 enrollment token 之前必须先认证 Broker。目前它只接受
一种信任锚：通过 `--ca` 传入的 CA 文件，或者由 `sagax token new --ca ca.crt`
生成、内嵌在 token 文件 token 中的 CA 指纹。`kubectl create token`
（TokenReview）签发的 token 是不透明的 ServiceAccount JWT，无法内嵌 CA pin，
因此这类用户首次登录必须传 `--ca ca.crt`。

本提案增加三种互补的信任方式，并修复没有提供信任锚时的误导性报错：

1. **系统根证书回退**：Broker 证书由公共 CA 签发时，`sagax login` 不需要
   `ca.crt`。
2. **`--ca-pin` / `SAGAX_CA_PIN`**：运维只需分发 CA 的 SHA-256 指纹，而不是
   完整证书。
3. **显式 TOFU（trust-on-first-use）引导**：仅用于隔离测试环境，首次连接会
   固定 CA，并在 stderr 打印醒目警告。

三项都是客户端改动，向后兼容。现有 `--ca` 和 token 内嵌 pin 的行为不变。TOFU
永远不会成为默认行为。

## 背景

Broker 使用 TLS 1.3，普通端点强制要求客户端证书；`/v1/enroll` 是例外，因为
调用方此时还没有客户端证书。从 CLI 的角度看，CA 证书有两个作用：

- 它是 Broker **服务端**证书的信任根。CLI 用它校验证书链和请求的主机名，然后
  才发送 enrollment token。没有它，网络攻击者可以截获首次登录、窃取一次性
  token，并用自己的密钥完成注册。
- 登录后它保存在 `~/.config/sagax/identity/ca.crt`，后续所有命令都复用它。
  CA 是公开信息，只有 Broker 持有 `ca.key`。同一个 CA 也用于签发 enrollment
  之后发放的客户端证书。

token 文件方式已经解决过这个引导问题：`sagax token new --ca ca.crt` 把 CA
证书的 SHA-256 内嵌进 token，CLI 用这个 pin 校验 Broker。TokenReview token 做
不到这一点，因为它的内容由 Kubernetes API server 控制。

### 当前行为与缺陷

`internal/client.loadTLSConfig` 在构建 TLS 配置前要求 CA 文件或 CA pin。当前
判断是：

```go
if cfg.CAFile == "" && len(cfg.CAPin) == 0 && !cfg.AllowNoClientCert {
    return nil, fmt.Errorf("a CA bundle or a pinned enrollment token is required")
}
```

enrollment 时 `AllowNoClientCert` 为 true，所以这个判断不会触发，代码随后调用
`os.ReadFile("")`，最终打印：

```text
sagax: read CA file: open : no such file or directory
```

这条信息没有告诉用户该传哪个参数。这个检查应该对所有 TLS client 生效，无论
是否要求客户端证书。

## 目标

- 存在安全替代方案时，让 `sagax login` 无需单独的 `ca.crt` 也能成功。
- 永远不静默跳过证书校验。
- 产生可操作的错误信息，列出所有支持的信任锚。
- 保持现有 token 文件 pin 行为和 `--ca` 行为不变。
- 不修改 Broker。

## 非目标

- 改变 Broker 证书的签发方式（cert-manager、公共 CA 签发、轮换私有 CA）。
- 把 TOFU 变成默认行为，或隐藏它的警告。
- 按用户区分的 ServiceAccount 身份。TokenReview 目前只接受一个
  ServiceAccount，所有 TokenReview 用户共享
  `system:serviceaccount:<namespace>:<sa>`。这属于另一个提案。
- 在 `config.json` 中为普通命令保存 CA pin。登录会保存 enroll 响应返回的
  Broker CA，后续命令继续使用 `ca_file`。

## 方案一：系统根证书回退

### 设计

当 `sagax login` 没有显式 CA 文件、也没有 CA pin 时，用
`x509.SystemCertPool()` 构建 TLS 配置，而不是立即失败。主机名校验和 TLS 1.3
仍然生效。如果 Broker 证书由公共 CA 签发（例如 Let's Encrypt），无需额外参数：

```bash
sagax login https://broker.example.com:8443
```

如果 Broker 使用私有 CA，而操作系统不信任它，握手会失败并返回
`x509: certificate signed by unknown authority`。CLI 把这个错误映射为提示：

```text
sagax: the broker certificate is not trusted by this system's root store.
Pass --ca ca.crt, or --ca-pin <sha256>, or use --trust-on-first-use only in
an isolated test environment.
```

### 范围

只对 `sagax login` 启用回退。普通命令从登录写入的配置中读取 `ca_file`；如果
文件缺失，仍然按现有逻辑报错。这样可以把影响范围控制在最小，避免让现有私有
CA 用户感到意外。

### 安全性

系统根证书是标准信任库。使用它不是降级：Broker 证书仍必须链到操作系统信任
的根，并匹配请求的主机名。私有 CA 会失败。企业 MITM 代理安装自己的根证书属于
操作系统层面的信任决定，不是 sagax 的决定。

### 测试

- 单元测试：注入自定义 `*x509.CertPool`（给 `client.Config` 增加用于测试的
  `SystemRoots` 字段），断言池内证书被接受、池外证书被拒绝。
- 单元测试：断言 "unknown authority" 错误被映射为上面的提示。
- 集成测试：`httptest.NewTLSServer`，把证书加入测试池；不带 `--ca` 登录成功。
- E2E：`main-test` 使用私有 CA，无法覆盖该路径。文档中说明这个限制。

## 方案二：`--ca-pin`

### 设计

增加全局参数和环境变量：

```text
--ca-pin <sha256>       Broker CA 证书的 SHA-256
SAGAX_CA_PIN=<sha256>   等价的环境变量
```

接受小写或大写十六进制，允许 `:` 分隔符，允许可选的 `sha256:` 前缀。统一
归一化为 32 字节。校验器已经存在：`client.pinnedVerifier` 会在 peer 证书链中
查找 SHA-256 与 pin 匹配的证书，把它作为根，并针对请求的 server name 校验
叶子证书。

运维可以用下面的命令计算并分发指纹：

```bash
openssl x509 -in ca.crt -noout -fingerprint -sha256
```

`sagax token new --ca ca.crt` 也应该打印它内嵌的 pin 值，方便运维把指纹和
token 放在同一条消息里。

### 优先级

定义一个确定性的顺序并写进文档：

1. `--ca ca.crt`：使用完整 CA 文件。如果 token 带 pin，或者同时提供了
   `--ca-pin`，交叉检查文件中是否存在与 pin 匹配的证书。不匹配则失败。
2. `--ca-pin`：使用 pin 校验器。
3. token 内嵌 pin：使用 pin 校验器。
4. 系统根证书：使用 `x509.SystemCertPool()`。
5. 否则：失败，并返回可操作的错误。

`--ca` 和 `--ca-pin` 同时出现只用于交叉检查。token 内嵌 pin 与不同的
`--ca-pin` 同时出现是致命冲突。这样可以避免过期 token 静默选择另一个 CA。

显式传入的 `--ca` 文件不存在时应当报错，不要静默回退到 token pin 或系统根
证书。旧配置里的 `ca_file` 失效时仍然可以回退到 token pin，因为配置不是本次
调用中用户的显式决定。

### 安全性

CA 指纹是公开信息，不是秘密，可以带外分发。它比完整证书短，可以和 Broker
URL、一次性 token 放在一起。轮换 CA 时需要在 Broker 证书变更前分发新的 CA
或 pin。

### 测试

- 单元测试：解析合法和非法的 pin 格式；拒绝错误长度和非十六进制。
- 单元测试：pin 校验器接受匹配的 CA，拒绝错误 pin，拒绝主机名不匹配。
- 集成测试：`--ca-pin` 登录成功；错误 pin 登录失败；`--ca` 加不匹配 pin
  失败。
- `main-test` E2E：使用私有 CA 指纹；`--ca ca.crt` 和
  `--ca-pin <fingerprint>` 都必须工作。

## 方案三：显式 TOFU 引导

### 设计

增加仅用于 login 的参数：

```text
--trust-on-first-use   首次连接接受 Broker CA 并固定它
SAGAX_TRUST_ON_FIRST_USE=true
```

行为：

1. 用 `InsecureSkipVerify=true` 完成 TLS 握手，但通过
   `VerifyPeerCertificate` 捕获 peer 证书链。
2. 用 Broker URL 校验叶子证书的主机名。主机名校验仍然必须执行；只跳过证书链
   校验。
3. enrollment 完成后，用捕获的证书链作为中间证书，验证捕获的叶子证书能够
   链到 Broker 返回的 CA。无论服务端发送的是根证书还是只有中间证书，这种方式
   都能工作，并且能确保保存的 CA 确实验证了引导期间看到的证书。链验证失败则
   失败。
4. 把返回的 CA 写入 `~/.config/sagax/identity/ca.crt` 并保存配置。后续命令
   使用正常的 CA 文件路径，不再走 TOFU。
5. 在 stderr 打印警告，包含固定的指纹，并提示用户带外核对。

TOFU 只在没有可用 CA 时生效。如果 CA 已存在，要求 `--force` 才能重新固定；
否则攻击者可以诱使用户替换已固定的 CA。`--trust-on-first-use` 与 `--ca` 或
`--ca-pin` 同时使用是致命错误，因为显式信任锚已经定义了信任。

### 安全性

TOFU 在首次连接时容易受到中间人攻击：攻击者可以出示自己的证书，获取一次性
token，然后转发 enrollment 或自己使用 token。因此这个参数是 opt-in、仅限
login、并且会打印醒目警告。它只适用于通过可信网络访问 Broker 的隔离测试环境。
绝不能由 agent 或脚本在没有人工决定的情况下启用。

### 测试

- 单元测试：捕获证书链、推导 CA、写入文件并打印警告。
- 单元测试：主机名不匹配仍然失败。
- 单元测试：第二次连接使用固定的 CA，并拒绝另一个 CA。
- 集成测试：自签名 `httptest` 服务；首次用 TOFU 登录成功，第二次不带 TOFU
  使用固定的 CA，换一个证书的服务端失败。
- E2E：不要对 `main-test` 运行 TOFU。只在一次性环境中测试。

## 考虑过的其他方案

- **始终要求 `--ca`（现状）。** 不采用：这正是本提案要消除的摩擦，而且当
  Broker 证书由公共 CA 签发时没有必要。
- **把 CA pin 内嵌进 ServiceAccount token。** 不可行：token 内容由 Kubernetes
  API server 控制。
- **复用 kubeconfig 的 CA。** 只有当 Broker 证书和 Kubernetes API server 使用
  同一个 CA 签发时才可行。Chart 不保证这一点，而且会把 Broker 的 PKI 和集群
  PKI 耦合在一起。
- **通过明文 HTTP 获取 CA。** 这相当于传输更弱、没有主机名校验的 TOFU；不
  采用，改为显式的 TLS TOFU 方案。
- **只支持公共 CA。** 对 `main-test` 这类私有 CA 部署没有帮助。

## 推荐默认值

三项都实现，行为如下：

- 不带参数的 `sagax login` 先使用系统根证书；私有 CA 会失败并给出提示。
- `--ca-pin` 是私有 CA 的推荐低摩擦路径：运维发送 Broker URL、一次性 token
  和一行 64 字符的指纹。
- `--ca ca.crt` 仍然是最显式的路径，也是 break-glass 选项。
- `--trust-on-first-use` 只用于隔离环境，绝不会因为缺少其他参数而被隐式
  启用。

## 实施计划

1. **修复信任锚检查。** 在 `internal/client.loadTLSConfig` 中，即使
   `AllowNoClientCert` 为 true，也要求 CA 文件、CA pin、系统根证书或 TOFU。
   返回可操作的错误，而不是调用 `os.ReadFile("")`。
2. **增加 pin 传递。** 给 `cli.Options` 增加 `CAPin []byte`，解析
   `--ca-pin`/`SAGAX_CA_PIN`，传给 `client.Config.CAPin`。复用
   `pinnedVerifier`，不要增加第二套校验器。
3. **增加系统根证书。** 给 `client.Config` 增加 `UseSystemRoots bool`（以及
   用于测试的 `SystemRoots *x509.CertPool`）。只在 enrollment 时设置。把
   `x509.UnknownAuthorityError` 映射为提示。
4. **增加 TOFU。** 给 `client.Config` 增加 `BootstrapTOFU bool` 和线程安全的
   证书链捕获。在引导期间只做主机名校验，enrollment 后推导并保存 CA，打印
   警告。重新固定必须经过 `--force`。
5. **打印内嵌 pin。** `sagax token new` 使用 `--ca` 时打印 SHA-256 值，而不是
   只打印 `ca_pin: embedded`。
6. **测试。** 为优先级、pin 格式、系统根证书、unknown-authority 提示、TOFU
   固定和重新固定保护增加单元与集成测试。保持现有 token pin 测试通过。
7. **文档。** 更新 `docs/user-guide.md`、`docs/deployment.md`、两个 broker
   README、`deploy/helm/sagax-broker/templates/NOTES.txt` 和内嵌 skill。补充
   zh-CN 版本。记录优先级表和 TOFU 警告。
8. **发布。** 不修改 Broker。CLI 改动一起发布；参数是新增的。现有显式传
   `--ca` 的用户行为不变；省略它的用户会走新的回退和提示。

## 安全考虑

- **不静默降级。** 系统根证书、CA 文件和 pin 都会校验证书链和主机名。只有
  显式 TOFU 跳过证书链校验，而且它仍然校验主机名。
- **常量时间 pin 比较。** `pinnedVerifier` 已经使用
  `subtle.ConstantTimeCompare`，保持不变。
- **CA 轮换。** 在轮换 Broker 证书前分发新的 CA 或 pin。TOFU 用户必须用
  `--force` 重新固定，并带外核对新的指纹。
- **token 窃取。** TOFU 会把一次性 token 暴露给首次连接的攻击者。文档中说明
  只要存在带外渠道，就优先使用 `--ca-pin`。
- **系统根证书库。** 由操作系统管理员控制。不要向其中加入应用专用根证书。
- **日志。** 登录时记录信任方式（`ca_file`、`ca_pin`、`token_pin`、
  `system_roots`、`tofu`）。绝不记录 token 或私钥。

## 未决问题

- 当 `ca_file` 缺失时，系统根证书回退是否应该作用于普通命令，还是仅限 login？
- `config.json` 是否应该增加 `ca_pin` 字段，让普通命令无需 CA 文件也能使用
  pin？登录目前会保存 CA，所以可能没有必要。
- TOFU 是否需要对非交互式调用额外要求 `--yes`？
- `sagax token new` 是否应该默认打印 pin，还是只通过参数打印？
- 是否增加 `sagax ca pin --ca ca.crt` 辅助命令？
- Broker 是否应该通过未认证端点暴露 CA 指纹？没有带外比对，它仍然不可信。

## 请求决策

- 批准三项方案以及上面的优先级顺序。
- 确认系统根证书回退仅限 login。
- 确认 TOFU 参数名，以及重新固定需要 `--force`。
- 确认按用户区分的 ServiceAccount 身份仍作为单独提案。

## 验收标准

- Broker 证书链到系统根时，`sagax login https://broker` 不带 `--ca` 也能成功。
- `sagax login --ca-pin <sha256>` 成功，错误 pin 失败。
- `sagax login --trust-on-first-use` 固定 CA、打印警告，后续命令使用固定的
  CA。
- 没有信任锚时产生一条可操作的错误，列出 `--ca`、`--ca-pin` 和
  `--trust-on-first-use`。
- 现有 token 文件 pin 和 `--ca` 行为不变。
- `go test ./...`、`go vet ./...`、`gofmt` 和 `make helm-test` 通过。
- 英文和 zh-CN 文档描述相同行为。
