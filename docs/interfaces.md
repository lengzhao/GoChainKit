# 模块与协议接口

[架构与组合原则](architecture.md) 说明如何界定消费接口和包装器责任。协议族内的规则与封印见 [组合协议](composition.md)，同一接口可由单个插件或组合插件提供。

GoChainKit 的通用组件依赖接口与协议能力，不规定具体区块头、交易字段、签名算法、ID 长度或状态承诺算法。稳定基础定义见 core/contracts.go；分支、共识、网络、复制、模型及资产的可选契约见 cap 对应子包，不保留旧路径别名。详见 [能力分层](capabilities.md)。

## 对象与标识

```go
type ID string
type Commitment string
type Transaction interface { ID() ID }
type Block interface { ID() ID }
```

ID 和 Commitment 是不可变的不透明字节字符串，不意味着十六进制或 32 字节。ID 必须稳定、非空，并在相应对象命名空间中唯一；对象生成后不能修改影响 ID 的内容。API 展示和网络编码由具体协议决定，含非法 UTF-8 的值应按字节或显式编码保存。

框架不要求交易存在 nonce、公钥、账户、手续费或键值操作，也不要求区块存在固定 Header、线性 Parent 或某种状态根字段。

## 协议能力

Protocol 由一组较小能力组成，开发者可以组合实现：

