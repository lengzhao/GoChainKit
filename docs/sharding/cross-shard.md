# 跨分片转账 · 按邻片区块自动执行

目标规范，配合[分片协议](protocol.md) D9–D12 阅读。接口和编码为拟议方案。当前代码仍走[旧 Claim 流程](cross-shard-v1.md)，下列接口尚未上线。

## D9 源片记录与承诺

Alice 在 A 向相邻 B 的 Bob 转账 100。A100 校验签名、显式源片和目的片、余额和 nonce，扣除 100 和手续费，写入发往 B 的出站消息。K=30 时，B130 必须取得 A100 的完整出站数据，给 Bob 记入 100。B130 没有本地交易时也必须完成入账。没有第二笔用户交易、领取手续费、Relay 服务或 Claim 重试队列。

统一消息信封包含版本、类型、平台域、原始源片、原始交易 ID、最终目的片、下一跳和有长度上限的载荷。首版只启用 Transfer，载荷包含发送方、收款方和金额。未知类型拒绝，不静默跳过。扩展处理器须绑定共识版本。原始交易 ID 在该平台和源片内标识一次转账，逐跳转发不改变原始身份。区块内顺序由执行顺序决定。出站数据与回执、状态、索引在同一提交边界持久化，按 (所属片, 块哈希, 下一跳) 查询。使用高度作为查找入口，不能仅按高度缓存分叉数据。

**完整性约束**：每个有效方向独立承诺有序完整列表。源片写入 Header 的父、左子、右子三个方向分别计算：

```text
OutRoot = H(domain, platform, sourceShard, slot, nextHop, count, canonicalLengthPrefixedMessages)
```

使用域分离、固定整数端序、明确长度和空列表测试向量。每个方向的邻块哈希指向过去，OutRoot 承诺本块输出，两者不得混用。接收方按自身在源片的方向直接重算并比较，不需要逐条或桶级 Merkle 路径。缺项、重复、换序、换方向和伪造空列表均应失败。列表中不含本块哈希，避免自引用。

**S1 冻结的编码**（`cap/shard/outbound.go`；测试向量在 `outbound_test.go`，已用独立 Python 实现核对）：

| 项 | 编码 |
| --- | --- |
| 消息信封 v1 | 大端：`u8 version=1 ‖ u16 kind ‖ platform[32] ‖ u32 origin ‖ originTx[32] ‖ u32 dst ‖ u32 nextHop ‖ u32 len ‖ payload`，载荷 ≤ 1024 字节。首版只有 kind=1 Transfer；未知版本或类型、尾随字节、origin = dst 均拒绝 |
| Transfer 载荷 | `from[32] ‖ to[32] ‖ u64 amount`（amount > 0） |
| OutRoot | `sha256("gochainkit/shard/out/v1\0" ‖ platform ‖ u32 source ‖ u64 globalSlot ‖ u32 nextHop ‖ u32 count ‖ (u32 len ‖ envelope)*)`，空列表同样有根 |
| Header.Links | 固定 3 项，依次为父、左、右：`null` 表示该方向此槽没有邻片；`{"Out":…}` 表示边已存在但还没到引用期；`{"Ref":…,"Out":…}` 表示正在引用。分片模式下 `Header.Outbox` 为空 |
| 每边上限 | 当槽活跃拓扑中经过该边的有序片对数 × `pairMessages`；超过上限则不能出块 |

## D10 邻片只读接口

下列路径由本片节点对外提供。请求发给指定源片，路径中的 shard 是提供数据的片。网络访问与共识执行分开。

| 拟议 GET 路径 | 用途及必要响应 |
| --- | --- |
| `/v1/shards/{shard}/heights/{height}` | 发现规范块候选。返回块哈希、当前链头、终局检查点及可验证的选链依据。响应可能随重组变化 |
| `/v1/shards/{shard}/blocks/{hash}` | 按哈希获取区块、Header、签章及验证所需材料。检查平台、分片、父链、槽位、哈希、授权与规范链归属 |
| `/v1/shards/{shard}/blocks/{hash}/outbox/{nextHop}` | 返回完整有序列表、条数、方向及块哈希。空桶返回可验证的零条记录 |
| `/v1/shards/{shard}/transfers/{originShard}/{txID}` | 查询本片所见的转入、转发或到账块、下一跳与确认状态。重组后仅把规范记录显示为有效 |

节点内的 NeighborSync 在邻片出块后立即预取头、验证材料及发往本片的完整列表，按链 ID、块哈希和方向存入本地 NeighborStore。利用 K 槽缓冲并行预取，执行器只读本地快照。改选时失效的是规范映射，不能按高度复用旧分支内容。记录预取命中率和等待时间。同步模块不签名、不发交易、不决定入账。

