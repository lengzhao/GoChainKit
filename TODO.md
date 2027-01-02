# GoChainKit 待办

当前能力、验收范围和待开发候选统一见[功能矩阵](docs/feature-matrix.md)。下文保留历史验收记录。框架接口评审结论见[架构与组合原则](docs/architecture.md)和[查询绑定](docs/api.md#绑定与失败行为)。部署与分片验收分别以[部署手册](docs/production-deployment.md)和[验证模式](docs/sharding/verification-modes.md)为准。组合场景仅供评审，不要求实现对应插件。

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
- P2 由 `TestSupervisorRetryAndStop`、`TestCheckpointWriteFailureAndRetry`、`TestTopologyRejectsUnversionedCheckpointAndRestoresView` 覆盖启动退避、取消回收、写盘失败、重启恢复和拒绝无版本检查点。运行状态含义见[运行新片](docs/sharding/root-management.md#33-运行新片)。
- 复跑命令为 `go test -race ./node ./shard ./cmd/gochainkit-shard/gateway ./cmd/gochainkit-shard/platform ./replication/neighbor ./protocol/composed/poa`。范围为本地测试，未进行多进程扩片压测或断电演练。

## 待验收

以下是已有功能的验证工作，不新增协议要求。

- [ ] 使用当前费表跑通多节点创建分片、根片确定激活时间、子片首块与重启，核对扣费和拓扑。
- [ ] 在分区恢复、父片换叉、检查点写入中断和重启场景核对各片块 ID、状态根和资产守恒。已有[同进程全验证重组](docs/sharding/linked-reorg.md)与[单机多节点冷启](docs/plans/2026-12-25-c1-08-host.md)记录。
- [ ] 用真实设备和支付凭据验证 SPC 注册、确认、取消与签名提交。
- [ ] 在多机持续负载下记录出块、终局耗时、跨片到账延迟和资源增长。默认 300 秒是 BatchBFT 跨片处理延迟，不作为超时即终局的判据。

## 设计范围

沿用直接邻片引用和联动重组。目标处理块终局即该次处理完成，不新增递归终局机制。多跳转发与跨片业务协作由应用按需实现。分片按需创建，不提供销毁或合并。详见[默认分片边界](docs/feature-matrix.md#默认分片边界)。
