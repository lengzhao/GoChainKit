# 多分片数据结构与字段推导

2026-12-19 · [正常路径设计](2026-12-19-normal-path.md) · [流程图](flows.md)

本文描述由分片清单组装的节点使用的格式。**区块头 v3、账户模型 v9、账户交易 v8、分片布局 v5 一起启用。** 新格式改变创世绑定、区块 ID 和交易签名。节点和钱包需要同步更新，使用新网络和新数据目录。没有旧数据迁移或双读逻辑。通用单链、PoW 和其他独立的共识插件不使用分片头 v3。

下面把“写入”和“可推导”分开。交易根等承诺可以重算，仍要写入块头，以便不同节点比较执行结果。时间、下一跳等字段只需要在执行视图中出现。

| 对象 | 线上 / 持久化表示 | 执行时表示 | 身份 |
|---|---|---|---|
| 区块 | [ShardBlock、ShardHeader](../../protocol/composed/shard_header.go) | composed.Envelope、Header | BlockID 绑定规范区块头 |
| 账户交易 | [Transaction 编解码](../../model/account/wire.go) | account.Transaction | TxID 绑定链身份和完整签名交易 |
| 跨片消息 | [WireMessage](../../cap/shard/outbound.go) | shard.Envelope | MessageID 绑定原始交易内的一次发送 |

## 1. 区块

分片区块采用规范 JSON。字节切片以 Base64 表示，数字按整数编码。下表列出逻辑长度，JSON 编码后的实际字节数不固定。通用执行结构的字段名与线上字段名可以不同。

| 区块字段 | 类型 | 用途及推导 |
|---|---|---|
| Header | ShardHeader | 写入。承诺本片历史、交易、执行结果和邻片依赖 |
| Transactions | 有序字节串列表 | 写入每笔完整交易的规范编码。仅存交易 ID 无法独立执行。可以为空 |
| Signature | 字节串 | 普通出块人对规范 Header 的签名，当前为 Ed25519 64 字节。创世和无签名补块为 null。执行层名为 Proof |

| Header 字段 | 类型 | 用途及推导 |
|---|---|---|
| Version | uint32 | 写入 3。由平台的布局版本约束，解码时核对 |
| ChainID | 32 字节 | 写入本片创世绑定，对应 Binding。由网络、创世状态、规则和布局等推导，用于链隔离。不同于分片编号和创世块哈希 |
| Height | uint64 | 本地高度。可由父块高度加一得到，保留便于索引与校验，创世为 0 |
| ParentHash | 32 字节 | 指向本片父块，创世为 null。高度无法指定具体父块 |
| TransactionsRoot | 32 字节 | 根据区块中有序交易重算，绑定交易内容及顺序 |
| StateRoot | 32 字节 | 从父状态执行强制输入和本地交易后重算，绑定完整状态 |
| ReceiptsRoot | 32 字节 | 按顺序绑定每条回执的交易 ID 与数据，覆盖回执内的跨片消息。节点重建出站列表前核对该根 |
| ProducerIndex | uint16 或 null | 普通块写入当届有序成员表的零基索引，首个出块人是 0。按 (Height − 1) mod N 校验。null 表示创世或无签名补块，不能用交易数量代替 |
| NeighborRefs | 3 × 32 字节 | 按父、左、右固定排列。不存在和预热中的边均填全零，由拓扑、激活槽和 K 区分。有效引用只写源块哈希 |
| Committee | 字节串 | 大端 uint16 成员数、32 字节成员集 ID，成员集切换时追加有序成员公告。普通块占 34 字节。全验证者可从父状态重算，保留该字段供只跟踪邻片头的校验器取得换届公钥并核对轮值 |

成员公告沿用 [AppendMembers](../../cap/shard/governance.go)，先写成员数，再为每名成员写 ID、密钥算法和公钥，各段使用单字节长度前缀。普通签名覆盖完整 Committee。具体装配见 [PoA 规则](../../protocol/composed/poa/rules.go)和[分片节点图](../../shard/graph.go)。

### 不重复写入区块的字段

