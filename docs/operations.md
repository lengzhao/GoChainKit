# 运维探针与指标

插件 `api/http/ops` 为独立的 `api/http/admin` 管理入口贡献三条只读路由。管理入口默认关闭，启用后只监听指定的回环 IP，所有请求须携带 Bearer 令牌。公共 `api/http` 拒绝装配此插件。完整的生产配置、Prometheus 抓取示例和故障处置见 [生产部署手册](production-deployment.md)。

| 路由 | 含义 |
| --- | --- |
| `GET /healthz` | 存活：进程在响应 HTTP，不访问任何依赖。 |
| `GET /readyz` | 就绪：已提交链头在 `probeTimeout` 内可读；若配置 `minPeers`，还要求 peer 数达标。失败返回 503 和固定原因，不回显依赖错误文本。 |
| `GET /metrics` | Prometheus 文本格式（0.0.4）。 |

## 装配

```yaml
metrics:
  use: api/metrics                      # 进程内共享指标登记表，无第三方依赖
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
  use: replication/importer
  deps: {..., observer: metrics}
replication:
  use: replication/sync
  deps: {..., observer: metrics}
consensus:                                  # PoW：上报链头难度
  use: consensus/pow
  deps: {..., observer: metrics}
producer:                                   # PoA：上报本节点 slot 签名/漏块
  use: protocol/composed/poa/sealer
  deps: {rule: rule, signer: signer, observer: metrics}
api-ops:
  use: api/http/ops
  config: {probeTimeout: 2s, minPeers: 0}   # 均可省略
  deps: {ledger: ledger, pool: pool, network: network, height: protocol, metrics: metrics, storage: [backend]}
admin:
  use: api/http/admin
  config: {enabled: true, listen: '127.0.0.1:9190', tokenEnv: GOCHAINKIT_ADMIN_TOKEN, auditFile: data/admin-audit.log}
  deps: {query: api-query, network: network, modules: [api-ops], observer: metrics}
# 在 node/default 的 resources 和 workers 中均加入 admin。
# 为 network/libp2p 设置 config.banFile: data/peer-bans.json 才能封禁。
# tokenEnv 指向一个事先设置的非空环境变量，建议使用至少 32 字节随机令牌；勿把令牌写入配置文件。
# 端口避开 9090（Prometheus 默认端口，通常与节点在同一主机）。
```

所有 `observer`、`metrics`、`height`、`pool`、`network`、`storage` 依赖都是可选的：缺省时组件持有 nil 接口，每个事件点只多一次 nil 判断，相应指标省略而不是输出 0。`ledger` 必须与 `api-query` 使用同一账本，否则启动失败；`height` 必须与账本协议兼容，且账本须能按 ID 读区块；`storage` 列出实现 `observe.DataFileProvider` 的后端（`storage/backend/bolt`），文件名（标签 `file`）在同一节点内不得重复。

### 内置配置覆盖

内置预设、devnet 模板和 authority 配置保留 `api/metrics` 与 `api/http/ops` 的定义，但没有装配 `api/http/admin`，因此默认没有探针和指标端点。需要时按上例添加管理服务；集成测试为每个配置启用管理服务后抓取指标，`scripts/production-drill.sh` 对 authority-init 生成的配置做同样的改动并实际抓取。

| 配置 | 协议 / 共识 | 链高度 | 出块来源 | 共识指标 | 存储文件 |
| --- | --- | --- | --- | --- | --- |
| `presets/single.yaml` | kv / single | ✓ | host | — | chain.db |
| `presets/pow.yaml` | powkv / pow | ✓ | importer | 难度（恒为 256） | chain.db |
| `presets/pow-account.yaml`、`pow-utxo.yaml` | composed-pow / pow | ✓ | importer | 难度 | chain.db |
| `presets/pow-reference.yaml` | composed-pow（引用正文）/ pow | ✓ | importer | 难度 | chain.db、archive.db |
| `presets/native-bitcoin.yaml`、`native-evm.yaml` | composed-pow / pow | ✓ | importer | 难度 | chain.db |
| `node/devnet/utxopow/template.yaml`（`gochainkit-devnet init` 生成） | composed-pow / pow | ✓ | importer | 难度 | chain.db |
| `gochainkit-authority-init` 生成的 `node.yaml` | composed / authority (PoA) | ✓ | importer | slot 签名 / 漏块 | chain.db |

