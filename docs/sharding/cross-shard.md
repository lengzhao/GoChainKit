# 可验证的跨片消息与资产转移（分片 09）

日期：2026-12-14。依据 [protocol.md](protocol.md) 的 D9–D12 和 §11 故障假设，确认凭据复用 [finality.md](finality.md)（分片 03）。

## 1. 落地位置

仓库的依赖守卫不允许 `model/account` 引用 `shard` 或 `protocol/*`。因此 protocol.md §9 中“`shard` 包承担 Message/Merkle/Claim”这一项，落地时做了如下调整：

| 包 | 内容 |
| --- | --- |
| `cap/shard`（新增，纯类型） | `Message` 及定长编码、`Message.ID(platform)`、二叉 Merkle（`MerkleRoot`/`MerkleProof`/`VerifyMerkle`）、`Claim`、`Home`、`Status`；两个接口：`SourceVerifier`（验证源片证明，返回 Outbox 根）和 `Outbox`（模型从回执导出消息） |
| `protocol/composed` | `Header.Outbox`（omitempty）：`Finalize` 按模型回执计算，`ValidateBlock`/`ValidateProposal` 重新计算并比对。没有消息时为空，非分片链的区块 ID 不变。`Protocol.Outbox(block, receipts)` 供中继使用 |
| `model/account` | 交易种类 `Kind`（0 transfer、2 xtransfer、5 claim），状态 `shard/outbox/<dst>`、`shard/inbox/<src>`、`shard/supply`，claim 的执行与准入，`NextOutbound`/`NextInbound`/`ReadSupply`/`MessageStatus`/`ClaimTransaction` |
| `protocol/composed/poa` | `SourceVerifier`（插件 `protocol/composed/poa/source-verifier`）、`SourceProof`、`Outbound`（无状态中继的取数函数） |

`model/account` 的分片模式由 `Config.Shard{Platform, ID, Count}` 和 `Config.Verifier` 开启。插件配置为 `shard`，依赖为 `verifier`。`Network` 必须等于 `gck-shard/<hex(PlatformID)>/<ID>`，因此分片参数已经被创世 binding 覆盖。交易 v2 的完整改造（签名域、`Shard` 字段、HTTP 421）仍归分片 08，本任务只**新增**字段，v1 交易的编码和 ID 不变。

## 2. 协议

**源片（xtransfer）**：执行顺序如下。
1. 校验 `home(sender)==self` 且 `home(To)!=self`；
2. 扣除 `Amount+Fee`，推进 nonce；
3. 分配序号 `seq = outbox[dst]`，然后 `outbox[dst]++`；
4. 回执写入 `0x02 ‖ Message.Encode()`；
5. 区块中全部消息的 `Message.ID` 按执行顺序组成 Merkle 树，根写入 `Header.Outbox`。该字段同时受区块签名和终局证书保护。

**源片证明（`SourceProof`）**：由两部分组成。
- `Headers`：从消息所在块 S 到 A 的连续区块头链，逐个校验父链接和高度。
- `Certificate`：03 的终局证书，要求 `Finalizes()==A`，即证书的 Target 是 A 的直接子块。

正常情况下每个块都有自己的终局证书，`Headers` 只有 1 个。终局停滞期间出的块没有直接证书，证明链会跨过整段停滞，上限 512 个头（2 s 时隙下约 17 分钟）。验证方只依赖平台清单推导出的 `{Binding, Members}`，不运行源片轻节点。

**目标片（claim）**：claim 交易不签名、不收费，上限 1 MiB（普通转账仍为 4 KiB）。处理分三步，先做便宜的检查：
1. **无状态检查**（交易池、构块、导入三处共用 `ValidateTransaction`）：
   - 每条消息都满足 `Dst==self`、`home(To)==self`；
   - 所有消息来自同一个 `Src`，且 `Src!=self`、`Src<N`；
   - 序号连续，消息数 ≤ 256。