| 派生值 | 数据来源与公式 |
|---|---|
| BlockID | 沿用 composed 的区块域和规范头双 SHA-256。签名独立存放，交易体通过交易根绑定 |
| 分片号 p、激活槽 A | ChainID 对应的本片配置和注册表 |
| 全局槽 S、时间 Timestamp | S = A + Height。时间为平台创世时间 + S × 槽长。协议解码恢复时间，直接读取 JSON 时须自行换算 |
| 邻片号和目标槽 | 父为 p / 2，左右子为 2p 和 2p + 1，按激活表判断存在性。进入引用期后引用 S − K，K 为固定引用延迟 |
| 出块人 ID、公钥 | 从当前有序名单按 ProducerIndex 读取。分片执行视图的 Producer 是大端两字节索引，不可再转成字符串当成员 ID |
| 确认进度 | 连续区块增量更新同一成员集的最近签名窗口，冷启动按父哈希回看。达到 ⌊2N/3⌋ + 1 时，最早一票所在块的父块达到确认门槛。重复成员只计一次，空签名不计，成员集 ID 改变时重新计数，不把两组票相加 |
| 跨片分组 | 由源块回执和拓扑派生。没有 Outbox、Links.Out 或独立消息根，不能用只含块头的远端列表替代本地执行 |

正常分片路径不发送独立共识投票，块头不写 Finality、View、Timeout 或重复的共识高度。质押投票使用 Election 合约调用。[确认函数](../../protocol/composed/poa/shard_header.go)供根片采纳、网关和工具使用，按**成员集**划分计数窗口。如果换届后成员集 ID 完全相同，计数连续。确认不设置存储层不可逆检查点。网关沿用 final 字段表示两端均达到确认门槛。

## 2. 账户交易

[账户交易](../../model/account/wire.go)在内存中仅保留下表除 Version 外的七个字段。签名、交易 ID、钱包和节点共用一套规范 JSON 编码。Kind 唯一决定 [Payload](../../model/execution/context.go) 的具体类型，分别为指向 TransferPayload、DeployPayload 或 CallPayload 的指针。系统方法参数仅在处理 Input 时解码，交易对象不保存 Op 或任何展开的业务参数。Payload 是内嵌 JSON 对象，仅选中一种业务结构。解码拒绝未知字段、错误版本及非规范编码。地址为 32 字节数组，金额与份额为无符号 128 位整数的十进制字符串；金额以最小单位表示，1 币等于 10¹⁸ 个最小单位。

| 公共字段 | 类型 | 用途及推导 |
|---|---|---|
| Version | uint8 | 固定 8，由编码器写入，解码时校验 |
| Kind | uint8 | 选择唯一载荷类型。0 仅表示本片转账 |
| Shard | uint64 | 签名绑定的执行分片，供网关路由。分片网络要求非零，普通单链允许省略或显式零 |
| Nonce | uint64 | 付款账户交易序号。可从账户状态预测下一值，仍须签名绑定具体值 |
| Fee | Amount | 用户授权的费用，合约交易预留该金额。实际扣费和退款从回执读取 |
| Payload | 分类对象 | 具体参数见下表。不得夹带其他交易类型的可选字段 |
| PublicKey | 字节串 | 账户验签公钥，当前 32 字节。Sender 为其 SHA-256 地址，不另传 From |
| Signature | 字节串 | 账户签名，当前 64 字节。生成签名时省略此字段，完成签名后写入。所有交易都要签名 |

| Kind | Payload 字段与用途 | 如何推导或校验 |
|---|---|---|
| 0 转账 | To 收款地址、Amount 金额 | 仅在 Shard 上执行，禁止出现 ToShard |
| 1 部署 | Code 压缩合约包、GasLimit 执行上限 | 从规范代码包计算合约地址，预留地址不可部署 |
| 2 调用 | Contract 目标地址、Input 参数字节、GasLimit 执行上限 | 从地址识别 VM 或 Go 原生合约。原生调用 GasLimit 为 0 |

### 原生 Call 的 Input

Input 内的 Method 选择函数，Args 是下表对应的参数对象。合约地址、方法和参数全部受签名保护。完整地址、权限、查询和示例见[系统合约设计](system-contracts.md)。

| 合约方法 | Args 字段与用途 | 推导与校验 |
|---|---|---|
| ShardManager.CreateShard | ID 新片编号、Activation 激活槽、Members 初始有序成员、Burn 销毁额 | Parent = ID >> 1，Right = ID & 1。Members 每项含成员 ID 与公钥 Key。Fee 和 Burn 分开计算 |
| Election.RegisterCandidate | Candidate.Member 出块身份与公钥、Candidate.Proof 出块密钥同意书、Stake 自有质押 | 金库归属签名账户，出块密钥签名独立于账户签名 |
| CrossShard.Transfer | DstShard 目标片、To 收款地址、Amount 金额 | 发起人从签名推导，目标片须为直接邻片 |
| Election.Delegate | ToShard 可选目标片、Candidate 候选人地址、Amount 本金 | 省略目标片时本地入金，指定其他片时发送投票消息。投票人从账户签名推导 |
| Election.Unbond | Candidate 候选人地址、Shares 撤销份额 | 申请人从签名推导，份额与金额不能互换 |
| Election.Redeem | Candidate 候选人地址、TicketID 票据编号 | 从票据和赎回时的金库净值计算支付金额 |
| Election.Resign | 空对象 {} | 候选人由账户签名确定 |
| Election.Stake、Unstake | Amount 质押或取回的金额 | 账户由签名推导，适用于成员治理模式 |
| Election.Vote | Child 目标子片、Vote.Epoch 轮次、Vote.Members 名单 | 父片由执行分片确定，票权从质押状态读取 |
| Governance.SetCreateFee | CreateFee 新最低建片费 | 正数，要求根片治理账户签名。只扣交易费 |