内置协议（kv、powkv、composed）都实现 `BlockHeight`，因此所有链配置都有 `gochainkit_chain_head_height`；第三方协议未实现时省略该指标。PoW/PoA 配置中 `node/coordinator` 不提交区块，故未接 `observer`，出块计数来自 `replication/importer`。devnet 生成的公共 API 默认监听 `127.0.0.1:8080`。容器部署需要访问时须有意识地配置监听及网络隔离。

## 管理操作和审计

管理路由在装配时按能力挂载。提供 PeerControl 时注册断开连接路由，同时提供 Ban 和 Unban 时才注册封禁管理路由。

设置 `GOCHAINKIT_ADMIN_TOKEN` 后，使用 `Authorization: Bearer <令牌>` 访问管理监听。`GET /v1/admin/node` 返回协议、监听地址和 peer 列表；公共 `/v1/node` 不包含地址和 peer。`POST /v1/admin/peers/{peerID}/disconnect` 仅断开当前连接，`POST /v1/admin/peers/{peerID}/ban` 持久封禁并断开，`DELETE /v1/admin/peers/{peerID}/ban` 解封。封禁文件应位于私有、持久的目录，重启时加载；损坏或不可读时网络启动失败。封禁按经过认证的 libp2p peer ID 拦截出入站连接。未配置 `banFile` 时封禁操作失败。

审计文件以 JSON 行追加并逐行 fsync，记录时间、方法、目标和结果，不记录令牌。带令牌的请求按方法分两类（GCK-19 起）：

| 类别 | 方法 | 路由 | 审计 |
| --- | --- | --- | --- |
| 只读 `read` | GET、HEAD、OPTIONS | `/healthz`、`/readyz`、`/metrics`、`GET /v1/admin/node`，以及挂载模块的其他 GET 路由 | 不写审计文件，只在内存计数（`gochainkit_admin_requests_total{class="read"}`）；审计已满或不可写时照常服务 |
| 变更 `mutation` | 其他所有方法 | `POST /v1/admin/peers/{id}/disconnect`、`POST /v1/admin/peers/{id}/ban`、`DELETE /v1/admin/peers/{id}/ban`，以及挂载模块的任何非只读路由 | 执行前写入 `access` 行；内置 peer 操作另写 `requested` 与 `success`/`failure` 行。任一行写入失败即返回 503 且不执行（fail closed） |

按方法分类不需要维护路由表，新挂载模块的非只读路由默认进入审计；因此挂在管理入口上的模块只能在非只读方法上改变节点状态。未授权请求（401）最多每秒记录一次、不记录请求路径，并且只在审计文件低于上限 3/4 时写入，剩余 1/4 留给变更操作，失败的令牌尝试无法把文件写满、阻断变更操作。

容量与轮转（`auditMaxBytes` 默认 64 MiB，最小 4 KiB；`auditKeep` 默认 0）：

