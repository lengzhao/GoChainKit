# GoChainKit 待办

2026-12-22 更新。框架接口评审结论见[架构与组合原则](docs/architecture.md)和[查询绑定](docs/api.md#绑定与失败行为)。部署与分片验收分别以[部署手册](docs/production-deployment.md)和[验证模式](docs/sharding/verification-modes.md)为准。组合场景仅供评审，不要求实现对应插件。

装配、分片、恢复和客户端的验证结果与复跑命令见[框架与节点验收记录](docs/testing/2026-12-20-framework.md)。

上一轮框架评审的 P2 已完成。E01 在最小场景复现并修复了旧链头被清理时的同步误报，历史节点退出原因仍待证据确认，见[故障复核](docs/sharding/throughput.md#2026-12-20-同步故障复核)。E02 已记录[执行、提交与查询基线](docs/performance.md#2026-12-20-账本分阶段基线)及复跑命令。

## 动态分片与生命周期复核

### P0
- [x] 节点组保留首个内部超时，父级取消正常退出。
- [x] 必要邻片参与者准备失败时不发布拓扑、不推进持久化边界，允许重试。

### P1
- [x] 订阅随实例关闭，重复 100 次后不保留旧回调。
- [x] 串行更新、原子读取拓扑，检查并发与重启。
- [x] 子图显式借用父级依赖，验证双平台隔离。
- [x] 配置图与 YAML 大整数无损往返。

### P2
- [x] 拆分扩容控制、运行监督、图装配与查询，区分注册、激活与运行状态。
- [x] 注入准备、持久化、启动和恢复故障，验证重试与重启。

### 二次评审修复

- [x] P0 隔离候选身份与同步状态，后续参与者失败或写盘失败时撤销。用 `TestDynamicTopologyConsumers` 验证更换父块后可重试，用 `TestCheckpointWriteFailureAndRetry` 核对撤销和提交顺序。
- [x] P1 使用候选窗口验证归档。`TestArchivedNeighborStagedReplay` 和 `TestRetryFailedReplay` 覆盖提交前不可见、撤销、连续失败与恢复。
- [x] P1 子节点资源就绪后公布地址，退出前撤回。`TestNestedReadinessAfterBind` 覆盖实际端口冲突和正常启动，`TestGatewayRoutesAdoptedShards` 覆盖网关刷新和地址撤回。
- [x] P1 关闭时聚合真实错误。`TestSupervisorShutdownError` 覆盖取消与关闭错误同时返回，`TestSupervisorRetryAndStop` 覆盖纯取消。

### 验证记录

2026-12-22 本地验证通过。改动文件已执行 gofmt，`go build ./...`、`make dependencies` 和 `go test ./...` 均通过，89 个含测试的包通过。相关包已运行 go vet，新增回归用例已通过竞态检查。

- P0 由 `TestGroupInternalDeadline`、`TestRequiredNeighborFailure`、`TestRetryFailedReplay` 覆盖内部超时、准备失败和连续归档故障。
- P1 由 `TestManagedNeighborSubscriptions` 循环装配、启动和关闭邻片服务 100 次，检查两个订阅均被回收。`TestTopologySubscriptionsAndWriters` 并发推进并读取检查点，重启后核对最高进度。`TestNestedParents` 并行验证父级隔离。`TestGraphExactTime` 验证 2⁵³ + 1 经过子图和配置解析后仍精确。
- P2 由 `TestSupervisorRetryAndStop`、`TestCheckpointWriteFailureAndRetry`、`TestLegacyCheckpointAndView` 覆盖启动退避、取消回收、写盘失败、重启和旧版检查点兼容。运行状态含义见[运行新片](docs/sharding/root-management.md#33-运行新片)。
- 复跑命令为 `go test -race ./node ./shard ./cmd/gochainkit-shard/gateway ./cmd/gochainkit-shard/platform ./replication/neighbor ./protocol/composed/poa`。范围为本地测试，未进行多进程扩片压测或断电演练。

## 可靠性原则与待验证边界

以下按实际验证范围记录进度。按需复用现有接口，不要求预先开发多共识组合器或独立 BFT 服务。

- [ ] P0 验证[组合终局性](docs/architecture.md#终局性组合)的全员认可、同分支祖先判断、缺失结果、冲突拒绝和终局不可回退。
- [x] P0 实现[同进程全验证节点的跨片联动重组](docs/sharding/linked-reorg.md)，用 `TestLinkedReorg57` 和 `TestLinkedReorgRecovery` 检查资产守恒、去重、级联回退、终局冲突和中断恢复。
- [ ] P0 验证[跨片终局发布](docs/sharding/finality.md#跨片终局约束)逐级覆盖真实依赖。
- [ ] P1 验证父片换叉对已发布创世的影响、拓扑检查点断电恢复、重组中重启及网络分区恢复后的收敛。

## 暂缓与候选方向

- 分片先覆盖全量验证和直接邻接路径。多跳转发、局部验证扩展及全网压力演练暂缓。旧阶段脚本不自动纳入当前验收。
- 共识与协议方向包括独立 BFT 最终性、GOVM 专属协议、轻客户端状态证明和外链结算。立项前明确所需信任假设和验证规则。
- 服务扩展包括地址与事件索引、可处理重组的订阅、钱包密钥管理、持久交易池与冲突替换。先确认使用方和恢复语义。
- 新签名套件、数据库后端、对象模型与并行执行按实际需求评估。并行执行须能验证结果与规定的串行顺序一致。