钱包的 kind 只有 transfer、deploy、call。operation 表达细分业务，例如跨片转账为 call / xtransfer，委托投票为 call / delegate。链上没有独立的 operation 字段。

签名域取本片 ChainID、用途 account/tx 和版本 8。TxID 为 SHA-256，输入依次为带零结束符的 gochainkit/account/tx/v8、ChainID 和包含签名的规范交易。见[账户签名与封装](../../model/account/account.go)。

## 3. 跨片消息

邻片协议使用一种异步调用消息。路由头为 56 字节，后接 [Call](../../cap/shard/outbound.go)。数字使用大端编码，以下偏移不含右端点。

| 字节区间 | 字段 | 用途及推导 |
|---|---|---|
| 0–8 | Origin | 最初执行交易的分片，转发时保持不变 |
| 8–40 | OriginTx | 源交易 ID |
| 40–44 | Seq | 同一交易中按发送顺序从 0 分配，最多 16 条 |
| 44–52 | Dst | 最终目标分片 |
| 52–56 | Length | 后续调用体长度，含 72 字节固定字段及非空 Input，总长不超过 1024 字节 |
| 56–88 | From | 发送合约地址，由执行环境绑定。原付款人或投票人由源系统合约写入 Input |
| 88–120 | Contract | 目标合约地址，决定由原生模块或 VM 执行 |
| 120–128 | Gas | 目标执行预算。系统方法为零，VM 为正数 |
| 128 起 | Input | VM 的函数和参数，或原生接收方法名、一个零字节及二进制参数 |