- 只读访问不再写审计，长期抓取与探针不会消耗容量。变更操作每次约 3 行、约 0.5 KiB，64 MiB 可容纳十万次以上操作。
- `auditKeep: 0`（默认）：写满后变更操作返回 503，只读端点不受影响，需运维轮转。审计文件以追加方式打开，可用 copytruncate 方式在线轮转；改名方式轮转后需重启服务以打开新文件。
- `auditKeep: N`（1..1000）：变更记录写不下时，节点把 `auditFile` 改名为 `auditFile.1`（原有 `.1`…`.N-1` 依次后移，最旧的 `.N` 删除），新建文件后继续写入。磁盘占用上限约 `(N+1) × auditMaxBytes`。代价是最旧的记录会被自动删除；需要完整留存时，保持 `auditKeep: 0` 并在外部归档，或在删除前把轮转出的文件收集到外部日志系统。未授权记录不会触发轮转。
- 监控：`gochainkit_admin_audit_file_bytes` 报告当前审计文件大小，`gochainkit_admin_requests_total{status="audit_unavailable"}` 计数因审计被拒绝的变更（告警 `GoChainKitAdminAuditNearlyFull`、`GoChainKitAdminAuditUnavailable`）。

保护审计文件和封禁文件的目录与备份。管理服务是明文 HTTP，因此仅允许回环 IP；远程访问应通过受保护的隧道。`/healthz`、`/readyz` 和 `/metrics` 同样需要令牌。

## 观测钩子

钩子契约在 `cap/observe`（只写的小接口，标签取值为固定常量），实现为 `api/metrics.Registry`（原子计数、有界标签表），由插件 `api/metrics` 注册。core 未改动，也不依赖 Prometheus 客户端库。

| 事件来源 | 接口 | 发出位置 |
| --- | --- | --- |
| 本地出块 | `ChainObserver.BlockCommitted(produced)` | `node/coordinator` 提交成功后；`replication/importer` 收到调用方提供的执行结果（PoW/PoA 本地出块）并存储后 |
| 导入 | `BlockCommitted(imported)`、`Reorg(depth)`、`BlockRejected(reason)` | `replication/importer`：未携带执行结果的区块（同步收到的对端区块）存储后计导入；`BranchChange.Detached` 非空计一次重组；失败按原因粗分，本地服务故障与取消不计 |
| 存储 | `StorageObserver.StorageError(op)` | `storage/kv` 有观测者时包装数据库句柄；不计未找到、回调自身返回的错误（冲突、已提交等）、关闭与取消 |
| 交易池 | `MempoolObserver.MempoolRejected(reason)` | `mempool/memory.Add`：`ErrFull` 计 `full`，`ErrInvalidTransaction` 计 `invalid`；重复提交被静默接受，不计 |
| 同步 | `SyncObserver.SyncStatus(local, best, known)` | `replication/sync` 每轮结束后；同步响应新增可选 `Height` 字段（对端规范链高度），旧版本节点不带该字段时不参与计算 |
| HTTP | `HTTPObserver.HTTPRequest(route, method, status, elapsed)` | `api/http`：外层包装 `api/transport` 有界处理器，记录最终状态码（含 429/503 与响应超限）；路由取 ServeMux 匹配的模板 |
| PoA（可选扩展） | `AuthorityObserver.AuthoritySlot(signed)` | `protocol/composed/poa/sealer`：签名成功时报 signed；`Ready` 首次看到更晚的 slot 时，若上一个被观察的 slot 轮到本节点且未签名，报 missed |
| PoW（可选扩展） | `WorkObserver.WorkDifficulty(expectedHashes)` | `consensus/pow`：每个轮询周期链头变化时读取链头区块的 `Work`（创世无工作量，不报） |
| 管理入口（可选扩展） | `AdminObserver.AdminRequest(class, status)`、`AdminAuditBytes(size)` | `api/http/admin`：`observer` 依赖实现该接口时（`api/metrics` 实现），每个请求结束后按类别与结果计数；审计文件打开、写入或轮转后报告大小 |
| 存储文件（可选扩展） | `DataFileProvider.DataFiles()` | `storage/backend/bolt` 报告数据库文件；`api/http/ops` 抓取时读取文件大小与所在文件系统空间 |

