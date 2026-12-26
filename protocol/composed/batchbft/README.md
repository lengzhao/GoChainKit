# BatchBFT 单检查点投票与分片 PoA 终局

BatchBFT（Batch Byzantine Fault Tolerance，批次拜占庭容错共识）将轮值出块与终局投票解耦。验证者对每批的检查点独立换轮投票，足额预提交确认该区块及其历史。当前分片预设组合 PoA 出块和 BatchBFT 终局。

早期设计代号为 C1。新链使用 `account-batchbft`。协议身份、签名域和持久化格式与旧测试链不兼容，请重新初始化网络。

C1-02 的 `Journal` 保护固定 21 人、15 票门槛的单检查点签名与证书。C1-03 的 `Batch` 接入分片 PoA、分支账本和交易池。现有预设保持原协议，宿主须显式选择 BatchBFT 新链。

## C1-08 独立入口

见[构建、21 节点启动、扩片与冷启复测](../../../docs/plans/2026-12-25-c1-08-host.md)。显式选择 account-batchbft 时，静态片和动态片均装配多批宿主。以下各阶段保留单独使用底层 API 时的约束。

## 新链时序

`account-batchbft` 在创世时统一设置时序。默认每跳在源槽后 5 分钟处理跨片输入。终局或同步滞后可能继续延长等待。默认 PoA 仍用 60 秒引用延迟。

| 清单字段 | 初始化参数 | 默认值 | 约束 |
|---|---|---|---|
| `slotSeconds` | `--slot-seconds` | 2 秒 | 1 至 3600 秒 |
| `delaySeconds` | `--delay-seconds` | 300 秒 | 正整数，至多 86400 秒，必须能被槽长整除 |
| `checkpointSlots` | `--checkpoint-slots` | 24 槽 | 2 至 1024，至多 K 槽，且不能超过公告期 `management.publicitySlots` |
| `election.termSlots` | `--election` 第一项 | 480 槽 | 批长的整数倍，整数除以 2 后必须大于 K，最大 2⁵³−1 |

K = delaySeconds / slotSeconds。选举仍需明确 21 席及两项保证金，首项可写 `default`。下面使用测试保证金，运行前按宿主说明配置密钥库密码。

```sh
gochainkit-shard init --profile account-batchbft --out ./c1-net \
  --election default:21:1:1

gochainkit-shard init --profile account-batchbft --out ./c1-custom \
  --slot-seconds 3 --delay-seconds 225 --checkpoint-slots 8 \
  --publicity-slots 8 --election 320:21:1:1
```

若改为 1 秒槽长并保留 300 秒延迟，K 会升至 300，需要同时增大届长，例如 720 槽。校验只保证时序关系成立，具体吞吐与故障恢复预算仍需实测。变更时序会改变平台身份，已有网络应保留原清单和数据库。旧版显式 120 秒、240 槽的清单省略批长时仍取 24。

动态片在本地高度 2K 完成交接。默认配置下，启动委员会确认 288…300，继任委员会确认 301…311，之后恢复 24 槽一批。若交接点恰为批末，只确认一次。初始片无需切批。离线验票用 `NewCommitteeWithTiming` 传入可信的批长、届长、K 与启动模式，原 `NewCommittee` 保留旧版独立验票语义。

## C1-03 接入