消息没有业务 Kind。CrossShard.Receive 和 Election.ReceiveStake 都使用两个 32 字节地址及 16 字节金额。Election.ApplyMembers 使用 MemberChange 编码。各接收方法和来源约束见[系统合约](system-contracts.md#跨片转账与消息分发)。

平台 ID 从布局恢复，消息版本由布局 v5 规定。下一跳为 NextHop(本跳发送片, Dst)。源回执使用 Origin 作为发送片，邻片输入使用被引用块所属的直接邻片。MessageID 沿用 gochainkit/shard/msg/v1 域，将平台 ID、Origin、OriginTx 和 Seq 绑定为 32 字节标识。改变下一跳不会改变消息编码或身份。MessageID 不替代内容校验。

### 一笔交易如何贯穿三种结构

例如 K = 3，片 2 在槽 100 执行发往片 1 的转账。交易 Kind 为 2，Shard 为 2，调用 CrossShard.Transfer，DstShard 为 1。回执产生 Origin 2、Dst 1、Seq 0 的 CrossShard.Receive 消息。片 1 在槽 103 的左子方向引用片 2 槽 100 的哈希，按父、左、右顺序消费输入，再执行本片交易。即使本片交易列表为空，也必须处理引用。

[源片输出缓存](../../protocol/composed/shard_output.go)按块哈希保存三个方向的有序列表，未命中时一次读取该块全部回执并核对父块和 ReceiptsRoot。[邻片预取](../../replication/neighbor/sync.go)在全验证模式下只从本机执行账本取数，可信模式要求配置的可信全节点达到列表一致门槛。派生缓存不属于共识状态。查询网关依赖配置节点返回的执行结果，不能独立凭邻片哈希证明消息包含关系。

## 4. 交易准备和消息状态

### 一份交易的生命周期

引擎按 Kind 解码唯一的 Payload。原生 Call 按地址和方法解析一次参数，绑定 Go 处理器。内部对象保存规范字节、交易 ID、付款人、静态成本和已解析调用。Wrap 拷贝外部输入，Unwrap 和编码接口返回副本。交易池、构块和重放使用同一对象时不再解析参数。

同一个引擎只缓存完成静态检查及验签的交易，按含签名的完整规范字节查找。FIFO 上限为 16,384 笔和 16 MiB 编码长度，任一达到即淘汰旧项。这个字节数不含 Go 对象开销。缓存未命中时从头验证。换链、重启或淘汰后允许重新解析。每次准入和执行仍根据当前状态检查 nonce、余额、费率、配额及合约规则。

### Receipt

每笔本片交易生成一条 core.Receipt，外层关联交易 ID，Data 是统一的 JSON 回执。转账、原生合约和 VM 共用同一个编码器。交易种类和方法从原交易读取。

| 字段 | 用途 |
|---|---|
| status | 交易执行结果 |
| gasUsed | 实际消耗的 Gas |
| fee、refund | 实际收费和退还金额 |
| contract | 可选的合约地址 |
| output | 方法返回的原始字节。CrossShard.Transfer 返回 32 字节 MessageID |
| events | 按执行顺序排列的事件 |
| messages | 成功提交的出站信封，数组位置对应 Seq。空列表省略 |

### MessageResult

目标片按 `shard/message/<32 字节 ID>` 保存消费结果，同时用于防重。值的固定开销为 9 字节，HTTP 接口将状态码映射为名称，字节串用 Base64 展示。

| 字段 | 编码及用途 |
|---|---|
| status | 1 字节，0 success、1 failed、2 outOfGas |
| gasUsed | 8 字节大端无符号整数 |
| output | 剩余字节，按具体方法解释，例如 StakeResult |

### 本地消息索引

源片直接从规范链回执建立 MessageID → (Block, Index, Tx, Seq, Origin)。Block 和 Index 定位区块和交易，Tx、Seq、Origin 供网关核验。目的片和目标合约取自信封及 Call，槽位由区块高度和激活表推导。索引不进入状态根，首次查询或重启后扫描历史，后续只更新变化的链段。先准备完整新分支，再移除旧分支记录。

节点 `GET /v1/messages/{id}/source` 返回源位置，目标节点 `GET /v1/messages/{id}?at=块哈希` 返回指定快照的消费结果。网关核对源交易、引用与目标状态，已发送且尚未到达消费槽时显示 pending。源片无须写入或更新 pending 状态。

### 本地派生数据

| 对象 | 定位方式 | 内容和生命周期 |
|---|---|---|
| BlockOutput | 源片实例、区块哈希、方向 | 父、左、右三个有序列表。每个源片缓存至多 256 个区块和 16 MiB 消息字节，超限淘汰旧项。单块超过上限时从回执按需重建 |
| TopologySnapshot | 不可变对象身份 | 分片 ID 对应激活槽和创世哈希。拓扑增长时替换，旧引用继续有效 |
| Confirmations | 当前链头哈希 | 成员集、最近不同签名者及对应父块、确认高度和哈希。可从普通签名重建 |

这三项均不进入共识序列化。交易成功时，Receipt.messages 和 BlockOutput 使用同一份信封编码。回执仍独立序列化，缓存对外返回副本，调用方无法改写其他分片读到的消息。

### 跨片输入

预计算时将信封和调用载荷解析为 PreparedMessage，保留 ID、元数据和已解析 Call。执行时取独立副本，按目标地址分发，无需再次解析 Call。缓存命中时复用准备结果，缓存失效或独立重放时重新准备。

## 5. 范围与验证

多跳消息编码可复用，实际执行仍限直接邻片。Send 在入队时返回 MessageID。[Election v4](validator-election.md#实时排名与候补)的前 2N 名保存在合约状态，届中仅锁定前 N 名。区块、交易和消息均不追加排名字段。

- [输出与拓扑测试](../../cap/shard/outbound_test.go)验证回执和方向列表共享信封编码、发送配额及冻结快照隔离。
- [批量重建测试](../../protocol/composed/neighbor_test.go)验证三个方向复用同一次读取，拒绝错误父块与回执根。[Hub 直读测试](../../replication/neighbor/plugin_test.go)验证命中时无需读取完整区块。
- [确认窗口测试](../../protocol/composed/poa/confirmation_test.go)对比顺序推进和冷启动回溯，覆盖重复成员、无签名块、换届和分支切换。
- [区块双片测试](../../protocol/composed/poa/shard_header_test.go)覆盖全验证与可信模式、序列化后独立导入、派生时间、签名计数与跨片到账。
- [交易载荷测试](../../model/account/wire_test.go)覆盖本片转账字段隔离、建片编号推导和非法字段拒绝。
- [消息编码测试](../../cap/shard/outbound_test.go)覆盖固定向量、平台上下文和多跳重新路由后身份不变。
- [交易复用测试](../../model/account/sigcache_test.go)覆盖并发读取、重复验签、跨引擎隔离和缓存淘汰。
- [跨片输入测试](../../protocol/composed/input_test.go)覆盖不同源块、拓扑和槽位，以及执行副本隔离。
- [消息查询测试](../../cmd/gochainkit-shard/transfer_test.go)核对同笔转账的 MessageID 与业务到账视图。
