# 单节点内存出块

本阶段实现 PluginKit 可装配的构块与提交闭环，作为后续持久化的行为基线。

后续接口已协议化，当前定义以 [模块与协议接口](interfaces.md) 为准。默认 KV 区块与交易只是一个协议实现，通用模块还通过另一种自定义格式的出块与恢复测试。

## 模块

- `mempool/memory`：保存有界待处理交易；配置 `ledger` 依赖后按链头状态准入（见下文）。
- `protocol/kv`：默认格式、编解码、构块与验证规则；通过依赖图注入。
- `protocol/kv/executor`：验证签名与连续序号，在发送者命名空间内写入键值，序号纳入状态根。
- `storage/kv` 搭配 `storage/backend/memory`：内存账本，提供创世块、快照、区块与回执查询及原子提交。
- `builder/basic`：选取交易、隔离执行、计算根并绑定候选结果；不移除交易。`maxTransactionBytes` 限制交易总字节，可选 `maxTransactions` 再限制笔数（0 为不限，本地出块策略，不是导入校验规则）。逐个跳过 Deferred/Rejected 候选的次数受 `maxSkips` 限制（默认 32，取值 1..4096），超过后只保留失败项之前的前缀，再超过一倍则产出无交易块，单次构块最多执行 `2×maxSkips+2` 次。
- `node/coordinator`：重新执行验证提议，提交成功后清理交易池。
- `consensus/single`：按固定间隔驱动提议、验证、提交；暂时无候选或链头冲突继续下一轮，内部错误终止运行，取消时退出。

Coordinator 位于 node 层，不导入插件实现。PluginKit 构造适配与注册也位于 node 包。

## 可选交易池策略

默认按到达顺序淘汰暂不可执行的交易。要优先保留 nonce 距离近、占用空间小的交易，可在节点插件图中加入 `mempool/compact`，并通过 `pool.deps.policy` 注入。以下片段沿用 `presets/single.yaml` 的节点名。

```yaml
priority:
  use: mempool/compact
  config: {maxAge: 2m}
pool:
  use: mempool/memory
  config: {maxTransactions: 1000, maxBytes: 16777216}
  deps: {protocol: protocol, ledger: ledger, observer: metrics, policy: priority}
```

发生容量压力时，策略先淘汰 nonce 缺口最大的暂缓交易，缺口相同时先淘汰较大的交易。候选交易在相同 nonce 距离内按体积从小到大排列，同等条件保留到达顺序。可选的 `maxAge` 只会缩短暂缓交易的有效期，交易池仍强制执行 `deferredTTL` 和容量限制。自定义策略实现 `mempool/policy.Policy`，在应用入口注册。方法在锁内执行，只能使用传入的元数据做快速计算。

## 数据和接口补充

默认 KV 区块 ID 使用域分离的规范头部编码。它的交易根和回执根是列表哈希，不提供 Merkle 包含证明；其他协议可以使用自己的格式和承诺算法。

StateReader 提供 Get（按 key）与 Scan（按前缀、升序）两种读取，不再提供整份状态的 Entries。执行器与模型应按 key 或最窄前缀读取；`core.ReadState` / `core.MaterializeState` 是 O(状态) 的参考工具，只用于参考承诺、全量快照存储、测试和工具。状态根通过 `StateCommitter.CommitState(父快照, 变更集)` 计算，为增量状态树留出接口。

## 验证入口

```sh
go test ./tests/integration -v
```

集成测试验证签名交易入池、构块、执行、提交、状态与回执查询、清理池，以及后续定时无交易块；另验证真实 PluginKit 依赖图复用同一存储实例。

失败路径包含父状态隔离、错误写入集被拒绝且链头不变、重复提交识别、重复序号拒绝、协调器提交失败不清理交易、无效提议拒绝及取消退出。

## 下一阶段

用事务数据库替换内存后端，保持接口行为：区块、状态、回执与链头一起提交。先验证正常重启，再做故障注入及子进程中断恢复，不能仅靠正常关闭证明崩溃一致性。