1. 导入本包，通过 PluginKit 的 `protocol/composed/batchbft/choice` 或 `NewChoice` 包装 PoA choice。依赖为 `base`、`members`、`verifier` 和按需注入的 `references`。目标是创世即启用的固定片、固定等权名单、PoA `PlaceholderBlocks=true`。生产规则和投票使用同一成员提供方。组合身份绑定基础排序、名单、版本、门槛、批长和届长，沿用原有轮值出块、生产签名水位及确定性占位块。链身份发生改变，禁止沿用旧链数据库。
2. 以该 composed 协议创建 KV 分支账本、执行器和 replication importer。用同一账本及其 importer 的 `Installer` 能力装配 `BatchDeps`。该层只提供本地 Go 接口。业务出块、网络、取数、换轮定时和就绪状态由宿主驱动。每个适用邻片引用均须通过 `References.CheckReference` 核验精确的片、高度和 ID。存在引用而缺少验证器时拒绝，不以原有确认进度充当终局。
3. 每批每成员仅在可信首次初始化时 `CreateBatch`，日志库独立于账本。重启关闭旧句柄，使用原始 F 的 ID 调用 `RecoverBatch`，包括发布结果未知时。单日志单活。日志缺失、损坏或重放中出现违规签名时停机保留现场，不清库、不重签。Batch 在预留本地提案时及重放该事件时，按当时已验历史和有效 POL 核对选值。之后到达的高分历史不会改写原意图。宿主还须保留原 PoA sealer 持久槽记录。
4. 导块仍走 importer。调用 `Refresh` 持久化同 F 的完整 H 历史，`Sign` 前也会刷新。先从本地账本取完整区块，再从 F 逐块重放并验证承诺与封印。默认首批 1…23，以后每批 24 槽。仅数本批正常签名块，零交易正常块计 1，`composed.IsEmpty` 计 0。规范头超过 H 时不计后缀。用 `Status` 和 `History` 读取最高分及其他已验历史，正文是按高度升序的区块编码数组的 wirecodec 编码。同步方仍须逐块导入验证。
5. `Sign` 至少等到 H+1 的槽起点加本机 `Skew`，按传入轮次和阶段选择值。提案优先已有非空 POL，缺正文先取数。预投先遵守锁，只有无锁、无严格旧轮同值 POL 且完整提案严格低分时才因分数投 nil。缺失提案仍可在超时后投 nil。用 `Receive`、`Accept`、`Expire` 驱动日志。
6. 一旦决定即停签。缺正文时 `Publish` 返回取数错误，保留决定。KV 账本提供可选能力 `DecisionPreparer`。只缺 H 时，收到决定或恢复日志会自动登记该 ID。连续缺多块时，宿主调用 `PrepareRecovery`，传入从已存父块之后到 H 的连续升序区块，重启后如仍缺多个块则重新登记。未实现此能力的账本沿用自身的导入限制，显式调用 `PrepareRecovery` 会报错。逐块通过 importer 验证导入后重试 `Publish`。`Status.Installed` 只表示日志已备齐证明与正文。账本的 `Finality` 返回独立的持久证书、终局点和交易池待处理标志。切换使用 BranchGroup 协调，保留兼容规范后缀，否则从决定值的后代重选。同一事务写规范高度、交易、回执、链头、联动回退计划、证书和 F。导块的 `Finalized` 字段仍由原策略计算。
7. 发布或回执丢失后先恢复账本和原日志，再重试同一 `Publish`。如果换叉，账本保留新旧链头，importer 按原顺序重放交易池增删，成功后确认。未确认期间禁止下一批投票和新规范导入。交易池仍受 5 秒维护预算、容量和有效性约束，内存池重启会丢失已确认维护过的内容。不能保证交易最终纳入。

### 保留与限制

- 恢复从创世起复验证书链、规范 ID 和游标。裁剪保留各次决定的起始状态以验证历史名单，最近一次决定的起始 F 及之后的状态还用于重放日志。关闭基于深度的侧链自动淘汰，普通导入仍受本地侧链容量和分叉深度限制。账本复验证书后，仅对当前批次决定指向的精确区块及已核对父链的缺失段放宽这两项限制，保留封印、执行、祖先和终局检查。登记仅驻留内存，发布时清除。账本快照包括独立终局记录，签名日志须单独保管。快照还原仍要求 `VerifyAll` 所需的完整状态，备份安排在裁剪前。
- 本阶段不运行网络驱动或自动交接，不提供邻片证书同步、动态片或换届验收。每批保留所有已验候选，日志、重放耗时和证书验证成本随历史增长。

