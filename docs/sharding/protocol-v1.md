# 分片协议与组件装配边界（分片 01）

> 历史设计与实现记录。原任务安排已由[开发计划](development-plan.md)替代。目标行为见[分片协议](protocol.md)。

日期：2026-12-13。基线：GoChainKit `c24e50c`（main）、lengzhao/vm `e3a5767`。

本文是分片平台的**架构决策记录**，后续分片 02–10 以本文为接口约定。本文已定稿的条目标为“决策”，留给后续任务实测或选择的条目标为“待定”，并写明默认值和决定时机。照例不考虑与旧交易、区块、磁盘格式兼容。

平台目标（父任务）：
- 每个分片 21 个 PoA 共识节点，默认每 2 秒出一个块。
- 单片普通转账持续 1,000 TPS，只统计已确认并已落盘的有效交易。
- 支持 Go 合约。
- 支持跨片转账。
- 支持故障恢复。

---

## 1. 现状盘点

### 1.1 GoChainKit

| 能力 | 已有（文件） | 与分片目标的差距 |
| --- | --- | --- |
| 链身份 | `core.ProtocolDescriptor{Name,Version,Network}`；composed 协议的 genesis binding 为 `DoubleHash(json{Network, GenesisTime, Model, genesis StateRoot, Rule.ID, Choice.ID}+选项)`（`protocol/composed/protocol.go:148`），其中 PoA `Rule.ID` 包含成员集哈希。区块头、PoA 签名域、p2p 信封和存储 meta 都会校验这个 binding | 没有平台 ID，也没有分片 ID；`Network` 只是自由字符串 |
| 账户交易 | `model/account` 的 `Transaction{Network,Nonce,To,Amount,Fee,PublicKey,Signature}`。签名为 `ed25519("gochainkit/account/sign/v1\0"‖json)`，地址为 `sha256(pubkey)`，nonce 从 1 起严格连续 | 签名域只有 `Network` 字符串，**不含 genesis binding**，两条同名链之间可以互相重放；没有走 `cap/signer` 的版本化签名域；没有交易种类、payload 和 gas 字段 |
| PoA | `protocol/composed/poa/*`：静态有序成员，`slot=(ts-genesis)/slotSeconds`，出块者为 `members[(slot-1)%n]`；缺席的 slot 直接跳过；区块头用 `ed25519/gck-domain-v1` 签名，签名域 `Chain=binding`；选链规则为“高度优先、同高取 ID 小者” | `Finalized()` 恒为空，没有最终性；防双签只靠进程内存，重启后在同一 slot 可能双签；只测过 3 个成员 |
| 账户状态 | `model/account/address/<32B>` 存 `balance‖nonce`；有 escrow 的 Lock/Release；支持 `state-tree/v1` 增量承诺 | PoA 下手续费只扣不记账（PoA 没有实现 `Economics`）；没有出入站消息状态 |
| 网络 | libp2p 请求/响应，固定协议 `/gochainkit/request/1`；信封携带描述符和 genesis 并逐条校验；`network/router` 提供版本化路由，`Broadcast` 只发一跳 | 没有 pubsub；一个 libp2p host 只能服务一条链；交易传播靠同步轮询时夹带 |
| 存储 | 每条链一个 bolt 库（`storage/kv`，格式 5）；打开时校验 meta 中的 protocol、genesis 和 branchPolicy | 正好满足“一个分片一个库”。终局指针为空，因此 PoA 不会裁剪历史状态 |
| 交易池与构块 | `mempool/memory`（FIFO，每个发送方最多 64 条，nonce 窗口 64）；`builder/basic` 只限制交易字节数（1 MiB） | 预设 `maxTransactions: 1000` 不够 2,000 tx/块；没有按笔数或 gas 设上限；区块解码上限 4 MiB；还没有 tx/s 基准 |
| 合约 | `cap/contract` 只有接口，没有任何使用方；`storage/journal` 提供嵌套检查点 | 第二阶段的全部条目都未完成 |
| 分片 | 无代码，只有设计约束（`plans/2026-10-20-govm-cap-design.md:161`）：不要往 core 里放固定邻片或大而全的 `ShardManager` | 全部需要新建 |

### 1.2 lengzhao/vm（`../vm`）