目前已有 bbolt 持久化和独立节点命令，见 storage.md 与 node-runtime.md。尚无对等网络或分布式共识保证，选用内存后端时历史状态随进程退出丢失。

交易池仅提供候选副本，builder/selector/fifo 负责按预算选择。构块器依 TransactionError 分类有限次剔除或延后候选；协调器在执行前验证候选绑定当前链头。Ledger owner 将构块读取、重新执行与原子提交绑定到同一账本。

## 交易池准入

`mempool/memory` 配置：

| 字段 | 默认 | 取值 | 说明 |
| --- | --- | --- | --- |
| `maxTransactions` | 无，必填 | >0 | 条数上限 |
| `maxBytes` | 无，必填 | >0 | 编码字节上限 |
| `maxDeferred` | `max(1, maxTransactions/4)` | 1..maxTransactions | 暂不可执行条目上限，超出挤出最旧的暂不可执行条目 |
| `deferredTTL` | `10m` | (0, 24h] | 暂不可执行条目的存活时限 |
| `maxPerSender` | 64 | >0 | 同一发送方（`Admission.Sender`）的条目上限 |
| `nonceWindow` | 64 | >0 | 允许领先链头状态的最大缺失前驱数，超出直接拒绝 |
| `recheckBudget` | 256 | >0 | 链头变化后单次 `Add`/`Candidates`/`Executable` 最多重新预检的条数，其余在后续调用中按“最久未检”优先继续 |

后五项只在依赖中配置 `ledger`、且协议实现 `core.AdmissionChecker` 时生效；预设、devnet 模板与 `gochainkit-authority-init` 均已配置 `deps: {protocol: protocol, ledger: ledger}`。不配置 `ledger` 时交易池只做无状态校验，暂不可执行交易可长期占满池（安全审查 H-5），只适合受信任的本地测试。

准入语义与淘汰顺序见 [接口](interfaces.md#状态化准入)。这些都是本地策略，不改变链规则或创世。预检不替代执行：构块器仍以执行结果为准，跳过 Deferred、驱逐 Rejected（例如超出 `recheckBudget` 尚未重检的条目、EVM 预检不覆盖的执行期失败）。同步只转发可执行条目，`/metrics` 只读计数，二者都不触发重检。交易池不按费率排序。原生账户交易按下述策略替换。

## 持久交易池

新生成的分片账户节点默认使用 `mempool/persistent`。旧配置和显式选择 `mempool/memory` 的节点保持原行为。手工装配时沿用内存池容量和策略配置，注入支持有状态准入的 `protocol`、同链 `ledger` 和独立的 `backend`（分片预设使用 `storage/backend/bolt`，每个节点单独的 `mempool.db`）。把 pool 加入生命周期资源，放在账本和协议绑定之后、网络和 API 之前。

新增、淘汰、移除及延迟状态变化同步提交。重启按入池顺序重新校验规范编码、交易 ID、链上回执和当前链头准入，清理已上链、过期和已失效的交易。延迟时间包含停机时间。协议不匹配、记录损坏或账本读取失败会中止启动。写盘失败时停止接受交易和提供候选，排查磁盘空间、权限与数据库后重启。不要用链数据库兼作交易池，也不要跨网络复制交易池。待处理交易仍受容量及 TTL 限制，节点本地保存不保证其他节点已接收或交易最终上链。

## 同 nonce 替换

两种池均识别可选的 `mempool.Replaceable`。仅由已验证的交易提供互斥键和替换判定。原生账户使用签名链、发送地址与 nonce 作为互斥键，相同 ID 仍幂等。不同 ID 必须保持除签名、MaxFee 外的签名内容不变，且新上限至少达到旧值的 110%（向上取整）。不满足时返回 `core.ErrReplacement`，该冲突属于节点本地策略。传播和重组回填会跳过冲突，不认定对端提交了非法交易。

替换保留原排序和持续延迟时间，校验替换后的字节及延迟容量，持久池原子删除旧 ID 并写入新 ID。已有数据库内的冲突按原入池次序处理。此策略不改变区块有效性、gas 扣费或共识身份。UTXO、EVM 等未提供该能力的交易维持原有准入策略。