## C1-02 日志接口

### 接入边界

1. 宿主从已执行的 F 读取对 F+1 生效的有序授权名单，校验届和链规则，调用 `NewCommittee`。实例摘要绑定检查点和完整名单，包括成员 ID、公钥和顺序。按实际链、消息用途和编码版本分域，签名载荷还绑定实例摘要、轮、阶段、成员索引和精确值。空 ID 只表示 nil。
2. 每个检查点、每个本地成员独占一份持久数据库的 `batchbft/v1` 命名空间。仅可信首次初始化调用 `Create`，重启调用 `Recover`。宿主负责关闭数据库，禁止回退快照、复制密钥并行运行或在恢复失败后重建空库。签名器在写事务内调用，恢复期间在读事务内重验，依赖不得重入同一数据库或日志。
3. 宿主负责槽末保护、定时、提案选择和取数。`SaveHistory` 通过注入的 `HistoryVerifier` 校验完整历史，按实际 H 块 ID 匹配，保存正文。验证器必须能从本地可信输入确定性地复验执行、祖先、生产者和邻片终局，返回本批正常块数。日志单测使用固定正文替身，Batch 集成测试使用真实分片 PoA。
4. `Receive` 输入单票，`Accept` 原子输入完整 POL 或非 nil 决定证书。重复身份按值保留证据，同阶段参与只计一次。通过 `Status` 查看水位、锁、可重提值和决定，使用 `Signed`、`Votes`、`Proof`、`History` 取回重播材料。出现冲突决定时保留证据并返回 `ErrConflict`，停止写入。

每份日志只允许一个活跃的 `Journal` 句柄。宿主在重开前须停止旧句柄的所有读写，恢复后只使用新句柄。旧句柄的读方法只看内存，`Status` 仍可能成功返回过期的锁或决定。写事务会核对日志头，这项检查无法保证旧读者看到最新状态。

## 持久化顺序

- 每次写事务核对旧日志头，原子追加事件和新日志头。头包含序号和从实例、签名人起算的滚动摘要。重启按序复验事件并重建状态，缺项、损坏或身份不符时拒绝恢复。存储或签名事务出错后原句柄失效，重新恢复再判断是否提交。
- `Sign` 先提交精确签名意图、水位和适用的锁，再调用密钥、验签、提交原票，最后返回。未完成意图只允许同位置同内容续签，已完成票直接取回。进轮、越过阶段或决定后不能回签。签名器已执行但提交回滚时可能对同一内容再次调用密钥。
- 预提交意图一经持久化，本轮预提交值就已固定。本轮预提交意图已落盘或签名步骤已关闭、且尚未决定时，同轮非 nil POL、匹配的提案或已有锁、完整已验历史三项齐备即补锁。三项到达顺序不限，锁随最后一项的事件一起持久化和重放，保留原票、签名意图及水位。进入下一轮后不再补旧轮锁。仅进入预提交阶段尚未写入意图时，仍在签名前锁定。
- 任意轮决定随形成证明的事件持久化，立即停签。缺正文时保留决定，按决定 ID 补齐验过的历史，再调用 `Install` 记录本地完成。该标志只说明证书与相符历史均已持久化。规范索引、回执、分支切换和 F 由上层 `Batch.Publish` 一致发布。
- 日志保留本实例原始事件和历史，恢复成本随数据量增长。摘要能检测日志缺损，不能识别整库被替换成较旧的一致快照。单份日志不跨实例使用，日志本身不裁剪。

## 复测

在仓库根目录执行以下命令。中断测试在 Bolt 事务回调后注入回滚或在提交后返回结果未知，关闭并重开文件，另测签名器报错。覆盖签名前后、决定记录、正文和安装步骤。未模拟整机掉电或磁盘固件故障。

