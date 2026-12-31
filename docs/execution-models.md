# 可组合执行模型

同一地址可以在不同链独立持有账户。执行片由签名交易显式指定，目的片由相应方法参数指定。

`cap/model.Engine` 是共识无关的交易与状态转换接口，只要求身份、交易编解码/准入、创世状态和 Execute。它不要求余额、nonce、UTXO、权益、奖励、验证者或特定区块头。新模型可以自行定义交易格式和状态语义，沿用最小 core.Transaction/Block。

Transition 返回 Writes、Deletes、Receipts 与模型自定 Effects。Apply 与存储共用 core.ApplyStateChanges：删除显式表达、nil/空值仍为存在的写入、写删相交或重复删除拒绝、保留父状态与字节所有权。组合层不能把未知 effect 当作余额或共识指令。

可选 ContextualEngine 接受 Parent、Candidate 和只读 History；Parent 是执行基线，不规定区块只能有一个引用。额外的高度、时间或证明能力可通过具体上下文的类型能力提供，基础 Engine 无需实现。区块定稿与挖矿/投票签名分离。

可选 Admitter 供交易池按链头状态预检单笔交易，区分永久无效、暂不可执行与可执行（[接口](interfaces.md#状态化准入)）；未实现时 composed 用单笔试执行得到同样的分类。

## 组合边界

组合模型接收多个 `model.Factory`，返回一个同类型工厂。链身份生成后，协议调用外层的 `model.ChainBinder`，外层须把同一身份传给需要绑定的子模型。交易路由、状态命名空间、手续费归属和回执归并由外层定义。详见 [同链共存](architecture.md#账户与-utxo-同链共存)。

`Execute` 和 `ExecuteInContext` 都以整块为单位。空交易批次仍可处理区块级输入。用 `model.Contextual(engine, forced)` 选择入口，普通执行和交易池试执行遵循相同规则。模型声明需要上下文却没有实现 ExecuteInContext 时，协议拒绝装配。分片协议强制向支持上下文的模型传入区块输入。包装器应明确谁消费邻片消息，禁止重复消费。

`Currency` 只要求 Credit，`Escrow` 只要求 Lock 和 Release。需要两种能力的消费者应显式要求两者。启用经济规则时，外层模型必须能唯一确定奖励记入哪个资产模型。

## 当前参考实现

- model/account 使用账户模型 v1、[账户交易 v1](sharding/data-structures.md) 和统一 CBOR 回执。签名域为 `{Chain: 链创世绑定, Purpose: account/tx, Version: 1}`。交易 ID 也绑定链。系统、Go 扩展和 VM 使用相同的合约地址、方法名与参数结构。
- model/utxo：全输入签名、花费授权、输出金额与守恒、手续费、显式消费、确定性删除及同批交易依赖；缺失输入暂缓，已知同批双花拒绝。

两者都是具体资产模型，不代表框架要求所有交易都是支付，或金额必须使用同一种类型。交易包装不可变；返回对象和状态变更均由调用方持有。

## 可选资产能力

cap/asset.Currency 在 Engine 外提供可信系统 Credit，用于由共识规则授权的奖励操作。此接口本身不判定奖励额度；组合规则必须先验证奖励与手续费，不能把它开放成任意用户mint入口。

cap/asset.Escrow 是进一步可选的锁仓适配。账户实现扣可用余额并保留nonce；UTXO实现按规范键序选择所有者输出、消费输入并创建找零。锁仓状态不再可被普通转账花费，释放回到余额或UTXO，并记录永久使用标记，禁止同ID再次释放或复用。

Lock/Release 是可信系统操作，调用的质押、托管或其他规则层须验签、确认资产所有权、验证释放条件和接收者。单独存在Escrow能力不构成DPoS，也不自动提供质押交易、选举或投票确认。

## 扩展原则

基础框架只按能力装配，不按UTXO/账户/PoW/DPoS名称选择分支。资产奖励需要Currency，质押规则需要Escrow或其他明确适配；无资产模型无需伪造这些方法。特定组合缺少必要能力应在装配时明确拒绝，而不是启动后返回unsupported或静默降级。

### GCK 本地 SPC 转账

根片 1 的账户模型版本追加 `+spc-localhost-18725-gck18/v3`，须使用独立创世。
新建双片开发网时使用 `gochainkit-shard init --shards 2 --spc-transfer-shard 2` 开启子片本片转账。
可重复指定不同子片，根片固定开启。配置对应清单中目标片的 `spcTransfers: true` 和账户模型的
`account.Config.SPCTransfers`，协议版本追加 `+spc-transfer-localhost-18725-gck18/v1/S<片号>`。
默认关闭，未启用的网络保持原验证规则和身份。此配置不能在旧链上热切换。

网关 `GET /v1/shards` 通过子片的 `spcTransfers` 字段声明能力，客户端将已开启的子片编号放入
`Platform.SPCTransferShards`。钱包不在能力缺失时退回根片。子片支付工具名为
`GCK S<片号> · fee <费用> GCK`，根片保留原有展示。签名只授权执行片内的转账，
目的地址、金额、费用、nonce 或分片变动均须重新确认。跨片交易不在该授权范围内。

原 32 字节 Ed25519 公钥继续走原验签路径。默认配置下，65 字节 SEC1 未压缩 P-256 公钥仅可签署片内 Asset.Transfer，
地址为 SHA-256(公钥)，凭据 ID 由钱包用于选取凭据。节点按公钥验证，无法据此证明硬件来源。

挑战为 SHA-256(wirecodec.Marshal([域字节串, 创世链 ID 原始字节, SigningPayload 原始字节]))，
域为 `gochainkit/account/spc/gck18/v2`。无签名交易包含片号、公钥、nonce、收款方、金额和 MaxFee。
Signature 字段存储规范 CBOR 的 SPCAssertion。节点校验 payment.get、localhost、
http://localhost:18725、支付对象中的收款地址小写 hex、GCK 十进制金额（最小单位为 10^-18 GCK，去除小数尾零）、费用说明与图标。
验证器要求 UP 和 UV，允许符合 WebAuthn 规则的备份标记，仅接受 37 字节无扩展认证器数据。
ES256 DER 签名覆盖 authenticatorData 与 SHA-256(clientDataJSON) 的拼接，重放沿用账户 nonce 规则。

钱包通过 SigningPlatform 获取链信息，调用 accountwallet.SPCAddress 和 PrepareSPC，
将返回的挑战直接交给浏览器，完成后将原始响应交给 SPCPayment.Finish，再调用 Gateway.Submit。
用户取消或浏览器不支持 SPC 时停止，不提交交易。

### GCK 本地合约 SPC

开发网初始化可用 `gochainkit-shard init --source --spc-contract-shard 1`，按片重复该选项。只需原包合约时可将 `--source` 换成 `--contracts`。默认不开启，不需要构建覆盖文件。

仅在隔离新创世的目标 `shards[]` 项设置 `spcContracts: true`。要求已配置合约 runtime，
源码发布还须启用 sourceWindow。模型插件同名开关对应 `account.Config.SPCContracts`。
合约 SPC 统一使用 `+spc-contract-localhost-18725-gck18-max-debit/v4/S<片号>`。
不能在已有网络上直接切换。合约 SPC 不改变转账展示，也不自动启用子片转账。

挑战沿用上面的三项编码，域为 `gochainkit/account/spc/contract/v1`，绑定执行片创世。
节点从交易重算 `GCK S<片号> Max debit`、GCK 金额及以下 v4 收款方字段。

| 操作 | PayeeName |
| --- | --- |
| CALL | `方法名@完整合约地址`，普通合约与已注册的系统合约共用此格式 |
| PUBLISH | `Publish`、一个 ASCII 空格和 SHA-256(Args) |
| DEPLOY | `Deploy`、一个 ASCII 空格和 SHA-256(Args) |

系统合约与源码合约的 CALL 使用相同的挑战、显示和验签规则。系统调用通过注册表编码，授权额必须等于方法本金。治理费率参数不计为本金。内部方法不能直接签署。候选人注册仍需成员密钥单独签署证明。

地址和摘要均为 64 位小写十六进制。发布和部署的 Allowance 必须为零。
MaxFee 必须为正。整棵调用树只有根合约能 Collect，累计不超过 Allowance；
执行失败回滚合约状态，保留 nonce 和费用。原生扣款上限为 Allowance + MaxFee，
溢出拒绝。该上限不涵盖 Token、NFT 或长期授权。

用 `accountwallet.PrepareSPCTransaction(platform, unsigned)` 报价，传入显式片号、nonce、
公钥及 Call。用返回值的 `Transaction()` 独立副本预览，逐项核对网络、片、账户、目标、
方法、参数或包内容、Gas 和费用。无法解码、金额失真、取消均停止。字段改变须重新准备和确认。
同一合约方法的不同参数可以显示相同的收款方。完整参数仍绑定到挑战，设备弹窗不展示全部 ABI 参数。
钱包必须显示完整目标和参数。若设备截断关键信息导致无法核对，应取消操作，不能改用普通登录或后台代签。

Finish 只封装已验证的断言。Gateway.SubmitWithLookup 超时后仅按原片和 ID 查询一次，
pending 仍需跟踪回执，未知状态保留错误，切勿自动重发。

修改签名或展示规则后，从 GoChainKit 根目录运行以下回归。节点和钱包应对同一份交易得出一致的挑战和展示字段。嵌套调用的累计扣款上限另由执行测试验证。

```sh
go test -count=1 ./model/account ./wallet/account -run '^(TestSPCVectors|TestNestedCollectBudget|TestSPCTransfer|TestSPCContractFinishVectors)$'
```

[固定向量](../model/account/testdata/spc.json) 使用模拟断言，Payload 和 Signed 为 Base64，
Chain 为原始 ASCII 字符串。包字节只测签名格式。真机启用前在隔离网用 localhost:18725
核对方法、包摘要、长地址截断和 18 位小数，取消后核对无 POST、nonce 不变，再重新确认并查回执。