| 能力 | 现状 | 对分片平台的影响 |
| --- | --- | --- |
| 状态 | `cap/state.StateStore` / `StateTransaction` 可插拔。一棵调用树共用一个事务；子调用不能单独回滚 | 宿主（GoChainKit）应自己实现 StateStore，把合约状态放进分片状态树，从而随区块原子提交并支持重组 |
| 部署地址 | `contract_`+hex(SHA256(`vm-deployment-v1`‖ChainID‖Sender‖Nonce‖Salt‖manifest))，确定性，包含 ChainID | 可以用 ChainID 区分平台与分片；分片归属通过选取 Salt 满足（见 §4） |
| 编译 | 依赖 Go 工具链，**跨机器不可复现** | 不能每个节点各自编译；必须对已编译产物（artifact）按内容寻址后上链 |
| 执行 | WASI/wazero 是纯净环境；每次调用新建 guest，耗时约 25 ms，每次分配约 20 MiB | 合约 TPS 远低于转账。1,000 TPS 指标只针对普通转账 |
| 错误 | `ExecutionError{Code}`，包括 `GAS_LIMIT_EXCEEDED`、`CONTRACT_ERROR/PANIC`、`EXECUTION_TIMEOUT`、`PROCESS_FAILURE` 等 | 必须区分“确定性失败”（会写入回执）和“本地故障”（不能进入区块，见 §7） |
| 跨合约 | 只有同步调用，没有异步或外部消息 | 跨片合约调用不在 v1 范围内 |

---

## 2. 拓扑与身份（决策）

**D1 静态分片集合。** 平台由一份**平台清单**（Platform Manifest）定义。清单固定以下内容：
- 分片数 `N`；
- 每个分片的 21 个成员及其初始分配；
- 公共参数。

v1 不支持动态增减分片或成员，也不支持重分片。

**D2 身份层次。**

| 标识 | 定义 | 用途 |
| --- | --- | --- |
| `PlatformID` (32B) | `sha256("gochainkit/shard/platform/v1\0" ‖ canonicalJSON(manifest))` | 平台唯一标识；各分片创世都绑定它 |
| `ShardID` (uint32) | `0..N-1` | 路由、消息寻址 |
| 分片 `Network` | `"gck-shard/" + hex(PlatformID) + "/" + ShardID` | 进入 composed binding |
| `ShardChainID` (32B) | 该分片的 composed genesis binding。它已经包含 Network、成员集、创世状态和规则 ID | **所有签名域的 Chain 字段**（区块、投票、交易）、交易 ID、p2p 信封 |
| VM `ChainID` | 与 `Network` 字符串相同 | `DeploymentInput.ChainID` |

推论：
- 每个分片的 `ShardChainID` 天然不同，所以任何签名都无法跨分片或跨平台使用。
- 节点无需新增校验即可拒绝打开其他分片的数据库，也会拒绝其他分片的 p2p 信封：现有的 meta 校验和信封校验已经覆盖这两种情况。

**D3 一个节点进程只属于一个分片。**
- 每个分片节点有独立的 libp2p host、bolt 库和 HTTP API。
- 一个物理节点要服务多个分片时，运行多个进程。

这样直接复用“一个 Network 对应一个链”的现状，不改 transport。

---

## 3. 交易与签名域（决策）

**D4 账户交易 v2。** 直接替换 `model/account.Transaction`，不保留 v1。新结构如下：

```go
type Transaction struct {
    Kind      uint8      // 1 transfer, 2 xtransfer, 3 deploy, 4 call, 5 claim
    Shard     uint32     // 执行分片；必须等于本分片 ID
    Nonce     uint64     // 发送方在其归属分片上的 nonce（claim 时为 0）
    To        [32]byte   // 收款方或合约
    Amount    uint64
    Fee       uint64     // 转账：固定费用；合约：费用上限
    GasLimit  uint64     // 仅 deploy/call 使用
    Payload   []byte     // deploy/call 参数，或 claim 证明；按种类限长
    PublicKey []byte     // claim 为空
    Signature []byte
}
```

- **签名**：使用 `cap/signer` 的 `ed25519/gck-domain-v1`，签名域为 `Domain{Chain: ShardChainID, Purpose: "account/tx", Version: "2"}`，载荷是去掉 Signature 后的规范编码。
  - 交易不再携带 `Network`；`Shard` 字段保留，供网关路由和错片快速判定。
- **交易 ID**：`sha256("gochainkit/account/tx/v2\0" ‖ ShardChainID ‖ 含签名的规范编码)`。
- **防重放**：
  - 跨链和跨片重放由签名域中的 `ShardChainID` 阻断；
  - 同一分片内的重放由严格连续的 nonce 阻断（沿用现有规则）。
