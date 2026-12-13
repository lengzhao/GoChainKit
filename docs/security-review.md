# 生产就绪度与安全审查（GCK-1）

审查日期：2026-12-11。范围：HTTP API、libp2p 网络与消息路由、密钥、共识/验证、配置默认值与 `cmd/` 入口。依据为本仓库源码与现有测试；修复后 `make ci`（gofmt、build、vet、`go test -race ./...`）通过。

本文只记录可由外部输入或配置真实触发的问题，不罗列泛化建议。位置中标注“main”的行号指修复前 main 分支，其余为当前分支。严重度按“谁能触发 × 影响”判定：未认证网络/HTTP 对端可致链停顿、改写主链或持续资源放大为高；需特定条件或影响有界为中；仅本地配置、开发路径或信息暴露为低。

## 结论摘要

| 编号 | 严重度 | 问题 | 结论 |
| --- | --- | --- | --- |
| H-1 | 高 | PoA 不校验未来时间戳，单个成员可独自改写主链 | 已修复 |
| H-2 | 高 | 导入器先拉正文、执行交易，后校验封印 | 已修复 |
| H-3 | 高 | 同步服务每个请求遍历整条主链 | 已修复 |
| H-4 | 高 | 构块对 Deferred/Rejected 候选逐个重试，O(n²) | 已修复 |
| H-5 | 高 | 交易池可被永久 Deferred 交易填满并经同步扩散 | 已修复（需配置 ledger 依赖；费率淘汰为后续任务） |
| M-1 | 中 | libp2p 入站流无按 peer 限制，帧缓冲按声明长度预分配 | 已修复 |
| M-2 | 中 | UTXO 余额查询每次全量扫描输出集 | 已修复（GCK-11，协议版本 `3/owner-index`） |
| M-3 | 中 | 有效侧链块无保存上限（低难度分叉、成员旧 slot 分叉） | 已修复 |
| M-4 | 中 | PoA 签名器在同一 slot 内重组后会再签一个块（同 slot 双签），导致集成测试 `TestAuthorityThreeNodesHTTPForkAndObserverRecovery` 偶发失败 | 已修复 |
| M-5 | 中 | 管理入口每次带令牌的访问都写审计，抓取与探针约 3 个月写满后监控失效 | 已修复（GCK-19） |
| L-1 | 低 | `GET /v1/node` 公开 peer 与监听地址 | 已解决（GCK-7，地址与 peer 移到管理入口） |
| L-2 | 低 | `/metrics` 每次抓取复制并解码整个交易池 | 已修复（交易池实现 `core.MempoolInspector` 时） |
| L-3 | 低 | 高度查询与 PoW 难度校验按祖先遍历 | 高度查询已改用持久化索引（GCK-18）；PoW 回溯有界，接受风险 |
| L-4 | 低 | HTTP 响应在内存中缓冲 | 接受风险 |
| L-5 | 低 | PoW `futureDrift` 无上界，时钟加法可溢出 | 已修复 |
| L-6 | 低 | 口令仅来自环境变量，无强度校验；compose 带开发默认口令 | 接受风险 |
| L-7 | 低 | 钱包信任节点返回的币额与网络名 | 接受风险 |
| L-8 | 低 | devnet 容器内监听 0.0.0.0；`protocol/powkv` 无封印预检 | 接受风险 |

已核对且未发现问题的部分见文末。

## 高危

### H-1 PoA 不校验未来时间戳

- 严重度：高
- 位置：`protocol/composed/poa/rules.go:158`（main，`Validate`）；`protocol/composed/poa/choice.go:26`
- 描述：PoA 验证只要求 slot 单调前进与轮值签名，不比较本机时钟。成员的 slot 每隔“成员数”出现一次，任一成员都可以离线为自己未来的 slot 连续签块（时间戳每块前进 n 个 slot），瞬间造出任意长度的合法链。`protocol/composed/poa/choice` 按高度选链，诚实节点会导入并切换到这条链。
- 触发条件：任一被攻破或恶意的轮值成员；无需其他成员配合。
- 处理结论：已修复。已封印区块时间戳超过本机时钟 `futureDrift` 秒即拒绝，默认 `max(15, 2×slotSeconds)`，取值 1..86400。时钟到达后，该块可重新导入。这是与 PoW `futureDrift` 相同的本地准入检查，不计入规则身份，已有链的协议绑定不变。回归测试：`protocol/composed/poa/rules_test.go` `TestSealedFutureBlockRejectedUntilClockReachesIt`。

