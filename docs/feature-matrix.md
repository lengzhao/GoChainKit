# GoChainKit 功能矩阵

功能状态按下表的代码、测试及演练范围记录。每行只列达到的最高阶段，验收范围以最后一列为准。可选预设和独立工具也算集成，默认启用情况另列。历史演练只证明当时的场景。

| 阶段 | 判断依据 |
|---|---|
| 已实现 | 有独立实现，尚未核实端到端接入 |
| 已集成 | 已接入宿主、预设、网关或客户端，目标场景尚缺验收记录 |
| 已验收 | 指定行为有通过的测试或演练记录。包级回归只覆盖该包行为，不代表整网生产验收 |
| 待开发 | 明确缺少的功能，候选项须另行决定是否立项。测试缺口单独列出 |

## 默认分片边界

- **终局**。BatchBFT 默认给源片留出 300 秒再处理邻片输入，这是正常运行预期。时间到不直接判定终局，同步或投票延迟时可能继续等待。目标块引用具体源块哈希，终局前源片换叉时，依赖旧块的状态随之回退，见[联动重组范围](sharding/linked-reorg.md)。
- **完成**。目标片处理该消息的区块达到终局，即视为这次跨片处理完成。业务成功仍看目标回执。沿用现有机制，不增加递归证明或额外确认轮次。当前[网关和钱包](sharding/wallet.md)对外报告 `final=true` 仍核对两端决议，普通分片 PoA 的到账不等于终局。
- **转发**。协议只处理直接邻片，避免自动多跳放大流量。[VM 合约](sharding/contracts.md#入站调用再次发送)可在接收时显式发送新消息，费用从剩余 Gas 中扣除。框架不编排跨片合约协作，也不承诺多笔操作原子完成。
- **治理**。仅在容量或业务确有需要时创建分片。保留创建、激活和成员变更，不提供分片销毁或合并。以上范围外能力不计入待开发。

## 框架与节点

| 功能 | 阶段 | 接入与验收范围 |
|---|---|---|
| PluginKit 依赖图、节点装配 | 已验收 | [框架验收](testing/2026-12-20-framework.md)覆盖独立包接入和装配 |
| 单节点、PoW、签名 PoA、P2P | 已验收 | [节点集成测试](../tests/integration)覆盖出块、三节点换叉、重启追赶和观察节点恢复 |
| 账户、UTXO、原生 Bitcoin、London EVM | 已验收 | [模型](../model)包级回归，分别选择模型。[预设](../presets)不提供同链混合执行 |
| Nano 区块与地址适配 | 已实现 | [适配器](../model/nano/adapter)测试通过，范围限原生组件，不据此认定可启动 Nano 网络 |
| 交易池持久化与冲突替换 | 已验收 | [交易池](../mempool)恢复及满池替换测试。[分片账户配置](../shard/account/profile.go)使用持久池，单链按节点配置选择 |
| Bolt 落盘、快照、审计、裁剪、监控 | 已验收 | [单链部署演练](production-deployment.md)覆盖备份恢复及管理入口，未覆盖分片集群整体恢复 |
| HTTP API、Go 客户端 | 已验收 | [客户端](../client)账户、UTXO、HTTP 和网关包回归，覆盖查询锚点与响应核对 |

## 分片与共识

| 功能 | 阶段 | 接入与验收范围 |
|---|---|---|
| BatchBFT 检查点投票与恢复 | 已验收 | 显式选择 `account-batchbft`。[单机 21 节点记录](plans/2026-12-25-c1-08-host.md)覆盖扩片、冷启和决议一致性 |
| 选举、保证金、换届、子片初始成员 | 已验收 | [系统合约](../model/system)与[账户模型](../model/account)测试覆盖继承、首届选举、候选不足与换届 |
| 按需创建、收费、根片确定激活时间 | 已集成 | [根片管理](sharding/root-management.md)与[宿主](../cmd/gochainkit-shard/platform)已接入。新费表下创建至首块的多节点流程单列待验收 |
| 动态拓扑、网关路由、重启恢复 | 已验收 | [装配测试](../cmd/gochainkit-shard/platform/activation_test.go)覆盖准备失败、检查点写失败重试、重启与地址发布 |
| 直接邻片转账和到账追踪 | 已验收 | [双片本地实网](wallet/gochainkit.md)覆盖扣款到到账。[网关测试](../cmd/gochainkit-shard/gateway)覆盖非邻片拒绝与回滚 |
| 引用校验与联动重组 | 已验收 | [同进程全验证](sharding/linked-reorg.md)覆盖级联回退、去重、资产守恒和中断恢复 |
| 跨片终局查询 | 已验收 | [BatchBFT 测试](../protocol/composed/batchbft/cross_test.go)覆盖证明、延迟和重启。[钱包测试](../cmd/gochainkit-wallet/track_test.go)检查冲突结果 |
| 直接邻片合约调用 | 已集成 | [钱包演示](../scripts/shard-wallet-demo.sh)提供目标执行成功与失败检查，限单次邻片调用 |
| VM 入站调用再次 Send | 已验收 | [三片模型测试](../model/account/crosschain_test.go)覆盖派生、重放与共享预算。[双片 PoA](../protocol/composed/poa/relay_test.go)覆盖空交易块、重启和再次投递。限本地回归 |

## 合约、钱包与应用

| 功能 | 阶段 | 接入与验收范围 |
|---|---|---|
| Go VM、部署、调用、Gas 与回滚 | 已验收 | [运行时](../contract)及[节点测试](../tests/integration/contract_test.go)覆盖部署、调用与重启。VM 版本以 [go.mod](../go.mod) 为准 |
| 系统合约统一 ABI、表单和签名 | 已集成 | [钱包](../cmd/gochainkit-wallet)及 [SPC 示例](../examples/gck/README.md)已接入，实体支付凭据另验 |
| VM Object 余额与租期 | 已集成 | [接口与租期规则](contract-vm.md#具名-object-的余额与租期)及[账户模型集成测试](../model/account/object_integration_test.go)。覆盖范围限本地执行 |
| 源码发布、查询、ABI 导出和只读调用 | 已集成 | [源码查询](source-query.md)经节点、Gateway 和 CLI 接入，需启用源码发布 |
| 密钥库、离线签名和交易跟踪 | 已验收 | [密钥库](../keystore)和[钱包 CLI](../cmd/gochainkit-wallet)包级回归 |
| Web 钱包与 Passkey | 已验收 | [本地网络记录](wallet/gochainkit.md)使用虚拟凭据，覆盖授权消费和跨片到账 |
| SPC 支付确认 | 已集成 | [本地钱包](wallet/localhost-wallet.md)有接入路径，真实设备与支付凭据尚待验收 |
| Explorer 和历史索引 | 已验收 | [索引测试](../indexer/index_test.go)覆盖分页、重启、重组与写入失败。范围见[索引说明](history-index.md) |

## 待开发候选

以下只记录已知缺口，尚未立项。当前没有因上述分片边界而必须新增的协议功能。

| 功能 | 阶段 | 何时需要 |
|---|---|---|
| 客户端独立验证终局证明 | 待开发 | 客户端需要脱离可信节点自行验签时。现有钱包核对节点返回的证据 |
| 合约内部资产变化和代币持有人索引 | 待开发 | Explorer 需要提供代币持仓及内部资产流水时。现有交易列表无法推导完整持仓 |
| 跨不兼容格式的旧链数据迁移 | 待开发 | 需要保留旧网历史并原地升级时。当前[升级说明](../README.md#数据格式与升级)要求重新生成创世和配置 |

后续验证任务见 [TODO](../TODO.md)。增加功能时同步给出实现入口、接入方式和验收证据，避免把演示脚本的存在当成演练通过。

## 本地复核

本次基线下列包已分批通过回归。可在仓库根目录复跑。网络测试需要本机监听端口。长稳、真实支付凭据和多机演练不在这组命令内。

```bash
go test -count=1 ./model/{account,bitcoin,evm,system,utxo} ./model/nano/... ./contract ./mempool ./storage ./indexer
go test -count=1 ./client/... ./keystore/... ./cmd/gochainkit-wallet ./cmd/explorer
go test -count=1 ./node/assembly ./replication/neighbor ./protocol/composed/{poa,batchbft} ./cmd/gochainkit-shard/{platform,gateway} ./tests/integration
```