```sh
go test -count=1 ./protocol/composed ./protocol/composed/poa ./protocol/composed/batchbft ./storage ./replication ./replication/neighbor ./tests/c1sim
go test -race -count=3 ./protocol/composed/batchbft ./tests/c1sim ./storage ./replication
go vet ./protocol/composed ./protocol/composed/poa ./protocol/composed/batchbft ./storage ./replication ./replication/neighbor ./tests/c1sim ./cap/chain
go build ./...
make dependencies
```

## C1-05 固定初始片的全量验证

按全局槽 s 取布局中的所有直接邻片。对初始邻片，s < K 不引用，s = K 引用创世，之后引用 s−K。每条引用先在本机已验证的邻片账本上读取已安装的 F，再核对以 F.ID 为锚的指定高度祖先 ID。账本在发布时验证决定与执行段，重开时从创世复验证书链。执行头 E、已收但未发布的决定和邻片头缓存都不能替代 F。交易池待确认标志只表示本机还有维护工作。

- 在同一全验证节点内，将同一个 `replication/neighbor/hub` 注入各片的 `ChoiceDeps.References`、KV 的 `Group`、邻片服务和服务端的 `Hub`。所有片在启动前注册，账本并行启动。Hub 按来源片将本机读取与已加入账本的终局证明关联。服务端编码器只需实现 `neighbor.ServingProtocol`。包装 `BranchGroup` 时应将 `Join` 收到的账本及其终局读取能力透传给 Hub。composed 的 `References` 仍指向本片邻片服务，负责头、前序、反向引用和消息列表。固定 21 人时为每个 `poa.NeighborShard` 设置 `fixedMembers: true`，名单须与邻片创世匹配。治理换届的接入方式见 C1-06。
- 包装 `ServerDeps.Ledger` 时同时透传同一账本的 `neighbor.Ledger` 和 `query.BlockReceipts`。缺少 `ReceiptBlock` 时 `NewServer` 在注册前返回错误，避免重启后无法重建邻片输出。服务端可省略祖先索引。
- 正常块和占位块使用同一规则。缺覆盖时导入返回 `chain.ErrDependency`，构块返回 `core.ErrNoProposal`。由邻片自身的 BatchBFT 实例补齐数据和投票证明、发布 F 后重试。已覆盖但 ID 不符时拒绝。即使超过 K 槽也要 15 票。已终局的占位链头可直接引用，无须等后继块。
- 仅纯缺证或数据未到时等待。本机邻片读取故障保留原错和 `replication.LocalServiceError`，混有缺证的故障也上报，纯取消不标记为本机故障。签名前先核对所有引用的终局，单边缺证不能掩盖另一边的冲突。
- 启动时各片先检查本地状态与证书，再在 Hub 中一起校验旧链头，随后按原流程处理联动回退与重选。持锁期间只从本机取邻片头。某片从较早备份还原，无法覆盖已有引用时，整组启动失败。须恢复匹配的历史及证书再重启，不能在锁内等待网络。包装 KV 的 `BranchGroup` 时须透传 `RecoveryContext` 的返回值到 `Join`。冷启动在发布锁内按本机规范高度分段补头，每段至多 MaxAncestry 个头，逐个验证后再核对目标 ID。建议持久化邻片归档以减少恢复耗时。
- 仅适用于同一固定平台内从槽 0 启动的直接邻片。宿主负责每批日志及实例切换。该组测试未启用动态拓扑、换届或远端轻验证，未改默认预设。

```sh
go test -count=1 -v -run '^TestCross' ./protocol/composed/batchbft
go test -race -count=3 -run '^TestCross' ./protocol/composed/batchbft
BATCHBFT_REAL_SLOTS=1 go test -count=1 -v -run '^TestCrossLatency$' ./protocol/composed/batchbft
```