共识扩展接口在 `cap/observe` 中定义，由共识组件以自己的可选 `observer` 依赖接收；`api/metrics` 只实现接口，不引用任何共识包，共识包也不引用 metrics。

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
| `gochainkit_blocks_rejected_total` | counter | `reason` = invalid / unknown_parent / duplicate / conflict / fork_depth / weak_branch / side_limit / peer_quota | 导入被拒；duplicate 在同步重发时属正常；后四种是侧链准入拒绝（见 storage.md「侧链准入」），持续出现 side_limit 说明侧块容量已满 |
| `gochainkit_chain_reorgs_total` | counter | — | 至少分离一个区块的规范链切换 |
| `gochainkit_chain_reorg_depth` | histogram | `le` = 1,2,3,5,10,20,50,100 | 每次重组分离的区块数 |
| `gochainkit_storage_errors_total` | counter | `op` = read / commit | 后端读取、写入与提交失败 |
| `gochainkit_mempool_rejected_total` | counter | `reason` = full / invalid | 交易池准入拒绝（含 HTTP 提交与同步转发） |
| `gochainkit_sync_local_height` | gauge | — | 同步视角的本地规范高度（首轮同步后出现） |
| `gochainkit_sync_best_peer_height` | gauge | — | 当前已连接 peer 声明的最高高度；无 peer 报告时省略 |
| `gochainkit_sync_gap_blocks` | gauge | — | 上两者之差，最小为 0 |
| `gochainkit_http_requests_total` | counter | `route`、`method`、`status` | 每个已完成请求 |
| `gochainkit_http_request_duration_seconds` | histogram | `route`、`method`、`le` = 5ms…10s | 请求耗时 |
| `gochainkit_admin_requests_total` | counter | `class` = read / mutation / unauthenticated；`status` = ok / denied / client_error / server_error / audit_unavailable | 管理入口请求（需 `api/http/admin` 的 `observer: metrics`；首次上报后出现，固定 15 个序列）。`audit_unavailable` 表示变更因审计已满或不可写被拒绝 |
| `gochainkit_admin_audit_file_bytes` | gauge | — | 当前审计文件大小（管理入口启动后出现） |

资源（抓取时读取；需 `storage` 依赖或对应平台）：

| 名称 | 类型 | 标签 | 平台 | 说明 |
| --- | --- | --- | --- | --- |
| `gochainkit_storage_file_size_bytes` | gauge | `file` | 全部 | 存储文件大小；文件尚未创建时省略 |
| `gochainkit_storage_filesystem_avail_bytes` | gauge | `file` | linux、darwin | 存储文件所在文件系统中非特权进程可用字节（`statfs` 的 `Bavail`） |
| `gochainkit_storage_filesystem_size_bytes` | gauge | `file` | linux、darwin | 该文件系统总字节 |
| `gochainkit_process_open_fds` | gauge | — | linux | 打开的文件描述符数（`/proc/self/fd`） |
| `gochainkit_process_max_fds` | gauge | — | linux | `RLIMIT_NOFILE` 软限制 |

平台相关实现在 `node/resource`（build tag：`statfs_unix.go` 为 `linux || darwin`，`fds_linux.go` 为 `linux`），其他平台对应指标省略。bbolt 文件只增不缩（释放的页在文件内复用），文件大小反映历史峰值。

共识（首次上报后才出现；其他共识的节点不输出）：

| 名称 | 类型 | 说明 |
| --- | --- | --- |
| `gochainkit_poa_slots_signed_total` | counter | 轮到本节点签名者、且已签名的 slot 数 |
| `gochainkit_poa_slots_missed_total` | counter | 轮到本节点签名者、slot 结束仍未签名的数量 |
| `gochainkit_poa_consecutive_missed_slots` | gauge | 自上次签名以来连续漏掉的本节点 slot 数 |
| `gochainkit_pow_difficulty` | gauge | 已提交链头的工作量，即封装该块的期望哈希次数；powkv 为常量 256 |

PoA 判定说明：