高度查询用于发现，后续读取固定同一哈希。区块按哈希存在仍可能是侧链，须由本地邻片验证器核对签章、连续区块头、选链和终局证据。证据不足时等待同步，单个 HTTP 响应不能裁决分叉。对已取得的来源数据设置大小、超时与并发上限。若使用分页，所有页必须绑定同一块和桶，完整重组并验证后方可执行。

| 情况 | 节点行为 |
| --- | --- |
| 与方向根匹配的空桶 | 成功，消费零条 |
| 超时、404、数据裁剪、缺页、源链尚未同步 | 暂缓验证，换节点或从归档补齐。不能据此永久拒绝块 |
| 某节点返回与方向根不符的数据 | 丢弃响应并换源。区分提供者错误与块本身无效 |
| 块承诺了错误高度、非法目的地或违反协议的消息 | 有充分证据后拒绝该候选块 |
| 引用块被源片改选 | 按[联动回滚规则](protocol.md)重新选链与重放 |

### D10 实现（S3）

`replication/neighbor` 实现 NeighborSync / NeighborStore，编码无关；`protocol/composed/poa.NeighborVerifier` 和 `composed.(*Protocol).NeighborHeader/NeighborList` 提供 composed PoA 的具体编码（契约见 `cap/shard/neighbor.go`）。

- **头**：`/blocks/{hash}` 返回 `{"shard","hash","raw"}`，`raw` 是 `composed.NeighborEnvelope{Header, Proof}` 的规范 JSON（不含区块体）。验证器按邻片清单身份检查 binding、父链与高度、出块人与签章、终局证书和 Links 结构（活跃边恰有条目、32 字节方向根、引用期前无引用、首个引用指向创世、此后必须有前驱）。邻片自身引用是否为其邻片的规范块由该片法定人数和终局证据负责，本片不递归验证。
- **选链与终局**：每个邻片维护已验证头树，按 `(Justified, View, Height, ID 较小)` 选规范链，且不离开最高终局检查点。块 A 的终局证据为“已验证头链上存在 Y，`Y.Finalized` 覆盖 A”。两个互斥检查点触发 `ErrSafetyHalt`，依赖它的查询与 `Run` 停止。
- **列表**：`/outbox/{nextHop}?page=N` 每页重复 `block/nextHop/pages/count`。取数端要求页号连续、全部页绑定同一块和方向、条数一致，然后按接收方方向重算 OutRoot。删改、重复、换序、混用分叉页、伪造空列表、换方向、伪造规范头、按错哈希返回块都记为提供者错误，降级该来源并换源；超时、404、缺页记为 `ErrUnavailable`，暂缓重试（`Wait` 指数退避），不当作空列表。
- **缓存与归档**：按 (链, 块哈希, 方向) 缓存，归档写入 `cap/storage`（`neighbor/headers/v1`、`neighbor/lists/v1`），只写验证通过的数据。启动时重新验证归档头，读取缓存或归档列表前按头重算方向根，篡改的归档会被丢弃并重新取数。断网后已取齐的槽可直接重放；`Sync.Serving` 让归档节点作为其他节点的数据源。
- **引用**：`Sync` 实现 `shardcap.ReferenceSource`：`Reference` 只读本地已验证视图，`VerifyReference` 检查高度、规范性（`ErrNotCanonical` 可随邻片改选撤销）与连续性（CV-18）。`Inputs(slot)` 按邻片 ID 升序给出引用块和完整列表，`Prefetch/Run` 利用 K 槽缓冲预取，并根据提供者链头发现较短的高视图重建分支。`Stats` 记录命中、未命中、提供者错误、不可用、重组和等待时间。
- **网关**：`GET /v1/accounts/{addr}?shard=k` 与 `GET /v1/fees?shard=k` 必须显式指定片号，缺省不默认 0；不再按地址取模选片（见[路由](routing.md)）。

**可复现示例**：`go test ./replication/neighbor -run ExampleHandler -v` 启动 D10 服务并打印按高度发现、按哈希取块、两页列表、创世空列表和链头以上高度的应答；`go test ./protocol/composed/poa -run TestNeighbor -v` 运行两组真实 PoA 分片（各 4 成员，K=3），双方经 HTTP 互取邻片数据出块与验证，并校验非空列表、终局证据、离线重放和伪造头拒绝。接口形态：