- **编码**：沿用 canonical JSON。如果分片 04 实测发现编码是瓶颈，再改为定长二进制（待定 P3）。

**D5 地址与归属分片。**
- 账户地址仍为 `sha256(pubkey)`（32B）。
- `home(addr) = uint64be(addr[0:8]) mod N`。
- 一个账户只在它的归属分片上持有余额和 nonce。

---

## 4. 路由与错片处理（决策）

**D6 交易必须在发送方的归属分片执行。** 判定规则如下：

| 种类 | 执行分片要求 | 不满足时 |
| --- | --- | --- |
| transfer | `Shard == self && home(sender) == self && home(To) == self` | 错片 |
| xtransfer | `Shard == self && home(sender) == self && home(To) != self` | 错片（同片转账必须使用 transfer） |
| deploy | `home(sender) == self && home(派生合约地址) == self` | 错片 |
| call | `home(sender) == self && home(To) == self`（v1 不支持跨片调用合约） | 错片 |
| claim | `msg.Dst == self` | 错片 |

错片校验分三层，**三处都要拒绝**：
1. 交易池准入时拒绝；
2. 构块时不选入；
3. 导入区块时整个区块非法。

HTTP 提交接口对错片返回 `421 Misdirected Request`，响应体为 `{"code":"wrong_shard","expected":k}`。v1 节点不代为转发，由钱包或网关按平台清单路由。

**D7 合约地址的分片归属。**
- VM 地址 `contract_<hex64>` 与宿主的 32B 地址按 hex 一一对应。
- 部署时 `DeploymentInput{ChainID: Network, Sender: hex(sender), Nonce: tx.Nonce, Salt}`。
- 钱包负责搜索 Salt，使 `home(addr) == 发送方的归属分片`，期望尝试 N 次。
- 链上只做校验，不做搜索。

---

## 5. 状态隔离（决策）

**D8 每个分片的状态和存储完全独立。**
- 每个分片有独立的 bolt 库和独立的状态树。
- 分片之间不共享任何键，也不读对方的状态。分片之间唯一的交互是 §6 定义的消息。

新增的状态键都放在 `model/account` 命名空间下：

| 键 | 值 | 说明 |
| --- | --- | --- |
| `model/account/address/<addr>` | `balance‖nonce`（不变） | 账户 |
| `shard/outbox/<dst u32>` | `nextSeq u64` | 本分片发往 dst 的下一条消息序号 |
| `shard/inbox/<src u32>` | `nextSeq u64` | 本分片期望从 src 收到的下一条消息序号 |
| `shard/supply` | `minted, outTotal, inTotal, burned`（u64 各一个） | 供应审计 |
| `contract/code/<manifestSHA256>` | 产物元数据，加上分块正文引用 | 见 §8 |
| `contract/state/<addr>/<key>` | VM 对象值 | 由宿主实现 `capstate.StateStore` 写入 |

**供应不变量**：全平台满足 `Σ 各分片余额 + Σ 在途 (outTotal_s − 对应目标分片的 inTotal) + Σ burned = 创世总量`。
- 创世时要求总量 ≤ 2^63，因此任何入账都不会溢出 u64。
- claim 入账因此只会成功或在验证时失败，不会出现“已消费但入账失败”的中间状态。

---

## 6. 跨片转账与消息（决策）

**D9 消息结构与承诺。** 源分片执行 `xtransfer` 时（`Dst = home(To)`）依次完成以下操作：
1. 扣除 `Amount+Fee`；
2. 分配序号：取 `seq = outbox[dst]`，然后令 `outbox[dst]++`；
3. 生成消息：

```go
type Message struct {
    Src, Dst uint32
    Seq      uint64     // (Src,Dst) 内从 1 起严格连续
    From, To [32]byte
    Amount   uint64
    TxID     [32]byte   // 源交易 ID
}
// MsgID = sha256("gochainkit/shard/msg/v1\0" ‖ PlatformID ‖ 规范编码)
```

区块中的全部出站消息按执行顺序组成二叉 Merkle 树，根写入 composed `Header.Outbox`（新增字段；没有消息时为零值）。
- 叶子哈希为 `sha256(0x00‖MsgID)`，内部节点为 `sha256(0x01‖L‖R)`，奇数个节点时提升（不复制）。
- `Header.Outbox` 受区块签名和最终性证书保护。

**D10 claim（入账）。** 目标分片只处理 `Kind=claim` 交易。

payload：

