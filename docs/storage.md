# 区块 状态与交易持久化

`storage/kv` 通过事务后端保存区块、按内容寻址的状态树（每块一个根）、已确认交易索引、回执和链头；提交成功后才清理内存交易池。`storage/backend/bolt` 使用 bbolt，`storage/backend/memory` 提供同一后端契约的内存实现。选链、协议验证、记录编码和恢复规则属于账本，不属于数据库后端。

## 装配与生命周期

账本 Deps 注入 Protocol 和 Backend，可选 BranchPolicy；路径属于 storage/backend/bolt 的 Config。构造函数不打开文件，账本 Start 调用后端 Open，恢复校验通过后发布数据库；Stop 关闭它拥有的句柄。每次 Open 返回独立拥有的句柄，不能把打开器当作共享的数据库实例，也不需要把后端另列为根节点资源。Bolt 文件权限为 0600，新建父目录权限为 0700，同一路径被占用时有限等待后返回错误。

`cap/storage` 只定义命名空间 KV 事务能力，不依赖区块、交易、签名、链头或共识。只读事务不暴露写操作，写回调失败或提交前取消会回滚；事务及命名空间句柄仅在回调期间有效。返回字节由调用方拥有，扫描按字节序确定排列。不得在事务回调内递归开启同一数据库事务或把句柄交给后台任务。

`storage/memory` 是构造时即打开的 `storage/kv + storage/backend/memory`，与 KV 账本共用提交、分支导入与恢复校验的同一实现（2026-12 起，此前为独立实现，维护两份分支与提交逻辑）。它不暴露 Start/Stop，运行器把它视为始终可用的账本，数据随进程释放。需要显式生命周期或验证后端替换时，直接装配 `storage/kv` 与 `storage/backend/memory`。

## 代码结构

`storage` 按职责分文件：`prepare.go` 提交前准备与校验；`kv.go` 生命周期、读取与线性提交；`branch.go` 分支候选与导入事务；`graph.go` 无 IO 的分支图算法（祖先路径、重组路径与索引增量、最终性保持），有独立表格测试；`recover.go` 打开数据库后的恢复校验；`policy.go` 选链策略解析，未显式注入且协议为 WorkProtocol 时使用 `protocol/work`（`cumulative-work/v1`）。

链读取、状态快照与提交三个依赖必须引用同一个 storage 实例。测试 `TestPersistentProductionGraph` 提供真实 PluginKit 装配示例。

```yaml
backend:
  use: storage/backend/bolt
  config: {path: data/chain.db}
ledger:
  use: storage/kv
  deps: {protocol: protocol, backend: backend}
```

换为 `storage/backend/memory` 不需要修改账本实现；数据只保留在本次 Open 的句柄中，关闭后不持久化。

独立节点 CLI 通过 node/default 管理账本生命周期，默认配置见 presets/single.yaml；集成测试另行验证存储与恢复边界。

## 落盘结构

- meta：本地格式版本、协议描述符、创世绑定、链头。
- blocks：区块哈希到完整区块，包含有序交易。
- nodes：状态树节点，键为节点 ID（sha256），值为规范编码；节点不可变，各版本共享未改动子树。编码规格见 `storage/statetree` 包注释。
- stateRoots：区块哈希到该块状态树根节点 ID。
- branchLinks（分支账本，格式 4 起）：区块哈希到轻量链接记录（版本字节，后接父块、高度、分数、最终性、交易数和回执数），约 40 字节/块。格式 5 起它是分支专有字段唯一的存放处。
- canonical（分支账本，格式 4 起）：8 字节大端高度到规范块哈希，只覆盖当前规范链。
- branches（格式 2–4 的分支账本，格式 5 已删除）：每块一条完整分支记录，内容是父链接、分数、最终性、区块、承诺、状态树根、执行结果，以及由区块和结果推导出的交易、回执记录，与其他桶完全重复。
- transactions：不透明交易 ID 到确认交易记录，包含协议编码字节、区块 ID 和块内索引。
- receipts：交易哈希到回执。
- roots 与 results：协议状态承诺与执行结果，供恢复时检查绑定。

交易索引通过可选的 `core.TransactionStore` 访问，返回 `core.ConfirmedTransaction`。它只覆盖已确认交易，待处理交易池不持久化。高度等字段由具体协议解析，不属于通用记录。