双片恢复测试关闭 F95 的账本和签名日志，将时钟推进 84 槽再重开，依次决定 119、143、167。A119 缺最后一票时 B156 必须等待 A96。另测相同 E、不同 F 的备份混用。延迟测试使用两个进程内全验证节点、独立 Bolt 账本和日志、内存邻片归档。按 2 秒一槽计时，从槽 1 开始构建首个零交易正常块，到源片发布 H23 并读回 F，再到对端独立安装该证明、验证槽 1 的精确 ID、头与列表。槽 24 起点加 1 秒为签名保护截止点。默认加速时钟，设置 BATCHBFT_REAL_SLOTS=1 后按墙钟节奏等待。投票由本地日志和测试密钥生成，区块与证明在进程内交付，未测公网传播、业务到账或集群吞吐。

## C1-06 固定初始片换届

### 授权与运行

- 新链使用同一个 `poa.Governed` 提供方装配出块规则、PoA choice 和 BatchBFT choice。以 21 个不同身份和公钥初始化，绑定本片账本，账户分片模型设置 `Election.TermSlots=240`、`Seats=21` 和正数注册保证金。实验关闭缺席扣罚。邻片配置相同创世名单，`FixedMembers=false`。本地选举、治理状态及分片名单公告支持至多 21 人。原有清单生成器和动态子片快照仍限制 16 人，未改默认预设。
- 以已安装 F 的 ID 读取执行后状态，取对 F+1 生效的有序名单。每届从首个授权点起核对身份、公钥和顺序。首届起点为创世，以后为 239、479 等。高度 120 冻结的候选仅在 240 起生效，候选不足则按原规则沿用名单。届号按高度计算，即使名单不变，签名仍绑定具体实例。
- F215 授权旧届投 239。即使 E 已到 246 或实际时间已跨多届，旧届只有 14 票时仍须等候。完整决定先记日志，精确正文补齐且执行通过后才可发布。发布回执不确定时恢复原日志重试。确认交易池维护并复核交接证明后，F239 才授权下一批投 263。换叉后按原规则重选兼容后代，撤销旧索引和回执，交易重新校验，过期槽按占位规则补齐。新批从空日志重新计算分数。
- 生产者可依合法父状态暂定出块。按链、片和生产密钥独占持久 `poa.SealerConfig.SlotFile`，跨届、重启和换叉保留同一文件。若已有生产历史却遗失文件，停签并恢复可靠副本。Sealer 无法自行区分首次创建和文件遗失。
- 宿主一次运行一个检查点。旧批发布并确认后，Reactor 退出，Host 为下一批选择独立日志。观察节点在 Host 装配时省略 Signer。直接使用单批 API 时还要设置 `BatchDeps.Observer=true`。观察节点同步、验票和发布但不签名。观察日志与成员日志不能互相恢复。恢复期宿主保持业务关闭，不能把单批启动成功当作已追平全链。曾参与签名的实例必须恢复原签名日志。
- 对方已切换实例时，按 H 向支持 `DecisionArchive.DecisionAt` 的节点取回已发布证明，按高度和 ID 取回终局段。接收方从本地 F 逐批验签、执行、发布，禁止直接跳到最新届。没有归档时需同实例在线节点或可信备份。账本包装器应透传归档能力。
- 读取 active、pending 时仅纯缺键可按治理规则使用缺省值。缺键混有读错或本机故障时，停止本次授权和证明服务，保留原错。恢复后重新读取该锚点的执行状态。
- 启用外部终局时，KV 要求验证器透传 `VerifyDecisionAt(context.Context, core.LedgerReader, core.Block, chain.Decision) error`，缺失时 `NewKV` 返回错误。准备、发布和冷启动均使用待核验账本。BatchBFT 的 `VerifySegment` 也会复核签票。直接调用 BatchBFT 的 `VerifyDecision` 或 `CommitteeAt` 时，须用 `composed.WithHistory` 提供带 `AncestorAt` 的完整账本视图，用于核对本届首个授权点。邻片仅验头可继续使用 `poa.WithSet`，本地名单和缓存不能替代决议验签的执行状态。

### 旧数据与退出