- TransactionCodec：交易编码与解码。
- TransactionValidator：无状态准入检查；状态相关验证仍属于 Executor。
- BlockCodec 由 BlockEncoder、BlockDecoder 和交易提取组成。高度查询只需编码，读取历史视图只需解码。
- BlockFactory 组合 GenesisProvider 和 ProposalFactory。前者提供创世，后者起草区块并根据执行结果定稿。
- CandidateValidator：执行前核对候选绑定当前 canonical cursor，旧候选返回 ErrConflict；格式错误不能伪装成链头冲突。
- BlockValidator：验证具体协议的引用关系、执行绑定和承诺；可以查询 ChainStore 检查额外引用。
- TrustedDecoder（可选）：`DecodeTrustedBlock` / `DecodeTrustedTransaction`。它执行与完整解码相同的解析、规范编码、链绑定和 ID 检查，只跳过签名验证；受信区块的 `Transactions` 以及对这些交易调用的 `EncodeTransaction` 也不重验签名。只有当 ID 覆盖签名所签的全部字节时才可实现。存储只用它读取自己导入时已完整校验过的记录；网络、交易池和用户输入必须走验签解码。边界见 [存储](storage.md#受信读取不重验签名)。
- StateCommitter：`CommitState(base, writes, deletes)` 由父状态加变更集得出承诺；nil base 表示空状态。结果必须等于完整结果状态的承诺，实现可以增量复用 base 的认证结构，也可以全量重算（参考实现）。

### 状态承诺方案

内置协议（`protocol/kv`、`protocol/powkv`、`protocol/composed`）通过配置 `stateCommitment` 选择方案，方案是链规则：

| 方案 | 状态根 | 每块开销 | 身份绑定 |
|---|---|---|---|
| `flat/v1` | 全量排序状态的域分离哈希 | O(状态) | kv/powkv 描述符 `1/flat/v1`，区块头 Version=1、StateScheme=1；composed 创世绑定追加 `/flat/v1` |
| `state-tree/v1`（默认） | `storage/statetree` 根节点 ID（空状态为全零） | O(变更 × 深度) | kv/powkv 描述符 `1/state-tree/v1`，区块头 Version=1、StateScheme=2；composed 创世绑定追加 `/state-tree/v1` |

两种方案的创世和协议描述符不同，存储与网络会拒绝混用。`state-tree/v1` 下账本保存的状态树根与协议承诺逐字节相同；当 `CommitState` 的 base 是账本快照（实现 `statetree.Source`）时只重建变更路径，其他 reader 会被物化后重建，结果相同。节点编码与哈希规格见 `storage/statetree` 包注释，属于共识规则。StateScheme 参与区块哈希。旧网络须重新初始化，不能原地切换方案。
- ProtocolBound：返回协议名称、版本、网络描述符。

编码必须确定；解码结果重新编码后必须得到相同的规范字节，ID 也必须保持不变。返回对象与字节由调用方拥有，不能引用可变的全局对象。具体协议负责输入大小、字段、签名域和算法约束。

ProtocolDescriptor 用于拒绝显然不匹配的依赖组合，不替代协议正确性证明。实现改变共识语义时必须调整版本或相关身份，不能仅因接口编译通过就认定相容。

## 构块 执行与提交

1. Mempool 通过协议验证和编码交易，保存独立字节副本，按编码长度限制容量。配置了状态化准入时（见下文），还按当前链头状态分类并有界保存暂不可执行交易。
2. TransactionSelector 从 Mempool.Candidates 的副本中按预算选择；BlockBuilder 读取当前 head 对应对象，经协议 Draft 生成候选，不能直接填写某个默认区块头。
3. Executor 在隔离 StateReader 上运行草稿，返回通用 Writes、收据载荷和状态承诺；Parent 绑定本次读取的 canonical cursor，BlockID 绑定草稿 ID。
4. 协议 Finalize 将执行结果纳入具体格式。构块器把 ExecutionResult.BlockID 重新绑定为最终区块 ID，再验证提议。
5. Coordinator 先调用 ValidateCandidate，再重新执行和验证，不信任缓存执行结果。
6. 存储核对写入集对应的状态承诺与协议验证结果，在原子重查 head 后一起保存数据，成功后交易池才移除交易。

### 状态化准入

`core.AdmissionChecker` 是协议的可选能力：`CheckAdmission(ctx, history, head, state, tx)` 按 canonical 链头区块与其快照对单笔交易做准入预检，返回 `core.Admission{Deferred, Sender, Gap}`。

- 永久无效（在当前链头上不可能再执行，如 nonce 已消耗、输入已花费、所有权或金额不符）返回匹配 `ErrInvalidTransaction` 的错误；其他错误是本地故障，不能当作交易无效。
- `Deferred=true` 表示仅凭链头不可执行（缺前驱 nonce、输入暂不可用、余额暂不足、时间锁/成熟度未到），与执行器的 `TransactionDeferred` 语义一致；`false` 表示可在链头之上单独执行。
- `Sender` 是不透明的配额分组键，空值表示不参与按发送方限额；`Gap` 是序号类模型缺少的前驱个数，其他模型为 0。
- 预检只用于本地准入，不改变区块有效性、链规则或创世；不得修改状态，不计算状态承诺，读取范围限于交易涉及的键。

`cap/model.Admitter` 是模型的对应可选能力，签名为 `CheckAdmission(ctx, state, tx, execution)`；`execution` 是链头之上下一块的执行上下文（本地时钟时间、高度+1，不含共识字段），模型不需要上下文时为 nil。composed 协议对实现 Admitter 的模型直接调用，否则只用模型对该交易做单笔试执行（不记账奖励/费用、不算状态根）并映射 Rejected/Deferred。

| 实现 | 预检 | Sender |
| --- | --- | --- |
| protocol/kv、protocol/powkv | nonce 已消耗拒绝；下一 nonce 可执行；更大 nonce 为 Deferred，Gap=缺口 | 发送方地址 |
| model/account | 已消费的 Nonce、无效签名和报价不足会被拒绝。Nonce 有空洞，或余额不足以预扣 GasLimit × GasPrice 加本片 Asset.Transfer 本金时暂缓。Allowance 不预冻结。分片系统方法还会执行对应的状态预检。 | 发送方地址 |
| model/evm | 只读发送方账户：gasLimit 低于固有 gas（与执行同用 geth `IntrinsicGas` 与链规则）、nonce 过低或发送方有代码拒绝；nonce 超前 Deferred；余额不足 gas×feeCap+value 时 Deferred；不运行 EVM | 发送方地址 |
| model/utxo | 按执行规则单笔试执行：输入不可用、coinbase 未成熟为 Deferred | 首个输入的所有者 |
| model/bitcoin | composed 单笔试执行：已知交易的输出被花费拒绝；未知输入、时间锁/序列锁 Deferred；脚本失败拒绝 | 无 |

`mempool/memory` 的可选依赖 `ledger`（`core.LedgerReader`）与协议的 AdmissionChecker 同时存在时启用状态化准入；缺任一时保持仅无状态校验的原行为。启用后：

1. `Add` 先按链头预检：永久无效或 `Gap > nonceWindow` 返回仅包装 `ErrInvalidTransaction` 的错误（HTTP 422，同步视为对端交易无效）。HTTP 受理与同步传播、重组回填都经过同一个 `Add`。
2. 同一 Sender 的条目不超过 `maxPerSender`，超出返回 `ErrFull`。
3. Deferred 条目不超过 `maxDeferred`，新的 Deferred 条目挤出最旧的 Deferred 条目；Deferred 持续 `deferredTTL` 后被驱逐。
4. 池满（条数或字节）时只淘汰 Deferred 条目（最旧优先），且仅在淘汰后新条目能放下时才淘汰；可执行条目从不因新交易被淘汰。可执行条目已占满时返回 `ErrFull`。
5. 链头变化后，`Add`/`Candidates`/`Executable` 先在池锁外对基于旧链头分类的条目重新预检：永久无效的驱逐，其余更新分类；新转为 Deferred 的条目从此刻计 TTL，并重新受 `maxDeferred` 约束。单次调用最多重检 `recheckBudget` 条，按“最久未检”优先，其余保留旧分类留待后续调用；未重检的条目仍由构块执行结果兜底（跳过 Deferred、驱逐 Rejected），正确性不依赖重检进度。

交易池另有两项可选只读能力，不支持的实现无需改动：

- `core.ExecutableMempool.Executable(ctx)`：按 Candidates 的顺序与副本规则，只返回最近一次分类为可执行的条目（未重检的条目沿用旧分类）。同步传播（`pendingBytes`）优先使用它，因此本节点的 Deferred 条目只留在本地；交易池未实现时回退到 Candidates。无状态池返回全部条目。
- `core.MempoolInspector.Stats()`：返回 `core.MempoolStats{Transactions, Deferred, Bytes}` 计数快照，不做任何预检或状态读取。`/metrics` 优先使用它，未实现时回退到 Candidates。

配置项见 [区块生产](block-production.md#交易池准入)。

`cap/observe` 定义只写的观测接口（`ChainObserver`、`StorageObserver`、`MempoolObserver`、`SyncObserver`、`HTTPObserver`）与 `Exporter`，以及可选扩展 `AuthorityObserver`（由 `protocol/composed/poa/sealer` 上报 slot 结果）、`WorkObserver`（由 `consensus/pow` 上报链头难度）和 `DataFileProvider`（由 `storage/backend/bolt` 报告数据文件，`api/http/ops` 读取大小与文件系统空间）。共识扩展让指标实现不依赖共识包。消费方以可选依赖 `observer` 接收，结果确定后调用；实现必须并发安全、不阻塞、不回调上报组件，标签取值只来自包内常量等有界集合。观测不影响链行为；未装配时组件持有 nil 接口。详见 [运维探针与指标](operations.md)。

ExecutionResult 中的 Parent 是执行基线，不是要求具体区块只能有一个父引用。自定义协议可以保存额外引用并在 ValidateBlock 中检查。

## 存储与恢复

存储使用协议编码字节保存区块和交易，不序列化 Go 接口值，不依赖具体结构体。确认交易记录只提供 Transaction、BlockID 和块内 Index，高度等元数据由协议解析。

StateReader.Root 返回不定长 Commitment。收据使用 TransactionID 与协议定义 Data，当前后端支持每交易最多一份聚合收据，也允许协议完全不产生收据。

Bolt 格式 5 保存协议身份与创世绑定。打开时拒绝身份、创世或格式不匹配。启动恢复验证完成前不向业务调用发布数据库。

## 默认协议

原固定类型已移到 protocol/kv，签名、SHA-256、默认区块头和序号规则只存在于默认协议及其执行器。protocol/kv 提供私有不可变包装和显式 Wrap/Unwrap 函数；协议与执行器的 PluginKit 注册均位于各自实现包。

配置图中的 protocol/kv 实例由交易池、执行器、构块器、存储与协调器共同引用。通用组件在构造时检查依赖描述符；KV 专属执行器拒绝其他协议。

## 自定义链接入

定义自己的 Transaction、Block，实现配套 Protocol 与 Executor，再通过 PluginKit 将它们注入通用模块。无需继承默认 KV 交易或区块头。

tests/testprotocol 提供测试样例：自定义 Label/Body 交易，无签名和 nonce，使用带前缀的二进制 SHA-512 标识、自定义区块字段与附加引用、64 字节状态承诺。tests/integration 验证它通过同一套交易池、构块、协调和 Bolt 后端完成出块、落盘、重开与继续提交。

## API 读取与受理

API 领域服务位于 `api`，不依赖 HTTP 或具体账户模型。`cap/query.Submitter` 返回受理结果而非隐含确认；本地 accepted 与观察到的 confirmed 均不承诺最终性。

`cap/query.ConfirmationReader` 把确认交易、可选回执和观察链头作为一个读取能力。内存与 Bolt 在同一锁/读事务内捕获这三者，协议解码在释放锁/事务后执行；不能通过依次调用独立 Transaction、Receipt、Head 来实现同样的保证。该能力与快照查询共享一个 LedgerIdentity。

状态查询先固定区块 ID，再读取对应快照；响应展示编码不改变 core.ID 或 Commitment 的不透明字节语义。具体 HTTP 契约见 [外部 API](api.md)。

## 当前能力边界

默认存储提供单一 canonical cursor，状态为键值快照、显式写入与删除集；多头链、特殊状态树可能需要扩展能力或替换相应插件。自定义区块格式不等于已经实现 GOVM 的多链协议，也不意味着任意共识算法可以互换。

这些边界属于当前具体组件能力，不应通过给所有交易、区块添加默认字段来解决。

## 依赖与错误契约

消费者使用 TransactionProtocol、BuilderProtocol、ExecutionProtocol、CoordinatorProtocol 与 LedgerProtocol 能力组合。默认协议可一次实现全部能力；不同消费者无需依赖完整 Protocol。

| 消费方 | 公开依赖与职责 |
| --- | --- |
| `builder/basic` | BuilderProtocol 组合交易协议、ProposalFactory 和 BlockValidator。交易池只需 CandidatePool，提供候选副本并允许移除无效交易。 |
| `node/coordinator` | CommitLedger 在同一账本上读取和提交，PoolRemoval 清理已确认交易。无需查询交易索引或接收新交易。 |
| `node/default` | 通过 LedgerBound 核对账本归属。若账本还实现 Lifecycle，运行器将其纳入资源管理。包装器隐藏生命周期时，宿主必须显式装配实际资源。 |
| `consensus/pow`、`consensus/authority` | ProductionLedger 提供协议与账本身份、链头和区块读取。挖矿循环通过 MiningProtocol 封印区块，只有配置工作量观测时才要求 WorkReader。导入器负责完整校验。 |
| `protocol/composed/poa` | 投票依赖 VoteChoice 和 TimeoutSchedule，占位块生产依赖 PlaceholderProtocol 和 SlotSchedule。启用占位块时，封印规则须保留 SlotPolicy，避免本地签署过期槽位。 |
| 邻片与动态扩容 | 邻片 HTTP 服务依赖 ServingProtocol 和可选 ArchiveProvider。扩容器通过 ExpansionTopology 更新拓扑并生成新片的依赖图。 |
| `api/query`、`replication/sync` | PendingPool 接收交易并提供候选列表，无需删除交易。 |
| `replication/importer` | ReorgPool 支持添加和移除，ImportLedger 负责分支导入、读取快照和确认索引，无需单链 Commit。 |
| `api/http/ops` | CandidateReader 只读取候选。若交易池还提供 MempoolInspector，优先读取计数。 |

这些接口按消费方拆分。可以把同一实例注入多个位置，协议描述符相同并不意味着两个实例共用账本。

Ledger 汇总读、状态与原子提交能力；LedgerIdentity 是进程内账本 owner，不是协议或网络身份。构块器、协调器与根节点必须绑定同一 owner，相同协议的不同账本不能混装。存储内部在写事务中重查 head，前置校验不能替代 CAS。

TransactionError 必须指明当前候选中的交易 ID 和 Rejected/Deferred。构块器有限次重建候选，Rejected 驱逐、Deferred 本轮跳过但保留；无效错误分类或内部错误直接上报。单节点共识对 ErrNoProposal、ErrConflict 重试；CommittedError 表示已提交、清理失败，不能作为未提交重试。

交易选择是独立子插件；状态树、虚拟机、网络与分布式共识保留替换方向，当前没有对应生产实现。

## 可选工作量与分支能力

BranchProtocol 是可选单父分支能力，与通用Protocol的任意引用格式分离；BranchPolicy独立提供不透明Score、Prefer选链和Finalized最终性，并绑定策略配置身份。WorkProtocol提供Parent、Work和BlockSealer，旧工作量规则自动适配为策略。BranchLedger.Import保存已验证的分支并返回主链切换中的Attached/Detached，存储独立阻止跨最终确认点的重组。可选的 `chain.AncestorIndex`（`LedgerHeight`、`AncestorAt`）按账本高度（创世为 0）回答祖先查询；答案只由 anchor 决定，与当前链头无关；没有高度索引的账本返回 `chain.ErrNoHeightIndex`。`api/height` 和 `chain/sync/v1` 有该能力时使用它，否则回退到遍历父链。通用 Protocol 与 Block 不因此要求 PoW 字段，原单节点 KV 组合继续可用。Network 仅提供有界通信与生命周期能力，不暴露 libp2p 的 host/peer 类型。

## 执行定稿与共识封印

`BlockFactory.Finalize` 绑定执行承诺。提供可选 `ProposalValidator` 的协议可让构块器验证尚未封印的提案；之后共识通过 `BlockSealer` 生成证明。持久化始终调用 `ValidateBlock`，未封印提案不能落盘。未提供新能力的旧协议仍按原定稿后验证路径运行。

状态变更的 `Writes` 与 `Deletes` 分开表达，空值仍表示存在的键。`core.ApplyStateChanges` 提供统一、复制隔离的应用语义；删除重复或与写入冲突明确拒绝。


## 实现分层与可复用运行能力

KV 执行语义由 `protocol/kv.NewExecutor` 提供，对应的配置适配与注册也在 `protocol/kv` 内。`protocol/powkv.NewExecutor` 显式接收内层 KV 执行器并验证其协议身份，不再引用插件层或隐式创建依赖。旧 KV/powkv 格式保持不变。

composed 的执行统一通过 `composed.NewExecutor(protocol, history)` 创建；Protocol 本身不再实现 Executor，也不公开 Base 具体类型桥接。模型上下文、奖励应用和执行结果整理归入独立 Executor，普通模型和上下文模型使用同一入口。

严格 JSON 解码 mechanics 复用 `common/jsoncodec`；每种协议继续决定大小上限、是否要求规范字节及签名和交易语义。KV 保留原有严格解码策略，不能因公共助手而改变历史编码接受规则。


`cap/replication.BlockImporter` 是验证、执行、分支提交及提交后交易池维护的独立能力，`cap/replication.Replicator` 是链追赶与交易传播的独立运行能力。两者都绑定协议和账本 owner。`replication/importer` 与 `replication/sync` 通过依赖图装配；PoW 调度器只依赖构块、封印和这些运行能力。同步插件拥有唯一网络消息 handler，不要求工作量证明能力。

协议可选实现 `IsBlockReceipt(core.Receipt) bool`，识别独立于用户交易的区块执行记录。组合协议委托给模型。只有显式识别的非交易记录可以保留在区块结果中，它们参与回执根和按块读取，不进入交易确认索引。包装该能力时须保留识别规则和模型身份。未识别的孤立回执与重复记录仍拒绝导入。见[入站派生消息](sharding/data-structures.md#4-交易准备和消息状态)。

Memory/Bolt 共享包内导入准备逻辑，后端分别持有原子提交和 CAS。正常导入只加载执行父块与规范链头的相关祖先，规范链交易和回执索引根据 Detached/Attached 增量更新；启动恢复仍全量核对。深链祖先遍历和全状态快照成本仍存在，不能据此承诺常数复杂度。

## 扩展能力入口

模型执行契约统一位于 `cap/model`，不保留旧 model 包接口别名。新增可选能力位于 `cap/<能力>`，具体接口状态、消费者和缺失能力处理见 [能力分层](capabilities.md)。这些草案不意味着已有 PoA、合约或引用体运行实现。
