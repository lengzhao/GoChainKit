# 能力接口分层

`core` 是格式无关的基础契约；`cap/<能力>` 是可按实际需求演进的扩展契约；领域实现与插件注册同包，通过类型化 Deps 装配。参见[架构与组合原则](architecture.md)。新增能力不进入基础 Block、Transaction 或 Protocol 的必选方法。

接口首先有明确消费者、替换需求与行为约束，再决定是否公开。每个插件完成一个内聚职责，通过 Deps 注入其他能力，不在内部隐藏构造子插件、不查询全局服务定位器。小接口按能力组合，不按每个方法机械拆插件。

## 依赖方向

- `cap` 只依赖 `core` 及必要的其他能力契约，不依赖领域实现、插件、PluginKit 或具体后端。
- 领域实现可以消费 `cap`；插件通过 Deps 提供实现，Config 仅保存可序列化配置。
- `cap` 根包不聚合全部接口。具体格式族的 Rule/Choice 继续留在 `protocol/composed`，它们依赖 Envelope，不适合反向搬进通用能力包。
- 既有分支、共识封印、网络、复制与资产扩展已归入对应 cap 子包；core 不反向依赖 cap。接口语义保持不变。

## 当前状态与消费者

| 路径 | 消费方与职责 | 状态 |
| --- | --- | --- |
| `cap/chain` | 分支存储：父块关系、选链/最终性策略、原子分支导入结果；可选 `AncestorIndex`（持久化高度索引）、`SideBranchAdmission`（侧链准入预检）、`SideBranchPruning`（侧链可删除承诺） | 已接入内存与 Bolt 存储、协议适配与导入器；分支账本实现高度索引与侧链准入，powkv 与内置 composed 规则/选链声明可删除承诺 |
| `cap/consensus` | 提案校验、无上下文封印与工作量能力 | 已接入 builder、composed、powkv 与 PoW；PoA 封印因需真实父块，使用领域内的父块参数契约 |
| `cap/network` | PeerView 提供协议身份与对端列表，Transport 增加请求与唯一 Handler，Network 管理连接和生命周期 | 已接入现有网络插件与消费方 |
| `cap/replication` | 导入、同步与监督：区块导入、传播运行器、本地故障标记 | 已接入 replication/importer、replication/sync、PoW 与 PoA |
| `cap/asset` | 可选资产模型与经济规则：Currency、Escrow 及其值类型 | 已接入账户、UTXO、composed；32 字节地址仅约束此资产族 |
| `cap/model` | composed Executor、模型插件：交易执行、变更与确定性执行上下文；显式 reader 或可选 Provider 为查询适配器提供读取能力；可选 Admitter 供交易池按链头状态预检 | 已接入现有账户、UTXO、composed 及可选模型查询；Admitter 已由账户、UTXO、EVM 实现，Bitcoin 走 composed 单笔试执行；唯一规范定义 |
| `cap/validator` | 规则与调度：绑定父块的有序成员集合 | 静态成员和[按父块读取的成员](../protocol/composed/poa/governed_test.go)已接入 PoA |
| `cap/signer` | 共识签名及验证适配：签名套件、公钥、链/用途/版本域分离 | 已提供版本化 Ed25519 验签与 keystore Signer，独立公钥预检 |
| `cap/body` | 引用体协议、同步与导入：解析引用、获取交易、完整装配 | 已提供独立正文归档、本地/远端补齐与请求服务，接入 composed 引用模式、导入、存储和分支恢复 |
| `cap/state` | 合约调用适配：最小 Reader、Journal 工厂、隔离状态与 LIFO 检查点 | 已提供有界 Journal 和借用快照适配；不包含 Host、事件或持久提交 |
| `cap/contract` | 合约模型：Runtime、CodeProvider、离线 Compiler、最小 Host | Runtime 已由 `contract` 包（插件 `contract/vm`，lengzhao/vm 版本见 [go.mod](../go.mod)）实现，见 [Go 合约运行时](contract-vm.md)；账户模型通过 Engine 接入部署与调用，DepthLimit 可选 |
| `cap/message` | 同步/投票等消息插件：复用一个 Network handler | Registrar、Requester、Broadcaster 可分别注入，MessageRouter 组合三者 |
| `cap/query` | API 领域服务：交易受理结果、同一视图的交易/回执/链头读取、可选历史高度索引 | 受理与确认查询已接入领域服务、内存及 Bolt；可选 api/height 适配器及 api/http/height 路由：分支账本使用持久化 canonical 高度索引（`chain.AncestorIndex`），线性账本回退为祖先遍历 |
| `cap/http` | 无账本 Transport、绑定链 owner 的 Server 与路由贡献能力 | `api/transport` 共用传输运行器；链 API 保留协议/账本检查，模型路由按需装配 |
| `cap/storage` | 命名空间 KV 事务、独立拥有的数据库句柄与后端打开器；可选 `KeyPager`（裁剪分页）、`StreamingReader`（在线快照） | 通用账本消费，内存/Bolt 后端实现（Bolt 支持全部可选能力）；不包含链规则 |
| `cap/keystore` | 可选本地机密保存、独占创建与口令来源 | 内存/加密文件实现，libp2p 身份适配消费；不强制 Signer 导出私钥 |
| `cap/observe` | 观测能力：出块/导入/重组/被拒块、存储错误、交易池拒绝、同步高度与 HTTP 请求的只写事件接口及指标导出；可选扩展 `AuthorityObserver`（PoA slot 签名/漏块）、`WorkObserver`（PoW 链头难度）、`DataFileProvider`（存储文件） | 已接入 node/coordinator、replication/importer、replication/sync、storage/kv、mempool/memory、api/http、consensus/pow、protocol/composed/poa/sealer、storage/backend/bolt（均为可选依赖）；`api/metrics` 实现、`api/metrics` 注册，`api/http/ops` 输出并附资源指标（`api/http/ops/resource`：文件系统空间 linux/darwin，文件描述符 linux）；全部内置预设、devnet 模板与 authority-init 已接线，见 [运维探针与指标](operations.md) |

