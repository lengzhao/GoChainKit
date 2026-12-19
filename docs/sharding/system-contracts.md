# Go 原生系统合约

2026-12-19 · [数据结构](data-structures.md) · [正常路径](2026-12-19-normal-path.md) · [流程图](flows.md)

账户交易 v8 只有转账、部署和调用。跨片转账、创建分片、调整建片费、登记候选人、投票和赎回都通过 Call 发起。合约决定可以写入哪些状态。节点验证签名和状态转换，按已确认的注册表启动新链。合约不能启动进程、分配端口或读取本机清单文件。

## 入口与职责

[地址和方法表](../../model/system/registry.go)定义五个固定地址。32 字节依次为十六进制前缀 `ff47434b`、27 个零字节和一字节编号。地址由节点内置，不能用部署交易替换。每条链有独立状态，同一地址在其他片不会获得根片权限。

| 编号 | 合约与位置 | 可写方法或内部入口 | 只读方法 |
|---|---|---|---|
| 01 | [ShardManager](../../model/system/management.go)，根片 | CreateShard 校验费用、公示期、父片、成员和容量，写入登记 | GetShard、ListShards、GetCreateFee |
| 02 | [Election](../../model/system/vault.go)，各片按配置启用 | RegisterCandidate、Delegate、Unbond、Redeem、Resign。另一种成员治理配置提供 Stake、Unstake、Vote | GetElection、GetTopN，限启用选举的链 |
| 03 | [Treasury](../../model/system/native_treasury.go)，各片 | 区块执行自动计入手续费、建片销毁额和出块奖励。 | GetSupply |
| 04 | [Governance](../../model/system/native_governance.go)，根片 | SetCreateFee 调整平台最低建片费 | GetParameters |
| 05 | [CrossShard](../../model/system/cross_shard.go)，各片 | Transfer 扣款并发出消息，Receive 只接受验证后的跨片输入 | 按 MessageID 查询到账结果 |

手续费与建片额沿用销毁规则。出块奖励直接增加候选人金库净值，由持有人按份额分享，无需再次发起领奖交易。普通用户无法直接调用奖励或结算入口。

### 调用链

```mermaid
flowchart TD
    T[用户签名的交易] --> K{Kind}
    K -->|0 Transfer| F[本片账户转账]
    K -->|1 Deploy| D[VM 部署并检查预留地址]
    K -->|2 Call| C[构建 execution.Context]
    C --> A{Contract 地址}
    A -->|普通地址| V[VM 执行 Input]
    A -->|预留地址| N[按地址和方法解码原生参数]
    N --> M[检查分片权限、签名账户和业务规则]
    M --> G[Go 合约执行]
    F --> S[区块状态与回执]
    D --> S
    V --> S
    G --> S
    S --> B[Treasury 记录资金变化并结算]
```

[交易编解码](../../model/account/wire.go)对两种调用共用 `CallPayload{Contract, Input, GasLimit}`。原生调用的 Input 是规范 JSON 字节，外层 JSON 把字节串编码为 Base64。内部只有 Method 和 Args 两个字段，方法名与地址一起确定参数布局。调用者由签名公钥推导。原生方法不经过 WASM，GasLimit 固定为 0，继续按操作收取固定费用，跨片转账和邻片委托使用跨片费率。普通 VM 调用仍按 Gas 计费。

