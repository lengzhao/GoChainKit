# GoChainKit TODO

更新日期：2026-12-12（GCK-9 收口）。依据本地源码、插件注册与运行接线整理；本次 `make ci`（gofmt、build、vet、`go test -race ./...`、告警规则校验）通过，生产部署演练 `scripts/production-drill.sh` 跑通。测试通过仅代表现有功能通过验证，不代表下列能力已实现或已达到生产要求。

本文为当前待办入口。`docs/plans/` 保留历史设计和实施记录；其中的旧状态不覆盖本文及实际源码。以下插件名是职责建议，实施时按真实替换需求确定注册边界，不要求每项独立成插件。

## 已完成基线

- [x] 配置驱动插件装配、节点生命周期与任务监督。
- [x] KV、账户、UTXO 模型；有界内存交易池、FIFO 选择、构块与执行。
- [x] single、PoW、签名 PoA；分支导入、选链、重组与恢复。
- [x] libp2p 身份、种子连接、交易传播与区块同步。
- [x] 内存/Bolt 存储、原子提交、确认交易与回执查询。
- [x] HTTP API、账户/UTXO 查询路由。
- [x] 加密密钥保存、版本化 Ed25519 签名/验签、静态验证者。
- [x] 基础 UTXO 钱包 CLI：创建、地址、余额、转账、离线签名及交易状态查询。
- [x] 有界 Journal、嵌套 LIFO 状态回滚。
- [x] 三节点开发网及网络、重组、重开集成测试。

## 第一阶段：消息与正文扩展

已于 2026-10-30 完成。全仓 `go test -race ./...`、`go vet ./...` 通过，审查问题已修复并有回归测试。配置与边界见 [第一阶段说明](docs/reference-bodies.md)。高度查询采用锚定祖先遍历，并非持久化高度索引（2026-12 GCK-18 起，分支账本通过 `chain.AncestorIndex` 使用持久化 canonical 高度索引）。

- [x] **消息 Router**（`network/router`）：由 Router 独占 Network Handler，将 `replication/sync` 改为路由消费者。
  - 验收：版本化路由；重复/未知路由拒绝；字节、并发、超时预算；注销和停机等待在途请求；现有同步集成测试通过。
- [x] **持久交易正文归档**（`storage/archive`）：与 mempool 及主链确认索引分离，保存已存主链、侧链重放所需正文。
  - 验收：规范编码及 ID 校验、幂等写入、容量与协议绑定；归档失败不得推进引用块提交；资源启动/关闭顺序明确。
- [x] **本地/远端正文补齐及请求服务**（`replication/materializer/local`、`replication/materializer/fetch`、`replication/body/remote`、`replication/body/server`）。
  - 验收：引用顺序、ID、正文承诺及预算校验；补齐前后区块 ID 和规范编码不变；缺正文不能作为空交易执行。
- [x] **引用块运行链路贯通**：接入协议适配、builder、commit/importer、存储读回、分支规划、策略历史视图及启动恢复。
  - 验收：清空交易池、断网重启后仍可重放全部已存分支；正文缺失或损坏明确失败；数据库事务内不联网补齐。
- [x] **锚定高度查询**：实现 `cap/query.HeightIndex`，增加按需 API 路由。
  - 验收：显式 anchor；主链变化不改变同一 anchor 查询结果；历史及侧链查询、缺失 anchor/高度均有测试。

## 第二阶段：合约框架与外部 VM

优先级 P1（智能合约目标下）；依赖真实 Runtime 契约和执行模型设计。引用体与合约是独立能力，合约框架可先使用完整正文协议验证。

- [x] **Runtime/Compiler 契约定稿**：与外部 VM 对齐 Artifact、RuntimeID、Host ABI、计量版本及错误语义；代码解析显式使用当前调用状态。
- [x] **代码与部署记录**（建议 `contract/code`）：内容寻址代码存于链状态；部署地址采用确定性协议规则。
  - 验收：产物身份校验；同区块部署后调用、分叉部署及重放一致；不依赖本地路径或时钟。
