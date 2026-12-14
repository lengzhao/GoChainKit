# 可组合执行模型

> 下文的地址归属、账户 v2 与选片限制记录已有实现。[新协议 D4–D8](sharding/protocol.md) 允许同地址在各链独立持有账户，交易显式指定执行片，跨片另指定目的片，各链独立计费。

`cap/model.Engine` 是共识无关的交易与状态转换接口，只要求身份、交易编解码/准入、创世状态和 Execute。它不要求余额、nonce、UTXO、权益、奖励、验证者或特定区块头。新模型可以自行定义交易格式和状态语义，沿用最小 core.Transaction/Block。

Transition 返回 Writes、Deletes、Receipts 与模型自定 Effects。Apply 与存储共用 core.ApplyStateChanges：删除显式表达、nil/空值仍为存在的写入、写删相交或重复删除拒绝、保留父状态与字节所有权。组合层不能把未知 effect 当作余额或共识指令。

可选 ContextualEngine 接受 Parent、Candidate 和只读 History；Parent 是执行基线，不规定区块只能有一个引用。额外的高度、时间或证明能力可通过具体上下文的类型能力提供，基础 Engine 无需实现。区块定稿与挖矿/投票签名分离。

可选 Admitter 供交易池按链头状态预检单笔交易，区分永久无效、暂不可执行与可执行（[接口](interfaces.md#状态化准入)）；未实现时 composed 用单笔试执行得到同样的分类。

## 当前参考实现

- model/account：账户交易 v2（[旧分片协议](sharding/protocol-v1.md) D4–D6）。签名走 `cap/signer` 的 `ed25519/gck-domain-v1`，签名域为 `{Chain: 链 genesis binding, Purpose: account/tx, Version: 2}`，交易 ID 同样绑定链；引擎由 composed 协议在算出 binding 后通过 `BindChain` 获得链 ID，校验签名需要 `verifier` 依赖。包含余额、nonce、手续费、金额溢出及重放检查；自转账只扣手续费。配置 `shard`/`shardCount` 时按 `home(addr)` 拒绝错片交易（错误类型 `WrongShardError`，HTTP 421）。
- model/utxo：全输入签名、花费授权、输出金额与守恒、手续费、显式消费、确定性删除及同批交易依赖；缺失输入暂缓，已知同批双花拒绝。

两者都是具体资产模型，不代表框架要求所有交易都是支付，或金额必须使用同一种类型。交易包装不可变；返回对象和状态变更均由调用方持有。

## 可选资产能力

cap/asset.Currency 在 Engine 外提供可信系统 Credit，用于由共识规则授权的奖励操作。此接口本身不判定奖励额度；组合规则必须先验证奖励与手续费，不能把它开放成任意用户mint入口。

cap/asset.Escrow 是进一步可选的锁仓适配。账户实现扣可用余额并保留nonce；UTXO实现按规范键序选择所有者输出、消费输入并创建找零。锁仓状态不再可被普通转账花费，释放回到余额或UTXO，并记录永久使用标记，禁止同ID再次释放或复用。

Lock/Release 是可信系统操作，调用的质押、托管或其他规则层须验签、确认资产所有权、验证释放条件和接收者。单独存在Escrow能力不构成DPoS，也不自动提供质押交易、选举或投票确认。

## 扩展原则

基础框架只按能力装配，不按UTXO/账户/PoW/DPoS名称选择分支。资产奖励需要Currency，质押规则需要Escrow或其他明确适配；无资产模型无需伪造这些方法。特定组合缺少必要能力应在装配时明确拒绝，而不是启动后返回unsupported或静默降级。
