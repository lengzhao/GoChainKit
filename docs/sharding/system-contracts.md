# Go 原生系统合约

账户交易 v1 统一调用合约。见[设计与实施记录](../plans/2026-12-20-account-contracts.md)。

## 入口与职责

[地址和方法表](../../model/system/registry.go)定义七个固定地址。32 字节依次为十六进制前缀 `ff47434b`、27 个零字节和一字节编号。地址由节点内置，不能用部署交易替换。每条链有独立状态，同一地址在其他片不会获得根片权限。

| 编号 | 合约与位置 | 可写方法或内部入口 | 只读方法 |
|---|---|---|---|
| 01 | [ShardManager](../../model/system/management.go)，根片 | CreateShard 校验费用、公示期、父片、编号和容量，写入登记 | GetShard、ListShards、GetCreateFee |
| 02 | [Election](../../model/system/vault.go)，各片按配置启用 | Register、Delegate、Unbond、Redeem、Resign | GetElection、GetTopN，限启用选举的链 |
| 03 | [Treasury](../../model/system/native_treasury.go)，各片 | 区块执行自动计入手续费、建片销毁额和出块奖励。 | GetSupply |
| 04 | [Governance](../../model/system/native_governance.go)，根片 | SetCreateFee 调整平台建片费 | GetParameters |
| 05 | [CrossShard](../../model/system/cross_shard.go)，各片 | Transfer 扣款并发出消息，Receive 只接受验证后的跨片输入 | 按 MessageID 查询到账结果 |
| 06 | [Asset](../../model/system/asset.go) | Transfer 从直接调用者转出，Collect 仅供受权合约收款，DepositToObject / ObjectWithdraw 操作当前合约对象 | BalanceOf、ObjectBalanceOf |
| 07 | [ContractManager](../../model/account/contract.go) | Deploy 部署不可升级的 VM 代码 | 无 |

## 执行边界

[账户批执行](../../model/account/batch.go)按地址和方法分发。签名绑定执行片、Nonce、GasLimit、MaxFee、Allowance 和完整调用。内置方法分别计费，部署和 VM 执行另计。区块按 GasLimit 累计，结算按实际用量。执行回滚丢弃业务写入、事件和消息，保留手续费和已消费的 Nonce。

Go 扩展由节点信任，使用按地址隔离的 Store。VM 通过宿主访问状态。同步调用仅提供直接 Caller，所有帧共享深度限制和重入检查。跨片消息的入账和区块奖励均为内部入口。

系统合约读写均按合约划分可访问的键。其他合约的成员表、供给量和治理费用通过限定用途的接口读取。同步写操作以直接调用者的账户支付本金，不能继承外层用户授权。Election.Register 依赖签名账户密钥和 Nonce，ContractManager.Deploy 需要顶层交易。跨片接收入口由协议调用。

### 调用与结算

[方法目录](../../model/account/directory.go)在启动时绑定已注册的方法及其调用适配器。签名系统调用复用预解析参数。Go 扩展既可以独立运行，也可以和 VM 互调。业务方法拿到的 Store 只允许访问本合约的键。Election 通过只读共识接口读取成员表，通过 Treasury.GetSupply 获取供给。ShardManager 通过 Governance.GetParameters 获取建片费。

Asset 统一执行余额操作。系统方法消费本金时，由调度器按本帧授权把本金直接结算到金库、销毁额或出站消息。赎回只付给直接调用者。入站收款与质押失败退款由接收流程结算。固定结算和内部查询成本包含在所属方法报价中。显式调用 Asset.Collect 时只能收到受权合约自身账户，后续支付通过 Asset.Transfer 单独计费。

同一笔交易内，Go 与 VM 的出站消息按成功入队顺序分配 0～15 的 Seq。接收端校验发送合约、目标、Gas 和序号范围，再按 MessageID 防重。任一同步调用失败都会撤销本笔尚未发布的消息。

## Gas 计量

| 合约编号 | 方法 | 调用范围 | Gas |
|---|---|---|---|
| 01 | CreateShard | 交易、子调用 | 4 |
| 01 | GetCreateFee | 交易、子调用、查询 | 1 |
| 01 | GetShard | 交易、子调用、查询 | 2 + 遍历 |
| 01 | ListShards | 交易、子调用、查询 | 3 + 遍历 |
| 02 | Delegate | 交易、子调用 | 2 |
| 02 | GetElection | 交易、子调用、查询 | 4 + 遍历 |
| 02 | GetTopN | 交易、子调用、查询 | 2 + 遍历 |
| 02 | Redeem | 交易、子调用 | 2 |
| 02 | Register | 仅交易 | 4 |
| 02 | Resign | 交易、子调用 | 2 |
| 02 | Unbond | 交易、子调用 | 2 |
| 03 | GetSupply | 交易、子调用、查询 | 1 |
| 04 | GetParameters | 交易、子调用、查询 | 2 |
| 04 | SetCreateFee | 交易、子调用 | 2 |
| 05 | Transfer | 交易、子调用 | 1 |
| 06 | BalanceOf | 交易、子调用、查询 | 1 |
| 06 | Collect | 仅子调用 | 1 |
| 06 | DepositToObject | 仅子调用 | 200 |
| 06 | ObjectBalanceOf | 仅子调用 | 100 |
| 06 | ObjectWithdraw | 仅子调用 | 200 |
| 06 | Transfer | 交易、子调用 | 1 |
| 07 | Deploy | 仅交易 | 部署费表 |

