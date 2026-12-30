# localhost 多分片 SPC 钱包

此入口用于 GoChainKit 本地测试资金。在线模式连接真实网关，SPC 批准后会提交交易；不传配置仍是原来的内存演练。

## 快速启动

需要 Go 1.26.1+、Node 22+（自动化浏览器验证用）、本地 GoChainKit 双片节点及网关。适配器与节点使用当前仓库的账户 v1 API。

已有网络时，复制 `examples/passkey/localhost.example.json`，将 `gateway` 改为网关 loopback 地址，`keystore` 改为网络生成的 faucet/keys **绝对路径**，`key` 为已注资测试账户。只支持 `http://localhost` 或 loopback IP 的网关，拒绝重定向。配置不包含密码或私钥。

```sh
export GOCHAINKIT_KEYSTORE_PASSWORD='your-local-network-test-password'
cd examples/passkey
go run . -config /absolute/path/to/wallet.json
# 打开 http://localhost:8080
# 改端口时两个参数一起改：
# go run . -config /absolute/path/to/wallet.json -addr localhost:8890 -origin http://localhost:8890
```

在线钱包只监听 loopback，RP ID 必须为 localhost，origin 必须为 http://localhost。钱包后端访问网关，浏览器不需要节点 CORS，也不会收到账户私钥。测试账户使用 GoChainKit 已有的加密 keystore 和密码环境变量，沿用节点的密码，不修改已有密钥。

没有网络时，可运行：

```sh
# 仓库根目录；默认建立独立 2片 × 1节点，API 48100、48200，网关 48999。
# 默认自动停止网络；KEEP=1 保留，DIR 请使用未存在的绝对目录。
DIR=/tmp/walletkit-drill KEEP=1 scripts/localhost-wallet-e2e.sh
cd examples/passkey
export GOCHAINKIT_KEYSTORE_PASSWORD=development-only-change-me
go run . -config /tmp/walletkit-drill/wallet.json
```

脚本默认克隆适配器锁定版本。已有源码时设置 `GOCHAINKIT_SRC=/absolute/path/to/GoChainKit`；请保证源码版本与锁定版本相同。`API_PORT`、`P2P_PORT`、`GATEWAY_PORT` 可避开其他本地环境；分片间端口步长为 100。脚本需 bash、python3、curl、git；未传密码时仅为新建隔离测试网络使用上述公开开发密码。

## 页面操作

1. 核对顶部的“在线”、网关、平台 ID 和账户。选择执行分片，余额与 nonce 随片刷新，错误时清空上次成功数据。目的片默认跟随切片，仍可显式更改。
2. 检测 SPC 能力，注册支付凭据。在线交易必须 SPC，普通 WebAuthn 对照按钮禁用；不会降级提交。
3. 输入完整收款地址和最小单位整数金额，点击“① 准备”。核对来源片、目的片、账户、金额、费用、nonce 和完整收款地址，再点“② 调起原生弹窗”。准备期间切片/改输入会作废原准备；原生身份验证期间切片也不会提交旧授权。
4. 批准后结果显示 `txID`、`shard` 和 `submitted`。点击“查询交易与回执”，确认 `transaction.status=confirmed`、回执 ID 与执行片一致。历史交易查询使用“交易执行分片”，不随当前账户分片更改。
5. 关闭/取消原生弹窗，不会向后端完成授权或提交。节点不可用时显示具体操作和分片；重新查询不会沿用旧余额。

提交请求或 finish 响应超时，不能认定未提交。保留操作编号，点“恢复提交结果”，取得固定交易 ID/执行片后查询。服务端在提交前保存恢复快照；结果仅在当前进程内保留 10 分钟，重启后不可恢复。切勿直接重做转账。浏览器结束付款界面失败不会覆盖服务端已返回的交易结果。

## 复现与证据

```sh
# 所有 Go 模块各自运行
(go test -race ./... && go vet ./...)
(cd wallet/account && go test -race ./... && go vet ./...)
(cd examples/passkey && go test -race ./... && go vet ./... && node --test online-ui.test.cjs)

# 真实双片 + HTTP 钱包 + 软件 SPC 认证器，对照直连节点账户和回执
DIR=/tmp/walletkit-http scripts/localhost-wallet-e2e.sh

# 同一网络生命周期内再运行真实 Chrome 的虚拟认证器 SPC 自动批准/取消
DIR=/tmp/walletkit-browser BROWSER=1 scripts/localhost-wallet-e2e.sh
# 可用 CHROME、PORT、DEVTOOLS 指定 Chrome 程序/钱包/调试端口
```

`test.log` 和 `evidence.jsonl` 保存逐片结果；浏览器证据在 `browser/browser-evidence.jsonl`，版本在 `browser/chrome-version.txt`。不归档生成的 keystore、密码或浏览器 profile。

2026-12-22 实测：macOS arm64，Go 1.26.1，GoChainKit `3e05f53d53b4`，双片各 1 节点，费用片 0 为 1、片 1 为 2。HTTP 流程在两片分别用 SPC payment.get 完成授权、提交和回执查询；各转出 10 后，余额分别减少 11/12，nonce 各加 1，另一片不变。逐片账户与各节点原生 `/v1/accounts/{address}` 一致。另用 Chrome 159.0.8154.108 headless、虚拟平台认证器、SPC autoReject/autoAccept 在两片各完成一次取消（余额/nonce 不变）和一次批准提交，均在对应片得到 confirmed 和 transfer 回执。浏览器及软件认证器结果不代表原生弹窗文字可见性或人工 Touch ID 验证。

## 浏览器与限制

- 桌面 macOS Chrome 或支持 SPC 的 Windows Chrome/Edge，需要可用的支付凭据。当前在线入口限定本机 localhost；手机/隧道不在本任务范围。
- Safari、Firefox 或环境检测为 SPC 不可用时明确拒绝，不转成普通 passkey。
- macOS Chrome 可能截断收款方地址，必须先核对页面完整地址。工具行尾号只是辅助；完整地址、金额、分片的**原生显示及 Touch ID/Windows Hello 人工观察仍须真机验收**。headless 的自动批准/取消与虚拟认证器只验证浏览器协议和页面流程。
- 用户与凭据、待授权操作、恢复结果都在钱包内存中；重启需重新注册凭据。测试账户密钥由配置的加密 keystore 持有。此示例不提供生产多用户登录/会话。
- 同一账户同一片的并行准备可能使用相同 nonce。节点拒绝冲突交易；钱包不自动改 nonce、改交易重签或重试。先查前一笔结果，再准备下一笔。
- 当前 Gateway 获取平台需所有配置片可达，因此一片故障可能阻止其他片准备新交易；账户单片查询独立报错。
- 跨片交易只把源链确认和首跳回执作为结果，不声称目的片到账或跨片终局。SPC 不支持任意合约内容展示。

停止保留网络：

```sh
SHARDNET_DIR=/tmp/walletkit-drill/net SHARDNET_BIN=/tmp/walletkit-drill/bin \
  /path/to/GoChainKit/scripts/shardnet.sh stop
# 网关 PID 在脚本最后输出；确认是本次测试的进程后停止。
```
