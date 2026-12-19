# 不可升级合约与相邻跨链扩展（分片 12/16）

> 2026-12-19 更新　正常流程的新方案见[多分片正常路径设计](2026-12-19-normal-path.md)和[流程图](flows.md)。已调整的字段见[数据结构](data-structures.md)，下文保留原版本说明。

依据 [2026-12-16 架构](2026-12-16-architecture.md) §3。本文记录已实现的规则、接口和验证。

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

实现方式是：库函数通过跨合约调用访问保留地址 `crosschain`，该地址永远不会是可部署地址。包装后的 runner（`contract/vm/runner`）在本地应答这些调用，依据是链为本次调用绑定的可信上下文（`cap/contract.CrossChainHost`）。vm 本身不了解分片拓扑。RuntimeID 中增加 `crosschain=v2`。

- `Send` 立即向发送调用收取 `20,000 + gas`；`gas` 是目标调用的预算，未用完的部分不退。编码后的输入最多 768 字节，单笔交易最多 16 条消息。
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

- 分片布局 v5 使用 `Seq u32`。消息 ID = `sha256("gochainkit/shard/msg/v1\0" ‖ platform ‖ u64 origin ‖ originTx ‖ u32 seq)`。转账的 Seq 固定为 0。
- [统一消息体](data-structures.md)为 `From[32] ‖ Contract[32] ‖ u64 Gas ‖ Input`。VM 使用 contract.EncodeCall，跨片转账、投票和成员变更使用[原生接收方法](system-contracts.md#跨片转账与消息分发)。
- 成功的合约交易把信封放入回执 `Receipt.Messages`，按 Seq 排序。出站列表由回执按执行顺序推导，区块头通过 ReceiptsRoot 绑定回执。

## 4. 预算（确定性）

- 源片：本块发往每个邻片的消息条数受 `PairMessages` 配额限制，该配额与转账共用；调用 gas 总量受 `GasSchedule.CrossGas` 限制（默认 1,000 万，属于共识参数，进入 contracts binding）。超额的 `Send` 使交易失败，因此目标端永远不需要截断。
- 目标片：来自单个邻片的调用 gas 总和超过 `CrossGas` 时，判定源块非法。
- 每个信封载荷不超过 1024 字节，所以字节数由“条数 × 1024”约束。治理预留容量尚未单独划分（见 §7）。

## 5. 目标端执行

- 每个块（包括空块）在处理用户交易之前，按“父、左、右”的列表顺序强制消费全部入站消息。
- 调用对 `Call.Contract` 执行，Caller 为 `crosschain/<origin>`，预算为 `Gas`，不收费，因为源片已经收取。
- 失败（revert、out of gas、合约未部署、本链无合约运行时）只回滚这一条调用，不阻塞后续消息。
- 被投递的调用暂不允许再派生消息，此时 `Send` 失败，该调用记为 failed。
- 每条已消费的调用都在状态中写入 `shard/message/<id>` → [MessageResult](data-structures.md#messageresult)。同一分支上重复消费会使区块非法。结果是状态的一部分，分支回滚时一并回滚，重放时重新生成。没有回调，也没有回执交易。

## 6. 查询

- 节点：`GET /v1/messages/{id}[?at=block]` 返回 found、状态锚点和 MessageResult 的各字段。
- 网关通过源节点的本地回执索引定位交易，优先使用 `GET /v1/messages/{id}`，已知来源也可用 `GET /v1/messages/{origin}/{tx}/{seq}`。两种查法都依次核对：源回执中的第 seq 条消息、源块是否在规范链上、目标片在 slot+K 的规范块是否引用了该源块、该块状态中的结果。返回 `pending | success | failed | unknown | incomplete`，以及独立的 `final`（两端均已终局）。
  - 源块已被替换：`incomplete`（conflict）。源回执消失：`unknown`。
  - 目标尚未到达对应槽：`pending`。目标引用了另一个源分叉：`incomplete`。

## 7. 未覆盖 / 待定

- 架构表中的 `Reverted`（“原执行分支已回滚，保留可查历史”）需要分支历史索引。目前回滚后查询会回到 pending、unknown 或 incomplete，不保留旧分支的执行记录。
- 治理预留容量、派生消息的标识与收费规则：架构文档标为待定，本次只禁止派生。
- 多跳调用不在本阶段范围内，只支持直接邻片。

## 8. 验证

- `contract`：`TestAddressIsCode`、`TestDeployRejections`（同链重复部署）、`TestCrossChainLibrary`（上下文、Send 地址与 gas、非邻片与忽略错误时整树失败、事件保序、嵌套帧隔离、用户不能伪造跨链调用）、`TestCrossChainLibraryOffShard`。
- `model/account`：`TestAdjacentContractCalls`（两片同地址、Seq/ID、空块强制消费、状态隔离、重放一致、重复消费拒绝、失败隔离、派生禁止、目标未部署）、`TestCrossChainBudget`（源片 gas 与条数预算、下一块恢复、目标超额拒块）、`TestDeployCodeAddress`。
- `cmd/gochainkit-shard`：`TestAdjacentMessageQuery`；`api/http/account`：消息路由。
- `scripts/shard-wallet-demo.sh` 第 6、7 步：同地址、独立状态、重复部署回滚、真正未部署的地址调用失败；Ping（1）→ Pong（2）实链执行，网关追踪成功、失败和终局。