```
Claim{ SourceHeader, FinalityCert, Messages []Message, Proofs [][]Hash }   // 同一源区块，最多 256 条
```

验证顺序（先做便宜的检查）：
1. 每条消息都满足 `Dst == self`、`home(To) == self`、`Src != self`、`Src < N`；首条消息 `Seq == inbox[Src]`，后续消息依次 +1。
2. `SourceHeader.Binding == 平台清单推导出的 ShardChainID(Src)`。
3. `FinalityCert` 证明 SourceHeader 已终局（§7），签名者取自清单中 Src 分片的成员集。
4. 每条消息的 Merkle 证明都能对上 `SourceHeader.Outbox`。

全部通过后入账 `To += Amount`，执行 `inbox[Src] += len`，`inTotal += Σ`。

- 目标分片**不需要运行源分片的轻节点**：证明自包含，只依赖平台清单。
- claim 不收手续费，也不需要签名。
- 防垃圾依靠两点：验证失败的 claim 在交易池准入阶段就被拒绝，且不消耗区块空间；每个 `(Src,Seq)` 只能被消费一次。

**D11 跨片重放与乱序防护。**
- `(Src,Dst,Seq)` 严格连续，入账后 `inbox` 状态单调推进：
  - 重复提交的 claim 首条 `Seq < inbox`，直接拒绝；
  - 跳号的 claim 进入交易池延迟队列（复用 deferred 机制）。
- 发往其他分片的消息无法通过第 1 步。
- 其他平台或分片伪造的区块头无法通过第 2、3 步。
- MsgID 包含 PlatformID，跨平台的 Merkle 叶子不可能重合。

**D12 中继（relay）。**
- 中继不可信、可以有多个，任何人都可以运行。
- 中继从源分片 API `GET /v1/shard/outbox?dst=&from=` 拉取已终局的消息、证明和证书，再提交到目标分片。
- 节点内置可选插件 `shard/relay`：配置其他分片的 API 端点后，按 `inbox` 进度自动补交。
- **活性假设**：至少一个诚实中继在线。v1 没有超时退款（待定 P5）。

> **实现说明（分片 09，见 [旧跨片实现](cross-shard-v1.md)）**：受依赖守卫约束，Message/Merkle/Claim 放在 `cap/shard`，源片证明验证与中继取数放在 `protocol/composed/poa`（`source-verifier` 插件、`Outbound`）。claim 携带的证明为“消息所在块到被终局块的区块头链 + 一张相邻证书”，可以跨越终局停滞。claim 交易上限 1 MiB。

---

## 7. 确认语义与最终性（决策）

**D13 确认等级。** 对外 API 和压测统一使用以下等级：

| 等级 | 含义 | 用途 |
| --- | --- | --- |
| `pending` | 进入本地交易池 | 仅作提示 |
| `included` | 位于本地规范链上的区块中，且已提交到 bolt（fsync） | 不保证不回滚 |
| `finalized` | 所在区块高度 ≤ 本地已终局高度，且处于终局链上 | **TPS 统计口径**、跨片证明、可以裁剪的历史 |
| 跨片 `delivered` | 目标分片上包含对应 claim 的区块已 finalized | 跨片转账完成 |

**D14 终局投票（PoA + FFG 式证书）。** 区块仍由轮值的单个出块者生成，终局由 21 个成员投票形成证书。
- **投票**：`Vote{Source{H,ID}, Target{H,ID}}`。
  - 签名域为 `Domain{Chain: ShardChainID, Purpose: "shard/vote", Version: "1"}`；
  - Source 是投票者所知的最高已证成块，Target 是它刚导入的规范链头。
  - 投票通过路由 `consensus/vote/v1` 一跳广播给全部成员。
- **法定人数**：`q = ⌊2n/3⌋+1`，n=21 时 q=15。
- **证成（justified）**：创世块是证成的。若 ≥q 张票的 Source 相同且已证成、Target 都是 B，则 B 证成，这些票组成证书 `Cert{Source,Target,Signers bitmap,Sigs}`。
- **终局（finalized）**：如果存在一张证书，其 `Source=A`，且 `Target.H == A.H+1`（Target 是 A 的直接子块），则 A 终局。
- **诚实成员的投票规则**（投票前必须把规则落盘，重启后仍然遵守）：
  1. 同一 Target 高度只投一张票；
  2. 不发出环绕票，即不存在 `s1 < s2 < t2 < t1`；
  3. Source 必须是自己已见到的证成块。