- 以 slot 为单位：每个 slot 只判一次。GCK-13 规定同一 slot 最多签一次，因此同一 slot 内发生重组后 `Ready` 拒绝再签，这不算漏块；签名后区块因冲突未能导入仍记为已签名。
- 只判定被 `Ready` 观察到的 slot：进程停止、或一次轮询跨过整个 slot 时，期间的 slot 不判定（计数偏乐观）；共识轮询间隔应明显小于 `slotSeconds`。
- 只有配置了 `producer`（本地签名者）的节点输出这些指标；多成员时只统计轮到本节点的 slot。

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
| GoChainKitDiskSpaceLow | 存储所在文件系统可用 < 10% 持续 10m | warning |
| GoChainKitDiskSpaceCritical | 可用 < 5% 持续 5m | critical |
| GoChainKitDiskFillingUp | 按 6h 趋势预测 24h 内写满，持续 30m | warning |
| GoChainKitDatabaseGrowthFast | 存储文件 1h 内增长 > 1GiB | warning |
| GoChainKitFileDescriptorsHigh | 文件描述符 > 软限制 80% 持续 10m（linux） | warning |
| GoChainKitAdminAuditUnavailable | 15m 内有变更操作因审计已满或不可写被拒绝 | critical |
| GoChainKitAdminAuditNearlyFull | 审计文件 > 64 MiB 的 80% 持续 10m（改了 `auditMaxBytes` 时同步调整阈值） | warning |
| GoChainKitPoAMissedSlots | 连续漏掉本节点 slot ≥ 3，持续 1m | critical |
| GoChainKitPoAMissRateHigh | 1h 内本节点 slot 漏块率 > 20%，持续 15m | warning |
| GoChainKitPoWDifficultyDrop | 难度低于 6h 内最大值的一半，持续 15m | warning |

在 Prometheus 配置的 `rule_files` 中引用该文件，抓取任务名取 `gochainkit`（或修改 `GoChainKitTargetDown` 的 `job` 选择器）。

### Alertmanager 路由

[deploy/prometheus/alertmanager.example.yaml](../deploy/prometheus/alertmanager.example.yaml) 按 `severity` 路由：`critical` 发往 `oncall-pager`（10s 分组等待，1h 重复），`warning` 发往 `team-chat`（12h 重复），其余落到 `default`；按 `alertname`、`instance` 分组；同一实例存在 critical 告警时抑制其 warning（例如 DiskSpaceCritical 抑制 DiskSpaceLow）。示例接收端是本地 webhook 地址，部署时替换为实际的 PagerDuty/Slack/邮件等配置。

### 校验

- `make rules`：本地有 `promtool`（Prometheus v3.16.0）时执行 `promtool check rules`，有 `amtool`（Alertmanager v0.35.1）时执行 `amtool check-config`；缺少工具时打印获取方式并跳过，不报错。`make ci` 包含该目标。也可用固定版本镜像：`make rules PROMTOOL="docker run --rm -v $PWD:/w -w /w --entrypoint promtool prom/prometheus:v3.16.0"`（`AMTOOL` 同理，镜像 `prom/alertmanager:v0.35.1`）。
- CI 的 `alert-rules` 任务用上述固定版本的官方镜像执行同一目标，规则或路由配置不合法时失败。
- 集成测试另外校验规则引用的每个 `gochainkit_*` 指标至少由一个内置配置导出（平台不支持的资源指标除外）。

## 已知限制

- 文件描述符指标仅 linux；文件系统空间仅 linux、darwin；其他平台省略。
- PoA 漏块只统计进程运行期间被观察到的 slot，不覆盖停机期间；跨进程重启的“每 slot 只签一次”保护不在本次范围内（见 GCK-13）。
- PoW 难度为链头区块的工作量，不是下一块的目标；需要目标值时按 `protocol/composed/pow` 的 compact bits 自行换算。
- `/metrics` 仅在显式启用管理入口并配置 `api/http/ops` 后可用，抓取请求须携带令牌。
