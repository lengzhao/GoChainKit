# libp2p 与开发用 PoW

本轮实现固定低难度的工作量证明链，不兼容比特币的交易、脚本、P2P 协议或经济规则。工作量证明和通信是独立插件；网络身份只用于连接认证，不代表共识投票权。

## 能力与边界

cap/consensus.WorkProtocol 在最小对象接口之外提供 Parent、Work 与可取消 Seal；具体 PoW 协议决定格式和验算规则。protocol/powkv 复用 KV 交易的签名和执行语义，但区块具有独立 PoW 格式与协议身份，不把 nonce 等字段加到所有区块。

cap/chain.BranchLedger.Import 保存验证后的任意已知父块分支，选链与最终性由注入的 BranchPolicy 决定，存储只保存不透明分数。PoW 策略以本地验算的累计工作量选链，不接收远端声称的累计工作量；严格更重才切换，同权暂留当前链。分支保存独立状态快照，主链切换时确认交易与回执索引随链头原子替换。replication/importer 负责完整验证、执行、导入，以及按新主链重新检查被撤销分支的交易。

示例协议固定要求区块 ID 的首字节为零（8 位目标），每个有效非创世块计 256 单位工作量；创世为零。该规则由协议版本固定，区块不能自报一个更容易的目标。挖矿从随机 nonce 起点搜索，多个矿工不必重复同一搜索序列。

固定难度、无奖励、无自动调难；空区块可正常挖掘。低难度用于测试节点竞争和重组，不适合承载有价值资产。网络分区期间双方均可继续出块，恢复连接后按累计工作量收敛；同权分区需要后续区块打破平局。

## libp2p 传输配置

network/libp2p 支持 listen、seeds、maxMessageBytes、timeout、maxInboundPerPeer（单个 peer 同时占用的入站流上限，默认 4，取值 1..32；全局入站流上限为 32）和 banFile（持久封禁名单，见下文），通过 Deps 注入 Libp2pIdentity；网络本身不读写密钥文件。身份适配器使用 Store 持久化密钥，默认开发图采用加密文件与环境口令来源。未配置身份依赖会在构造时失败，不再隐式生成临时身份。listen 与 seeds 使用 libp2p multiaddr，种子地址须包含对方 peer ID。详见 [密钥保存](key-management.md)。

请求协议在进入业务处理前比较协议描述符及规范创世区块的 SHA-256 指纹。不同链即使协议名称相同也不能互通。节点地址和错误消息不会代替链协议验算。

默认 payload 上限 4 MiB、超时 5 秒，入站与出站各最多 32 个并行请求。帧在分配读取缓冲前检查长度；业务接入仍需限制块批次、祖先查询及交易数量。Connect、流读写和等待出站预算均受超时或调用者取消约束。种子连接失败会定期重试，节点关闭时取消重连并等待请求处理结束。

Network 由根节点的 resources 管理生命周期。出块调度通过 Replicator 协调同步，不持有网络连接管理能力。无效网络输入应拒绝并继续服务；存储故障须向根运行器上报。

## 启动多节点

```sh
go run ./cmd/gochainkit --config presets/pow.yaml
```

默认监听本机 19001，数据文件为 data/pow-chain.db。身份由 keystore 保存，启动前须通过 GOCHAINKIT_KEYSTORE_PASSWORD 环境变量提供该保存目录的口令；口令不写进 YAML。命令行启动后打印 Listening 地址，包含连接所需 peer ID。

复制 preset 为第二、第三个配置；分别使用独立数据库、密钥目录及监听端口，例如 19002 和 19003。把第一个节点打印的完整地址写入其他节点 network.config.seeds，种子连接会自动重试。节点必须使用相同协议配置和创世，复用旧 KV 数据库会被拒绝。旧明文 identityPath 不会被自动导入或覆盖；切换身份保存前先按密钥文档显式导入，或按新 PeerID 更新连接地址。

consensus/pow 的 interval 控制挖矿尝试间隔，mining 默认为 true，设 false 即只监督同步服务。同步轮询由独立 replication/sync 插件的 interval 配置控制；旧 consensus.config.syncInterval 已移除。停机可使用中断信号或 CLI 的 --run-for。关闭多个矿工后用 mining: false 重启同一批数据，连接到更重链可继续追赶；同权分支需要后续工作量打破平局。

同步采用分页的主链区块和本地验证，不将其他节点的链头声明直接当作可信状态。接收块在父块快照上重执行、验证工作量后再导入；同步游标与二进制 ID 在传输中保持字节形式。资源与消息限制是保守的默认值；指标、告警与部署步骤见 [运维探针与指标](operations.md) 和 [生产部署手册](production-deployment.md)，大规模网络仍需按实际负载压测。


## 同步、导入与共识装配