- **选链改动**：先比较包含最高证成块的分支，再比较高度，同高取 ID 小者；永不回滚到已终局块以下。`Choice.Finalized()` 返回最新终局块，从而启用裁剪。
- **跨片证明**：`FinalityCert` 指“Source=A 且 Target 为 A 直接子块的那张证书”。验证方只需检查 A 的区块头和这一张证书：15 个签名者中至少 9 个诚实，而诚实成员只会以已证成块作 Source。
- **预期延迟**：块 h 在 t 时刻出块，h+1 在 t+2s 出块并收集到票后，h 终局。正常情况约 3–5 s；出块者缺席时每缺一个 slot 再加 2 s。
- **出块防双签**：`poa/sealer` 的“每个 slot 只签一次”记录改为落盘，在签名之前写入。

> **实现说明（分片 03，见 [finality.md](finality.md)）**：证书由出块者写入子块的 `Header.Finality`，只能以父块为 Target，且 Source 必须等于父块头记录的证成块。因此投票的 Source 取“Target 区块头记录的证成块”，而不是投票者本地所知的最高证成块。证成、终局与选链都是区块头的纯函数。正常情况下，h 块导入时 h-2 已终局（约 4 s）。

---

## 8. 合约装配边界（决策，细节交给分片 05/06）

- **D15 VM 定位**：`../vm` 作为外部 Go module，由节点程序导入并注册为 `contract` 插件（注册与实现放在同一包）。生产环境只允许 WASI/wazero runner，并开启 `RequireDeterminism`。
- **D16 状态归宿主**：GoChainKit 实现 `capstate.StateStore`，底层是当前区块执行用的 `state.Journal`。
  - 一笔合约交易对应一个 VM 事务；
  - VM 失败时回滚该交易的 journal 检查点；
  - 区块提交跟随账本；
  - 重组和恢复复用现有路径。
  - 不使用 VM 自带的 bbolt 或 filesystem 状态。
- **D17 产物上链**：部署交易携带 `manifestSHA256` 和 artifact 正文。
  - 正文约 3 MB，超过单笔交易 4 KiB 和区块 4 MiB 的上限，因此需要专用的 code 正文路径（待定 P2）。
  - 节点在验证部署时只校验摘要，不在链上编译。
- **D18 结果分类**：
  - `GAS_LIMIT_EXCEEDED`、`CONTRACT_ERROR`、`CONTRACT_PANIC` 是确定性失败：交易进入区块，扣除已用 gas 对应的费用并推进 nonce，回执记录失败码；
  - `EXECUTION_TIMEOUT`、`PROCESS_FAILURE`、`STATE_FAILURE` 和取消是本地故障：出块者丢弃该交易；导入者遇到时不认为区块非法，而是本地停机重试，不能把故障写进分叉判断。
- **D19 费用**：转账收取固定费用 `Fee`；合约费用为 `gasUsed × price`，并以 `Fee` 为上限。v1 的手续费一律记入 `shard/supply.burned`（待定 P4）。

---

## 9. 组件装配与包边界

依照仓库约定：包少而内聚，注册与实现放在同一包，不兼容旧格式。

| 包（新增/修改） | 插件名 | 职责 | 负责任务 |
| --- | --- | --- | --- |
| `shard`（新增） | `shard/manifest`、`shard/relay` | 平台清单解析与 PlatformID/ShardChainID 推导、`home()` 路由、Message/Merkle/Claim 编解码与验证、中继、`/v1/shard/*` API | 08、09 |
| `model/account`（修改） | `model/account` | 交易 v2、种类分派、错片校验、outbox/inbox/supply 状态、claim 执行；依赖 `shard/manifest` | 08、09 |
| `protocol/composed/poa`（修改；原计划新增 `consensus/finality`，因依赖守卫禁止 `consensus/*` 引用 `protocol/composed`，改放此处） | `protocol/composed/poa/choice`、`protocol/composed/poa/voter` | Vote/Cert 编解码与验证、持久化投票锁、`consensus/vote/v1` 路由、聚票与证书池、举证、驱动 `Choice.Finalized` | 03 |
| `protocol/composed`（修改） | — | 新增 `Header.Outbox`；`poa/choice` 增加“证成优先”和终局；`poa/sealer` 持久化防双签 | 03、09 |
| `contract`（新增） | `contract/vm` | 宿主侧 StateStore、Deploy/Call 编排、gas 结算、code 正文；导入 `github.com/lengzhao/vm` | 05、06 |
| `mempool`、`builder`（修改） | — | 按笔数和字节设上限；交易池容量 ≥ 4 个区块的交易量；评估 pubsub 传播 | 02、04 |
| `cmd/gochainkit-wallet`（修改） | — | 账户 v2 签名、路由、Salt 搜索、跨片转账与 claim 追踪 | 07 |
| `cmd/gochainkit-shard-init`（新增） | — | 由平台清单生成 N×21 个节点配置与密钥 | 02、08 |

