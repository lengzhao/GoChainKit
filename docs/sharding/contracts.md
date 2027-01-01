# 不可升级合约与相邻跨链扩展（分片 12/16）

适用于[当前分片协议](protocol.md)和[统一交易](data-structures.md)。系统接收入口见[系统合约](system-contracts.md)。

## 1. 代码地址

- 地址 = vm deployment v1 在固定输入 `{ChainID: "gochainkit/contract-code/v1", Sender: "code", Nonce: 0, Salt: 0}` 上对产物 manifest 摘要的哈希，形如 `contract_<hex64>`。manifest 覆盖 Wasm 模块、ABI 和 gas profile；产物包是规范编码，节点会校验。
- 分片号、部署者、nonce 和初始状态都不参与计算。同一包在每条链上地址相同，各片状态独立。
- 同一链上同一代码只能部署一次，第二次部署回滚（扣 nonce 和手续费）。不支持升级或替换。
- 部署不执行初始化函数，也不记录部署者，因此不存在“首个部署者抢管理权”的问题。若需要管理员，应把它写进代码；管理员不同，代码就不同，地址也不同。
- 交易移除了 `Salt` 字段；`cap/contract.Deployer` 变为 `Deploy(ctx, journal, pkg)`，离线可用 `contract.Address(pkg)` 计算地址。

## 2. 跨链基础库 `contract/crosschain`

合约直接 `import "github.com/lengzhao/GoChainKit/contract/crosschain"`。vm 只编译单个源文件，也不允许包级变量，所以 `compiler.Compile` 会把库链接进源码：`crosschain.F(...)` 改写为未导出函数 `crosschainF(...)`。未导出函数不会进入 ABI。链接结果属于编译源码，因此也被代码地址覆盖。

| 函数 | 含义 |
| --- | --- |
| `ShardID() uint64` | 当前执行片；纯单链为 0 |
| `IsNeighbor(n) bool` | n 是否为本块的直接邻片（边已激活） |
| `IsCrossChain() bool` | 当前帧是否由跨链消息调用。嵌套调用的下一层帧为 false |
| `SourceShard() uint64` / `MessageID() string` | 消息来源片和消息 ID（hex），非跨链调用时为 0 / "" |
| `SourceContract() string` | 来源合约地址，仅跨片入站帧可见 |
| `Send(target, contract, gas, function, args...) (string, error)` | 指定邻片目标 VM 合约，空字符串使用同地址。成功入队立即返回十六进制 MessageID |

实现方式是：库函数通过跨合约调用访问保留地址 `crosschain`，该地址永远不会是可部署地址。包装后的 runner（`contract/vm/runner`）在本地应答这些调用，依据是链为本次调用绑定的可信上下文（`cap/contract.CrossChainHost`）。vm 本身不了解分片拓扑。RuntimeID 中增加 `crosschain=v1`。

- `Send` 立即向发送调用收取 `crossSendGas + crossByteGas × inputBytes + gas`；`gas` 是目标调用的预算，未用完的部分不退。编码后的输入默认最多 768 字节，每笔交易或每次入站执行最多发送 16 条消息。
- 目标为非邻片、超出预算或没有上下文时，`Send` 失败会使**整个调用树**失败，即使合约忽略了返回的错误。失败交易不产生任何消息。
- 来源帧之前和之后记录的事件按原顺序保留。

示例合约 [Ping/Pong](../../examples/contracts/pingpong.contract) 用返回值关联源片回执与目标片结果。下例指定目标合约，若要调用邻片上的相同地址则将 remote 设为空字符串。

```go
func PingTo(target uint64, remote string, n int64) (string, error) {
    return crosschain.Send(target, remote, 200000, "Pong", n)
}
```

接收方若限制调用来源，须同时核对 IsCrossChain、SourceShard 和 SourceContract。仅凭来源分片无法区分该片上的不同合约。VM 不能指定原生系统合约为调用目标。

## 3. 消息