区块和交易通过 Protocol 编码为字节，再写入存储封装，恢复时通过对应协议解码；不保存 Go 接口实例，也不依赖默认格式。状态与通用元数据采用 gob 封装，保留二进制键值。当前格式为 5（2026-12 GCK-18：删除分支账本的 branches 记录；GCK-17 的格式 4 增加 branchLinks 和 canonical 派生索引；格式 3 起用状态树替代每块完整快照）。线性账本在格式 5 中的布局与格式 3 相同，只是版本号不同。格式 2、3、4 的库打开时返回 `ErrNeedsMigration`，需先用 `gochainkit-storage migrate` 离线迁移；格式 1、缺少必要创世绑定的库，以及标为格式 5 但仍有 branches 命名空间的库都会被拒绝。

### 分支记录按引用组装（格式 5）

格式 4 中，branches 占 branch 模式每块新增逻辑字节的约 44%，总量约为 linear 的 1.8 倍。逐字段核对后，它的每个字段在别处都有一份，侧块和规范块都一样：

| branches 字段 | 格式 5 的存放处 |
| --- | --- |
| 父块、分数、最终性（以及交易数、回执数） | branchLinks |
| 区块编码 | blocks（侧块导入时也写入） |
| 协议状态承诺 / 状态树根 | roots / stateRoots（状态被裁剪后 stateRoots 不再保留） |
| 执行结果（含按序回执） | results（创世没有） |
| 交易记录（编码、所在块、块内序号）、回执映射 | 由区块和执行结果确定性推导，与导入时 `prepareCommit` 共用同一函数 `blockRecords` |

因此格式 5 不再保存 branches。需要整条记录时（重组规划、侧块祖先上的重复交易检查、启动深度检查），`loadBranch` 在一个读事务里按块 ID 读取 branchLinks、blocks、roots、stateRoots、results，然后用受信解码（见下文）解出区块，推导交易和回执记录。侧块的交易、回执和结果原本就写在 blocks 和 results 中，不依赖 branches，也不依赖规范链索引。transactions 和 receipts 仍然只索引规范链，语义不变：重组时，被分离的块按组装出的交易 ID 删除索引条目，新接入块的组装记录写入索引。裁剪、侧块淘汰和 `Prune` 删除侧链时，删除对象相应减少 branches 这一项；`Prune` 删除状态前也不再与 branches 中的状态树根副本比对。

branchLinks 和 canonical 与区块记录、链头在同一事务中写入：导入一个块时写入它的链接；链头切换时删除被分离块的高度，写入新接入块的高度。导入、侧链准入和选链只组装分叉点以上的分支记录，祖先判断借助 canonical 直接定位规范链上的块；重复交易检查的规范链部分改查已确认交易索引。这样单块开销与链高无关，只随侧链长度和重组深度增长。

### 高度索引（`chain.AncestorIndex`）

分支账本实现可选能力 `chain.AncestorIndex`：`LedgerHeight(id)` 返回块的账本高度（到创世的父链接数，创世为 0），`AncestorAt(anchor, h)` 返回 anchor 在高度 h 的祖先。实现在一个读事务内，从 anchor 沿 branchLinks 向上走，遇到“在本高度就是规范块”的块后直接读 canonical[h]。这个块以下的祖先链就是规范链，所以结果只由 anchor 决定，与当前链头无关；并发重组也不会让一次读取混入两条链。规范 anchor 需要 O(1) 次读取，侧块 anchor 需要 O(到规范链的距离) 次。线性账本没有该索引，返回 `chain.ErrNoHeightIndex`，调用方回退到原来的父链遍历。

- `api/height`：先由 anchor 的协议高度和账本高度算出目标的账本高度，再调用 `AncestorAt`，只读取 anchor 和结果两个块，并核对结果的协议高度。`maxDepth`（默认 100,000）仍按 anchor 到目标的距离判定 `ErrFull`，所以错误语义与遍历一致。
- `chain/sync/v1`：服务端以当前链头为 anchor 读取页内各高度的块，按 `LedgerHeight` 加 `AncestorAt` 判断请求方的 locator 和 cursor 是否在本链上，请求方的 locator 也这样生成。冷启动后第一页只读取页内的块，不再遍历和解码整条链。账本没有该能力时仍使用原来的内存缓存索引。

## 离线维护：迁移与全量审计