2. **序号检查**：首条消息 `Seq < inbox[Src]` 时，claim 已被消费，**拒绝**。
3. **证明检查**：`SourceVerifier` 校验区块头链和证书，再逐条做 Merkle 校验，`MsgID` 绑定 PlatformID。验证失败直接**拒绝**；验证先于延迟判断，所以伪造的“未来序号” claim 也会被丢弃，不会滞留在交易池里。

之后：
- `Seq > inbox` 时**延迟**（`Admission.Gap` 为缺少的条数，`Sender` 为 `shard/claim/<src>`）；
- 否则入账：`To += Amount`、`inbox += len`、`supply.In += Σ`。

**供应审计**：`shard/supply = {Out, In, Burned}`，其中 PoA 链没有 Economics，手续费计入 Burned（P4 的默认值）。每个分片都满足：

```
Σ 余额 + Burned + Out − In = 创世分配
```

全平台在途金额为 `Σ Out − Σ In`。

**中继**：`poa.Outbound(ctx, protocol, sourceLedger, dst, from, limit)` 从源片的已终局区块向前回溯，直到找到序号 `from`，然后按区块生成 claim（每个块各自证明一次，超过 256 条时拆分）。
- 中继不保存任何状态，进度取自目标片的 `NextInbound(src)`，所以中继重启、多个中继并发都是安全的。
- 未终局的消息不会出现在结果里。

**状态查询**：`account.MessageStatus` 用源片链头、源片终局、目标片链头、目标片终局四个状态，读取 outbox 和 inbox 序号判定：

| 状态 | 含义 |
| --- | --- |
| `unknown` | 源片尚未发出该序号 |
| `sent` | 已在源片链头 |
| `source-finalized` | 源块已终局，可以领取 |
| `included` | 已在目标片链头入账 |
| `delivered` | 入账块已终局（D13 的“跨片 delivered”） |

## 3. 异常与恢复

| 情况 | 行为 |
| --- | --- |
| 伪造（篡改消息、改写 Outbox、冒充他片、证书不足或错误或来自他片、证书不相邻、头链断裂） | 准入阶段拒绝，执行阶段也拒绝（含有它的块整体非法），不入账 |
| 重复（同块、跨块、重启后，或多个中继提交重叠的 claim） | 每个 `(Src,Seq)` 只入账一次。后到的因 `Seq < inbox` 被拒绝，交易池将其丢弃 |
| 乱序 | 跳号的 claim 进入延迟队列，补齐后按序入账 |
| 延迟（中继离线） | 消息在源片累积。中继恢复后从 `inbox` 进度继续补交，不丢失也不重复（F6） |
| 未确认（源块未终局，或源片终局停滞） | 中继构造不出证明，状态停在 `sent`。终局恢复后证明跨越停滞区间，照常送达。源片如果重组掉未终局的消息，这些消息永远不会被领取（T-RP-6） |
| 目标片崩溃或重启 | inbox、余额和供应与账本原子提交，重启后一致。claim 被重组掉时会回到可领取状态，中继按 inbox 进度重新提交（T-XS-4） |
| 无超时退款 | 依照 P5，v1 依赖至少一个诚实中继 |

## 4. 验证结果

运行环境：macOS，`go test`。复用 03 的进程内集群，使用真实的 composed 协议、bolt 存储、执行器、sealer 和 voter，只模拟传输层；每个块和每张票都重复投递，每个 slot 都检查终局安全性。平台共 3 个分片，运行其中 0、1 两片，分片 2 只存在于清单中，供冒充测试使用。每片 7 个成员（f=2）；`-race` 或 `-short` 下每片 4 个成员。每个场景结束时，都对两片的链头状态和终局状态分别检查供应守恒，并检查各片收到的总额不超过对方发出的总额。