### H-2 导入器在校验封印前拉取正文并执行交易

- 严重度：高
- 位置：`replication/importer.go:57`（main，`Import`）；`protocol/composed/protocol.go:300`（main，`ValidateCandidate`）
- 描述：导入顺序原为“补齐正文 → ValidateCandidate → 执行全部交易 → ValidateBlock”。PoW 规则没有实现 `CandidateRule`，工作量与 PoA 签名都只在执行后检查。引用正文链还会先向其他 peer 拉取正文。
- 触发条件：任一通过协议与创世握手的 libp2p 对端（创世公开），经 `chain/sync/v1` 返回工作量或签名无效的区块（每页最多 32 块、2 MiB），每块都会触发完整执行与正文拉取。
- 处理结论：已修复。新增可选能力 `cap/consensus.SealValidator`。`composed.Protocol.ValidateSeal` 只用区块头校验父链接、绑定与规则封印：工作量、难度、权威签名和时间戳上限。`replication/importer` 在补齐正文和执行之前调用它，`ValidateBlock` 在执行后仍然必须调用。回归测试：`replication/importer_test.go` `TestImporterChecksSealBeforeFetchOrExecution`，`protocol/composed/counter_test.go` `TestValidateSealRejectsInsufficientWork`。

### H-3 同步服务每个请求遍历整条主链

- 严重度：高
- 位置：`replication/sync.go:174`、`:232`（main，`canonical`/`handle`）
- 描述：`handle` 持有同步全局锁，从链头逐块读取并解码到创世，再在内存中匹配 locator，单次请求的代价为 O(链高)。本地每个 tick 对每个 peer 的 `syncPeer` 也会重复一次。链增长后，单次遍历可能超过 5 s 的 Router 超时，导致同步永久失败。
- 触发条件：任一已连接对端持续发送 `chain/sync/v1` 请求；链足够长时，诚实流量也会触发。
- 处理结论：已修复。主链 ID 索引（升序 ID 加位置表）缓存在同步服务中；链头变化时，只从新链头回溯到缓存中的共同祖先，增量截断和追加。请求只读取返回页内的区块，语义与原实现一致：取最高共享 locator，游标优先，无匹配时从创世开始。回归测试：`replication/sync_test.go` `TestSyncServeReadsBoundedAndFollowsReorg`，覆盖重复请求的读取量与重组后的分页。

### H-4 构块对不可执行候选逐个重试

- 严重度：高
- 位置：`builder/basic.go:89-128`（main）；`protocol/composed/protocol.go:266`（`Draft` 内逐笔验签）
- 描述：执行器每报告一笔 Deferred/Rejected 交易，构块器只移除这一笔，然后重新 Draft（逐笔验签）并执行整个提案。交易池中有 n 笔此类交易时，单次构块需要约 n²/2 次验签和执行；交易池上限为 1000 时，约为 50 万次 Ed25519 验签。PoA slot 为 2 s，构块超时后会错过 slot，PoW 出块同样停滞。
- 触发条件：见 H-5。任何人都能提交无状态校验有效、但永远处于 Deferred 的交易，例如 UTXO 引用不存在的输出。
- 处理结论：已修复。新增 `builder/basic.maxSkips`（默认 32，取值 1..4096）。超过该次数后只保留失败项之前的前缀，再超过一倍则产出空块，单次构块最多执行 `2×maxSkips+2` 次。Deferred 交易仍留在交易池中。回归测试：`builder/basic_test.go` `TestBuildBoundsDeferredRetries`。

### H-5 交易池可被永久 Deferred 交易填满

