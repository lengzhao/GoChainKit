# 分片协议 · 固定槽位与相邻分片引用

## 正常路径

分片只接收 Type=1、Version=1 的区块头。父、左、右三个方向各占 32 字节，尚无对应邻片历史的方向使用全零值。源片执行结果由回执根绑定。目标片按引用的源块哈希准备消息，复用已解析的 Call，先执行跨片输入，再处理本地交易。没有本地交易的区块仍执行跨片输入。普通分片 PoA 以出块签名推导确认进度。启用 BatchBFT 后另有检查点终局，见[确认与恢复边界](finality.md)。

账户模型 v1 对所有调用使用统一回执。源片从回执建立可重建的本地消息索引，目标片仅保存状态、Gas 与输出。账户交易 v1 使用确定性 CBOR。启用新协议需新创世和新数据目录。

- [正常路径设计](2026-12-19-normal-path.md)和[流程图](flows.md)
- [数据结构与字段推导](data-structures.md)和[跨片执行与查询](cross-shard.md)
- [按需创建与激活](root-management.md) · [选举与换届](validator-election.md) · [动态费率](dynamic-fees.md)
- [验证模式](verification-modes.md) · [联动重组](linked-reorg.md) · [验收范围](development-plan.md)
- [系统合约](system-contracts.md) · [邻片合约调用](contracts.md) · [钱包与交易跟踪](wallet.md)

## 交易、费用与确认

**同一密钥在所有分片使用同一地址。** 账户的完整标识是 (ChainID, address)。各链独立维护余额、nonce、合约代码和存储。无需预注册，首次收款按本片规则创建状态。创世允许不同链分配给同一地址，片内禁止重复，平台总量计入每笔分配。增加分片不迁移任何账户，不使用地址取模、虚拟分片或全局 nonce。

### 交易和查询

账户交易 v1 统一使用 Contract、Method 和 Args。签名域为 account/tx v1，字段见[数据结构](data-structures.md)。

分片网络要求 Shard 为正整数，网关按此字段转发。纯单链可省略 Shard 或显式使用 0，两者签名原文不同。Transfer 只在本片入账。跨片转账签名调用 CrossShard.Transfer，Args.DstShard 必须指定当前可用的直接邻片。投票委托的目标片从 Election.Delegate 的 Args.ToShard 读取。执行视图中的 DstShard 根据载荷派生。

| 操作 | 执行规则 |
| --- | --- |
| transfer | 仅在 Shard 修改本片两个账户，禁止 DstShard |
| call / CrossShard.Transfer | Shard 扣款，Args.DstShard 必填且须为已激活的直接邻片，允许两端地址相同，源片与目的片均不得为 0 |
| deploy / VM call | 在 Shard 部署或调用，禁止顶层 DstShard。合约地址只由代码决定（[contracts.md](contracts.md)），各片同地址、状态独立，无 Salt。调用只访问本片实例 |
| 查询 | 网关显式指定片号，直连节点读取本链。可聚合展示各片余额，不合并可花费余额，不跨片推断 nonce |

网关按已签 Shard 转发。路径与签名片号冲突时拒绝，误投节点返回 421 与交易指定片号，不改写、不代签。未知或未激活链拒绝。钱包先选择执行片，查询该片的链身份、nonce 与费率，跨片时另选目的片。展示两端片号、到账金额和费用。账户地址不能用于推导任何片号。

### 各链独立定价

每片独立设置 GasPrice，可选[每 60 块按本片负载调价](dynamic-fees.md)。按 GasLimit × GasPrice 预扣，受 MaxFee 限制。按 GasUsed 结算，未用部分退回。

沿用首版源片一次收费。目的片执行系统消息不再向用户收费，不能因本片调费拒绝已发出的消息。各片共用可跨片资产的单位，独立费率不代表兑换不同资产。例如同一地址在 A、B 的余额为 100、7，nonce 均为 0。A 最低费 2、B 最低费 5。A 向 B 同地址转 30 并付 2，到账后余额为 68、37，nonce 为 1、0。B 新发本地交易付 2 必须拒绝。

### 分片激活与消息

分片编号从 1 开始。激活槽为 A 的分片在全局槽 S 处的本地高度为 S − A。邻片引用按全局槽对齐，动态父片从子片创世后 K 槽起引用子片，此前该方向填零。子片在创世槽 H 即引用父片 H−K 的区块，详见[启动窗口](root-management.md)。跨片调用仅投递给已激活的直接邻片。每笔最多发出 16 条消息，成功提交后由回执根绑定。失败调用不发布消息。目标片按 MessageID 防重，结果可在处理块的状态快照上查询。

[方法表与调用权限](system-contracts.md#gas-计量)、[VM 执行](../contract-vm.md)、[钱包与跟踪](wallet.md)分别描述计费、合约状态和用户查询。网关的 final 要求源片和目的片处理块都被已安装的终局检查点覆盖。

## 历史资料

[旧版协议](../archive/protocol-v1.md)与[早期设计及差距分析](../archive/shard-protocol-history.md)保留当时的字段、假设和测试口径。