旧成员须保持签名能力、原票、锁、证明、已验分支和正文可用，直到交接决定已持久发布、交易池维护完成，并核实归档副本能提供证明链及重放所需正文。继续保留历史检查点状态、证书、规范正文、生产水位与防回签日志。当前没有自动删除旧日志或安全销毁密钥的流程，旧密钥仍受单届故障上限约束。

上述条件用于运维交接。链上解押仍遵循现有候选退出、名单约束和提款票规则。取消质押后须等满一届并满足赎回检查。没有把本机收到证书的时间写入合约，也未实现强制绑定交接的质押退出。正式质押需要可确定性重放的链上交接凭据。

### 复测

```sh
go test -count=1 -v -run '^TestHandoffAuthority' ./protocol/composed/batchbft
go test -race -count=1 -v -run '^TestHandoff' ./protocol/composed/batchbft
```

使用独立 Bolt 账本、真实候选注册和选举、持久生产槽文件、加速时钟和进程内路由。证明由测试密钥生成。覆盖 239 换叉、旧轮末票迟到、发布回执丢失、240…246 防重签、263 清分、裁剪后冷启动以及从创世跨两次换届追至 F503。未测动态片、真实网络吞吐或集群恢复时间。

## C1-07 动态片 r2

采用 [r2 协议增补](../../../docs/plans/2026-12-24-c1-07-handoff-review.md)。显式选择 `account-batchbft`，保持默认 `account-poa` 不变。宿主导入 BatchBFT、accountbatchbft、neighbor 和对应基础插件，选全验证、21 席、15 票。以下举例沿用旧版 K=60、批长 24、届长 240。根管理启用 BatchBFTHandoff。运行时与离线创世共用 choice 组合，子片通过借用的 Hub 查询已加入的父账本。仅有本地候选头或名单缓存不够。

- 根登记按执行次序保存 Sequence。完整前缀、G−K 的父锚和 A 齐备后才发布同 G 组。启动摘要绑定根记录、锚和名单。冷启动须保留拓扑文件及其对应的根与父片账本，不能从一份扩展清单直接恢复签名。
- Host 在装配时绑定 BatchRules，运行时管理日志数据库和每批的 Reactor。协议包装器必须保留 BatchRules。首次创建和恢复仍由宿主明确选择。不得在日志缺失时自动回退到首次创建。
- A 的最后一批从 F119 到 H120。安装后读取持久 F 并完成交易池对账，再切换至 B 的独立实例。h121 在交易前首次冻结下一届。自然启动时若候选不足，h240 续用 B，候选充足时按普通规则换届。
- 全验证 Hub 需能复算任意历史槽的父名单。现阶段此模式保留规范链历史状态，执行 Prune 仍可能增加磁盘占用。单片原有裁剪规则保持不变。

### 本地复核

```sh
go test -race ./shard ./node ./model/system ./protocol/composed/batchbft -run 'Test(ActivationGroup|ManagedNeighborSubscriptions|Supervisor|MultipleResources|ChildFirstElection|RegistrationNotice|DynamicStartup|StartupCheckpoints|InstalledParentRosters)' -count=1 -timeout 8m -v
go test ./cap/shard ./shard/... ./model/system ./model/account ./protocol/composed/... ./replication/neighbor ./storage ./node ./cmd/gochainkit-shard/platform
go vet ./shard/... ./protocol/composed/batchbft ./replication/neighbor ./model/system ./storage
go build ./...
make dependencies
```

TestActivationGroup 使用可控父锚读取器，验证同组缺锚、混合错误、同 F 补锚、历史槽和多级 PluginKit 创世。TestDynamicStartup 在两个独立临时目录依次运行，使用真实注册交易、Bolt、选举、邻片服务、受控时钟和测试密钥。测试宿主在重开时显式装配子片，直接传递签名票，不模拟公网传输。其检查点恢复覆盖 F119、120、143、167、239、263 和 E121，另验证 F120 丢确认及新旧日志错配。TestChildFirstElection 区分空候选与测试预置候选。集群吞吐和恢复耗时另行验收。