| 场景（验收项 / 测试矩阵） | 测试 | 结果 |
| --- | --- | --- |
| 正常路径 T-XS-1、未确认、重启 T-XS-4 | `TestCrossShardTransferLifecycle` | 状态依次经过 sent → source-finalized → included → delivered。未终局时中继产出 0 个 claim，余额不变。入账后、终局前目标片全员崩溃并重启，余额、状态和 inbox 不变，中继不再重复领取，之后正常终局。反向 1→0 的转账正常 |
| 重复 T-RP-3、T-XS-3 | `TestCrossShardDuplicateClaims` | 同一个 claim 在同一轮提交两次，加上一个只含首条消息的竞争 claim；之后在后续块再次提交；目标片全员重启后再提交一次。余额只增加一次，`In=30`。重复的 claim 在准入时被拒绝；包含已消费 claim 的块执行失败 |
| 乱序 T-RP-4、延迟 T-XS-2 | `TestCrossShardOutOfOrderAndDelayedRelay` | 中继离线期间 4 个源块共 5 条消息全部终局，但都没有入账。最后一个 claim 的准入结果为 `Deferred, Gap=3`；倒序提交的 3 个 claim 全部滞留在交易池；补交第 1 个后，5 条消息按序入账，中继再查为 0 |
| 未确认（终局停滞） | `TestCrossShardAcrossFinalityStall` | 停掉 f+1 个源片成员后转出的消息，在停滞期间状态一直是 sent，也构造不出 claim。成员恢复后，证明的区块头链长度 ≥ 2，消息正常送达 |
| 伪造 T-RP-5、T-RP-7、T-WS-6、T-WS-3 | `TestCrossShardForgedClaims` | 篡改金额、收款人、序号，`Src` 改写为 2，改写源头 Outbox 去承诺伪造消息，签名少于法定人数，签名错误，用他片证书，证书不相邻，头链断裂：10 种情况在准入和执行中都被拒绝，提交到交易池后也不入账。claim 发错分片、transfer 发往他片、xtransfer 发往本片都被拒绝。之后合法的 claim 正常送达 |
| Merkle 与编码 | `cap/shard TestMerkleProofsAllSizes`、`TestMessageEncodingAndID` | 1–33 个叶子的每个位置都能通过验证；错误的叶子、索引、路径和根都会被拒绝；叶子与内部节点有域分离；MsgID 绑定平台 |
| 配置与种类 | `model/account TestShardConfigBinding`、`TestUnshardedChainRejectsCrossShardKinds`、`TestClaimSizeLimit` | 分片参数必须与网络名一致；非分片链拒绝 xtransfer 和 claim；claim 不受 4 KiB 限制 |

**变异检查**：以下四种改动分别让对应测试失败。
- 去掉 inbox 序号检查：重复测试失败（“resubmitted claim admitted”）；
- 去掉证书验证：伪造测试失败（“few-signatures admitted”）；
- 去掉 Merkle 校验：伪造测试失败（“amount admitted”）；
- 不写供应记录：生命周期测试的守恒断言失败。

**CI**：依赖守卫、gofmt、build、vet 和 `go test -race ./...` 全部通过。

## 5. 尚未覆盖，留给其他任务

- **节点装配（08）**：`cmd/gochainkit-shard` 生成的节点图还没有启用分片模式。需要用平台清单推导各片的 binding 和成员集，配置 `source-verifier`，并给 `model/account` 传入 `shard` 配置和 `verifier` 依赖。需要的 binding 由各片创世推导，分片模式的 binding 本身不依赖 verifier。
- **HTTP 接口（08 / 10）**：`GET /v1/shard/outbox`、`/v1/shard/status` 和内置的 `shard/relay` 插件，可以直接包装 `poa.Outbound` 与 `account.MessageStatus`。v1 中继目前以库函数形式提供。
- **E 层级（10）**：多进程网络上复跑本矩阵，加上跨片比例 10% 的压测（T-PF-2）。
- `Outbound` 从源片终局块向前回溯；如果源片从未向某个 dst 发过消息，会扫描到创世。生产中继应当从 inbox 进度对应的位置开始，或者补充高度索引。