- 严重度：高
- 位置：`mempool/memory.go:42-74`（`Add` 只做无状态校验，满后返回 ErrFull，无淘汰）；`api/service.go:154`（`admit`）；`replication/sync.go:394`（`pendingBytes` 把交易池内容随同步传播）；`model/utxo/utxo.go:315`（输入不存在时为 Deferred）；EVM nonce 过高、KV nonce 缺前驱、Bitcoin 时间锁同理。
- 描述：交易池准入只验证编码与签名，不检查状态。攻击者用任意新密钥签名引用不存在输出的 UTXO 交易，即可通过准入。这类交易永远不会被确认，也不会被淘汰（`builder` 只移除 Rejected），在 `maxTransactions`（默认配置 1000）或 `maxBytes` 用满后，所有正常交易都返回 `429 capacity`。同步还会把这些交易推送到所有 peer 的交易池，因此影响全网。
- 触发条件：未认证 HTTP `POST /v1/transactions`，或任一 libp2p 对端在同步请求中附带交易。
- 处理结论：已修复（GCK-10）。新增可选协议能力 `core.AdmissionChecker` 与模型能力 `cap/model.Admitter`，按 canonical 链头状态把交易分为永久无效（拒绝，HTTP 422）、暂不可执行（Deferred，有限接纳）和可执行；KV/PoW-KV、账户、EVM、UTXO、Bitcoin 均已实现（契约见 [接口](interfaces.md#状态化准入)）。`mempool/memory` 新增可选 `ledger` 依赖，HTTP 受理、同步传播与重组回填都经同一 `Add` 预检；Deferred 条目受 `maxDeferred`（默认 maxTransactions/4）与 `deferredTTL`（默认 10m）约束，池满时只淘汰 Deferred 条目，可执行交易不会被垃圾挡住；按 `Admission.Sender` 限额 `maxPerSender`（默认 64），nonce 缺口超过 `nonceWindow`（默认 64）直接拒绝；链头推进后重检并驱逐已永久无效的条目。H-4 的 `maxSkips` 仍限制构块重试。预设、devnet 与 authority-init 均已接 `ledger`；未配置时保持原无状态行为（仍有风险）。
- 残余风险：Deferred 份额仍可被持续洪泛轮换，攻击者可挤出诚实的 Deferred 交易（例如先于前驱到达的后续 nonce），但不再影响可执行交易；UTXO 输入不可用时无法区分“已花费”与“未知”（Bitcoin 可识别已知交易的输出），使用新密钥即可绕过按发送方限额，由 Deferred 总量与 TTL 兜底；可执行交易之间不按费率淘汰或替换，持有资金的攻击者可用可执行交易占满 `maxTransactions`（受每发送方限额约束，需真实余额/输出）。费率排序/替换与持久池已列入 TODO。
- 残余风险处理（GCK-14）：
  - 同步传播：`mempool/memory` 实现 `core.ExecutableMempool`，`pendingBytes` 只转发最近分类为可执行的条目，Deferred 条目不再经本节点扩散。选择按分类过滤而非按来源 peer 限额：交易池不记录来源 peer（HTTP、同步、重组回填共用 `Add`），按 peer 计数需要改 `Mempool.Add` 契约，而对端本身仍按自身 `maxDeferred`/`maxPerSender` 接纳；过滤在发送端即切断 Deferred 的放大路径。未实现该能力的交易池仍转发全部候选。尚未重检的条目沿用旧分类，可能短暂转发刚变为不可执行的条目，由对端准入拒绝或延期。
  - 重检开销：链头变化后每次 `Add`/`Candidates`/`Executable` 最多重检 `recheckBudget`（默认 256）条，按最久未检优先轮转，持续出块时也不会让尾部条目永远得不到重检；`/metrics` 改读 `core.MempoolInspector` 计数，不再触发重检。单次调用的最坏代价从 O(池大小) 次状态会话降为 O(recheckBudget)；扫描判定哪些条目过期仍为 O(池大小) 的内存操作。未重检条目由构块执行结果兜底。`GET /v1/transactions/{id}` 查询未命中确认索引时仍走 Candidates，受同一预算约束。
  - EVM 固有 gas：`model/evm` 预检用 geth `IntrinsicGas`（与执行相同的消息字段与链规则）拒绝 gasLimit 不足的交易（`ErrInvalidTransaction`，HTTP 422），不再入池后才在构块时被驱逐。
- 回归测试：`mempool/admission_test.go`（洪泛、字节界、TTL、链头重检、按发送方与 nonce 窗口、并发计数）；`mempool/hardening_test.go`（Executable 过滤、Stats 不重检、重检预算续检与轮转公平、配置校验）；`replication/sync_test.go` `TestPendingPropagatesOnlyExecutable`；`model/evm/intrinsic_test.go` `TestAdmissionRejectsBelowIntrinsicGas`；`api/http/admission_test.go` `TestHTTPFloodOfDeferredTransactions`；`protocol/composed/admission_test.go` `TestPropagatedFloodBoundedByStatefulAdmission`（无状态节点经同步向有状态节点洪泛）、`TestEVMAdmissionNonceAndFunds`、`TestBitcoinAdmissionSpentAndUnknownInputs`；`protocol/kv`、`model/account`、`model/utxo` 的 `admission_test.go`。

## 中危

### M-1 libp2p 入站流无按 peer 限制

- 严重度：中
- 位置：`network/libp2p.go:350`（main，`receive`）；`:294`（main，`read` 按声明长度 `make`）
- 描述：传输层共有 32 个入站槽，在读取请求之前分配，Router 的 `maxPerPeer` 要到读取完成后才生效。单个 peer 打开 32 个流且不发送数据，就能占满全部槽位，持续整个超时时间（默认 5 s），之后可以重复。帧长度头只要声明约 8 MiB，就会立即分配对应缓冲。
- 触发条件：任一可连接的 libp2p 对端，无需通过协议握手。
- 处理结论：已修复。新增 `network/libp2p.maxInboundPerPeer`（默认 4，取值 1..32），在占用全局槽位之前检查。帧缓冲随实际收到的字节增长。回归测试：`network/libp2p_test.go` `TestInboundStreamsBoundedPerPeer`。大量伪造 PeerID 仍可分摊占用槽位，需要连接管理与封禁名单，已归入 TODO 的“独立管理入口”（GCK-7 已提供按 PeerID 的持久封禁；伪造大量新 PeerID 仍是残余风险）。

### M-2 UTXO 余额查询全量扫描

- 严重度：中
- 位置：`model/utxo/coins.go:37`；`api/http/utxo/routes.go:132`
- 描述：`GET /v1/addresses/{address}/utxos` 每次扫描整个输出前缀，再按所有者过滤，代价为 O(UTXO 集)，与 `limit/offset` 无关。请求会检查取消，因此受 `requestTimeout`（10 s）与 `maxConcurrent`（64）约束，但单个客户端即可让节点 CPU 与存储读取持续饱和。
- 触发条件：未认证 HTTP 客户端并发请求。
- 处理结论：后续任务。需要按所有者建立索引；索引是否进入状态承诺属于协议决策，也可作为本地派生索引，需要单独设计。在此之前，生产部署应把查询 API 放在带限流的反向代理之后。
- 2026-12-11 更新（GCK-11）：已修复。所有者索引进入共识状态（`model/utxo/owner/` 前缀），与输出在同一状态转换中更新，查询只扫描该所有者的输出（见 `model/utxo/README.md`）。UTXO 模型协议版本变为 `3/owner-index`，创世与状态承诺改变；旧 UTXO 链需要新链身份或协调迁移，没有自动迁移。公共查询 API 仍建议放在带限流的反向代理之后。

### M-3 有效侧链块无保存上限

- 严重度：中
- 位置：`replication/importer.go`（任何验证通过的分支都会执行并保存）；`storage/branch.go`
- 描述：PoW 链在首次调整难度之前使用 `initialBits`。开发预设的难度极低，攻击者可以从创世附近低成本挖出任意多个侧链块；PoA 成员可以用自己过去的 slot 从任意祖先分叉签块。这些块都是有效块，会被执行并永久保存，导致磁盘与执行开销无界增长。
- 触发条件：PoW 网络中的任一对端（难度越低越容易）；PoA 网络中的任一成员。
- 处理结论：已修复（GCK-12）。分支账本新增本地侧链准入 `sideBranches`，不改变链规则、选链身份或存储格式（见 [存储·侧链准入](storage.md#侧链准入)）：
  - 最大分叉深度 `maxForkDepth`（默认 64）：分叉点比链头低超过 64 块就拒绝，即使分支更重也拒绝。从创世附近发起的低难度分叉，以及成员用旧 slot 发起的分叉，都在补正文和执行之前被拒绝。查找分叉点只回溯「链头加 64 个祖先」窗口和已保存的侧块，不扫描整条主链。
  - PoW 最小工作量 `minWorkPercent`（默认 25）：侧分支自分叉点起的累计工作量低于主链同高度区间的 25% 就拒绝；`protocol/composed/pow` 每次调整难度最多 4 倍，诚实竞争分支不会低于这个比例。选链会切换过去的块不做这项检查。
  - 侧块总量 `maxBlocks`（默认 1024）：满了以后淘汰死分支（分叉点已在窗口外，不可能再被延伸或重组），在同一事务中删除；不淘汰主链和窗口内的分支，淘汰不了就拒绝。删除沿用 GCK-5 的 `chain.SideBranchPruning` 承诺：`composed` 在 Rule 与 Choice 都声明时才声明，内置 `protocol/composed/pow`、`protocol/composed/poa/rules`、`protocol/composed/poa/choice`、`protocol/work` 已声明，`powkv` 本来就已声明。
  - 按 peer 配额：`replication/sync` 在上下文中标注已认证的 PeerID，`replication/importer` 限制单个 peer 每分钟最多导致保存 256 个侧块（`peerSideBlocks`/`peerSideWindow`）。切换主链时按被分离的块数计，这样权威成员同 slot 重签换头的刷块也受限。
  - 拒绝原因 `fork_depth`、`weak_branch`、`side_limit`、`peer_quota` 计入 `gochainkit_blocks_rejected_total`，标签集合固定。账本在 `Import` 中原子地再检查一次，所以本地出块同样受约束。重启时从分支图重建侧块索引。
  - 回归测试：`storage/side_test.go`（深度外拒绝、弱分支拒绝、无承诺时满了拒绝、只淘汰死分支且重启一致、默认窗口内 4 块深重组成功、prune 清扫被淘汰块的节点），`replication/side_admission_test.go`（peer 的 4 块深重组、深分叉在执行前拒绝并计入指标、按 peer 配额），`protocol/composed` 承诺委托测试。
  - 残余风险：不作承诺的自定义协议满了以后只拒绝、不删除，死分支一直占用容量，需要调大上限；被淘汰块独有的状态树节点要等手动 `prune` 回收；选链会切换过去的块不受总量限制（每次最多超出一次重组的深度），PoA 同分换头只靠 peer 配额限流；节点与网络分叉超过 `maxForkDepth` 后不会自动重组，需要人工从备份或重新同步恢复。

### M-4 PoA 三节点集成测试偶发失败（根因：签名器同 slot 双签）

- 严重度：中。CI 不可信，并且诚实成员会在同一 slot 签出两个互相冲突的块。
- 位置：`protocol/composed/poa/sealer.go` `Sealer.Seal`/`Ready`；表现在 `tests/integration/authority_network_test.go` 的 `at` 断言。
- 描述：在 main 上以 `-race -count=60` 运行可以复现。原签名器只检查“当前 slot 大于父块 slot 且轮到本成员”，不记录自己已经签过哪些 slot。测试中三个断开的成员各自在 slot 1/2/3 出块。连接时时钟仍停在 slot 3，member-2 重组到 winner（slot 1 的块）后，又在 slot 3 以 winner 为父签出第二个高度 2 的块，即同 slot 双签。测试在这个块上等到三节点链头一致并取作 `target`，随后 member-0 在 slot 4 出了高度 3 的块，API 返回的 `at` 因此与 `target` 不一致。失败输出：`target` 为 `h=2 ts=genesis+3 prod=member-2`，`at` 为 `h=3 ts=genesis+4 prod=member-0`。
- 触发条件：成员在本 slot 已出块，又在同一 slot 内因重组切换到另一个父块。时序决定测试是否失败。
- 处理结论：已修复，是生产代码缺陷，没有只放宽测试。`Sealer` 用互斥锁记录已签名的最高 slot，`Seal` 拒绝为不高于它的 slot 再签名，`Ready` 也会提前返回 `ErrNoProposal`。每个签名器进程每个 slot 最多签一个块，重组后放弃本 slot 剩余时间，等下一个属于自己的 slot。限制：记录只在内存中，同一 slot 内重启不受保护；验证规则仍不拒绝双签，双签证据与惩罚不在本次范围。回归测试：`protocol/composed/poa/sealer_test.go` `TestNoSecondSignatureInSameSlot`。集成测试另断言 slot 4 的链头只能是 member-0 以 winner 为父的高度 2 块。`go test -race -count=100` 连续通过。

### M-5 管理入口审计被抓取与探针写满（GCK-19）

- 严重度：中
- 位置：`api/http/admin.go`（GCK-7 引入，main ab1f54f）
- 描述：每个带令牌的请求（包括 Prometheus 每次抓取 `/metrics` 和每次 `/healthz`、`/readyz` 探针）都写一行约 115 字节的审计并 fsync；审计达到 64 MiB 上限或不可写时，管理入口对所有请求返回 503。15s 抓取约 3 个月写满，此后在没有任何人为操作的情况下监控与探针全部失效。此外未授权尝试虽每秒限一行，持续一周左右也能写满，从而阻断封禁等变更操作。
- 触发条件：长期正常运行（无需攻击者）；或能访问回环端口的本地进程持续发送无令牌请求。
- 处理结论：已修复。请求按方法分为只读（GET/HEAD/OPTIONS）与变更（其他方法）：只读请求不写审计，只在内存计数并通过 `gochainkit_admin_requests_total{class,status}`（3×5 个固定序列）暴露，审计已满或不可写时仍可用；变更请求执行前写入并 fsync，失败即 503 且不执行。未授权记录只写到上限的 3/4，为变更保留空间。新增可选的按大小内置轮转（`auditMaxBytes`、`auditKeep`，默认 64 MiB、不轮转），开启后最旧记录会被删除，由运维在完整留存与无人值守之间选择。新增 `gochainkit_admin_audit_file_bytes` 与两条告警。残余：只读访问不再逐条留痕，只有计数；挂在管理入口上的模块若在 GET 上改变状态则不会被审计（约定：状态变更只用非只读方法）。回归测试：`api/http/admin_test.go` `TestAdminReadsDoNotGrowAudit`、`TestAdminFullAuditKeepsReadsAndRefusesMutations`、`TestAdminUnwritableAuditKeepsReadsAndRefusesMutations`、`TestAdminUnauthorizedRecordsCannotFillAudit`、`TestAdminAuditRotation`；演练 `scripts/production-drill.sh` 第 5、5c 步。

## 低危

### L-1 `GET /v1/node` 公开网络拓扑

- 严重度：低
- 位置：`api/http/server.go:226-232`
- 描述：未认证请求可以拿到本节点 multiaddr 与全部 peer ID，便于攻击者定位网络。
- 处理结论：接受风险。默认监听 127.0.0.1，开发网络需要该信息。对外暴露 API 前，应通过配置移除 `network` 依赖或在代理层屏蔽该路由；管理与公开查询的分离已列入 TODO。
- 2026-12-11 更新（GCK-7）：已解决。公共 `GET /v1/node` 只返回协议身份；监听地址与 peer 列表改由令牌鉴权的管理入口 `GET /v1/admin/node` 提供。

### L-2 `/metrics` 每次复制交易池

- 严重度：低
- 位置：`api/http/ops/routes.go:151`
- 描述：每次抓取都调用 `Pool.Candidates`，复制并解码全部交易（最多 `maxBytes`，即 16 MiB），只是为了计数。
- 处理结论：已修复（GCK-14）。交易池可选实现 `core.MempoolInspector.Stats()`，`/metrics` 只读计数（并新增 Deferred 条数与字节数），不复制交易、不触发状态化重检；`mempool/memory` 已实现，未实现的交易池仍回退到 Candidates（原风险保留）。回归测试：`api/http/ops/routes_test.go` `TestMetricsReadPoolStatsWithoutCandidates`。

### L-3 祖先遍历型查询与校验

- 严重度：低
- 位置：`api/height`（`AtHeight` 按锚点遍历，见 `docs/reference-bodies.md`）；`protocol/composed/pow/rules.go:185-209`（每块最多回溯 `retargetInterval` 个祖先）
- 描述：高度查询为 O(锚点高度)，PoW 每块验证最多读取 2016 个祖先（默认值）。
- 处理结论：接受风险。前者受 HTTP 超时与并发约束，文档已说明它不是持久化高度索引；后者有界，并已由 H-2 前移到执行之前。持久化高度索引已列入 TODO 的性能项。
- 2026-12-12 更新（GCK-18）：分支账本实现 `chain.AncestorIndex`，`api/height` 与同步冷启动改用持久化 canonical 高度索引，与链高无关；线性账本仍按祖先遍历。PoW 调难回溯仍为有界遍历，接受风险。

### L-4 HTTP 响应全量缓冲

- 严重度：低
- 位置：`api/transport/server.go:275`
- 描述：为了统一错误改写，响应先写入内存，最多 `maxResponseBytes`（8 MiB）× `maxConcurrent`（64），约 512 MiB。
- 处理结论：接受风险。缓冲总量有界且可配置，部署时应按内存调小两者。

### L-5 PoW `futureDrift` 无上界

- 严重度：低
- 位置：`protocol/composed/pow/rules.go:175`
- 描述：`Clock().Unix()+FutureDrift` 可能溢出为负数，之后所有区块都被判为“过于未来”。
- 处理结论：已修复。限制为不超过 `MaxFutureDrift`（2³²），只拒绝此前会导致故障的配置，不改变规则身份。回归测试：`protocol/composed/pow/rules_test.go` `TestFutureDriftUpperBound`。

### L-6 口令来源与开发默认口令

- 严重度：低
- 位置：`keystore/secret/env.go:25`；`model/utxo/wallet/secret.go:17`；`compose.yaml:7`
- 描述：口令只能通过环境变量提供，同用户进程和 `/proc/<pid>/environ` 可以读取，也没有强度校验。compose 未设置口令时会回退到 `development-only-change-me`。
- 处理结论：接受风险。KDF 为 scrypt（N=2¹⁷，r=8，p=1）+ AES-256-GCM，弱口令只影响离线破解成本。默认口令只用于本地演示，`docs/docker-devnet.md` 已写明。生产应通过 `secret` 插件接入 KMS 或文件型密钥来源（当前可另写 `SecretSource` 插件）。

### L-7 钱包信任节点响应

- 严重度：低
- 位置：`model/utxo/wallet/wallet.go`（`Send` 使用 `/v1/node` 返回的网络名与 `/utxos` 返回的币额）
- 描述：UTXO 签名不承诺输入金额。恶意或被劫持的节点可以少报币额，使找零变少、多出的部分成为手续费；也可以返回错误的网络名。
- 处理结论：接受风险。钱包设计上连接自有节点，默认地址为 127.0.0.1，远程连接应使用 https。将输入金额纳入签名需要升级协议。

### L-8 开发网络监听地址与开发协议

- 严重度：低
- 位置：`node/devnet/init.go:241`、`:247`；`protocol/powkv/protocol.go:285`
- 描述：devnet 节点在容器内监听 0.0.0.0，compose 只把端口发布到 127.0.0.1。`protocol/powkv` 为 8 位难度的开发协议，没有实现 `SealValidator`，仍是先执行后校验。
- 处理结论：接受风险。两者都只用于开发，生产链应使用 composed 协议与自定义监听配置。

## 已核对且未发现问题

- HTTP：`api/transport` 默认值为请求体 2 MiB+1 KiB（`MaxBytesReader`）、`ReadHeaderTimeout` 5 s、`ReadTimeout`/`WriteTimeout` 15 s、`IdleTimeout` 30 s、请求超时 10 s、并发 64（超出立即返回 429），默认监听 127.0.0.1。请求 JSON 拒绝未知字段与尾随数据，ID 长度受限，错误响应只含固定错误码。EVM `call` 的 gas 受区块 `gasLimit` 约束，超时会取消解释器。交易工具服务的请求体与并发上限均有界。
- 消息路由：帧与路由名长度、全局及按 peer 的并发、超时、响应大小都有上限；未认证发送方被拒绝。正文服务的请求体为 2 KiB，ID 为 1 KiB，正文经过规范编码与 ID 复核。
- 同步：请求中的交易总量不超过 2 MiB，locator 不超过 128 个，响应页不超过 32 块、2 MiB，区块解码前先检查 4 MiB 上限与规范 JSON。
- 密钥：scrypt + AES-GCM，AAD 绑定 key ID；目录 0700、文件 0600，拒绝符号链接与宽松权限；用 `os.Root` 防止路径逃逸；写入采用临时文件、fsync、link 方式；口令与私钥用后清零；签名错误不回显存储信息。authority-init 与 devnet 拒绝覆盖已有目录。
- 共识与模型：PoW 紧凑难度要求规范编码，难度调整有夹逼与上限；金额运算均使用带溢出检查的 `asset.Add`；UTXO 检查同交易与同区块内的双花和输出冲突；PoA 签名域绑定完整区块头与链绑定。外部输入路径上未发现 panic（唯一的 `panic` 位于 `storage/statetree` 内部的不可达分支）。