---

## 10. 配置样例

### 10.1 平台清单 `platform.yaml`（所有节点共享，内容必须逐字节一致）

```yaml
version: 1
name: gck-demo
shardCount: 2
genesisTime: 1797120000      # Unix 秒
slotSeconds: 2
epochSlots: 100
quorum: 15                   # 可省略，默认 ⌊2n/3⌋+1
stateCommitment: state-tree/v1
limits:
  maxBlockTransactions: 4000
  maxBlockBytes: 3145728
  maxClaimMessages: 256
contracts:
  runtime: wasi
  determinismPolicy: go-deterministic-v5-binary-codec
  maxArtifactBytes: 8388608
shards:
  - id: 0
    members:                  # 21 个，有序
      - id: s0-v00
        key: { algorithm: ed25519/gck-domain-v1, bytes: "<base64 32B>" }
      # ... s0-v20
    allocations:
      - { address: "<hex32>", amount: 1000000000000 }   # 地址必须满足 home(addr)=0
  - id: 1
    members: [ ... 21 个 ... ]
    allocations: [ ... ]
```

校验规则：
- 每个分片恰好有 `n` 个成员，且成员公钥在全平台唯一；
- 每条初始分配的地址归属分片必须与所在分片一致；
- 全平台分配总量 ≤ 2^63。

### 10.2 分片节点插件图（在现有 authority 生成图基础上的差异）

```yaml
manifest:   { use: shard/manifest, config: { path: ./platform.yaml, shard: 1, member: s1-v07 } }
model:      { use: model/account, deps: { manifest: manifest } }
members:    { use: protocol/composed/poa/members, deps: { manifest: manifest } }   # 成员来自清单
rule:       { use: protocol/composed/poa/rules, deps: { manifest: manifest, members: members, verifier: verifier } }
protocol:   { use: protocol/composed, deps: { manifest: manifest, model: model, rule: rule, choice: choice } } # network/genesisTime 由清单推导
choice:     { use: protocol/composed/poa/choice, deps: { members: members, verifier: verifier } }
voter:      { use: protocol/composed/poa/voter, config: { lockFile: ./data/vote-lock.json, evidenceFile: ./data/evidence.jsonl }, deps: { choice: choice, ledger: ledger, router: router, signer: signer } }  # node.workers 加入 voter
producer:   { use: protocol/composed/poa/sealer, config: { slotFile: ./data/sealer-slot.json }, deps: { rule: rule, signer: signer } }
pool:       { use: mempool/memory, config: { maxTransactions: 16000, maxBytes: 33554432, maxPerSender: 256 } }
builder:    { use: builder/basic, config: { maxTransactions: 4000, maxTransactionBytes: 3145728 } }
contract:   { use: contract/vm, config: { runtime: wasi, codeDir: ./data/code }, deps: { manifest: manifest } }
relay:      { use: shard/relay, config: { interval: 1s, peers: { "0": "http://s0-a:8080" } }, deps: { manifest: manifest, ledger: ledger, pool: pool } }
api-shard:  { use: shard/manifest#api }   # /v1/shard/info|outbox|finality；错片返回 421
```

（插件名和依赖名是装配约定，最终以实现为准。原则是：清单是这些参数唯一的配置来源，节点本地只配置 `shard`、`member`、路径和端点。）

---

## 11. 故障假设