- 分片布局 v1 使用 `Seq u32`。消息 ID = `sha256("gochainkit/shard/msg/v1\0" ‖ platform ‖ u64 origin ‖ originTx ‖ u32 seq)`。顶层单笔转账 Seq 为 0。嵌套调用共用交易内序号 0～15，系统消息也可以使用非零序号。
- [统一消息体](data-structures.md)为 `From[32] ‖ Contract[32] ‖ u64 Gas ‖ Input`。VM 使用 contract.EncodeCall，跨片转账、委托和候选人登记使用[原生接收方法](system-contracts.md#跨片转账与消息分发)。
- 成功的合约交易把信封放入回执 `Receipt.Messages`，按 Seq 排序。出站列表由回执按执行顺序推导，区块头通过 ReceiptsRoot 绑定回执。

## 4. 预算（确定性）

- 源片：本块发往每个邻片的消息条数受 `PairMessages` 配额限制，该配额与转账共用；调用 gas 总量受 `GasSchedule.CrossGas` 限制（默认 1,000 万，属于共识参数，进入 contracts binding）。超额的 `Send` 使交易失败，因此目标端永远不需要截断。
- 目标片：来自单个邻片的调用 gas 总和超过 `CrossGas` 时，判定源块非法。
- 每个信封载荷不超过 1024 字节，所以字节数由“条数 × 1024”约束。治理预留容量尚未单独划分（见 §7）。

### 配置 VM 发送开销

在 `gochainkit-shard init` 启用 `--contracts` 或 `--source` 时指定以下参数。平台清单的 `contracts` 配置适用于初始片和后续创建的片。

| 建网参数 | 清单字段 | 默认值 | 含义 |
|---|---|---:|---|
| `--cross-send-gas` | `crossSendGas` | 20,000 | 每次发送的固定 Gas，填 0 使用默认值 |
| `--cross-byte-gas` | `crossByteGas` | 0 | 每字节 Gas，0 表示不另收字节费 |
| `--cross-max-input` | `crossMaxInput` | 768 | 每次发送的编码输入上限，填 0 使用默认值，最大 952 字节 |

`inputBytes` 按方法名和所有类型化参数的 CBOR 编码总长度计算，包括编码开销。载荷共 1,024 字节，两个地址和目标 Gas 占 72 字节，不重复计入输入。超限时发送失败，增加 Gas 不能扩大上限。配置字节费时，最大输入对应的固定费与字节费之和必须低于 VM 的 `maxGas`。

```sh
gochainkit-shard init --out ./send-net --shards 2 --validators 1 --contracts \
  --cross-send-gas 20000 --cross-byte-gas 4 --cross-max-input 900
```

按此示例，编码后 100 字节、目标预算 200,000 的发送扣除 220,400 Gas。目标仍获得 200,000 Gas。

这是建网共识参数，改变它会改变平台和链身份，不能在已有网络单节点热改。它不调整每单位 Gas 的[价格](dynamic-fees.md)，也不影响原生 Asset.Transfer 和 CrossShard.Transfer，两者目前均按 1 Gas 计费。

## 5. 目标端执行

- 每个块（包括占位块）在处理用户交易之前，按“父、左、右”的列表顺序强制消费全部入站消息。
- 调用对 `Call.Contract` 执行，Caller 为 `crosschain/<origin>`，预算为 `Gas`，不收费，因为源片已经收取。
- 失败（revert、out of gas、合约未部署、本链无合约运行时）只回滚这一条调用，不阻塞后续消息。
- [入站调用](../../model/account/crosschain.go)可以显式调用 `Send`，每次只发送到一个已激活的直接邻片。
- 每条已消费的调用都在状态中写入 `shard/message/<id>` → [MessageResult](data-structures.md#messageresult)。同一分支上重复消费会使区块非法。结果是状态的一部分，分支回滚时一并回滚，重放时重新生成。没有回调，也没有回执交易。

### 入站调用再次发送

接收合约可以在同一次 VM 调用中再次发送，无需新的用户交易。每次 `Send` 都从当前调用剩余 Gas 扣除固定开销 加上为目标调用指定的预算。目标片不再从中间合约余额扣款。未用完的目标预算不返还，没有 100 倍乘数。

以默认配置为例，片 4 向片 2 发送时预付 700,000 目标 Gas，发送开销合计 720,000 Gas，另计片 4 自身的执行费用。片 2 已执行 50,000 Gas，再向片 5 分配 200,000 时扣 220,000，片 2 还可使用 430,000。片 5 看到的来源是片 2 以及片 2 的发送合约。接收方应验证来源并自行决定是否继续。

- Gas 不足、超过配额或合约回滚时，本次调用的状态修改与全部待发消息一起撤销，不消耗出站配额。后续入站仍继续执行。已成功发送后，下一片业务执行失败不会撤销上一片的执行。
- 多条入站和本地交易共享各邻片的条数与 `CrossGas` 上限。先处理入站，再按交易顺序执行本地调用。子消息有新 ID，按新的发送槽再等待 K 槽，不自动继承原路径或回调。
- 分片账户模型启用 VM 后，协议描述符增加 `+inbound-send/v1`。新旧链身份不同。部署时同步更新节点、网关与钱包使用的链配置，按[升级说明](../../README.md#数据格式与升级)初始化新网络，保留原数据。

## 6. 查询

- 节点：`GET /v1/messages/{id}[?at=block]` 返回 found、状态锚点和 MessageResult 的各字段。
- 网关通过源节点的本地回执索引定位交易，优先使用 `GET /v1/messages/{id}`，已知来源也可用 `GET /v1/messages/{origin}/{tx}/{seq}`。两种查法都依次核对：源回执中的第 seq 条消息、源块是否在规范链上、目标片在 slot+K 的规范块是否引用了该源块、该块状态中的结果。返回 `pending | success | failed | unknown | incomplete`，以及独立的 `final`（两端均已终局）。
  - 源块已被替换：`incomplete`（conflict）。源回执消失：`unknown`。
  - 目标尚未到达对应槽：`pending`。目标引用了另一个源分叉：`incomplete`。

派生消息可直接按新 MessageID 查询，或用发送片、父 MessageID 和 Seq 查询。网关返回的 `parentMessage` 标明父消息，此时 `tx` 复用该 ID，不能当作签名交易查询。每个消息的 `final` 仅覆盖本次发送和接收，不涵盖后续消息。

## 7. 未覆盖 / 待定

- 架构表中的 `Reverted`（“原执行分支已回滚，保留可查历史”）需要分支历史索引。目前回滚后查询会回到 pending、unknown 或 incomplete，不保留旧分支的执行记录。
- 治理预留容量未单独划分。普通业务只支持直接邻片，不提供自动多跳、跨片回调或业务编排。

## 8. 验证

- `TestInboundSend`、`TestInboundSendBudgetAndOrder` 检查 4 → 2 → 5、失败回滚、共享预算和发送顺序。`TestInboundSendRestart` 检查双片 PoA 发送后重启与重建。

- `contract`：`TestAddressIsCode`、`TestDeployRejections`（同链重复部署）、`TestCrossChainLibrary`（上下文、Send 地址与 gas、非邻片与忽略错误时整树失败、事件保序、嵌套帧隔离、用户不能伪造跨链调用）、`TestCrossChainLibraryOffShard`。
- `model/account`：`TestAdjacentContractCalls`（两片同地址、Seq/ID、占位块强制消费、状态隔离、重放一致、重复消费拒绝、失败隔离、派生预算不足、目标未部署）、`TestCrossChainBudget`（源片 gas 与条数预算、下一块恢复、目标超额拒块）、`TestDeployCodeAddress`。
- `cmd/gochainkit-shard`：`TestAdjacentMessageQuery`；`api/http/account`：消息路由。
- `scripts/shard-wallet-demo.sh` 第 6、7 步：同地址、独立状态、重复部署回滚、真正未部署的地址调用失败；Ping（1）→ Pong（2）实链执行，网关追踪成功、失败和终局。
