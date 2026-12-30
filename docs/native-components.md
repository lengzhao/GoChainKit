# BTC/ETH 原生交易库

本层复用成熟实现，不引入新的交易模型。`model/bitcoin/adapter` 使用 btcd 的 `wire/v2`、`txscript/v2`；`model/evm/adapter` 使用 go-ethereum 的 `core/types`。调用方直接获得上游原生交易类型，可继续调用上游签名、地址、脚本构造等能力。适配器只负责有界严格编解码和明确的验证入口。

当前固定 wire/v2 与 txscript/v2 为 v2.0.0，go-ethereum 为 v1.17.10；更新依赖时需要重新验证上游语义。BTC 更新版模块要求 Go 1.26.10，本次保持仓库 Go 1.26.1 工具链。Geth 的 core/types 会引入原生交易所需的密码学依赖，但不会启动 Geth 客户端。

## 直接复用

```go
btc, err := bitcoin.New(bitcoin.Config{})
// 检查 err；raw 是 Bitcoin 原生交易字节。
tx, err := btc.Decode(raw) // *wire.MsgTx
err = btc.VerifyScripts(ctx, tx, prevouts) // map[wire.OutPoint]*wire.TxOut

eth, err := ethereum.New(ethereum.Config{ChainID: "1337"})
txETH, err := eth.Decode(rawETH) // *types.Transaction
sender, err := eth.Sender(ctx, txETH) // common.Address
```

导入路径分别为 `github.com/lengzhao/GoChainKit/model/bitcoin/adapter` 和 `github.com/lengzhao/GoChainKit/model/evm/adapter`。上例省略常规错误处理，实际应用应逐次检查。适配器没有 I/O 和关闭资源，可并发调用；调用期间不得并发修改交易、prevout 或输入字节。Decode/Encode 返回调用方拥有的数据。

BTC 默认交易限额 4 MiB，脚本使用上游 `StandardVerifyFlags`。可通过 `Config.ScriptFlags` 显式指定上游标志（指针值 0 表示不启用标志）；这是脚本策略选择，不是完整 Bitcoin 共识验证。ETH 默认限额 1 MiB，要求显式正的十进制 uint256 chain ID。两者可配置的本地交易限额上限为 4 MiB。

## 验证边界

BTC 脚本验证仅证明交易在**调用方提供的 prevout** 下通过脚本策略；不证明输出真实存在、未花费，不验证全套金额、费用、成熟期、timelock 或区块上下文规则。`decode` 只验证编码，不证明交易有效。BTC witness 保留在交易编码里，txid 仍按上游定义不包含 witness。

ETH sender 拒绝未签名、无重放保护和错误 chain ID 的交易。签名恢复使用上游 LatestSignerForChainID，不按区块高度判断交易类型是否已激活，也不验证余额、nonce、费用、intrinsic gas 或执行结果。支持某类型的编码与恢复不意味着已验证 blob sidecar 等附加数据。

有状态执行、出块、持久化和节点同步见[原生模型完整自定义链](native-chains.md)。两个 adapter 均为直接调用的 Go 库，无需插件注册。

Ethereum 工具和 EVM 模型共享 `model/evm/adapter.Codec` 的 canonical 编解码；工具保留 LatestSigner，EVM 保留 London 准入策略。模型冻结并缓存解析结果，但执行时仍校验当前实例策略及真实链状态。EVM 的私有 `stateSession` 负责独立 rawdb/trie 的恢复、预算、提交、差量和关闭，不改变账本持久格式。

## Nano (XNO)

`model/nano/adapter` 适配 Nano 状态区块：规范 JSON 编解码、`nano_`/`xrb_` 地址（BLAKE2b-40 校验和）和 raw 金额（1 XNO = 10^30 raw，十进制字符串，使用 `big.Int`）。

```go
xno, err := nano.New(nano.Config{})
// 检查 err；raw 是状态区块的规范 JSON。
block, err := xno.Decode(raw) // *nano.Block
pub, err := nano.AddressToPublicKey("nano_...")
```

导入路径 `github.com/lengzhao/GoChainKit/model/nano/adapter`。默认交易限额 1 MiB，可配置上限 4 MiB。`Decode` 拒绝未知字段、多余字节和非规范编码；`ParseRaw` 只接受 0 到 2^128−1 范围内的十进制 raw 整数，除 0 外禁止前导零。

解码校验 `state` 类型、账户与代表地址、32 字节 `previous`/`link`、64 字节签名、8 字节 work 和十进制 `balance`。它不验证签名、工作量、链上存在性或确认状态；这些属于节点 RPC 和执行模型。

对接 [Nano RPC 的 block_create](https://docs.nano.org/commands/rpc-protocol/#block_create) 时，将响应中的 `block` 对象单独传给 `DecodeRPC`。它允许空白和字段重排，检查可选的 `link_as_account` 与 `link` 一致，拒绝重复字段、其他扩展字段和尾随数据。再调用 `Encode` 可得到本库固定字段顺序的紧凑 JSON，不保留派生字段。