`replication/importer` 通过 `ImportDeps` 接收分支协议、账本、执行器和交易池，负责一次完整的验块、执行、原子导入及重组后的交易池维护。协议实现可选能力 `cap/consensus.SealValidator`（composed 已实现）时，导入器在补齐正文与执行交易之前先用区块头校验工作量、权威签名与时间戳上限，封印无效的远端块不会触发正文拉取或执行。保存未切为主链的有效分支时，也会回收其中尚未在当前主链确认的交易，避免独立矿工只能通过追上源链才看到已从源节点交易池移除的交易；不因此改变选链或同分保持当前链头的规则。已提交后的维护失败保留 `CommittedError`，清理使用独立限时上下文，正常停机不会取消已成功提交后的必要清理。

导入器同时执行侧链准入（见 [存储·侧链准入](storage.md#侧链准入)）：执行前先调用账本的 `AdmitBranch`，按分叉深度、PoW 工作量比例和侧块总量拒绝；另外按来源 peer 配额限流。`replication/sync` 用 `replication.WithPeer` 在上下文中标注拉取对象，这个对象是 Router 请求的已认证 PeerID。`replication/importer` 的 `peerSideBlocks`（默认 256）限制单个 peer 在每个 `peerSideWindow`（默认 `1m`）内导致保存的侧块数：未成为主链的块计 1，切换主链时按被分离的块数计，这样同分换头的刷块（例如权威成员反复重签自己的 slot）也受限。配额用完后，该 peer 再发来不延伸链头的块就拒绝（`peer_quota`），窗口结束后恢复；跟踪的 peer 数最多 4096 个。本地出块不带 peer，不受配额限制。`peerSideBlocks` 取负数停用配额。拒绝原因计入 `gochainkit_blocks_rejected_total`。

`replication/sync` 通过 `SyncDeps` 接收分支协议、只读账本视图、交易池、网络和导入器，负责主链分页追赶及交易传播。账本实现 `chain.AncestorIndex`（分支账本，格式 4 起）时，服务端直接按持久化 canonical 高度索引定位，冷启动第一页也只读取页内的块；否则缓存主链 ID 索引，链头变化时只从共同祖先增量更新。持久索引路径只读取返回页内的区块。缓存路径在首次构建和分叉切换时还要读取祖先。每页最多 32 块、2 MiB；超过 2 MiB 的单个区块（例如携带大合约部署包）单独成页且不附带待传播交易，其大小由协议的 DecodeBlock 与传输层限制约束，因此 `network/libp2p` 默认 `maxMessageBytes` 为 8 MiB，可承载 base64 编码后的 4 MiB 区块。它通过显式注入的 MessageRouter 注册 `chain/sync/v1`；停止时注销路由、拒绝新请求、取消并等待已进入的处理器，再上报故障。Router 是同一 Network Handler 的唯一所有者，正文服务等其他消费者注册独立路由。见 [路由与引用正文](reference-bodies.md)。

### 网络与路由依赖

`network/router` 独占底层 Handler，消费 `cap/network.Transport`，由宿主管理资源启动和停止。网络插件可继续提供完整 Network，消费方只声明自己使用的部分。

| 消费方 | 网络能力 | 路由能力 |
| --- | --- | --- |
| 同步 | PeerView 列出对端 | Registrar 注册同步页，Requester 请求同步页 |
| 远程正文来源 | PeerView 选择对端 | Requester |
| 正文服务 | 无 | Registrar |
| PoA 投票 | 无 | Registrar 与 Broadcaster |
| 运维探针 | PeerView 统计对端 | 无 |

Registrar 返回的注册句柄由使用者关闭。路由器声明协议绑定时，同步、正文和投票在装配阶段核对协议身份。已认证的发送方身份继续来自网络层。

### 发送方身份、断开与广播

Network Handler 签名为 `func(ctx, from, payload)`，`from` 是传输层认证的对端身份（libp2p 为 PeerID，取自加密连接而非载荷），与 `Peers()`、`Request` 使用相同编码。Router 把 `from` 原样交给路由处理器，并按发送方限制并发：`maxPerPeer`（默认 `max(1, maxConcurrent/4)`，不得超过 `maxConcurrent`），单个 peer 无法占满全部入站槽位；传输层另按 `maxInboundPerPeer` 限制，慢速或空闲流也无法占满传输层槽位。`Network.Disconnect(peer)` 关闭当前连接，不等于封禁，对端或种子重连仍可再次连接。持久封禁由 `network/libp2p` 的 `banFile` 提供（2026-12 GCK-7）：名单为 PeerID 的 JSON 数组（最多 10000 个，文件不超过 1 MiB），按认证后的 PeerID 拦截出入站连接，启动时加载，文件损坏或不可读时网络启动失败；未配置 `banFile` 时封禁操作失败。封禁、解封与断开通过令牌鉴权的管理入口操作，见 [运维探针与指标](operations.md#管理操作和审计)。

`MessageRouter.Broadcast(ctx, route, data)` 对当前全部 peer 尽力扇出，逐个复用 `Request` 的字节、超时和出站并发预算；单个 peer 失败只计入 `BroadcastResult.Failed`，返回错误仅表示参数非法、已停止或取消。响应被丢弃，因此需要应答语义的场景仍应使用 `Request`。它是基于请求的扇出，不是 gossip/pubsub；大规模网络的多跳传播需另行实现。

`consensus/pow` 只负责构块、封印调度与监督，通过 `PoWDeps` 接收协议、账本视图、构块器、导入器和同步服务；不隐藏创建子插件。链头改变时取消旧父块上的挖矿。同步和导入不要求 `WorkProtocol`，其他使用单父块分支的共识可以复用；多父块或 DAG 同步需要独立实现对应能力。

构造时同时检查协议描述符和同一个 `LedgerID`，防止同协议的不同账本被误装配。网络对端的无效输入只拒绝该请求；本地依赖故障通过 `LocalServiceError` 上报，不因为与取消或交易错误同时发生而被吞掉。

成功保存但未切换到主链的合法分支，其交易若尚未被当前主链确认，也会尝试回收到交易池；否则源节点确认后停止传播交易，而独立矿工又可能长期保持各自同工作量分支，交易会滞留侧链。该回收与重组回收共享逻辑，不改变选链或交易执行规则；交易池容量及本地状态相关构块校验仍生效。保存后维护失败仍返回 CommittedError。

## C1 固定名单单检查点同步

显式导入 `protocol/composed/c1` 并选择 `protocol/composed/c1/choice` 和 `protocol/composed/c1/reactor`。这是固定初始片、21 人等权、15 票门槛下的单个 F→H 实例。现有预设不自动启用。普通 PoA voter 与 C1 票的签名域、轮次和终局语义不同，不能混用。

- 在同一 PluginKit 图注入 `protocol`、`ledger`、`importer`、`signer`、`journal`、`peers`、`router`。`journal` 使用本成员本实例独占的持久 Backend，须与账本分库。`peers` 指向链网络，`router` 指向该网络的消息路由器。导入器必须同时支持普通导块和决定安装。
- 将同一个 reactor 放到 Runner 的 `resources` 和 `workers`。先启动账本、网络和路由，再启动 reactor，最后启动业务资源。账本在 Hub.Join 内只做本地协调。reactor 在 Start 中开放恢复取数路由，重放本地决定、补齐缺块并确认交易池后才返回。此时 Runner 才能继续启动后续资源、发布就绪并运行出块、投票和裁剪协程。退出时先停止协程，再注销路由、等待请求并关闭日志。
- 仅在受信的首次创建时设置 `bootstrap: true`。记录原始 F 的区块 ID。重启时移除 bootstrap，设置 `recoverAnchor` 为原始 ID 的十六进制串，即使发布应答丢失而账本 F 已推进。缺失、损坏、错成员或错实例的签名日志均须停止排查。禁止重新初始化代替恢复。
- `poll` 默认 200ms，`timeout` 默认 1s，第 r 轮的阶段等待时间为 `(r + 1) × timeout`。`skew` 默认 1s，投票在 H 槽结束加偏差之后启动。网络请求复用路由超时。投票定时与远端取数独立，预投和预提交各自等待同轮 15 个不同身份的参与票，允许混合值。业务头变化不触发换轮。

路由 `c1/exchange/v1` 按实例轮询。每页最多 64 张原始签名，包含提案、冲突票、旧轮推进票，同时提供决定证书、有效 POL 和本地最高分历史的 ID。接收方按本地 F 对应的名单验签，重放不会重复计票。页上限 512 KiB，使用 composed 的 32 字节块 ID，单票签名最多 4096 字节。按 ID 每次取一个块，网络和路由限额须覆盖单块及封装。完整后缀从 H 逆查至本地祖先，再按正序带上来源 peer 交给导入器。只有本地已验决定对应的精确路径可申请恢复准入。候选按本地重执行结果评分，普通分支容量、深度和 peer 配额仍然适用。

发布切换留下待确认交易池变更时，普通切换、联动回退及重选都不能改头。启动、发布重试和确认时检查待重放的 New 等于实际规范头。异常时保留证书、F 和变更记录，拒绝重放和开放业务。Hub 仅在邻片引用不再兼容时才会计划截断。引用已经由对应邻片终局覆盖且该终局不回退时，合法换叉应保留引用。直接调用联动接口的回归测试覆盖防御边界，未证明合法引用能自动触发该计划。

发布完成后保持本实例在线提供历史。无可用正文副本时，恢复停在取数阶段，可取消后使用原日志再次启动。跨批实例调度、归档交接、跨片证明来源、换届和动态片装配由后续阶段负责。复现命令为 `go test -race -count=1 -run 'TestReactor|TestPendingHead|TestBatchPublicationCrash' ./protocol/composed/c1`。测试使用独立 Bolt 账本和真实 Router，传输层在进程内模拟断连和丢块。
