# 运维探针与指标

插件 `api/ops` 为 `api/http` 贡献三条只读路由。它不含链内容、不接受写入，仅返回固定字符串和数值；生产中应把监听地址限定在可信网络或置于鉴权代理之后（独立管理入口仍属待办）。

| 路由 | 含义 |
| --- | --- |
| `GET /healthz` | 存活：进程在响应 HTTP，不访问任何依赖。 |
| `GET /readyz` | 就绪：已提交链头在 `probeTimeout` 内可读；若配置 `minPeers`，还要求 peer 数达标。失败返回 503 和固定原因，不回显依赖错误文本。 |
| `GET /metrics` | Prometheus 文本格式（0.0.4）。 |

## 装配

```yaml
metrics:
  use: observe/metrics                      # 进程内共享指标登记表，无第三方依赖
ledger:
  use: storage/kv
  deps: {protocol: protocol, backend: backend, observer: metrics}
pool:
  use: mempool/memory
  deps: {protocol: protocol, ledger: ledger, observer: metrics}
host:                                       # consensus/single 经 host 提交
  use: node/coordinator
  deps: {..., observer: metrics}
importer:                                   # PoW/PoA 经 importer 提交
  use: importer/branch
  deps: {..., observer: metrics}
replication:
  use: sync/chain
  deps: {..., observer: metrics}
api-ops:
  use: api/ops
  config: {probeTimeout: 2s, minPeers: 0}   # 均可省略
  deps: {ledger: ledger, pool: pool, network: network, height: protocol, metrics: metrics}
api:
  use: api/http
  deps: {query: api-query, modules: [api-ops], observer: metrics}
```

`presets/single.yaml` 与 `presets/pow.yaml` 已完整接线。所有 `observer`、`metrics`、`height`、`pool`、`network` 依赖都是可选的：缺省时组件持有 nil 接口，每个事件点只多一次 nil 判断，相应指标省略而不是输出 0。`ledger` 必须与 `api-query` 使用同一账本，否则启动失败；`height` 必须与账本协议兼容，且账本须能按 ID 读区块。

## 观测钩子

钩子契约在 `cap/observe`（只写的小接口，标签取值为固定常量），实现为 `runtime/metrics.Registry`（原子计数、有界标签表），由插件 `observe/metrics` 注册。core 未改动，也不依赖 Prometheus 客户端库。

| 事件来源 | 接口 | 发出位置 |
| --- | --- | --- |
| 本地出块 | `ChainObserver.BlockCommitted(produced)` | `node/coordinator` 提交成功后；`importer/branch` 收到调用方提供的执行结果（PoW/PoA 本地出块）并存储后 |
| 导入 | `BlockCommitted(imported)`、`Reorg(depth)`、`BlockRejected(reason)` | `importer/branch`：未携带执行结果的区块（同步收到的对端区块）存储后计导入；`BranchChange.Detached` 非空计一次重组；失败按原因粗分，本地服务故障与取消不计 |
| 存储 | `StorageObserver.StorageError(op)` | `storage/kv` 有观测者时包装数据库句柄；不计未找到、回调自身返回的错误（冲突、已提交等）、关闭与取消 |
| 交易池 | `MempoolObserver.MempoolRejected(reason)` | `mempool/memory.Add`：`ErrFull` 计 `full`，`ErrInvalidTransaction` 计 `invalid`；重复提交被静默接受，不计 |
| 同步 | `SyncObserver.SyncStatus(local, best, known)` | `sync/chain` 每轮结束后；同步响应新增可选 `Height` 字段（对端规范链高度），旧版本节点不带该字段时不参与计算 |
| HTTP | `HTTPObserver.HTTPRequest(route, method, status, elapsed)` | `api/http`：外层包装 `runtime/http` 有界处理器，记录最终状态码（含 429/503 与响应超限）；路由取 ServeMux 匹配的模板 |

## 指标

基础（抓取时读取依赖）：`gochainkit_up`、`gochainkit_start_time_seconds`、`gochainkit_ledger_head_readable`、`gochainkit_ready`、`gochainkit_mempool_transactions`、`gochainkit_mempool_deferred_transactions` 与 `gochainkit_mempool_bytes`（交易池实现 `core.MempoolInspector` 时）、`gochainkit_network_peers`（需 network）、`gochainkit_go_goroutines`、`gochainkit_go_heap_alloc_bytes`、`gochainkit_go_gc_cycles_total`、`gochainkit_scrape_duration_seconds`。

链高度（需 `height`，协议实现 `BlockHeight`：protocol/kv、protocol/powkv、composed）：

