# 跨分片转账 · 按邻片区块自动执行

## 当前实现

账户交易 v1 将相邻分片之间的转账编码为 **Call → CrossShard.Transfer**。本片 Transfer 只含 To、Amount。源、目标分片都部署固定地址 05 的 Go 原生合约。完整字段见[数据结构](data-structures.md)，参与者和执行顺序见[流程图](flows.md)。

1. 钱包用源片的链身份、账户 nonce 和费率构建 Call。Args 包含 DstShard、To、Amount，目标分片必须是活跃邻片。付款人来自验签公钥。
2. 源片校验余额与可用配额，扣款并收手续费。CrossShard 使用[统一发送入口](../../model/execution/send.go)生成发往目标片 05 的 Receive 调用，付款人、收款人与金额由源合约写入。源片出账计入 Supply.Out。
3. Send 按交易内发送顺序返回 MessageID。单笔转账的 Seq 为 0，钱包用平台 ID、源片、交易 ID 和 Seq 计算同一个 ID。只有源交易成功提交才产生可消费的消息。
4. 邻片在槽 S + K 按源块哈希重建有序输入，先于本地交易执行。空交易列表仍需处理跨片输入。引擎按 MessageID 防重并分发，CrossShard.Receive 核对源合约身份，将全额记入收款人余额和 Supply.In。目标片不扣费，不改变收款人 nonce。
5. 网关 `GET /v1/transfers/{origin}/{tx}` 返回到账进度和 messageID。目标片 `GET /v1/messages/{messageID}` 返回执行结果。到账与区块确认分别展示。

Election 和 VM 的跨片消息共用路由、编号、排序及消费记录，具体方法由[目标合约](system-contracts.md#跨片转账与消息分发)解释。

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

## D12 非邻片路由与容量（规划）

沿树的唯一路径逐跳转发，每次只向距离目的片更近的邻居发出。校验上一跳、下一跳、显式目的片和消息不变字段，拒绝回送和绕路。以 0 起始片号为例：

```text
3@100 → 1@130 → 0@160 → 2@190 → 6@220
  扣款     转发     转发     转发      入账
```

四跳最早耗时 4×60 秒，另计等待数据与终局的时间。只在源片扣款和收取用户手续费，中间片同时计入等额转入与转出，余额不变。任一一致的依赖闭合快照应满足：

```text
全部余额 + 已销毁手续费 + 各片累计转出 − 各片累计转入 = 创世分配总额
```

**容量必须在发出之前约束。** 每块必须处理所有入站，不能在接收端截断。首版可按每个有向源片与最终目的片对设置固定的每槽消息数和字节配额。静态路由下，同一对在同一条边的每个槽只对应一个源槽。装配时累加经过每条边及节点的最坏负载，包含证明、转发、回执与本地执行预算。超限清单拒绝启动，源片超额交易留待后续槽。优先验证根片汇聚和连续占位块转发，不预设一定达到吞吐目标。

**S6 第一阶段已实现的路由层**（`cap/shard/route.go`，不依赖地址归属）：

| 函数 | 作用 |
| --- | --- |
| `NextHop`、`Path`、`Layout.Hops` | 树上唯一路径和逐跳处理槽（第 i 跳在 origin 槽 + i×K），供状态查询与钱包使用 |
| `Layout.Route` | 按签名中的目的片生成首跳信封；目的片等于源片、未激活或下一跳边不存在时拒绝 |
| `Layout.Quota` | 源片按（源片, 目的片）每槽预留 `pairMessages` 条；超额返回 `ErrQuota`，交易留到后续槽。每条边上限是经过它的各对配额之和，所以只要源片预留了，沿途每跳都有容量，接收端不截断 |
| `Layout.Inbound` | 按路径位置和 K 反推源槽（第 i 跳的源槽 = 当前槽 − i×K，下溢拒绝），要求源片、目的片在源槽已存在并激活，路径上每片在各自处理槽已激活；`Outputs` 与 `Route` 做同样检查。按父、左、右顺序（即邻片 ID 升序）校验完整入站列表，分为本片入账和转发。转发只改 NextHop。下一跳与路径不符、回送、绕路、未知类型、块内重复、`Seen` 已处理、单对超额或边未进入引用期时，整块拒绝；`Seen` 取不到历史时返回 `ErrUnavailable` 等待重试 |
| `Layout.Outputs` | 原有的边上限之外，增加路径校验和每对配额校验，发出和转发的消息都要通过 |

确定性模拟（`route_test.go`）覆盖 K=30 下 3@100→1@130→0@160→2@190→6@220 的同地址转账：中间片余额不变，源片只扣一次，6 号片 219 未到账、220 到账，中间片块内没有本地交易也照常转发，每槽满足供应等式。热点测试让 7 片持续超过 2K 槽满额互发，根片入站正好达到最坏值 2×3×4×16=384，所有边都不超限，超额部分被延后，最终每笔恰好到账一次。

留待 S5 合入后完成：接入执行器做实际入账和转发，持久化 `Seen` 和按原始交易 ID 的逐跳状态查询，重组后修正这些状态，以及验证目的片调费不阻塞在途转账。中间片不收费；信封里没有费用字段，转发路径不读取费表。