| 编号 | 假设 | 失效后果 |
| --- | --- | --- |
| F1 | 每个分片 21 个成员中拜占庭成员 ≤ 6（n ≥ 3f+1） | 拜占庭 ≥ 7 时可能出现两张冲突的终局证书；**源分片作恶可以向其他分片伪造入账（通胀）**。v1 不做削减，只要求冲突证书可以被检测和举证 |
| F2 | 至少 15 个成员在线且网络部分同步 | 终局停滞，但出块继续（只要该 slot 的出块者在线），`included` 不受影响 |
| F3 | 节点时钟偏差 ≤ 1 s（NTP） | 偏差超过 `futureDrift` 的块被拒绝，相应 slot 被跳过 |
| F4 | 成员私钥不泄露；投票锁和 slot 签名记录落盘后不丢 | 丢失后可能双签。可以检测，但 v1 不惩罚 |
| F5 | 进程可能在任意点崩溃；bolt 提交原子，fsync 后持久 | 依靠启动恢复和重放保证一致（分片 03 验证） |
| F6 | 中继不可信，但至少一个诚实中继最终在线 | 跨片入账延迟；不会丢失，也不会重复 |
| F7 | 平台清单在全网一致，并通过带外方式分发 | 清单不一致的节点因 binding 不同直接无法互通（安全失败） |
| 不覆盖 | 动态成员、长程攻击、全网 >1/3 合谋、跨片合约调用、重分片 | — |

---

## 12. 待定选型

| 编号 | 问题 | 默认/建议 | 决定方 |
| --- | --- | --- | --- |
| P1 | 交易传播：同步轮询夹带，还是新增 pubsub/推送路由 | 先实测现有机制在 21 节点、1,000 TPS 下的表现，不达标再加 `tx/push/v1` 一跳推送 | 分片 02/04 |
| P2 | 3 MB 合约产物如何上链 | 建议走独立的 code 正文路由，并在区块验证前完成补齐（复用 reference-body 的 materializer 模式）；备选是分块上传交易 | 分片 05/06 |
| P3 | 交易编码 JSON 还是定长二进制 | 默认 JSON，实测为瓶颈再换 | 分片 04 |
| P4 | 手续费去向：销毁，还是记给出块者 | v1 销毁并计入审计；之后可由 PoA 实现 `Economics` | 负责人 |
| P5 | 跨片转账超时退款 | v1 不支持，依赖 F6；如需支持，增加反向消息和截止高度 | 负责人 |
| P6 | 证书聚合：逐个 ed25519 签名还是 BLS 聚合 | 逐个签名（15×64B，验证 < 1 ms），不引入新曲线 | 分片 03 |
| P7 | 签名批量验证与并行执行 | 先做签名并行预验证；状态执行保持串行 | 分片 04 |

---

## 13. 容量估算（供分片 02/04 校准）

- 1,000 TPS × 2 s = 2,000 笔/块。目标留 2 倍余量，即 `maxBlockTransactions = 4000`。
- 账户 v2 转账按 JSON 约 350 B 计，一个块约 0.7–1.4 MB，小于 4 MiB 解码上限和 6 MiB 路由上限。
- 单块验证预算为 2,000 次 ed25519 验签，约 60 ms 单核；状态执行加提交需控制在 < 600 ms，以便为传播和投票留出时间。
- 投票流量：21 票 × 21 个接收者 × 每 2 s 一轮，可以忽略。
- 合约调用约 25 ms/次，即单片串行约 40 次/s，**不计入** 1,000 TPS 指标。

---

## 14. 测试矩阵

层级：U=单元，I=进程内多节点集成，E=多进程端到端（分片 10）。