节点必须先停止（Bolt 持有独占锁）。

```sh
# format 2/3/4 → 5：写入 chain.db.migrating，成功后原文件改名为 chain.db.bak。
# 失败时原文件不动，残留输出留待检查。format 2 会逐块核对转换后的状态树
# （树校验、条目与原快照逐项一致）。
gochainkit-storage migrate --db data/chain.db

# 全量审计：只按配置构建账本子图（协议、后端、选链策略），不触及网络与密钥；
# 逐块由父状态与执行结果重新推导，并核对整棵状态树与协议承诺。
gochainkit-storage verify --config presets/single.yaml   # --ledger 指定账本插件 ID，默认 ledger
# 通过后输出链头：head <区块ID十六进制> height <高度>（线性账本没有高度索引，只输出 head）
```

升级时的完整顺序（先备份，再停机、迁移、审计、启动）与回退方式见 [生产部署手册](production-deployment.md#8-升级与迁移)。

迁移不需要协议：区块、索引、承诺与执行结果逐字节复制，承诺因状态内容不变而保持有效。branches 不复制。格式 2/3 的分支账本，branchLinks 和 canonical 从 branches 和链头推导，推导时检查结构：只有一个创世、父块都存在、没有环；格式 4 原样复制这两个索引。丢弃每条 branches 记录前，先逐条核对它能被保留的记录复现（`checkDroppedBranches`）：区块字节、承诺、状态树根（两边都有时）、执行结果与记录一致，父块、分数、最终性和计数与链接一致，回执与执行结果一致，交易记录都指向本块且序号不重复。任何一项不一致，迁移都会失败，原文件不动。交易编码与区块是否一致需要协议才能判断，这一项和其他协议层面的核对都由 `verify` 完成。确认 `verify` 通过后再删除 `.bak`。迁移在单个写事务中复制整库，需要与原库相当的额外磁盘空间。

## 原子性与恢复

协议验证、编解码和状态承诺计算在存储锁与事务外完成，事务中重新检查 canonical head，再原子保存。具体区块的引用、序号与承诺规则由协议校验，通用存储不访问默认区块头。重复区块返回 ErrAlreadyCommitted，链头变化返回 ErrConflict。

所有记录写入和链头更新处于同一事务。默认同步开启，不设置 NoSync。若写事务回调成功但提交阶段返回错误，返回 ErrCommitUnknown，调用者应查询持久化结果后决定是否重试。

重开采用分层校验，启动开销不随"链高度 × 状态规模"增长：

1. 格式、协议描述符、创世 ID/承诺/编码、创世状态树根、桶结构；
2. 链头区块、执行结果与父块绑定，以及链头状态：逐个核对状态树节点哈希，并由树重算协议状态承诺；
3. 分支账本额外执行 `validateBranches`，分为全量的轻量检查和有界的深度检查：
   - 全量轻量检查，O(块数)，只读键和链接记录，不解码区块：所有 branchLinks 的结构（唯一创世，每个父块存在且高度恰好低一，因此无环）；canonical 恰好等于链头祖先链；blocks、roots 的键集合与链接一一对应，results 覆盖除创世外的所有块；每块有状态根或合法的裁剪标记；transactions 和 receipts 的条目数等于规范链各块声明的数量。
   - 有界深度检查：对创世、链头及其 W 个祖先（W 为 `sideBranches.maxForkDepth`，默认 64，停用时取 64），以及全部侧块，按引用组装分支记录，核对执行结果绑定本块、父块和承诺，推导出的交易数和回执数等于链接记录；由解码出的区块核对父链接；由父块链接重算策略分数和最终性；检查侧块祖先上没有重复交易；检查链头仍优于该块；并核对窗口内规范块的每笔交易和回执都在索引中且内容相同。

   安全边界：窗口以下的规范块，启动时只做结构检查，不重算分数，不比对完整记录。依据是这些记录都在导入时于同一写事务中完整校验过（父链接、分数与最终性推导、重复交易、索引变更），区块记录不可变；而重组深度受 `maxForkDepth` 限制，选链不会再读取窗口以下的规范记录。窗口以下记录在磁盘上被篡改或损坏，启动时不一定能发现（结构性损坏和索引条数不符除外），需要用离线全量审计 `gochainkit-storage verify`（`VerifyAll`）检查。`VerifyAll` 先对所有块执行深度检查，并要求确认交易和回执索引与规范链记录完全相等，再逐块重算状态。需要在启动时保留旧的全量强度，可设置 `storage/kv` 配置 `fullBranchCheck: true`，此时启动成本为 O(块数) 次区块解码和策略回调。停用 `maxForkDepth` 后，选链可能读取窗口以下的记录，此时建议开启 `fullBranchCheck`。

### 受信读取（不重验签名）

区块在导入时已由 `prepareCommit` 完整校验：完整解码（逐笔验签）、`ValidateBlock`、交易编码往返，并在同一事务中落盘。之后再从本地存储读出时，只需证明读到的正是那个块。协议可实现可选能力 `core.TrustedDecoder`（`DecodeTrustedBlock` / `DecodeTrustedTransaction`）：它保留解析、规范编码、链绑定，以及由 ID 计算覆盖的全部检查，只跳过签名验证。存储在此之后照常核对 ID 与键一致，并核对重新编码后的字节与存储字节相同。参考协议 kv、powkv 已实现，composed 未实现，回退为完整解码。

依据：kv/powkv 的交易 ID 是包含签名的完整交易编码的哈希，区块 ID 通过交易根覆盖所有交易 ID。因此存储字节被篡改或替换，包括签名字节，都会改变 ID 而被拒绝。只要字节与导入时相同，签名就是导入时验过的那些。可选的协议优化：kv/powkv 的 `Transactions(block)` 和 `EncodeTransaction` 不再对已包装的对象重复验签。交易对象只能通过验签的 `WrapTransaction`/`DecodeTransaction`，或者来自已验签或受信读出的区块才能构造；`EncodeTransaction` 仍检查链绑定。

| 路径 | 解码方式 |
| --- | --- |
| `Block`、`Transaction`、`Confirmation` 等账本读取（查询、同步服务、策略和协议回调读取历史、`AncestorAt` 的调用方） | 受信 |
| 导入规划：读链头和候选块比较、`BranchChange` 的分离/接入块、组装侧块和重组记录 | 受信（候选块刚在本次导入中完整校验） |
| 侧链准入 `AdmitBranch`、`wouldSwitch`、`weakBranch` | 受信 |
| 启动有界检查：链头、窗口 W、全部侧块 | 受信 |
| 导入（`Import`/`Commit`，无论来自网络还是本地出块）中的 `prepareCommit` | 完整验签 |
| `fullBranchCheck` 启动、`VerifyAll`（`verify`、快照恢复审计）逐块深度检查与重推导 | 完整验签 |
| 网络收到的块与交易（同步、gossip、mempool） | 完整验签（不经过存储解码） |

因此被跳过的只有“已落盘区块的签名在读出时是否仍然有效”这一项。磁盘损坏或篡改仍由 ID 检查发现；要对签名本身重新审计，使用 `verify` 或 `fullBranchCheck`。

历史块状态不在启动时重放；读取时节点哈希不符会返回 `statetree.ErrCorrupt`。全量审计（逐块由父状态与执行结果重新推导并核对整棵状态树）由 `KVStore.VerifyAll` 提供，供离线命令 `gochainkit-storage verify` 使用。恢复使用私有读取实例，验证通过后才发布；并发 Stop 会取消并等待启动。不代表已经完成硬件掉电测试。

状态树节点缓存默认 64 MiB（`storage/kv` 配置 `nodeCacheBytes`，负值关闭）。节点不可变，缓存无需失效。

## 验证入口

```sh
go test ./storage -v
go test ./tests/integration -run TestPersistentProductionGraph -v
```

测试包含：

- 保存后关闭并重开，读取区块、二进制键值状态、确认交易和回执。
- 注入写入中途错误，验证区块、状态、交易、回执均不可见，链头不变。
- 子进程在事务提交前直接退出，重开后仅可见旧链头。
- 子进程在提交成功后跳过 Close 直接退出，重开后数据仍完整。
- 重复提交和不同链标识被正确处理。
- 真实插件图装配后完成出块，重开后查询上一笔交易，再以连续序号继续出块。

## 当前边界

状态以不可变状态树存储，每块只写入变更路径上的节点；读取快照为 O(1) 打开、按需加载。协议状态承诺 `state-tree/v1`（内置预设与生成器默认）增量计算；未配置 `stateCommitment` 时为 `flat/v1`，仍全量计算。默认保留所有历史；可按下文的最终性和保留窗口手动裁剪。设计见 [增量状态存储设计](plans/2026-12-07-state-storage-design.md)。

事务行为参考 [bbolt 官方说明](https://github.com/etcd-io/bbolt#transactions)。进程退出测试验证软件提交边界，不模拟硬件故障或所有文件系统异常。

## 可选分支策略

存储依赖可选的 `BranchPolicy`，协议只需实现单父分支能力 `BranchProtocol`，不要求 `WorkProtocol`。策略通过 `Score` 生成不透明分数，通过 `Prefer` 决定是否切换，通过 `Finalized` 声明已确认祖先；存储保存每个分支的执行结果、快照、分数和最终性，并原子切换主链及确认交易、回执索引。新分支不能越过当前最终确认点；分支自身最终性也不能回退。切链时不仅要求新分支包含旧确认点，新分支自身记录的最终性也必须相同或更新；缺少同等确认的侧链可以保存，不能成为主链，避免两次切换遗忘原确认点。相同分数如何处理由策略定义。旧 `WorkProtocol` 未显式配置策略时自动使用累计工作量适配器，同工作量仍保留原链头。

策略回调只得到只读历史视图，在存储锁和事务外执行；候选区块通过参数传入，尚未存入历史。创世回调的历史只包含创世块，不传 nil。回调必须确定性执行且尊重取消；存储仍使用链头CAS和事务保证写入原子性。`PolicyID` 必须绑定规则版本及全部影响选链/最终性的配置。Bolt重开会核对策略身份，并按上文「原子性与恢复」的分层校验重算链头窗口与全部侧块的分数、最终性和索引（`fullBranchCheck: true` 时为全部块；不重放各块状态），再发布可用数据库。

本次分支记录格式由累计工作量字符串改为不透明分数，增加策略身份绑定；之前未记录策略身份的PoW数据库会明确拒绝打开，不自动迁移或覆盖。普通线性KV数据库继续兼容。

`ExecutionResult.Deletes` 显式删除状态键，与 `Writes` 中的nil或空value不同；删除键重复或同时存在于写入集时拒绝。执行器、模型和存储统一通过 `core.ApplyStateChanges` 应用变更；落盘结果保留删除集，分支快照和恢复重验使用同一语义。

过期侧链记录仅在协议和策略明确满足下文的引用约束时回收。

### 手动状态裁剪

`KVStore.Prune(ctx, retain)` 手动执行一次状态裁剪；默认不会自动裁剪。停止节点后也可运行 `gochainkit-storage prune --config node.yaml --retain 128`（可用 `--ledger` 选择账本）。`retain` 是从当前规范链头向后保留的边数，最小值为 1；只裁剪同时早于保留窗口和当前规范链最终性指针的状态，创世状态保留。没有最终性时不裁剪。窗口内所有分支的状态仍可查询和用于导入；被裁剪的状态通过 `Snapshot` 查询返回 `core.ErrNotFound`，不能再从该状态执行新块。增大保留窗口不能恢复已裁剪数据，恢复旧状态需要裁剪前备份。

裁剪在单个后端事务中写入裁剪标记并清理不可达状态树节点；即使没有可裁剪状态（例如没有最终性），也会执行这次节点清扫，回收只被已淘汰侧块引用的节点。已有快照在 `Close` 前保护其节点，调用方应及时关闭快照。并发导入与裁剪相互排斥；取消或确定的事务错误回滚，`core.ErrCommitUnknown` 表示提交结果未知。裁剪需要后端实现 `cap/storage.KeyPager`；内置 Bolt 和内存后端支持。它分页读取键，仍需将分支元数据和可达节点 ID 保存在内存中，并扫描所有保留状态树，可能占用较长时间、内存和数据库写锁，应在低负载时手动运行。保留的创世状态、窗口状态及已打开快照可能共享节点，只有所有引用都消失后才会回收。

默认保留区块、分支图和执行记录，以支持分支策略和协议回查。只有协议和分支策略均实现 `chain.SideBranchPruning` 并明确保证所有跨区块引用均为父链接、将来不依赖最终性之前分叉且完全位于保留窗口之外的侧链时，才删除这类完整侧链的区块、分支和执行记录；仍被保留分支引用的祖先不会删除。规范交易与回执索引和共享正文归档始终保留，故不能限制正文归档占用的磁盘空间。引用正文模式仍要求本地归档和 materializer 可用。启动恢复允许明确标记的已裁剪状态缺失，但仍验证规范链头和分支；`VerifyAll` 要求所有历史状态及其父状态，裁剪后不能再完成全量审计，应在裁剪前运行或从完整备份执行。不要将没有最终性的工作量策略的确认深度当作最终性。

内置 `powkv` 协议声明父链接是其唯一的跨区块引用；`composed` 协议在其 Rule 与 Choice 都声明时才声明，内置 `protocol/composed/pow`、`protocol/composed/poa/rules`、`protocol/composed/poa/choice` 与累计工作量选链 `protocol/work` 都只读父链，均已声明。这些选链都不声明最终性，因而 `Prune` 不会删除侧链；侧链回收由下文的侧链准入淘汰完成。自定义最终性策略若也满足上述约束，可显式实现该能力。不可将确认深度冒充最终性。

### 侧链准入

分支账本（`storage/kv`、`storage/memory`）对非规范块（侧块）施加本地准入策略，配置项为 `sideBranches`。这些规则不改变区块有效性、选链策略身份或存储格式，只决定本节点保存和执行哪些有效侧块：

```yaml
ledger:
  use: storage/kv
  config:
    sideBranches: {maxForkDepth: 64, maxBlocks: 1024, minWorkPercent: 25}
```

| 配置 | 默认 | 含义 |
| --- | --- | --- |
| `maxForkDepth` | 64 | 分叉点比链头低超过该块数就拒绝（`fork_depth`），即使该分支更重也拒绝，等于本地最大重组深度。应不大于 `prune --retain`：窗口外的状态可能已被裁剪，本来也无法从那里执行 |
| `maxBlocks` | 1024 | 已保存的非规范块总数上限。满了以后先淘汰死分支，否则拒绝（`side_limit`） |
| `minWorkPercent` | 25 | 只对实现 `Work` 的协议生效：侧分支自分叉点起的累计工作量低于主链同高度区间工作量的该百分比，就拒绝（`weak_branch`）。依据是 `protocol/composed/pow` 每次调整难度最多 4 倍 |

取 0 使用默认值，取负数停用该项（不安全，只用于测试或受控环境）；`maxForkDepth` 停用后，弱分支检查和淘汰也一并停用，因为二者依赖分叉点；`minWorkPercent` 不得超过 100。

- 延伸当前链头的块不受限制。选链策略会切换过去的块（`Prefer` 为真）不受工作量检查和总量上限限制，但仍受深度限制；切换后被分离的旧主链块成为侧块，所以侧块数量可以暂时超过 `maxBlocks`，每次最多超出一次重组的深度。
- 死分支指分叉点已落到「链头加 `maxForkDepth` 个祖先」窗口之外的整棵侧链子树：准入规则不会再延伸它，它也不可能再成为主链。只有协议和策略都实现 `chain.SideBranchPruning` 时才会淘汰，在导入新侧块的同一事务中删除所有死分支的区块、分支和执行记录；不淘汰主链块和窗口内的分支。被淘汰块独有的状态树节点由下次 `Prune`（或 `gochainkit-storage prune`）的清扫回收，共享正文归档不删除。不满足该承诺的协议在满了以后只拒绝，不删除，死分支一直占用容量，需要运维人员调大上限，或改用声明了承诺的协议。
- `replication/importer` 在补齐正文和执行交易之前调用账本的 `chain.SideBranchAdmission.AdmitBranch` 预检；账本在 `Import` 中按同样规则、在同一提交事务内再检查一次，所以共识引擎本地出块也遵守。侧块索引（侧块到父块的映射）在启动时由链接索引和 canonical 推导，提交结果未知或 `Prune` 删除侧链后会重新扫描链接索引重建（O(块数) 的小记录，不解码分支记录），重启后行为一致。链头窗口直接按高度从 canonical 读取。

## 在线一致性备份与快照恢复

运行中的 `*storage.KVStore` 提供 `ExportSnapshot(ctx, writer)`，在单个只读事务中逐条导出所有命名空间的同一时点视图。内置 Bolt 后端和存储观测包装支持 `storage.StreamingReader`，不改变原 `Scan` 的语义；不支持流式读取的后端明确报错。快照为 `GCKSNAP1` 版本头、存储格式（当前为 5）、按命名空间/键排序的长度前缀记录与 SHA-256 尾部。帧格式未变，导出为格式 5。恢复同时接受格式 3 和 4 的快照：写入临时库后，格式 3 先在同一库内推导 branchLinks 和 canonical；两者都逐条核对 branches 记录能被保留的记录复现，然后删除 branches 命名空间（后端需支持 `cap/storage.NamespaceDropper`，内置 Bolt 和内存后端已支持），升级到格式 5，再照常执行 `Start` 和 `VerifyAll`（完整验签）。核对失败时恢复失败，不发布。其他格式明确拒绝。格式 5 的快照不能导入旧版本节点。单字段上限 64 MiB，超限明确失败；校验和检测损坏，不提供来源认证。旧的未发布 gob 原型不是兼容格式。

在线运维入口为可选 `storage/admin` 插件，默认预设不启用。仅使用 Unix socket，不监听 TCP；授权依赖文件系统权限。先创建由节点用户管理的私有目录（0700），不要与不可信用户共享该用户身份。示例在节点配置中增加：

```yaml
backup-admin:
  use: storage/admin
  config: {socket: '/absolute/private-directory/admin.sock'}
  deps: {ledger: ledger}
```

并把 `backup-admin` 同时添加到 `node/default` 的 `deps.resources` 和 `deps.workers` 列表（保留已有资源与 worker）。socket 权限为 0600，父目录必须没有组/其他用户权限；已有 socket/文件拒绝覆盖。正常关闭会移除 socket，崩溃留下的 socket 须确认旧进程已退出后人工移除。管理接口只提供 `GET /v1/snapshot`，单并发，超时 30 分钟；禁止将其代理到公网。Unix socket 需要操作系统支持。

```sh
# 原节点继续运行，无需直接打开或复制被其独占的 Bolt 文件。
gochainkit-storage backup --socket /absolute/private-directory/admin.sock --out backup.snap
# export 是 backup 的别名；输出目标必须不存在，文件权限 0600。

# 配置提供原账本相同的 protocol、policy、archive/materializer 依赖；
# 只构建账本子图，不打开配置中的原数据库，不启动网络或密钥服务。
gochainkit-storage import --config presets/single.yaml --in backup.snap --db data/restored.db
# restore 是 import 的别名。恢复目标必须不存在，不能替换运行中的库。

# 将一份节点配置的 backend 路径改为 data/restored.db，再执行（输出链头 ID 与高度，用于切换前核对）：
gochainkit-storage verify --config restored-node.yaml
```

停机切换、检查与故障处置步骤见 [生产部署手册](production-deployment.md#6-备份与恢复)，并由 `scripts/production-drill.sh` 演练。

导出先写同目录临时文件、检查传输校验和并 Sync，成功后以不覆盖方式发布；导出错误、断连、取消均丢弃临时文件。API 调用方也必须在错误时丢弃输出。导入 API 为 `storage.RestoreSnapshot(ctx, reader, destination, deps)`，或未启动 KVStore 的同名方法：先写目标目录中的临时 Bolt 文件，检查帧边界、排序、校验和、版本与 EOF，再检查协议/创世/策略绑定并执行 `VerifyAll`，全部成功才以硬链接发布。已有目标包括符号链接均不覆盖，任何失败清理临时文件。需要同目录硬链接支持；不支持时返回错误，不降级为覆盖式替换。中途进程崩溃可能留下 `.gck-backup-*` / `.gck-restore-*.db`，不视为可用备份。该流程不宣称完成硬件掉电测试。

传输阶段不缓存整个账本；内存受单条记录上限与约 4 MiB 导入批次约束（另加一个最大记录、数据库缓冲及命名空间列表）。恢复审计沿用现有 `Start` / `VerifyAll`，其内存与运行时间仍随账本规模增长。参考型协议仍需对应外部归档/物化器，快照不打包外部文件；应另行备份归档，保持其在导出时点的内容可用。

备份持有长只读事务，Bolt 的旧页会保留，文件扩容重映射可能等待它结束，因此不保证写入零延迟。避免慢速介质/读者，留足磁盘空间，在业务可接受的窗口备份。恢复切换前停止节点、保留原文件、修改配置并校验新库；不会自动替换现有数据库。