系统模块按地址和方法把 Args 解码成当前调用的参数，交易对象不再保存 Op 或参数副本。签名、交易 ID、网关、钱包和节点均使用同一份 v8 字节。两类合约写入同一份区块状态，有 VM 执行时共享区块日志。原生方法只返回业务输出，账户层统一生成 [Receipt](data-structures.md#receipt)，成功时按顺序附上出站消息。跨片 VM 消息不能替代本地签名调用系统合约，跨片委托由 Election.ReceiveStake 接收。

## 执行边界

[账户模块](../../model/account/native.go)负责验签后的执行调度和 VM 适配。[原生模块](../../model/system/registry.go)集中维护五个合约的地址、方法、参数和业务规则。两者依赖[共享执行接口](../../model/execution/context.go)。系统模块无需导入账户模块。普通转账仅更新本片账户。

本地合约调用统一使用 `Call(context.Context, *execution.Context, []byte) (execution.Result, error)`。每次调用单独创建上下文，Input 单独传入。

| 信息 | 来源和用途 |
|---|---|
| Caller、Address、TxID | 从公钥、目标合约和交易 ID 取得。合约参数不能指定签名账户 |
| ShardID、Height、Slot | 取执行片、当前高度和区块槽位。没有分片区块信息时用高度作为槽位 |
| Store、Emit | 读写当前区块视图，收集本次调用的事件供回执使用 |
| Deploy、GasLimit、Rule、Quota | 标识部署、执行上限、当前费率和额度。原生方法沿用固定收费规则 |

原生 Go 代码受节点信任，直接使用状态视图并按方法检查权限。VM 合约只通过受限宿主接口访问状态，无法直接取得 Store。跨片 VM 入站仍保留来源片和源合约身份。

## 跨片转账与消息分发

钱包的 `account transfer --dst-shard` 创建 Kind=2 的 Call，地址为 05，GasLimit 为零。Input 的 Method 为 Transfer，Args 包含 DstShard、To、Amount。源片核对签名账户的 nonce、余额、跨片费率和邻片配额，扣除本金与手续费。目标片只增加收款余额，保留收款人 nonce。两端各自记入 Out 和 In。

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

[发送入口](../../model/execution/send.go)绑定源合约、源交易和区块。Send(dst, contract, input) 在入队时返回 32 字节 ID。VM 的 [SDK](../../contract/crosschain/crosschain.go) 另接收 gas、函数名和参数，返回十六进制 ID。目标地址为 contract_ 加 64 位小写十六进制，空字符串表示同地址。目标 VM 可用 SourceShard、SourceContract 和 MessageID 读取来源。

| 源合约 | 允许的目标入口 | 业务效果 |
|---|---|---|
| CrossShard | CrossShard.Receive | 按源片签名账户、收款人及金额入账 |
| Election | Election.ReceiveStake | 按投票人、候选人及本金执行委托 |
| 父片 Election | 子片 Election.ApplyMembers | 按轮次、激活槽和名单更新成员 |
| VM 合约 | 指定的 VM 合约 | 在源片支付的 Gas 预算内执行 |

原生接收方法未注册为交易入口。引擎先验证引用和消息来源，在本片交易前依次消费，按 MessageID 防重并保存执行结果。钱包在签名时即可计算转账 ID，实际到账以目标片执行记录为准。无本地交易的区块仍处理输入。

每笔调用的执行上下文持有一个 [Sender](../../model/execution/send.go)。原生合约和 VM 共用路由、Seq、每笔数量上限、分片对配额和跨片 Gas 预算。发送者身份由本地执行帧提供。Send 暂存消息并返回 ID，交易成功后统一提交配额、消息和源片索引。

目标片通过同一个入口读取已解析 Call，检查消费记录，再按地址分发。原生接收方法包括 Receive、ReceiveStake 和 ApplyMembers。Election 仅返回业务输出，投票查询从 [MessageResult](data-structures.md#messageresult) 解码，无需单独的投票结果表。

## 例子 · 在根片创建 5 号片

```go
call, err := system.ShardManager.Call("CreateShard", system.CreatePayload{
    ID: 5, Activation: 100, Members: members, Burn: createFee,
})
if err != nil {
    return err
}
tx, err := account.NewCall(account.ShardID(1), nonce, fee, call)
if err != nil {
    return err
}
return tx.Sign(ctx, signer, rootChainID)
```

这里的最后一步只签名。完整提交路径见[建片命令](../../cmd/gochainkit-shard/create.go)。根片合约从 5 推导父片 2 和右侧方向。登记块达到普通签名确认门槛后，[节点扩片器](../../shard/expander.go)采纳注册表、准备新片并在槽 100 激活。已有链的签名域不变。

## 治理与查询

- 创世清单可显式配置 `management.governor`，值为 32 字节账户地址的十六进制文本。省略或全零时关闭参数写入。此地址只获准在根片设置正数建片费，无权直接发币、指定出块人或替换 Go 代码。
- 初始最低费用来自 `management.createFee`。SetCreateFee 仅从治理账户扣除交易费，参数金额不会被扣除。后续交易按执行顺序读取新值，历史状态仍保留原值。新费用超过清单默认值时，建片命令要求显式指定销毁额。
- 原生实现随节点二进制发布。升级需要节点采用一致的协议版本。当前没有链上替换 Go 代码的入口，也没有赋予治理账户任意修改平台参数的权限。
- [只读 HTTP 接口](../../api/http/account/routes.go)采用 `GET /v1/system/{contract}/{method}`，contract 填 64 位十六进制地址。GetShard 必须附带 `?id=5`。可用 `at` 指定区块，返回 at 和 result。ListShards 包括创世和动态登记的分片，按 ID 排序。每项含 ID、Parent 和 Activation。动态登记的完整成员和交易信息仍可从 `GET /v1/shards/registry` 获取。
- [验证用例](../../model/account/native_test.go)覆盖签名往返、预留地址与方法匹配、治理授权、历史查询、建片费用和动态注册。[实时前 2N 名与届中锁定](validator-election.md#实时排名与候补)和跨片 Send 返回 MessageID 的执行顺序见[正常路径](2026-12-19-normal-path.md)。