| 名称 | 类型 | 标签 | 说明 |
| --- | --- | --- | --- |
| `gochainkit_chain_head_height` | gauge | — | 已提交链头高度；链头不可读时省略 |

事件指标（需 `metrics`）：

| 名称 | 类型 | 标签 | 说明 |
| --- | --- | --- | --- |
| `gochainkit_blocks_produced_total` | counter | — | 本节点构建并持久提交的区块 |
| `gochainkit_blocks_imported_total` | counter | — | 来自对端并持久存储的区块（含侧链块） |
| `gochainkit_blocks_rejected_total` | counter | `reason` = invalid / unknown_parent / duplicate / conflict | 导入被拒；duplicate 在同步重发时属正常 |
| `gochainkit_chain_reorgs_total` | counter | — | 至少分离一个区块的规范链切换 |
| `gochainkit_chain_reorg_depth` | histogram | `le` = 1,2,3,5,10,20,50,100 | 每次重组分离的区块数 |
| `gochainkit_storage_errors_total` | counter | `op` = read / commit | 后端读取、写入与提交失败 |
| `gochainkit_mempool_rejected_total` | counter | `reason` = full / invalid | 交易池准入拒绝（含 HTTP 提交与同步转发） |
| `gochainkit_sync_local_height` | gauge | — | 同步视角的本地规范高度（首轮同步后出现） |
| `gochainkit_sync_best_peer_height` | gauge | — | 当前已连接 peer 声明的最高高度；无 peer 报告时省略 |
| `gochainkit_sync_gap_blocks` | gauge | — | 上两者之差，最小为 0 |
| `gochainkit_http_requests_total` | counter | `route`、`method`、`status` | 每个已完成请求 |
| `gochainkit_http_request_duration_seconds` | histogram | `route`、`method`、`le` = 5ms…10s | 请求耗时 |

标签基数有界：`route` 是注册的路由模板（去掉方法前缀，如 `/v1/blocks/{id}`），未匹配归为 `unmatched`，不使用原始路径；`method` 归一到 GET/HEAD/POST/PUT/PATCH/DELETE/OPTIONS/other；`(route, method, status)` 组合超过 512 后新组合并入 `route="other"`。

注意：

- `produced` 与 `imported` 互斥。`node/coordinator` 只提交其共识引擎确定的区块，内置引擎中即本地提案；将来若有引擎经 host 提交对端区块，需要另行区分来源。
- 同步高度是对端未经认证的声明，只用于监控，不参与选链；恶意 peer 可抬高差距，告警时应结合其他节点核对。
- 计数器随进程重启归零，告警表达式使用 `increase`/`rate`。

## 告警规则

示例规则见 [deploy/prometheus/gochainkit-alerts.yaml](../deploy/prometheus/gochainkit-alerts.yaml)；集成测试会解析该文件，并校验其引用的指标均由完整接线的节点导出。阈值按秒级出块假设，需按链调整：

| 规则 | 条件 | 级别 |
| --- | --- | --- |
| GoChainKitTargetDown | 抓取目标 `up == 0` 持续 2m | critical |
| GoChainKitNotReady | `gochainkit_ready == 0` 持续 2m | critical |
| GoChainKitNoPeers | peer 数 < 1 持续 5m | warning |
| GoChainKitHeadStalled | 链头高度 10m 未增长，再持续 5m | critical |
| GoChainKitSyncLagging | 同步差距 > 20 持续 10m | warning |
| GoChainKitDeepReorg | 15m 内出现深度 > 5 的重组 | critical |
| GoChainKitFrequentReorgs | 1h 内重组 > 10 次 | warning |
| GoChainKitInvalidBlocks | 15m 内无效块 > 10 | warning |
| GoChainKitStorageErrors | 5m 内出现存储错误 | critical |
| GoChainKitMempoolSaturated | 交易池因满拒绝持续 10m | warning |
| GoChainKitHTTPServerErrors | 5xx 比例 > 5% 持续 10m | warning |
| GoChainKitHTTPLatencyHigh | 路由 p95 > 1s 持续 10m | warning |

在 Prometheus 配置的 `rule_files` 中引用该文件，抓取任务名取 `gochainkit`（或修改 `GoChainKitTargetDown` 的 `job` 选择器）；通知路由由 Alertmanager 负责。

## 尚未覆盖

磁盘占用、文件句柄等资源指标；其余 presets（pow-account、pow-utxo、native-*、devnet 模板等）的 `api-ops` 与观测接线；PoA 漏块等共识专属指标；Alertmanager 路由与通知渠道示例。