不保留旧扩展接口的 core/model 路径、别名或转发函数；无消费者的旧 Message/Transport 定义已删除。模型实现仍位于 `model/account`、`model/utxo`；`model/asset` 仅保留地址派生、费用编码与安全加法等算法助手。状态应用直接使用 `core.ApplyStateChanges`，cap 不包含应用算法。交易编码、磁盘格式与链规则未因此改变。

`core.TrustedDecoder` 是 core 中的可选协议能力，消费者为存储：读取已落盘、导入时已完整校验的区块和交易时跳过签名验证，ID 与字节核对不变；kv、powkv 已实现，composed 未实现时回退为完整解码（见 [存储·受信读取](storage.md#受信读取不重验签名)）。

`core.AdmissionChecker` 是 core 中的可选协议能力，消费者为 `mempool/memory` 和 `mempool/persistent`（后者强制要求有状态准入和独立 backend），由 protocol/kv、protocol/powkv 与 composed 协议实现；未实现或交易池未配置 `ledger` 时降级为无状态准入，行为与以前一致。`core.ExecutableMempool`（同步只传播可执行条目）与 `core.MempoolInspector`（`/metrics` 只读计数）是交易池的可选能力，由两种交易池实现，消费者未发现时回退到 `Candidates`。

## 契约边界

执行上下文仍将历史限定在执行父块的确定性祖先链，禁止读当前主链回执索引及节点本地额外侧链。Candidate 是稳定执行视图，不把封印后的变化反灌为模型输入。

成员集合不强制权益和票重；签名服务不接管出块规则。 `PublicKey.Algorithm` 标识完整且版本化的签名套件，必须统一算法参数、公钥/签名编码、Domain 与载荷的规范编码及预哈希规则；同套件的独立 Signer／Verifier 实现必须互操作，不能自行选择 framing。不支持或不匹配的套件须在构造或校验时显式拒绝。首个实现套件为 `ed25519/gck-domain-v1`，编码见 [基础能力](govm-foundation.md)。引用体装配保持原 Block.ID 和规范线上编码，完整交易是附属数据；不同编码语义的格式不能谎称满足该契约。

Journal 的检查点仅属于单次执行、单个实例，Revert 和 Release 都按 LIFO 消栈。Release 只保留内存变更，不是持久提交；外层回滚仍能撤销内层成功调用。事件必须与调用状态一起回滚。成功/合约 Revert/OutOfGas 是确定性结果，本地取消或运行器故障返回 error；是否收费和消耗序号属于具体链规则。

Runtime 身份包含产物格式、指令语义和计费版本；代码内容寻址，不使用本地路径、时钟或超时决定链上执行结果。跨合约调用、资产转移和特定对象模型按需求增加可选能力，当前 Host 不强制这些字段。

## 装配与演进

必需能力通过非可选 Deps 在构造期验证，缺失或协议/创世绑定不兼容时启动失败。可选能力必须有明确降级语义：未配置合约 Runtime 就不接受合约交易，不能静默忽略；缺失 Materializer 就拒绝引用体区块，不能部分执行。

当前 cap 中尚无具体实现的新接口是可评审设计入口，不代表功能可用。后续用真实消费方验证后可以删减或调整；只有已有替换需要才进一步拆接口。不得通过添加空实现伪造支持。

基础查询 API、静态成员 PoA、Journal、消息 Router、引用体装配及正文请求已接入；锚定高度查询通过可选适配器提供。运维能力（`api/http/admin` 管理入口、`api/http/ops` 探针与指标、`storage/admin` 在线快照、`gochainkit-storage` 迁移/审计/裁剪/备份恢复）见 [生产部署手册](production-deployment.md)。配置、预算与恢复边界见 [第一阶段说明](reference-bodies.md)。后续推进事件与状态一体回滚 Host、独立确定性 Runtime；动态成员、多分片证明与跨链执行仍是后续独立能力。
