# 跨分片转账 · 按邻片区块自动执行

## 当前实现

账户交易 v1 将相邻分片之间的转账编码为 **Call → CrossShard.Transfer**。本片 Transfer 只含 To、Amount。源、目标分片都部署固定地址 05 的 Go 原生合约。完整字段见[数据结构](data-structures.md)，参与者和执行顺序见[流程图](flows.md)。

1. 钱包用源片的链身份、账户 nonce 和费率构建 Call。Args 包含 DstShard、To、Amount，目标分片必须是活跃邻片。付款人来自验签公钥。
2. 源片校验余额与可用配额，扣款并收手续费。CrossShard 使用[统一发送入口](../../model/execution/send.go)生成发往目标片 05 的 Receive 调用，付款人、收款人与金额由源合约写入。源片出账计入 Supply.Out。
3. Send 按交易内发送顺序返回 MessageID。单笔转账的 Seq 为 0，钱包用平台 ID、源片、交易 ID 和 Seq 计算同一个 ID。只有源交易成功提交才产生可消费的消息。
4. 邻片在槽 S + K 按源块哈希重建有序输入，先于本地交易执行。空交易列表仍需处理跨片输入。引擎按 MessageID 防重并分发，CrossShard.Receive 核对源合约身份，将全额记入收款人余额和 Supply.In。目标片不扣费，不改变收款人 nonce。
5. 网关 `GET /v1/transfers/{origin}/{tx}` 返回到账进度和 messageID。目标片 `GET /v1/messages/{messageID}` 返回执行结果。到账与区块确认分别展示。

Election 和 VM 的跨片消息共用路由、编号、排序及消费记录，具体方法由[目标合约](system-contracts.md#跨片转账与消息分发)解释。

### 非邻片业务

[发送入口](../../model/execution/send.go)要求下一跳就是目的片。协议不自动转发用户消息，避免中间片承担额外流量。[旧路由模拟](../archive/shard-routing-d12.md)只验证路径和配额。

例如片 2 与片 3 都连接根片 1。业务需要经过片 1 时，先由片 2 调用片 1 的合约记录请求，再由应用在片 1 提交独立交易触发发往片 3 的调用。两次发送各有自己的交易、费用和 MessageID。应用负责授权、去重和失败处理，第二笔失败不会自动撤销第一笔。[入站调用](contracts.md#5-目标端执行)不能直接再次发送。[建片指令](root-management.md)按系统规则传递，不提供通用转发服务。

### 按 MessageID 查询

网关 `GET /v1/messages/{id}` 支持可选参数 `?shard=源片编号`。已知来源时可直接定位，省略时逐片查找。源节点通过本地回执索引返回位置，目标片只保存消费结果。网关重新计算 ID，核对源回执、源块、目标块的引用、完整消息列表和目标块状态。`GET /v1/messages/{origin}/{tx}/{seq}` 复用同一核验流程。`GET /v1/transfers/{origin}/{tx}` 将同一结果映射为金额与到账进度。

网关状态包括 unknown、pending、success、failed、incomplete。final 单独表示两端处理块是否都被各自已安装的终局决议覆盖。节点 `GET /v1/messages/{id}?at=块哈希` 只读指定分片快照，省略 at 时读当前头。pending 由网关推导，到账以目标片为准。详见[字段定义](data-structures.md#messageresult)。

### 跨片重组约束

**区块哈希确定执行依赖。** 若源片 A2 包含转出 100 的交易，目标片 B3 引用 A2 并入账，A2 被同高度的 A2′ 替换后，B3 不能继续作为有效的规范块。即使 A2′ 仍包含相同交易，也必须重新校验引用并执行。

具体步骤见[跨分片联动重组方案](linked-reorg.md)。实现须满足以下要求。

1. 从受影响分片最早引用失效块的位置回退，连同本片后继块和其他分片对这些块的依赖逐级处理。只允许重组未终局部分，遵守[跨片终局约束](finality.md#跨片终局约束)。
2. 按新分支的实际引用和协议顺序整块重放。余额、合约状态、`Supply.Out`、`Supply.In`、MessageID 消费记录、回执及查询索引必须与新历史一致。若转出消失，旧入账也必须消失。若消息再次出现，只能入账一次。
3. 用同一组依赖一致的区块快照核对资产守恒。扣款尚未入账时只计一次在途金额，到账后不得再计在途。手续费、增发和销毁按协议分别核算。测试应覆盖换叉、重复投递、回退中断和重启后重放。

**范围。** 同进程全验证节点会回退失效后缀，按新引用同步并执行后继块。仅有邻片头的节点继续做[引用校验](../../replication/neighbor/reference.go)，不能替邻片决定换叉。缺少合法后继时可能停在一致前缀，不能据超时或查询失败退款。

### 示例与核对

从片 1 向邻片 2 的 recipient 发送 100 个最小单位，钱包负责挑选源片 nonce 和费用。以下构建代码沿用调用方提供的 signer、源片链 ID 和账户参数。

```go
payload, err := system.CrossShard.Call("Transfer", system.TransferArgs{
    DstShard: 2, To: recipient, Amount: asset.Units(100),
})
if err != nil {
    return err
}
tx, err := account.NewCall(account.ShardID(1), nonce, fee, payload)
if err != nil {
    return err
}
return tx.Sign(ctx, signer, sourceChainID)
```

钱包 `account transfer --shard 1 --dst-shard 2 ... --wait` 输出中的 `submitted.kind` 为 call，`submitted.operation` 为 xtransfer。应核对 `submitted.messageID` 与 `transfer.status.messageID` 相同、`transfer.status.status` 为 credited。仅观察余额增量无法证明某一笔消息到账。

- [源片费率与目标片执行顺序](../../model/account/neighbor_test.go)
- [接收方法授权与地址校验](../../model/system/registry_test.go)
- [跨片投票](../../model/account/vault_test.go)与[成员变更](../../model/account/election_test.go)
- [异步调用与不同地址的合约](../../model/account/crosschain_test.go)

---

## 输入的来源和重放

源片执行时按交易顺序和 Seq 构造 BlockOutput。目标片读取前验证引用、源块头与边的激活状态。

- 全验证模式通过本机 Hub 定位源账本，检查源块已收录且高度匹配，按哈希和下一跳直读输出。各源片保有自己的输出缓存，Hub 和接收端不另存一份列表。未经账本收录的草稿不能凭缓存命中参与消费。
- 邻片服务端通过 HTTP 或 Hub 提供本片输出。`neighbor.NewServer` 在注册前检查 `ServerDeps.Ledger` 是否实现 `query.BlockReceipts`。包装器须透传同一账本的 `ReceiptBlock`，祖先索引仍可选。
- 缓存未命中时调用一次 `ReceiptBlock`，按哈希批量读取该分支的区块回执。核对父块与回执根后，一次重建三个方向。重建不按交易 ID 逐笔查询，也不依赖交易当前所在的分支。
- 可信模式沿用分页读取和配置的一致性门槛。网关查询依赖所连接节点，单凭邻片哈希无法独立证明单条消息。

可信模式启用本地归档时，节点按来源分片、源块哈希、下一跳保存验证过的列表。离线重放在无提供者且无可信节点配置时读取本机归档，检查本地校验和与消息方向。归档依赖本地存储可信，校验和仅用于检测损坏。
