# GoChainKit 集成（账户 v1）

`wallet/account` 属于 GoChainKit 根模块，包路径为（`github.com/lengzhao/GoChainKit/wallet/account`），用 WalletKit 的 `Sign` 流程签 GoChainKit 分片平台的账户 v1 交易。对齐 GoChainKit `docs/sharding/wallet.md`。

## 复用而不重写

| 内容 | 来源 |
|---|---|
| 交易类型与规范编码 | GoChainKit `model/account.Transaction`（`SigningPayload`，验签后通过 `wallet/account.EncodeSigned` 输出） |
| 签名域 | `account.Domain(ShardChainID)` = `{Chain, "account/tx", "1"}` |
| 交易 ID | `account.Wrap(tx, chain)`：`sha256("gochainkit/account/tx/v1\0" ‖ chain ‖ CBOR)` |
| 密钥与签名 | WalletKit `keystore`（加密文件 / 内存）和 `keystore/signer`，兼容旧 GoChainKit 密钥文件 |
| 本地验签 | `keystore/ed25519.Verifier`，与节点同一实现 |
| 回执格式 | `client/account.DecodeReceipt`、`account.ReceiptMessages` |

## 交易准备和读取

原生 SPC 转账和合约交易共用 `webauthn.PrepareAccount` 与 `Freeze`。转账展示本金，合约展示授权金额与手续费上限之和。两者都在创建支付请求前检查可用余额，不需要额外的 passkey 授权。

发布源码时读取执行片的 `publication`，用 GoChainKit 的 `PublicationConfig` 核对编译器、运行时、源码上限和计费参数。缺少配置或不匹配时停止准备交易。合约详情使用 `client/account.LoadContract` 在同一锚点读取元数据和源码，仅 Active 状态加载 ABI。哈希一致性检查不提供独立的共识证明。

Explorer JSON v2 的区块摘要用 `TxCount` 表示交易数。交易列表仅由详情页单独返回。

## 依赖方向

GoChainKit 单向依赖 WalletKit 根模块。账户适配器的导入路径为 `github.com/lengzhao/GoChainKit/wallet/account`，包名为 `accountwallet`，下例使用别名 `gochainkit`。终端示例见 [examples/terminal](../../examples/terminal)。

离线适配器实现 WalletKit 的 Adapter。它与账户 SDK 共用平台描述、费用计算、签名交易编解码和模型验签规则。合约 ABI 由链侧的 common/contractabi 解析。网络请求由 wallet/account/gateway 交给 client 层，浏览器授权由 passkey 和 webauthn 子包处理。

- [原生 SPC 示例](../../examples/gck/README.md)
- [本地双分片钱包](localhost-wallet.md)
- [合约交易](../../wallet/account/SOURCE.md)
- [Snap 示例](../../examples/snap/README.md)

## 用法

```go
// gateway 和 gckks 分别导入 wallet/account/gateway 和 wallet/account/keystore
gw := &gateway.Gateway{Base: "http://127.0.0.1:47999"}
p, _ := gw.Platform(ctx)                       // 各片 ShardChainID 与费表
// kssigner 来自 WalletKit/keystore/signer，core.ID 来自 GoChainKit/core
ks, _ := kssigner.New[core.ID](kssigner.Config{KeyID: "account-000"}, kssigner.Deps{Store: encryptedStore})
signer := gckks.Signer{S: ks}
acct, _ := signer.Owner(ctx, p)               // 同一地址在每条链上各有独立账户

tx := gochainkit.Tx{Kind: gochainkit.KindTransfer, Shard: account.ShardID(1), Nonce: n + 1, To: to, Amount: 100}
tx.Fee, _ = p.Quote(tx)                         // 按执行链报价
signed, err := gochainkit.Sign(ctx, p, acct, tx, signer)          // 可换成 passkey.Guard(signer, auth)
adm, err := gw.Submit(ctx, signed)              // 网关按签名中的 Shard 路由，节点解码并验签
receipt, err := gw.Wait(ctx, signed)            // 等确认，并用 CheckReceipt 核对回执属于这笔交易
```

签名前拒绝（不调用签名器）：缺少 `Shard`、片号或目的片超出平台、目的片等于执行片、费用低于执行链报价、nonce 为 0、账户不属于该平台、地址与公钥不符、交易公钥不是账户公钥。

