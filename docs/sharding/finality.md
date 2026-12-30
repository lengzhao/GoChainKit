# 分片确认与恢复边界

现行依据为[正常路径](2026-12-19-normal-path.md)和[数据结构](data-structures.md)。

| 观察对象 | 可以得出的结论 |
| --- | --- |
| 直接邻片引用 | 目的块依赖指定源块。转账是否到账还要核对两端处理记录，见[钱包](wallet.md) |
| 分片正常路径 | 同届 N 人时，从 H+1 开始沿同一分支统计后续普通块的不同有效签名成员，达到 ⌊2N/3⌋+1 时确认 H。H 本身、占位块和重复成员不增加计数 |
| 普通 PoA 投票 | 配置投票型分支选择时按该实现处理投票和证书。分片正常路径不要求独立投票、证书或递归邻片证明 |

节点从本地历史推导确认进度。恢复时对照各片相同高度的块 ID 和状态根，发生分支变化时重新核对源块引用和目标执行结果。单次查询失败不能证明回滚。签名计数没有给出跨分支不可逆保证。全验证节点按[实际引用](linked-reorg.md)联动回退。

## 跨片终局约束

**当前限制。** [分片 PoA](../../protocol/composed/poa/choice.go) 对分片块的 `Finalized` 返回空 ID。普通 PoA 不产生网关终局标志。启用 BatchBFT 后，网关仅在源、目标处理块均被各自已安装的决议覆盖时返回 `final=true`。详见[查询接口](wallet.md)。引用延迟 K、根片确认窗口和两端确认均不能单独作为不可逆结算的依据。

