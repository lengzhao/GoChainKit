# 分片共识与直接邻片引用

现行依据为[正常路径](2026-12-19-normal-path.md)和[数据结构](data-structures.md)。

**占位块**（placeholder block）用于填补缺席槽或满足新片启动规则。它没有出块人、签名或用户交易，仍须执行强制入站消息，因此可能改变状态。正常签名块即使没有用户交易，也属于普通块。

Go 接口使用 `Placeholder`，PoA 配置键为 `placeholderBlocks`，插件路径为 `protocol/composed/poa/placeholder`。压测报告用 `placeholderBlocks` 统计占位块，用 `zeroTxBlocks` 统计所有无用户交易的块，后者包含前者。

根片编号为 1，分片 p 的左右子片为 2p 和 2p+1。槽 S 的本地高度为 S 减激活槽。按父、左、右固定顺序引用直接邻片在 S−K 的块哈希，无邻片或预热期填零。按引用哈希取得对应方向的有序输入，核对引用与父状态后执行。区块头不再单独承诺方向消息根。

普通块由当槽获授权的成员签名。确定性占位块不带普通出块签名，不增加签名人数。邻片引用表达执行依赖，不能作为源块已不可逆的凭据。确认统计见[分片确认](finality.md)。

历史记录见[S0 共识与补块设计](../archive/shard-consensus.md)。