- [x] **Host 与事件回滚**（建议 `contract/host`）：合约状态命名空间、确定性上下文、有界事件缓冲。
  - 验收：嵌套 checkpoint/revert 同时覆盖状态与事件；内层成功仍可被外层回滚；资源限制明确。
- [x] **部署/调用编排**（建议 `contract/processor`）：caller 认证、代码解析、Runtime 选择、执行结果与回执。
  - 验收：Success/Revert/OutOfGas 与本地故障区分；未配置 Runtime 拒绝合约交易；故障不得部分提交。
- [x] **Gas 及费用策略**：明确 intrinsic gas、执行预算、费用预留/结算/退款、nonce 和失败收费规则。
  - 验收：溢出及上限校验；不重复计费；确定性失败和本地故障采用不同回滚边界。
- [x] **真实外部 VM 插件接入**：在最终节点程序注册外部模块，不注册生产占位 VM。
  - 2026-12-13 分片 05：`contract`（插件 `contract/vm`）接入 lengzhao/vm v0.1.0（wazero、确定性策略、Gas），代码/部署/状态存链状态，`cmd/gochainkit` 已注册；真实部署、调用、Revert、OutOfGas、重开与重放一致性测试通过，见 [Go 合约运行时](docs/contract-vm.md)。
  - 2026-12-14 分片 06：`model/account` 支持部署/调用交易（依赖注入 `contract/vm` 与 `storage/journal`），费用预留/结算/退款、区块 Gas 上限、每笔交易 checkpoint 回滚状态与事件、回执；同块部署调用、失败、Gas 耗尽、嵌套回滚、重开重放与节点级 API 测试通过，规则见 [Go 合约运行时](docs/contract-vm.md#合约交易modelaccount)。
  - 验收：真实部署、调用、Revert、OutOfGas、重开重放及确定性测试通过；完成前不宣称支持合约执行。

## 第三阶段：长期运行与运维

优先级 P1（长期部署目标下）；可独立于合约推进。

2026-12-12 收口结论（GCK-9）：本阶段各项已完成，部署、监控、备份恢复、升级迁移与故障处置步骤见 [生产部署手册](docs/production-deployment.md)，并由 `scripts/production-drill.sh` 实际演练。下列各项中的“遗留”“残余风险”是明确接受或留待按需扩展的限制，不阻塞单节点或小规模 PoA/PoW 部署；汇总见手册「已知限制与残余风险」。

- [x] **性能基线**：建立状态规模、链高度、分支数量、吞吐、延迟、磁盘增长及恢复耗时基准，据测量确定优化目标。
  - 2026-12-06 已有 `tests/bench`：出块（memory/bolt × 状态规模）与参考状态承诺基准，CI 冒烟运行。尚缺链高度、分支数量、磁盘增长与恢复耗时基准。
  - 2026-12-12 GCK-17：修复 branch 账本（pow、PoA）出块、导入和重启随链高线性退化。存储格式升到 4，增加 branchLinks 和 canonical 派生索引，导入只加载分叉点以上的记录；启动改为 O(块数) 轻量结构检查，加上对重组窗口和侧块的深度检查，全量检查由 `verify` 或 `fullBranchCheck` 执行；`migrate` 支持 2/3→4，恢复格式 3 快照时自动升级。前后对比见 [性能基线](docs/performance.md)。遗留的读块重复验签、高度查询与冷同步遍历已由 GCK-18 解决。
  - 2026-12-11 GCK-3：`tests/bench` 补齐链高度、分支数量、磁盘增长与重启恢复基准（`make bench`，CI 跑 `make bench-smoke`），结果见 [性能基线](docs/performance.md)。
  - 2026-12-12 GCK-18：存储格式升到 5，删除与其他桶重复的 branches 记录，改为按块 ID 引用组装；branch 每块逻辑增量下降 42–44%，与 linear 只差约 113 B/块的派生索引。`migrate` 支持 2/3/4→5，丢弃记录前逐条核对；格式 3/4 快照导入后升级。新增 `chain.AncestorIndex`，`api/height` 和 `chain/sync/v1` 冷启动改用 canonical 索引：查创世在 1k/10k 下约 44 µs，冷同步首页约 3.5 ms，与链高无关。新增 `core.TrustedDecoder`，读已落盘区块不再重验签名（导入、`fullBranchCheck`、`VerifyAll` 仍完整验签）。前后对比见 [性能基线](docs/performance.md)。遗留：composed 协议未实现受信解码；transactions 索引的交易字节仍与 blocks 重复（linear 和 branch 都是这样）。
- [x] **增量状态与状态承诺**：替代每块完整快照及全量状态根扫描的扩展瓶颈。
  - 状态树按块保存根并共享不可变节点，分支记录引用树根，不再内嵌完整状态；format 2→3 迁移会转换旧快照和分支记录。
  - `state-tree/v1` 增量承诺已版本化并绑定创世，内置配置和生成器已默认采用。
  - 验收：执行、侧链、重组与重开结果一致；新承诺算法如改变链规则，显式版本化并绑定创世。
- [x] **历史/侧链裁剪与归档策略**：明确保留窗口、最终性前提和正文可用性约束。
  - 验收：不破坏允许范围内的重组、查询与恢复；不能直接删除仍有引用的数据。
  - 2026-12-11 GCK-5：`KVStore.Prune` 与 `gochainkit-storage prune --config --retain N`（停机、手动）：只裁剪同时早于保留窗口和最终性指针的状态，清扫不可达状态树节点；完整侧链只在协议与策略都实现 `chain.SideBranchPruning` 时删除。GCK-12 的侧块淘汰在导入时删除死分支。结论：内置 PoW/PoA 选链不声明最终性，因此不裁剪历史状态，只回收被淘汰侧块的节点；规范交易/回执索引与正文归档始终保留，不能限制归档占用。见 [存储·手动状态裁剪](docs/storage.md#手动状态裁剪)。
- [x] **备份、恢复与迁移工具**：一致性备份、快照导入导出、版本检查、恢复校验及迁移失败处理。
  - 2026-12-11 GCK-6：`storage/admin`（仅 Unix socket，文件系统权限授权）提供在线一致性快照；`gochainkit-storage backup`/`import`（别名 `export`/`restore`）：校验和、格式与协议/创世/策略绑定、`VerifyAll` 全部通过后才以硬链接发布，从不覆盖。
  - 2026-12-12 GCK-17/18：`migrate` 支持格式 2/3/4→5（校验后替换、保留 `.bak`，失败时原文件不动），格式 3/4 快照导入时自动升级；GCK-9 起 `verify` 输出链头 ID 与高度，便于切换前核对。
  - 2026-12-12 GCK-9：演练脚本跑通在线备份 → 导入 → 审计 → 切换启动、格式 4 → 5 迁移。遗留：快照不含密钥、配置与外部正文归档；无来源认证；恢复审计耗时随账本规模增长。
- [x] **观测能力**：链头/同步差距、peer、交易池、出块、重组、存储错误及资源使用指标；健康/就绪状态与告警接线。
  - 2026-12-06 已有 `api/http/ops`：`/healthz`、`/readyz`（链头可读、可选 minPeers）、`/metrics`（进程、链头可读、交易池、peer）。尚缺链高度/同步差距、出块/重组计数、存储错误与 HTTP 请求指标（需 core 外事件钩子）及告警接线。
  - 2026-12-11 GCK-2：`cap/observe` 事件钩子（core 外、可选依赖）+ `api/metrics` 登记表，新增链头高度、同步差距（同步响应带可选对端高度）、出块/导入/被拒块、重组次数与深度、存储读/提交错误、交易池拒绝、HTTP 请求计数与耗时；single、pow presets 已接线；告警示例 `deploy/prometheus/gochainkit-alerts.yaml`。尚缺磁盘/文件句柄等资源指标、其余 presets 接线、共识专属指标（如 PoA 漏块）与 Alertmanager 路由示例。
  - 2026-12-11 GCK-16 收尾：全部内置预设、devnet 模板与 authority-init 生成配置接入 `api-ops` + `api/metrics`（表驱动集成测试逐一装配并抓取）；资源指标（bbolt 文件大小、所在文件系统可用/总空间 linux+darwin、文件描述符 linux）；共识指标经 `cap/observe` 可选扩展（PoA 本节点 slot 签名/漏块/连续漏块，PoW 链头难度）；新增磁盘、数据库增长、句柄、PoA 漏块、PoW 难度骤降告警；Alertmanager 按 severity 路由示例；`make rules` 与 CI `alert-rules` 用固定版本 promtool/amtool 校验。已知限制见 [运维探针与指标](docs/operations.md#已知限制)（其他平台省略资源指标、停机期间 slot 不判定、`/metrics` 鉴权依赖独立管理入口）。
- [x] **独立管理入口**：生产启停、peer 断开/封禁等能力；明确鉴权、权限和审计，不与公共查询默认混用。
  - 2026-12-06 已具备底层原语：Network Handler 携带认证发送方、`Network.Disconnect`、Router 按 peer 限流与 `Broadcast`。
  - 2026-12-11 GCK-7：`api/http/admin` 默认关闭，只监听回环 IP，Bearer 令牌（`tokenEnv`）鉴权，JSON 行审计（64 MiB 上限）；`GET /v1/admin/node`、peer 断开、持久封禁/解封（`network/libp2p.banFile`，出入站拦截，重启加载）；`api/http/ops` 只能挂在管理入口，公共 `/v1/node` 不再返回地址和 peer。结论：启停交给进程管理器（systemd 等），不提供远程启停；单一共享令牌，不分权限；审计满后拒绝管理访问，需要轮转（见手册）。
- [x] **自动化验证**：持续集成接入单元/集成测试、race、vet；增加长期运行、资源耗尽、网络分区和异常退出验证。
  - 2026-12-06 CI 已接入（`.github/workflows/ci.yml`，本地 `make ci`）：gofmt、build、vet、race 全量测试、基准冒烟。2026-12-11 增加告警规则与 Alertmanager 配置校验（`make rules`，CI 用固定版本官方镜像）。
  - 2026-12-11 GCK-8：CI 中加入分区重连与分页追赶、进程被杀后重启、Bolt 写入中途被杀、`EFBIG` 写入失败恢复、交易池与路由洪泛测试；周期性存储/节点 soak 与 tmpfs 上的真实 `ENOSPC` 测试手动执行，见 [故障验证](docs/testing/fault-validation.md)。遗留：soak 不在 CI 中；未做硬件掉电测试。
- [x] **生产部署手册与演练**（GCK-9）：[生产部署手册](docs/production-deployment.md) 覆盖配置与安全默认值、密钥、启动检查、监控、备份恢复、裁剪、升级迁移、故障处置与残余风险；`scripts/production-drill.sh` 按手册在临时目录完成部署与恢复演练。

- [x] **安全审查遗留项**（见 [生产就绪度与安全审查](docs/security-review.md)，2026-12-11）：H-1～H-5、M-1～M-4、L-2、L-5 已修复，L-1 已解决，其余低危项接受风险。
  - 2026-12-11 H-5 已修复：`core.AdmissionChecker`/`cap/model.Admitter` 链头预检，`mempool/memory` 可选 `ledger` 依赖、Deferred 上限与 TTL、池满只淘汰 Deferred、按发送方限额与 nonce 窗口，HTTP 与同步共用。
  - 2026-12-11 GCK-14：同步只转发可执行条目（`core.ExecutableMempool`），`/metrics` 只读计数（`core.MempoolInspector`，L-2 一并修复），链头重检按 `recheckBudget` 分批，EVM 预检补固有 gas。费率淘汰/替换归入下方“持久交易池与替换策略”。
  - 2026-12-11 M-2 已修复（GCK-11）：UTXO 所有者索引进入共识状态，按地址查询只扫描该所有者的前缀。协议版本变为 `3/owner-index`，创世与状态承诺随之改变，旧 UTXO 链需要新链或协调迁移，没有自动工具。
  - 2026-12-12 M-3 已修复（GCK-12）：账本侧链准入 `sideBranches`（最大分叉深度 64、PoW 最小工作量 25%、侧块上限 1024，满了以后淘汰死分支，需要 SideBranchPruning 承诺），导入器执行前预检，按 peer 配额 256 个/分钟。遗留：不作承诺的自定义协议满了以后只拒绝；被淘汰侧块的状态节点要等手动 prune 回收。
  - 2026-12-11 M-4 已修复（GCK-13）：签名器每个 slot 最多签一次。遗留：记录只在内存中，同一 slot 内重启或同一密钥多实例仍可能双签；验证规则不拒绝双签。
  - 低危：L-1 已由 GCK-7 解决（公共 `/v1/node` 只返回协议身份）；L-3 的高度查询已由 GCK-18 改用持久化高度索引，PoW 调难回溯有界、接受风险；L-4、L-6、L-7、L-8 接受风险，见 [安全审查](docs/security-review.md)。

## 按需扩展：确定目标后排期

以下项目不作为通用框架完成的必选条件。

- [ ] **动态验证者**：基于明确父状态/祖先输入的成员变更、epoch 切换和重组恢复。
- [ ] **BFT 最终性**：投票、法定人数、证书、锁定及抗双签规则；不能用单签 PoA 替代。
- [ ] **GOVM 协议与模型**：专属格式、地址、nonce/gas 及业务规则；复用正文、费用和合约能力。
- [ ] **查询索引与订阅**：地址交易历史、合约事件索引、WebSocket/SSE；重组时有撤销/重放语义。
- [ ] **钱包扩展**：账户模型签名适配、密钥元数据/列表、按需导入导出及其他协议适配；基础 UTXO 钱包已完成。
- [ ] **持久交易池与替换策略**：明确重启恢复、nonce/费用排序、按费率淘汰、冲突替换（RBF）语义；不与正文归档合并。状态化准入、配额与 Deferred 过期已由 H-5 修复提供。
- [ ] **其他签名套件/数据库后端**：有实际需求时通过既有能力接口增加，避免仅为目录完整而实现。
- [ ] **轻客户端与状态证明**：先确定状态承诺及证明验证规则，再提供同步/查询能力。
- [ ] **分片与跨链**：外链头来源、证明验证、防重放及结算；字段存在不算功能实现。
- [ ] **对象模型与并行执行**：真实模型消费者、读写集验证、冲突处理及与规定串行顺序等价的结果。

## 执行与完成标准

1. 每批先确认具体消费者、依赖、链规则和失败语义，再确定插件边界。
2. 先完成确定性串行路径与故障处理，再考虑并行及性能优化。
3. 相关测试和真实插件图验证通过后再勾选；仅有接口、文档或测试替身不算完成。
4. 完成能力时同步更新本文、`docs/capabilities.md` 和运行说明；历史计划保留原日期及上下文。
5. 不以增加接口数量为目标；已有能力优先复用，外部 VM、工具链和 ABI 工具按职责独立维护。

## 参考

- [能力分层与当前状态](docs/capabilities.md)
- [GOVM 能力组合设计](docs/plans/2026-10-20-govm-cap-design.md)
- [基础插件实施说明](docs/govm-foundation.md)
- [存储及恢复边界](docs/storage.md)
- [网络同步边界](docs/network-consensus.md)