`gckks.Signer` 只签账户 v1 的签名信封（`Purpose = "account/tx"`、`Version = "1"`），不会被用来签共识投票等其他域。

## 授权与链上签名

| | 谁 | 签什么 |
|---|---|---|
| 链上签名（必需） | GoChainKit 账户密钥 `ed25519/gck-domain-v1`，在 GoChainKit keystore 内 | 执行链域下的规范交易 CBOR，节点验签 |
| 授权（可选） | 用户 passkey（WebAuthn，UV） | `Adapter.SigningBytes`：信封 = 前缀 ‖ 执行链 ID ‖ 用途 ‖ 版本 ‖ 规范交易，覆盖片号、目的片、费用、nonce、金额 |

`passkey.Guard(gckks.Signer, auth)` 只在信封与批准内容一致时才调用 keystore，且以 Store 为准只能用一次。批准后改片号、费用或 nonce 返回 `ErrUnauthorized`，keystore 不会被调用。不用 passkey 时直接传 `gckks.Signer`。

## 回执核对

`CheckReceipt` / `Gateway.Wait` 要求回执与交易 ID 和执行片一致，并且有区块：

- 链内转账使用成功回执且无出站消息；
- 跨片转账：回执携带首跳信封，核对 `Origin` = 执行片、`OriginTx` = 交易 ID、`Dst` = 目的片，以及付款方、收款方和金额。它只证明源链扣款并发出了消息，**不证明目的链到账**。
- 合约：`account.Receipt`。

## 测试

```sh
(cd wallet/account && go test -race ./...)    # 单元：节点引擎验签、篡改、签名前拒绝、回执、passkey
scripts/gochainkit-e2e.sh                       # 真实节点：使用当前检出的源码，起 2 片 × 1 节点 + 网关
```

| 测试 | 覆盖 |
|---|---|
| `TestNodeVerifiesExplicitShardTransaction` | 用 GoChainKit keystore 签 shard 1 转账和 2→1 跨片；执行片的 `account.Engine.DecodeTransaction` 接受，交易 ID 一致；另一片返回 `WrongShardError{Expected}` |
| `TestNodeRejectsTampering` | 签名后改 / 删 `Shard`，改 / 删 `DstShard`，改 `Fee`（升或降）、`Nonce`、`Amount`，节点均拒绝；用他链 ID 签名，节点和 Adapter 都拒绝 |
| `TestRejectedBeforeSigning` | 10 种非法请求在签名器被调用前失败 |
| `TestKeystoreSignerScope` | 原始字节、其他用途的域、带尾随字节的信封都被拒签 |
| `TestCheckReceipt`、`TestCheckCrossShardReceipt` | 回执属于其他交易、其他片、无区块、类型不符，或信封的来源、交易、目的、金额、收款方不符时拒绝 |
| `TestOptionalPasskeyAuthorization` | passkey 批准后改片号、费用、nonce 被拒；批准的交易签一次且节点接受；第二次使用和过期被拒；不用 passkey 也能签 |
| `TestLiveNetwork`（e2e 脚本） | 验证片内交易与跨片到账。 |

## 跨片到账与终局

源片回执确认后，用 `gw.Track(ctx, signed.Shard, signed.ID, "arrived", 10*time.Minute)` 等待到账。检查错误和 `Reached`，观察超时可能只返回部分历史。目标可选 `included`（源片已包含）、`arrived`（目的片已到账）或 `final`（两片均已终局）。到账后仍可能重组。普通分片 PoA 等待 `arrived`，启用 BatchBFT 才使用 `final`，可检查同一次跟踪的 `History`。默认 300 秒的处理延迟不保证在该时间内达到终局，见[钱包跟踪](../sharding/wallet.md)。

`gw.Transfer(ctx, origin, id)` 读取一次。持有签名交易时，用 `gw.TransferOf(ctx, platform, signed)` 在执行链上重算 ID，并核对目的片和金额。两者均用返回值的 `Stage()` 判断当前阶段。GoChainKit 客户端负责相邻分片、实际处理槽位和规范块证据检查。网关缺少查询接口时返回 `gateway.ErrNoTransferQuery`，不会用余额推断到账。

双片脚本在源片回执后等待到账，再按签名交易复查当前视图。证据文件分别记录跟踪历史和复查结果。