```text
GET /v1/shards/0/heights/1
{"height":1,"ids":["<hex>"],"head":"<hex>","headHeight":1,"finalized":0}
GET /v1/shards/0/blocks/<hex>
{"shard":0,"hash":"<hex>","raw":"<base64 NeighborEnvelope>"}
GET /v1/shards/0/blocks/<hex>/outbox/1?page=0
{"block":"<hex>","nextHop":1,"index":0,"pages":2,"count":3,"items":["<base64 envelope>", ...]}
```

**节点装配**：多片清单生成的 `node.yaml` 启用邻片协议。`protocol` 绑定本片 Layout（进入创世绑定，`Bindings` 同步改为带 Layout 推导），`references` 指向 `replication/neighbor` 服务；该服务使用 `protocol/composed/poa/neighbor-verifier` 验证邻片头，归档写入成员目录下的 `neighbor.db`，作为节点资源和后台任务运行，首次查询时自动打开归档（账本恢复会在资源启动前验证链头）。`replication/neighbor/server` 作为 API 模块挂载上述三条只读路由，同时提供本链数据和本节点已验证的邻片归档。`init` 自动把邻片成员的 API 写入 `endpoints`；单独生成配置时用 `gochainkit-shard config --neighbor <片号>=http://host:port`（每个邻片至少一个），缺失则拒绝生成。构块时邻片数据未齐返回 `ErrNoProposal`，本槽不出块、稍后重试，节点不退出。

真实进程验证（3 片 × 4 成员，`--delay-seconds 6`，K=3）：各片持续出块，片 1@52 的父向引用等于片 0@49 的规范块，片 1 节点能提供它归档的片 0 数据。停掉片 0 全部成员后，片 1、片 2 停在 70（片 0 最后高度 67 + K）且进程存活；片 0 重启后三片同步推进，邻片始终落后 K。网关按 `?shard=0/1/2` 查询同一地址得到三个独立账户，缺省片号返回 400，未知片号返回 404。

账户模型尚未产生出站信封，真实节点上的列表为空；非空列表由 composed PoA 双片测试覆盖。旧的 Claim 流程在启用 Layout 后不再产生 Outbox 承诺，入站执行与清理分别在 S4、S7 完成。`/transfers/...` 查询属 S6。

## D11 确定性执行与重放

1. 构块者和验证者使用相同规则解析邻片引用。取数层先取得并验证所有依赖，生成按块哈希固定的只读输入。提交前重查依赖版本，发生改选则放弃过期结果。
2. 按邻片 ID 升序、桶内原始顺序执行全部入站，之后按块内顺序执行本地交易。首版建议允许同块花费已入账余额。执行器不访问网络、墙钟或可变的远程链头。
3. 最终目的片核对 DstShard 后向本地收款地址加款。中间片仅转发。按确定顺序形成系统回执、出站桶和状态根，构块、提案验证、导入、同步及离线重放必须得到相同结果。
4. 一条边的源高度 h 只在接收高度 h+K 消费。连续父链、固定引用和完整桶确保同一规范历史不重复消费。按块原子提交，崩溃后从最后已提交父状态恢复。重组先撤旧状态再执行新分支，不在旧余额上追加。取消 Claim 专用 Inbox 游标；可保留按原始交易 ID 的可回滚查询索引。
5. 源片回执、桶、依赖证据必须支持落后节点追块。剪枝前确认归档可恢复或存在带必要依赖的可信检查点。不能把 K 当作数据保留上限。

## D12 非邻片路由与容量

沿树的唯一路径逐跳转发，每次只向距离目的片更近的邻居发出。校验上一跳、下一跳、显式目的片和消息不变字段，拒绝回送和绕路。以 0 起始片号为例：

```text
3@100 → 1@130 → 0@160 → 2@190 → 6@220
  扣款     转发     转发     转发      入账
```

四跳最早耗时 4×60 秒，另计等待数据与终局的时间。只在源片扣款和收取用户手续费，中间片同时计入等额转入与转出，余额不变。任一一致的依赖闭合快照应满足：

```text
全部余额 + 已销毁手续费 + 各片累计转出 − 各片累计转入 = 创世分配总额
```

**容量必须在发出之前约束。** 每块必须处理所有入站，不能在接收端截断。首版可按每个有向源片与最终目的片对设置固定的每槽消息数和字节配额。静态路由下，同一对在同一条边的每个槽只对应一个源槽。装配时累加经过每条边及节点的最坏负载，包含证明、转发、回执与本地执行预算。超限清单拒绝启动，源片超额交易留待后续槽。优先验证根片汇聚和连续空块转发，不预设一定达到吞吐目标。