| ID | 场景 | 期望 | 层级 | 任务 |
| --- | --- | --- | --- | --- |
| T-ID-1 | 同一清单在不同机器上推导 PlatformID 和每个 ShardChainID | 逐字节一致；改动清单任一字段都会改变 ID | U | 08 |
| T-ID-2 | 用分片 0 的库启动分片 1 的节点 | 打开失败（genesis/protocol mismatch） | U | 08 |
| T-ID-3 | 分片 0 的节点连接分片 1 的节点 | 信封被拒绝，不导入任何数据 | I | 08 |
| T-WS-1 | 错片：`tx.Shard` ≠ 本分片 | API 返回 421 `wrong_shard{expected}`；交易池拒绝 | U/I | 08 |
| T-WS-2 | 错片：`Shard` 正确但发送方的归属分片 ≠ 本分片 | 交易池拒绝 | U | 08 |
| T-WS-3 | 错片：转账类型错误（transfer 的 To 在他片，或 xtransfer 的 To 在本片） | 拒绝 | U | 08/09 |
| T-WS-4 | 拜占庭出块者把错片交易打进区块 | 其他节点导入时判定整块非法，选链不受影响 | I | 08 |
| T-WS-5 | 部署时派生的合约地址不归属本分片 | 拒绝；钱包搜索 Salt 后成功 | U | 06/07 |
| T-WS-6 | claim 的 `msg.Dst` ≠ 本分片 | 拒绝 | U | 09 |
| T-RP-1 | 跨片重放：把分片 0 的已签交易原样提交到分片 1（篡改 Shard 字段或不改） | 签名域不匹配，验签失败 | U | 08 |
| T-RP-2 | 跨平台重放：同一私钥、同名平台，但清单不同 | 验签失败 | U | 08 |
| T-RP-3 | 同一个 claim 提交两次（同块内、不同块、重启后） | 第二次因 `Seq < inbox` 被拒绝，余额只增加一次 | U/I | 09 |
| T-RP-4 | claim 跳号（缺少 seq k，先交 k+1） | 进入延迟队列；补交 k 后两条依次入账 | I | 09 |
| T-RP-5 | 用 Src=0 的消息冒充 Src=2（改写 Src） | Merkle 证明或 binding 校验失败 | U | 09 |
| T-RP-6 | 源分片发生重组后，对已被回滚的出站消息提交 claim | 没有终局证书，拒绝 | I | 09 |
| T-RP-7 | 伪造证书：签名不足 15 个、签名者不在清单内、同一成员重复签名、用他片成员签名 | 全部拒绝 | U | 03/09 |
| T-RP-8 | 证书的 Target 不是 Source 的直接子块 | 不认为 Source 已终局，拒绝 | U | 03 |
| T-FN-1 | 21 个节点正常出块 | 终局高度持续推进，落后链头 ≤ 2 个块 | I | 03 |
| T-FN-2 | 停掉 6 个成员 | 继续出块和终局 | I/E | 03 |
| T-FN-3 | 停掉 7 个成员 | 继续出块；终局停滞；恢复后终局追上 | I/E | 03 |
| T-FN-4 | 成员在投票后崩溃重启，同高再次收到冲突块 | 不投第二票（投票锁已落盘） | U/I | 03 |
| T-FN-5 | 出块者重启后在同一 slot 再次签名 | 拒绝（slot 签名记录已落盘） | U | 03 |
| T-FN-6 | 网络分区 11/10 后恢复 | 两侧都无法终局；恢复后收敛到一条链，已终局块不回滚 | E | 03 |
| T-FN-7 | 构造双签和环绕投票 | 节点能检测到，并输出举证记录 | U | 03 |
| T-XS-1 | 跨片转账正常路径 | 源分片扣款，目标分片入账；全平台供应不变量成立 | I/E | 09 |
| T-XS-2 | 中继全部离线后恢复 | 恢复后按序补齐，无重复 | I | 09 |
| T-XS-3 | 多个中继并发提交同一批 claim | 只有一个生效，其余被拒绝 | I | 09 |
| T-XS-4 | 目标分片在 claim 入账后崩溃（`included` 但尚未 `finalized`） | 重启后状态一致；若发生重组，claim 可以重新提交 | I | 09 |
| T-PF-1 | 单片 21 节点，持续 1,000 TPS 转账 30 分钟 | `finalized` 且已落盘的有效交易 ≥ 1,000 TPS；p99 终局延迟和内存平稳 | E | 04 |
| T-PF-2 | 多片并行压测 | 每个分片各自 ≥ 1,000 TPS，跨片比例 10% 时依然成立 | E | 10 |
| T-CT-1 | 部署、调用、确定性失败（OutOfGas/Revert）、本地故障 | 前三类写入回执并按规则收费；本地故障不进入区块 | I | 05/06 |
| T-CT-2 | 包含合约的区块经历重组、重启和重放 | 状态根一致 | I | 06 |
| T-RC-1 | 任意节点 kill -9 后重启 | 自动追平链头；终局与投票锁连续 | E | 03 |
| T-RC-2 | 备份恢复后节点重新入网 | 校验通过，不会二次投票 | E | 03 |

---

## 15. 任务边界速查

- **02**：用清单生成 21 节点配置，固定 2 s 出块；确定 P1 和交易池、构块参数。
- **03**：`poa/choice` 终局与选链改造、`poa/voter`；持久化防双签；覆盖 T-FN-*、T-RC-*。
- **04**：1,000 TPS 压测与优化（P3、P7）；统计口径为 D13 的 `finalized`。
- **05/06**：D15–D19 与 P2。
- **07**：交易 v2 签名、路由、Salt 搜索、跨片转账追踪。
- **08**：D1–D8 和 `shard` 包的清单与路由部分；T-ID-*、T-WS-*、T-RP-1/2。
- **09**：D9–D12；T-RP-3..8、T-XS-*。
- **10**：在 E 层级复跑全部测试，输出报告。