<!-- /methods -->

遍历查询默认预算为 65,536，可由调用者调整。GetShard 和 ListShards 每遍历一条分片登记加 1，含初始登记。GetElection 和 GetTopN 按实际访问的候选人每人加 4，排名数据每 64 字节加 1，不足 64 字节按 64 计算。部署使用[运行时费表](../contract-vm.md#gas-参数共识规则)。

## 跨片转账与消息分发

钱包的 `account transfer --dst-shard` 调用 CrossShard.Transfer，Args 包含 DstShard、To、Amount。Allowance 等于转出本金，GasLimit 为 1。源片校验邻片配额并扣款，目标片只增加收款余额。

```mermaid
sequenceDiagram
    participant W as 钱包
    participant X as 源片 CrossShard
    participant S as 统一发送入口
    participant B as 目标片执行引擎
    participant R as 目标片 CrossShard
    W->>X: Call Transfer
    X->>S: Send 目标片、05、Receive 参数
    S-->>X: MessageID
    X-->>W: 源片回执可推导同一 ID
    B->>B: 按源块哈希预计算并验证输入
    B->>R: 验证来源后执行 Receive
    R-->>B: 入账并记录执行结果
```

[发送入口](../../model/execution/send.go)绑定源合约、源交易和区块。Send(from, dst, contract, gas, input) 在入队时返回 32 字节 ID。VM 的 [SDK](../../contract/crosschain/crosschain.go) 另接收 gas、函数名和参数，返回十六进制 ID。目标地址为 contract_ 加 64 位小写十六进制，空字符串表示同地址。目标 VM 可用 SourceShard、SourceContract 和 MessageID 读取来源。

| 源合约 | 允许的目标入口 | 业务效果 |
|---|---|---|
| CrossShard | CrossShard.Receive | 按源片直接付款人、收款人及金额入账 |
| Election | Election.ReceiveStake | 按投票人、候选人及本金执行委托 |
| 邻片 Election | Election.ReceiveCandidate | 用付款人的本金和已授权出块身份在本片登记候选人 |
| VM 合约 | 指定的 VM 合约 | 在源片支付的 Gas 预算内执行 |

原生接收方法未注册为交易入口。引擎先验证引用和消息来源，在本片交易前依次消费，按 MessageID 防重并保存执行结果。钱包在签名时即可计算转账 ID，实际到账以目标片执行记录为准。无本地交易的区块仍处理输入。

每笔调用的执行上下文持有一个 [Sender](../../model/execution/send.go)。原生合约和 VM 共用路由、Seq、每笔数量上限、分片对配额和跨片 Gas 预算。发送者身份由本地执行帧提供。Send 暂存消息并返回 ID，交易成功后统一提交配额、消息和源片索引。

目标片通过同一个入口读取已解析 Call，检查消费记录，再按地址分发。原生接收方法包括 Receive、ReceiveStake 和 ReceiveCandidate。Election 仅返回业务输出，投票查询从 [MessageResult](data-structures.md#messageresult) 解码，无需单独的投票结果表。

## 例子 · 在根片创建 5 号片

```go
call, err := system.ShardManager.Call("CreateShard", system.CreatePayload{
    ID: 5, Burn: createFee,
})
if err != nil {
    return err
}
tx, err := account.NewCall(account.ShardID(1), nonce, fee, call)
if err != nil {
    return err
}
tx.Allowance = createFee
return tx.Sign(ctx, signer, rootChainID)
```

这里的最后一步只签名。完整提交路径见[建片命令](../../cmd/gochainkit-shard/platform/create.go)。根片合约从 5 推导父片 2 和右侧方向。登记块达到普通签名确认门槛后，[节点扩片器](../../shard/expander.go)采纳注册表。公示期满后指令逐跳传递，子片以 [2K 个占位块](root-management.md) 启动并继承父片名单。已有链的签名域不变。

## 治理与查询

- 创世清单可显式配置 `management.governor`，值为 32 字节账户地址的十六进制文本。省略或全零时关闭参数写入。此地址只获准在根片设置正数建片费，无权直接发币、指定出块人或替换 Go 代码。
- 初始费用来自 `management.createFee`。SetCreateFee 仅从治理账户扣除交易费，参数金额不会被扣除。后续交易按执行顺序读取新值，历史状态仍保留原值。建片命令和钱包自动读取费用，执行时必须与签名报价相等，任何变化都需重新签名。
- 原生实现随节点二进制发布。升级需要节点采用一致的协议版本。当前没有链上替换 Go 代码的入口，也没有赋予治理账户任意修改平台参数的权限。
- [只读 HTTP 接口](../../api/http/account/routes.go)采用 `GET /v1/system/{contract}/{method}`，contract 填 64 位十六进制地址。GetShard 必须附带 `?id=5`。可用 `at` 指定区块，返回 at 和 result。ListShards 包括创世和动态登记的分片，按 ID 排序。每项含 ID、Parent 和 Activation。动态登记的完整成员和交易信息仍可从 `GET /v1/shards/registry` 获取。
- [验证用例](../../model/account/native_test.go)覆盖签名往返、预留地址与方法匹配、治理授权、历史查询、建片费用和动态注册。[实时前 2N 名与届中锁定](validator-election.md#实时排名与候补)和跨片 Send 返回 MessageID 的执行顺序见[正常路径](2026-12-19-normal-path.md)。