**设计要求，尚未完整实现。** 本片的[组合终局点](../architecture.md#终局性组合)只给出上限。发布终局前，每个将被覆盖的块所依赖的邻片块都必须按确切 ID 获得不可回滚保证。这条原则沿依赖逐级成立，也包括动态子片创世引用的父片锚点。各片高度可能不同，不能跨片比较高度来代替引用校验。

例如 B108 引用 A106，而 A 只终局到 A100。即使 B 的本地规则已认可 B108，也只能推进到所有依赖都满足条件的连续前缀。B108 可以先执行并显示到账，仍需允许[联动重组](cross-shard.md#跨片重组约束)。依赖暂不可验证时等待。若已发布的终局与依赖冲突，停止受影响的推进并保留两端块 ID 和终局点，禁止静默改写历史。

验收要同时检查安全性和恢复能力。分区、占位块、成员切换和重启期间不得出现冲突终局。恢复通信并满足各规则的推进条件后，验证节点能继续推进，尤其检查父片等待子片引用、子片又等待父片锚点的情况。

---

# 历史附录 · 区块确认与故障恢复（分片 03）

> 以下全文保留旧阶段的设计假设、编号和实验记录。涉及旧字段、递归证明、独立投票或 TC 补块的要求仅适用于当时的方案，不作为当前分片验收条件。

## 1. 确认凭据

| 对象 | 内容 | 说明 |
| --- | --- | --- |
| `Checkpoint` | `{Height, ID}` | 区块高度与 32 字节区块 ID |
| `Vote` | `{Source, Target}` | 签名域为 `{Chain: 链 binding (ShardChainID), Purpose: "shard/vote", Version: "1"}`，签名内容是 Vote 的 JSON |
| `Certificate` | `Vote` + `Signers`（按成员顺序的位图，高位在前）+ `Signatures`（按置位顺序） | 签名数 ≥ `Quorum(n) = ⌊2n/3⌋+1`（n=21 时为 15）|
| `Header.Finality` | `{Justified, Finalized, Certificate?}` 的确定性 CBOR | 创世块为空，含义是“创世即证成、即终局” |

**确定性规则**（`poa.Choice.ValidateFinality`，只依赖父块头）：
1. 不带证书时，子块继承父块的 `Justified` 和 `Finalized`。
2. 带证书时，必须满足 `Cert.Target == 父块` 且 `Cert.Source == 父块.Justified`，签名者取父块锚定的成员集。子块的 `Justified` 设为父块；如果 `Target.Height == Source.Height+1`，`Finalized` 设为 Source。
3. 头中的字段必须与按上述规则重新计算的结果逐字节相等，否则整块非法。

**跨片验证接口**（给 09 复用）：
- `poa.VerifyCertificate(ctx, verifier, binding, members, cert)`：自包含，只需要平台清单推导出的 binding 和成员集。
- `cert.Finalizes()`：返回被终局的 Source；只有 Target 是 Source 的直接子块时才成立（T-RP-8）。
- `poa.HeaderFinality(envelope)`：读取任意区块头记录的证成和终局状态。

## 2. 选链与确认等级

- **Score** = `(头中 Justified.Height, Height)`。**Prefer** 依次比较：证成高度高者优先，其次高度，最后 ID 字节序小者。
- **`Finalized(b)`** 返回头中的 `Finalized.ID`。存储层已经保证终局单调，并拒绝把规范链切到不包含当前终局块的分支（`keepsFinality`），因此已终局块不会回滚。
- **确认等级**按 D13：`included` 指在规范链上且已 fsync；`finalized` 指高度 ≤ 链头记录的 `Finalized.Height`。
- **正常延迟**：h 块导入时，h-1 证成、h-2 终局，即落后链头 2 个块，2 s 时隙下约 4 s。出块者缺席一个 slot 时延迟加 2 s。

## 3. 投票者（`protocol/composed/poa/voter`）

- 每次规范链头变化时，成员对新链头 T 投 `Vote{Source: T.Justified, Target: T}`。同一 Target 的诚实票 Source 必然相同，因此可以直接聚合。
- **投票锁**（`lockFile`）保存 `{Target, Source}`，规则是 Target 高度严格递增、Source 高度不减，这排除了双票和环绕票。锁**先 fsync 落盘再签名**（临时文件写入、fsync、rename、目录 fsync）。崩溃最多导致少投一票，不会多投。
- 收到的票依次做窗口检查（终局高度 < Target ≤ 链头+64）、去重（相同的签名票不再验签）、成员与签名验证，然后计票。每个成员在同一 Target 高度只计第一张票。凑够法定人数后组成证书，放入 Choice 的证书池，供下一个出块者写入区块头。
- 新收到的票会向所有已连接节点转发一跳，因此非全连接拓扑也能传开。本地最新一票每隔 `rebroadcast`（默认 1 s）重发一次，用于分区恢复后补齐。
- **举证**：同一成员的两张票 Target 高度相同（`double`），或一张票的区间严格包含另一张（`surround`），都会生成 `Evidence{Kind, Member, A, B}`。两张票都带签名，可以独立验证。举证可写入 `evidenceFile`（JSONL）。v1 只检测，不罚没。
- **出块 slot 记录**（sealer `slotFile`）：签名前落盘当前 slot。重启后，同一 slot 不会再签第二个块。

## 4. 失联、冲突与恢复行为

| 情况 | 行为 |
| --- | --- |
| ≤ 6 个成员失联（n=21） | 继续出块（缺席成员的 slot 被跳过），终局照常推进 |
| ≥ 7 个成员失联，或网络不满足部分同步 | 凑不齐证书，终局停滞；只要轮到的出块者在线就继续出块，`included` 不受影响。恢复后的下一张相邻证书会一次性追平终局 |
| 网络分区（如 11/10） | 两侧都凑不齐 15 票，均不产生新终局；各自可以出块。分区恢复后，按“证成优先、其次高度”收敛到一条链。分区期间的块都未终局，可以重组 |
| 出块者双签（同一 slot 出两个块） | 两个块都合法。诚实成员只为先看到的那个投票，并按 ID 收敛到同一个块；同一高度不会第二次投票 |
| 成员双投或环绕投票 | 冲突票不计入证书，并生成举证。拜占庭成员 ≤ 6 时不可能出现两张冲突证书（FFG 可追责安全性）|
| 重复消息（块、票） | 块重复导入是空操作（`ErrAlreadyCommitted`）；重复票在验签前就被去重，不计票，也不转发 |
| 进程崩溃 / kill -9 | bolt 原子提交，重启后链头和终局与崩溃前一致。投票锁与 slot 记录在签名前落盘，所以重启后不会双投或双签。节点通过同步追平链头后继续投票 |
| 投票锁或 slot 记录损坏 | 节点拒绝启动（安全失败），需要人工处理 |
| 从备份恢复（T-RC-2） | **必须同时保留 `vote-lock.cbor` 和 `sealer-slot.cbor`**，或者恢复后等终局越过备份时刻再启用签名者。否则可能对旧高度二次投票（可检测，但违反 F4）|

**活性说明**：Source 不减的规则在极端分叉下可能让成员暂时无法投票，直到它所在的分支出现更高的证成块。这时选链的“证成优先”会把诚实成员拉回证成更高的分支。

## 5. 验证结果

运行环境：macOS，`go test`。进程内集群使用真实的 composed 协议、bolt 存储、执行器、sealer 和 voter，只模拟传输层，并**对每个块和每张票都重复投递一次**。每个 slot 结束后检查两项不变量：全局同一高度只有一个终局块；每个节点的终局单调、不切链。集群规模为 n=21（容错 f=6）。`-race` 构建下规模降为 n=7（f=2），场景不变，只检查并发安全；所有故障数都按 f=⌊(n-1)/3⌋ 推导。

| ID | 测试 | 结果 |
| --- | --- | --- |
| T-FN-1 | `TestClusterFinalityFollowsHead`（21 成员，43 个 slot）| 链头 43，终局 41；每个 slot 都满足终局 ≥ 链头-2 |
| T-FN-2 | `TestClusterFinalityQuorumLoss`：停 6 个，42 个 slot | 链头 5→35，终局 3→33 |
| T-FN-3 | 同上：再停 1 个（共 7 个），42 个 slot；随后 7 个从磁盘重启 | 链头 35→63，终局停在 34；重启后 6 个 slot：链头 69、终局 67 |
| T-FN-6 | `TestClusterPartitionHeals`：11/10 分区 30 个 slot 后恢复 | 分区前终局 4，分区期间 5（分区前已收集的票）；两侧链头 20..22 分叉；恢复 6 个 slot 后收敛，链头 27、终局 25 |
| 冲突区块 | `TestClusterEquivocationIsContained`：出块者双签并分发给两半成员，另有 6 个拜占庭成员对两个块都投票 | 没有冲突终局；所有诚实节点都记录了 `double` 举证；8 个 slot 后链头 14、终局 12 |
| T-FN-4/5, T-RC-1 | `TestClusterRestartKeepsLocks` | 重启后投票锁一致；同高冲突块不会再投票；重启的出块者拒绝在同一 slot 再签（对照组：不带记录的 sealer 会签）；10 个 slot 后全网链头 14、终局 12 |
| T-FN-7 | `TestVoterRecordsEvidence`、`TestConflictClassification` | 检测出 double 和 surround，举证中的两张票都能独立验签；伪造成员的票被拒绝 |
| T-RP-7 | `TestVerifyCertificate` | 14 个签名、重复签名、签名者超出成员集、他片成员、他片 binding、篡改 Target、位图过长都被拒绝 |
| T-RP-8 | `TestVerifyCertificate` | 非相邻证书 `Finalizes()=false` |
| 头字段篡改 | `TestValidateFinalityRejectsTampering` | 抬高终局、修改证成、以祖父块为 Target、Source 与父块的证成块不符、删掉一个签名、缺少字段，均被拒绝 |
| 真实网络 | `tests/integration TestAuthorityFinalityOverNetwork`（libp2p + router，4 成员）| 4/4：链头 8、终局 6；3/4：链头 14、终局 12；2/4：链头 18、终局停在 13；2 个成员从磁盘重启（锁保留）后：链头 24、终局 22 |

变异检查：去掉投票锁判断后，`TestClusterRestartKeepsLocks` 失败（“restarted member voted twice at one height”）。

## 6. 尚未覆盖 / 交给其他任务

- 多进程的 21 节点 kill -9 和分区（T-FN-6 E 层级、T-RC-1/2）：依赖分片 02 的组网脚本，按[新计划](development-plan.md)复跑并覆盖跨片回滚。
- 出块者双签目前靠投票规则消化，还没有输出区块级举证（只对投票输出举证）。
- 证书使用逐个 ed25519 签名（P6 默认方案），15×64 B，验证 < 1 ms。
