# 生产部署手册

本手册说明单个 GoChainKit 节点从配置、启动、监控到备份恢复、升级和故障处置的操作步骤。所有命令都已在 [scripts/production-drill.sh](../scripts/production-drill.sh) 中按顺序实际执行，见文末「演练」。字段名、默认值和端点以源码为准；更详细的语义见 [运维探针与指标](operations.md)、[持久化存储](storage.md)、[外部 API](api.md) 和 [网络与共识](network-consensus.md)。

适用范围：节点用户自己运行的链（PoA 或 PoW），使用 Bolt 账本。GoChainKit 是框架，不是现成的公链客户端：链规则、成员和创世由部署方决定。合约执行、BFT 最终性、动态验证者、持久交易池都还没有实现（见 [TODO](../TODO.md)），需要这些能力的链不应按本手册上线。

## 1. 前置条件

- Go 1.26.1（与 `go.mod` 一致），用 `go build` 构建 `gochainkit`、`gochainkit-storage`，按需构建 `gochainkit-authority-init`、`gochainkit-wallet`。
- Linux 或 macOS。`storage/admin` 需要 Unix socket，快照导入需要同目录硬链接；文件描述符指标只在 Linux 上输出，文件系统空间指标在 Linux 和 macOS 上输出。
- 专用的系统用户和私有数据目录（0700）。数据库、密钥目录、审计文件、封禁文件、admin socket 都放在这个用户名下，不与其他用户共享。
- 磁盘：数据库所在文件系统至少留出与数据库同等大小的空闲空间（`migrate` 会完整复制一份，快照导出和导入也各需要一份）。
- 时钟同步（NTP）。PoA 按 slot 出块，并拒绝时间戳超前本机 `futureDrift` 秒的块。
- 同一主机上的 Prometheus（或带认证隧道的采集端），因为管理入口只监听回环地址。
- 一个可靠的地方存放密钥口令、管理令牌、快照和密钥目录的备份。

## 2. 配置

### 2.1 生成起点

两种方式，任选其一：

- PoA：`GOCHAINKIT_KEYSTORE_PASSWORD=... gochainkit-authority-init --directory /srv/gck/node`。目录必须不存在，生成 `node.yaml`、加密密钥目录 `keys/`（共识密钥 `consensus`，P2P 身份 `p2p` 在首次启动时创建）。它生成的是单成员链，`slotSeconds: 2`；多成员链需要所有节点使用相同的 `protocol`、`rule`、`members`、`choice`、`model` 配置（同一创世），每个节点保留自己的 `keys` 和 `signer`。多成员装配没有包含在演练中。
- 复制预设：`presets/` 下的 `pow*.yaml`、`native-*.yaml` 是开发配置（低难度、固定端口、相对路径 `data/...`）。复制后至少改为绝对路径、独立端口，并检查链参数。`presets/pow.yaml` 使用的 `protocol/powkv` 是 8 位固定难度的开发协议，没有封印预检（安全审查 L-8），不要用于有价值的链；生产应使用 `protocol/composed` 系列。

生成的配置默认不启用管理入口、`storage/admin` 和封禁。按 2.2 补齐后再启动。配置文件权限设为 0600，口令和令牌不写入配置。

### 2.2 生产覆盖

在生成的配置上替换或新增以下条目（演练脚本用同样的内容替换 `ledger`、`pool`、`network`、`node` 四个条目，并新增 `admin`、`backup-admin`；路径换成你的数据目录）：

```yaml
ledger:
  use: storage/kv
  config:
    fullBranchCheck: false            # 默认；启动只做有界深度检查，全量审计用 verify
    sideBranches: {maxForkDepth: 64, maxBlocks: 1024, minWorkPercent: 25}
  deps: {protocol: protocol, backend: backend, observer: metrics}
pool:
  use: mempool/memory
  config: {maxTransactions: 1000, maxBytes: 16777216, maxDeferred: 250, deferredTTL: 10m, maxPerSender: 64, nonceWindow: 64, recheckBudget: 256}
  deps: {protocol: protocol, ledger: ledger, observer: metrics}   # ledger 依赖开启状态化准入
network:
  use: network/libp2p
  config:
    listen: [/ip4/0.0.0.0/tcp/19001]   # 按需；演练用 /ip4/127.0.0.1/tcp/0
    seeds: []                          # 其他节点的完整 multiaddr（含 /p2p/<PeerID>）
    banFile: /srv/gck/node/peer-bans.json
    maxInboundPerPeer: 4
  deps: {protocol: protocol, identity: identity}
admin:
  use: api/http/admin
  config: {enabled: true, listen: '127.0.0.1:9190', tokenEnv: GOCHAINKIT_ADMIN_TOKEN, auditFile: /srv/gck/node/admin-audit.log}
  deps: {query: api-query, network: network, modules: [api-ops], observer: metrics}
backup-admin:
  use: storage/admin
  config: {socket: /srv/gck/node/run/admin.sock}
  deps: {ledger: ledger}
node:
  use: node/default
  config: {shutdownTimeout: 5s}
  deps:
    ledger: ledger
    host: host
    consensus: consensus
    resources: [network, router, api, admin, backup-admin]   # 保留原有资源，再加两项
    workers: [api, admin, backup-admin]
```

注意：

- `admin` 和 `backup-admin` 必须同时出现在 `node/default` 的 `resources` 和 `workers` 中。
- 管理端口不要用 9090，那是 Prometheus 的默认端口，而 Prometheus 通常就在同一台主机上。
- `run/` 目录须为 0700，socket 路径须为绝对路径；Unix socket 路径长度有限（macOS 约 104 字节，Linux 108 字节）。
- 公共 API（`api/http`）保持 `127.0.0.1`，需要对外服务时放在带限流和 TLS 的反向代理之后。`api/http/ops` 只能挂在管理入口上，挂到公共 API 会启动失败。

### 2.3 安全默认值清单

| 项目 | 位置 | 默认 | 生产建议 |
| --- | --- | --- | --- |
| 公共 API 监听 | `api/http.listen` | `127.0.0.1:8080`（authority-init 为 `127.0.0.1:0`） | 保持回环，经反向代理对外；`/v1/node` 只返回协议身份 |
| 公共 API 预算 | `api/http` | 请求 2 MiB+1 KiB，响应 8 MiB，并发 64，请求超时 10s | 按内存调小 `maxResponseBytes × maxConcurrent`（L-4） |
| 管理入口 | `api/http/admin.enabled` | `false` | 启用，仅回环 IP（非回环拒绝启动） |
| 管理令牌 | `api/http/admin.tokenEnv` | 无，启用时必填 | 指向非空环境变量，至少 32 字节随机值；不写入配置 |
| 审计 | `api/http/admin.auditFile` | 无，启用时必填 | 私有持久目录；只记录变更操作（断连、封禁、解封等非只读方法）和限速的未授权尝试，探针和抓取不写入 |
| 审计容量 | `api/http/admin.auditMaxBytes` / `auditKeep` | 64 MiB / 0（不轮转） | 写满后只拒绝变更操作（503），探针、指标、节点状态照常；需要无人值守时设 `auditKeep`（如 5），否则外部 copytruncate 轮转（见 §5） |
| 运维端点 | `api/http/ops`（挂在 `admin.modules`） | 不启用 | `/healthz`、`/readyz`、`/metrics` 都要令牌；`probeTimeout` 2s，`minPeers` 0（多节点网络建议设为 ≥1） |
| 封禁持久化 | `network/libp2p.banFile` | 空（封禁操作失败） | 私有持久目录；文件损坏时网络启动失败（fail closed） |
| 入站流 | `network/libp2p.maxInboundPerPeer` | 4（1..32，全局 32） | 默认 |
| 网络消息 | `network/libp2p.maxMessageBytes` / `timeout` | 4 MiB / 5s | 默认 |
| 在线备份 | `storage/admin.socket` | 不启用 | 启用；父目录 0700，socket 0600，只有 `GET /v1/snapshot` |
| 最大分叉深度 | `storage/kv.sideBranches.maxForkDepth` | 64 | 默认；应不大于 `prune --retain`；负数停用（不安全） |
| 侧块上限 | `sideBranches.maxBlocks` / `minWorkPercent` | 1024 / 25 | 默认 |
| 侧块按 peer 配额 | `replication/importer.peerSideBlocks` / `peerSideWindow` | 256 / `1m` | 默认 |
| 启动校验 | `storage/kv.fullBranchCheck` | `false` | 默认；停用 `maxForkDepth` 时改为 `true` |
| 状态节点缓存 | `storage/kv.nodeCacheBytes` | 64 MiB | 按内存调整，负数关闭 |
| 交易池 | `mempool/memory` | `maxDeferred` = maxTransactions/4，`deferredTTL` 10m（≤24h），`maxPerSender` 64，`nonceWindow` 64，`recheckBudget` 256 | 必须配置 `ledger` 依赖，否则退化为无状态准入（H-5 风险仍在） |
| 构块重试 | `builder/basic.maxSkips` | 32（≤4096） | 默认 |
| PoA 时钟 | `protocol/composed/poa/rules.futureDrift` | `max(15, 2×slotSeconds)` 秒 | 默认；保持 NTP |
| 停机超时 | `node/default.shutdownTimeout` | 生成配置为 5s | 默认 |

`maxTransactions` 和 `maxBytes` 没有默认值，生成的配置写的是 1000 和 16 MiB。`maxForkDepth`、`fullBranchCheck`、交易池参数都是本地策略，不属于链规则，修改它们不影响协议绑定。

## 3. 密钥与口令

- 口令只能通过环境变量提供：`keystore/secret/env` 读取 `GOCHAINKIT_KEYSTORE_PASSWORD`（变量名可在 `key-secret` 中更改）。管理令牌由 `api/http/admin.tokenEnv` 指定的变量提供，演练使用 `GOCHAINKIT_ADMIN_TOKEN`。
- 用 systemd `EnvironmentFile=`（0600，属主 root 或节点用户）或密钥管理系统注入这两个变量，不要写进配置、命令行参数或镜像。环境变量对同用户进程可见（安全审查 L-6）；需要 KMS 时可以另写一个 `SecretSource` 插件。
- 加密密钥目录（`keystore/encrypted-file`，scrypt + AES-256-GCM，目录 0700、文件 0600）包含共识密钥和 P2P 身份。目录和口令分开备份；丢失其中之一就无法恢复该身份。改变口令不会重新加密已有密钥。
- 不要在两台主机上同时运行同一个共识密钥：签名器只在进程内存中记录已签 slot（GCK-13），两个实例或同一 slot 内重启都可能双签。
- 详见 [密钥保存](key-management.md)。

## 4. 启动与健康检查

```sh
export GOCHAINKIT_KEYSTORE_PASSWORD=... GOCHAINKIT_ADMIN_TOKEN=...
gochainkit --config /srv/gck/node/production.yaml
```

启动时打印 `Listening: <multiaddr>/p2p/<PeerID>` 和 `API: http://...`；管理入口地址不打印，就是配置中的 `listen`。`SIGINT` 和 `SIGTERM` 都会正常停机（退出码 0），停机后 admin socket 被删除。建议用 systemd 管理，`Restart=on-failure`，`RestartSec` 不小于 PoA 的 `slotSeconds`。

健康检查（全部需要令牌，无令牌返回 401）：

```sh
H="Authorization: Bearer $GOCHAINKIT_ADMIN_TOKEN"
curl -fsS -H "$H" http://127.0.0.1:9190/healthz        # ok：进程在响应
curl -fsS -H "$H" http://127.0.0.1:9190/readyz         # ready：链头可读（且 peer 数 ≥ minPeers）；否则 503
curl -fsS -H "$H" http://127.0.0.1:9190/metrics | grep gochainkit_chain_head_height
curl -fsS -H "$H" http://127.0.0.1:9190/v1/admin/node  # 协议、监听地址、peer 列表
```

公共 API 上没有这些路径（404）。启动失败时进程以非零码退出并打印原因，常见原因见 §9.6。

## 5. 监控

Prometheus 抓取管理入口，令牌放在只有 Prometheus 用户可读的文件中：

```yaml
scrape_configs:
  - job_name: gochainkit            # 告警规则 GoChainKitTargetDown 按这个 job 名匹配
    scrape_interval: 15s
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/gochainkit-admin-token
    static_configs:
      - targets: ['127.0.0.1:9190']
rule_files: [/etc/prometheus/gochainkit-alerts.yaml]
alerting:
  alertmanagers:
    - static_configs: [{targets: ['127.0.0.1:9093']}]
```

- 告警规则：复制 [deploy/prometheus/gochainkit-alerts.yaml](../deploy/prometheus/gochainkit-alerts.yaml)（22 条：抓取失败、未就绪、无 peer、链头停滞、同步落后、深重组、无效块、存储错误、交易池饱和、HTTP 5xx 与延迟、磁盘空间与增长、文件描述符、管理审计不可用与将满、PoA 漏块、PoW 难度骤降）。阈值按秒级出块设定，按链调整。
- Alertmanager：参考 [deploy/prometheus/alertmanager.example.yaml](../deploy/prometheus/alertmanager.example.yaml)，按 `severity` 路由（critical 呼叫值班，warning 发到聊天），把示例 webhook 换成实际的接收端。
- 校验：`make rules`（有 promtool/amtool 时执行，CI 用固定版本镜像执行）。
- 审计文件容量（GCK-19 起）：只读请求（GET/HEAD/OPTIONS：`/healthz`、`/readyz`、`/metrics`、`/v1/admin/node`）不写审计，只计入 `gochainkit_admin_requests_total{class="read"}`，长期抓取不再消耗审计容量；审计写满或不可写时它们照常返回 200（演练验证过）。变更操作（断连、封禁、解封等其他方法）执行前写入并 fsync，写不进去就返回 503 且不执行，计入 `status="audit_unavailable"` 并触发 `GoChainKitAdminAuditUnavailable`。未授权尝试每秒最多一行，且只写到上限的 3/4，不能挤占变更操作的空间。
- 审计轮转：默认 `auditKeep: 0`，不自动删除任何记录，`GoChainKitAdminAuditNearlyFull` 告警后用 copytruncate 方式在线轮转（复制后截断，演练验证过节点继续写入；改名方式轮转需要重启节点）。设 `auditKeep: N` 后节点在写满时自行改名为 `.1`…`.N` 并删除最旧的一份，无需人工干预，但最旧记录会被删除：要求完整留存时，把轮转出的文件收集到外部归档。
- 指标与限制的完整列表见 [运维探针与指标](operations.md)。

## 6. 备份与恢复

### 6.1 在线备份

```sh
gochainkit-storage backup --socket /srv/gck/node/run/admin.sock --out /backup/gck/chain-$(date +%Y%m%dT%H%M).snap
```

- 节点继续运行；快照是单个只读事务中的一致视图，带 SHA-256 校验和，权限 0600，目标文件已存在时拒绝。
- 快照不含密钥目录、封禁文件、审计文件、配置和外部正文归档（`pow-reference` 的 `archive.db`），这些要另外备份。
- 备份持有长只读事务，期间 Bolt 文件扩容可能等待；在低负载时段进行，留足磁盘空间。
- 快照只校验完整性，不认证来源；存放和传输时自行保护。保留多代快照，并定期按 6.2 在临时目录恢复一次，确认可用。

### 6.2 恢复与切换

```sh
# 1. 导入到一个新路径（目标必须不存在）。只构建账本子图，不打开配置中的原库，可在节点运行时执行。
gochainkit-storage import --config /srv/gck/node/production.yaml --in /backup/gck/chain.snap --db /srv/gck/restore/chain.db
# 2. 复制一份配置，把 backend 的 path 改成恢复路径，全量审计并记下链头。
gochainkit-storage verify --config /srv/gck/restore/verify.yaml
#   ledger verified: every stored block re-derived and its state tree checked
#   head <区块ID十六进制> height <高度>        （线性账本没有 height）
# 3. 停止节点，保留原库，再换上恢复的库（或改配置中的 path）。
systemctl stop gochainkit
mv /srv/gck/node/chain.db /srv/gck/node/chain.db.pre-restore
mv /srv/gck/restore/chain.db /srv/gck/node/chain.db
# 4. 启动并检查：/readyz 就绪，链头高度不低于第 2 步的高度，GET /v1/blocks/<head> 能读到该块。
systemctl start gochainkit
```

- 导入会检查帧、排序、校验和、格式、协议/创世/选链策略绑定，并执行完整审计（完整验签），全部通过后才以硬链接发布。格式 3、4 的快照导入时自动升级到格式 5。
- 恢复的库停在快照时点。快照之后出的块，在多节点网络中由同步补回；单节点链上这些块就丢失了，恢复后从快照链头继续出块。
- 不再需要后删除 `chain.db.pre-restore`。

## 7. 裁剪

```sh
systemctl stop gochainkit
gochainkit-storage prune --config /srv/gck/node/production.yaml --retain 128
```

- 默认不自动裁剪。`--retain`（必填，≥1）是从规范链头向后保留的块数；只裁剪同时早于保留窗口和规范链最终性指针的状态。内置 PoW 和 PoA 的选链都不声明最终性，所以裁剪不删除历史状态，只清扫只被已淘汰侧块引用的状态树节点（被 `maxBlocks` 淘汰的侧块留下的节点靠它回收）。
- 裁剪后 `verify`（`VerifyAll`）需要全部历史状态，无法再完成全量审计：先备份、先 verify，再裁剪。
- `maxForkDepth` 应不大于 `--retain`。
- 裁剪持有写锁并扫描所有保留的状态树，在低负载时段停机执行。

## 8. 升级与迁移

### 8.1 二进制升级与存储格式

当前存储格式为 5。新版本打开格式 2、3、4 的库会拒绝启动（`storage format 2, 3 or 4 requires migration to format 5`），格式 1 不支持。步骤：

```sh
# 1. 在线备份（旧版本节点运行中）
gochainkit-storage backup --socket .../admin.sock --out /backup/gck/pre-upgrade.snap
# 2. 停机，另外复制一份数据库文件
systemctl stop gochainkit && cp -p chain.db /backup/gck/chain.db.pre-upgrade
# 3. 换新二进制后迁移（格式 2/3/4 → 5）。结果先写到 chain.db.migrating，成功后原文件改名为 chain.db.bak
gochainkit-storage migrate --db /srv/gck/node/chain.db
# 4. 全量审计，核对输出的链头与升级前一致
gochainkit-storage verify --config /srv/gck/node/production.yaml
# 5. 启动，按 §4 检查；确认运行正常后再删除 chain.db.bak
systemctl start gochainkit
```

- 迁移失败时原文件不动，`chain.db.migrating` 留作检查；重试前先移走它（存在 `.migrating` 或 `.bak` 时 `migrate` 拒绝执行）。
- 迁移需要与原库相当的额外磁盘空间。
- 回退：旧版本二进制打不开格式 5 的库，也不能导入格式 5 的快照。需要回退时，停机后用旧二进制和 `chain.db.bak`（或第 2 步的副本）。
- 也可以不迁移：用新版本 `import` 旧版本导出的格式 3/4 快照，导入时自动升级。

### 8.2 协议或链规则变更

存储格式迁移不改变链规则。协议版本变化会改变创世或状态承诺，旧库因协议/创世不匹配被拒绝，`migrate` 不处理这种情况。已知的例子：

- UTXO 模型 `3/owner-index`（GCK-11）：所有者索引进入共识状态，创世和状态承诺随之改变。旧 UTXO 链需要在新链身份下重新开始，或由所有节点协调一次迁移（重放），没有自动工具。
- 预设默认 `stateCommitment: state-tree/v1`：用旧预设生成的库需要重新生成，或在配置中显式写回 `stateCommitment: flat/v1`。

升级前对照版本说明确认是否有协议变化；有变化时按新链规划，或所有节点在同一高度协调切换。

## 9. 故障处置

### 9.1 节点落后或分叉超过 maxForkDepth

现象：`GoChainKitSyncLagging` 或 `GoChainKitHeadStalled`；`gochainkit_blocks_rejected_total{reason="fork_depth"}` 持续增长；链头与其他节点不同。

1. 核对 `/v1/admin/node` 的 peer 列表和 `gochainkit_network_peers`，确认网络连通、种子正确、本机没有被封禁。
2. 同步高度是对端未认证的声明；对比多个节点的 `/v1/chain/head` 再下结论。
3. 落后但没有 `fork_depth` 拒绝：通常是网络或性能问题，节点会自行追上。
4. 分叉点比链头低超过 `maxForkDepth`（默认 64）：节点不会自动重组。停机后，从处在正确链上的节点取一份快照，按 §6.2 恢复并切换；或者删除本地库（先备份），从创世重新同步。不要为此停用 `maxForkDepth`；确需临时调大时，不要超过已裁剪的保留窗口，并同时开启 `fullBranchCheck`，恢复后改回。

### 9.2 磁盘满

现象：`GoChainKitDiskSpaceLow/Critical`、`GoChainKitDiskFillingUp`，随后出现存储错误，节点可能报告提交结果未知（`ErrCommitUnknown`）并退出。

1. 释放空间或扩容（清理旧快照、`.bak`、日志），不要删除数据库目录中的文件。
2. 启动节点，启动校验会核对链头和最近窗口；再按 §4 检查。
3. 启动失败或怀疑损坏：停机执行 `gochainkit-storage verify`，不通过则按 §6.2 从快照恢复。
4. bbolt 文件只增不缩，释放的页在文件内复用。要回收文件空间，导出快照再导入到新文件后切换。

### 9.3 存储错误告警

现象：`GoChainKitStorageErrors`（`gochainkit_storage_errors_total{op="read"|"commit"}`）。

1. 查看节点日志和系统日志（I/O 错误、文件系统只读、磁盘满）。
2. 先处理底层问题（§9.2）。只读错误也可能是状态树节点损坏（`statetree.ErrCorrupt`）。
3. 停机执行 `verify`。通过就启动并继续观察；不通过就从最近一份通过审计的快照恢复。

### 9.4 PoA 漏块

现象：`GoChainKitPoAMissedSlots`（连续漏掉本节点 slot ≥3）或 `GoChainKitPoAMissRateHigh`。

1. 确认节点在运行且 `/readyz` 就绪；漏块指标只统计进程运行期间被观察到的 slot。
2. 检查时钟同步：时钟偏差会让其他节点拒绝本节点的块（超过 `futureDrift`），或让本节点错过 slot。
3. 检查口令变量和共识密钥：签名器每次签名时从 keystore 读取密钥，口令缺失或错误时无法签名。
4. 检查构块耗时和交易池（`GoChainKitMempoolSaturated`）、CPU/磁盘负载。
5. 不要在另一台主机上启动同一个共识密钥来"顶替"，也不要在同一 slot 内重启签名节点：两者都可能导致同 slot 双签。

### 9.5 peer 洪泛与封禁

现象：`gochainkit_blocks_rejected_total` 中 `peer_quota`、`invalid` 增长；`gochainkit_mempool_rejected_total` 增长；带宽或 CPU 异常。

```sh
curl -fsS -H "$H" http://127.0.0.1:9190/v1/admin/node                                  # 查看 peer
curl -fsS -X POST   -H "$H" http://127.0.0.1:9190/v1/admin/peers/<PeerID>/disconnect   # 只断开，可重连
curl -fsS -X POST   -H "$H" http://127.0.0.1:9190/v1/admin/peers/<PeerID>/ban          # 持久封禁并断开（需要 banFile）
curl -fsS -X DELETE -H "$H" http://127.0.0.1:9190/v1/admin/peers/<PeerID>/ban          # 解封
```

- 封禁按认证后的 PeerID 拦截出入站连接，写入 `banFile`，重启后仍有效（演练验证过）；每次操作都先写入审计，审计写不进去时操作返回 503 且不执行（`GET /v1/admin/node` 等只读查询不受影响）。
- 攻击者可以生成大量新 PeerID，封禁不能完全挡住；入站流按 peer 限制、侧块按 peer 配额、交易池按发送方限额是兜底。持续攻击时在防火墙层按 IP 限制。
- 公共 API 的洪泛（429 `capacity`、`GoChainKitHTTPServerErrors`）在反向代理层限流。

### 9.6 启动校验失败

节点启动时打印失败原因后退出。按原因处理：

| 原因 | 处理 |
| --- | --- |
| `requires migration to format 5` | 按 §8.1 迁移 |
| 协议、创世或选链策略不匹配 | 配置与库不属于同一条链：检查是否用错配置、改过链参数或升级引入了协议变化（§8.2） |
| 结构或绑定检查失败（链接、索引、状态根、承诺不符） | 停机执行 `verify` 确认；按 §6.2 从快照恢复 |
| 数据库被占用 | 另一个进程（旧节点、`verify`、`prune`）还持有 Bolt 锁，先停掉它 |
| admin socket 已存在 | 上次异常退出留下的 socket：确认旧进程已退出后手工删除 |
| 审计文件、封禁文件不可读或损坏 | 检查权限和内容；封禁文件是 PeerID 的 JSON 数组 |
| 管理入口配置错误 | `listen` 必须是回环 IP；`tokenEnv` 指向的变量必须非空；`auditFile` 必填；`auditMaxBytes` 为 0（默认）或 ≥ 4096；`auditKeep` 在 0..1000 |

启动只深度检查链头附近 `maxForkDepth` 个块和全部侧块，窗口以下的规范块只做结构检查。怀疑历史数据损坏时用 `verify`，或临时开启 `fullBranchCheck: true` 启动一次（启动时间随块数增长）。

### 9.7 快照恢复失败

`import` 失败时目标路径不会出现，临时文件被清理（进程崩溃时可能留下 `.gck-restore-*.db`，可删除）。

| 原因 | 处理 |
| --- | --- |
| 校验和不符、截断、帧错误 | 快照损坏：换一份快照；检查存放介质和传输过程 |
| 协议/创世/策略绑定不符 | `--config` 与快照不属于同一条链，换成原节点的配置 |
| 审计（VerifyAll）失败 | 快照内容不一致：换更早的一份，并检查源节点（§9.3） |
| 不支持的格式 | 只接受格式 3、4、5 的快照；格式 5 快照不能导入旧版本 |
| 目标已存在 | 换一个新路径，导入从不覆盖 |
| 不支持硬链接 | 换到支持硬链接的文件系统 |
| 引用正文链缺少归档 | 先恢复外部正文归档，再导入 |

## 10. 已知限制与残余风险

汇总自 [生产就绪度与安全审查](security-review.md) 和各功能文档：

- 交易池：Deferred 份额可被持续洪泛轮换，挤出诚实的 Deferred 交易；新密钥可绕过按发送方限额；可执行交易之间不按费率淘汰或替换（RBF、持久交易池未实现）；交易池不持久，重启后未确认交易需要客户端重播。
- 侧链：不作 `SideBranchPruning` 承诺的自定义协议在侧块满了以后只拒绝；被淘汰侧块的状态节点要等手动 `prune` 回收；同分换头只靠 peer 配额限流；分叉超过 `maxForkDepth` 后不会自动重组，需人工恢复。
- PoA：已签 slot 只记录在内存中，同一 slot 内重启或同一密钥多实例可能双签；验证规则不拒绝双签，没有双签证据和惩罚；没有 BFT 最终性，裁剪不会删除历史状态。
- 管理入口：明文 HTTP，只能回环访问，远程访问需要受保护的隧道；令牌是单一共享令牌，没有分权；审计写满（默认 64 MiB、不轮转）或不可写时拒绝所有变更操作，只读的探针、指标和节点状态不受影响；开启 `auditKeep` 后最旧的审计记录会被自动删除；只读访问不留审计记录，只有计数。
- 网络：大量伪造 PeerID 可以分摊占用入站槽位；同步高度是对端未认证的声明，只用于监控。
- 口令只能来自环境变量，没有强度校验（L-6）；钱包信任所连节点返回的币额和网络名（L-7）。
- HTTP 响应在内存中缓冲，总量约 `maxResponseBytes × maxConcurrent`（L-4）。
- 存储：启动不做全量检查，窗口以下的规范块被篡改时启动不一定发现，要靠 `verify` 或 `fullBranchCheck`；`ExportSnapshot`/`VerifyAll` 的耗时与内存随账本规模增长；快照没有来源认证；composed 协议没有受信解码，读块时仍完整验签；交易索引中的交易字节与区块重复存储。
- 进程崩溃、磁盘写满（tmpfs 上的 ENOSPC）和 Bolt 写入中途被杀已有测试（[故障验证](testing/fault-validation.md)），但没有做过硬件掉电测试。
- 开发协议 `protocol/powkv` 没有封印预检，devnet 容器内监听 0.0.0.0（L-8），二者只用于开发。

## 11. 演练

[scripts/production-drill.sh](../scripts/production-drill.sh) 在新的临时目录中按本手册执行一遍，需要 Go 和 curl：

```sh
scripts/production-drill.sh                     # 成功后删除临时目录
GCK_DRILL_KEEP=1 scripts/production-drill.sh    # 保留目录以便检查
# 可选：GCK_DRILL_DIR=<空目录>  GCK_DRILL_ADMIN_PORT=19190  GCK_DRILL_BLOCKS=5
```

步骤：构建二进制 → `authority-init` 生成单成员 PoA 配置 → 套用 §2.2 的覆盖 → 启动 → 校验无令牌返回 401、带令牌访问 `/healthz`、`/readyz`、`/metrics`，公共 API 上没有这些路径 → 20 次只读访问后审计文件大小不变且 `gochainkit_admin_requests_total{class="read"}` 计数 → 封禁一个 PeerID 并检查 `banFile` 与审计中的 ban 记录、截断审计文件后变更操作继续写入 → 把审计文件填到 64 MiB，确认 `/healthz`、`/readyz`、`/metrics`、`/v1/admin/node` 仍返回 200、解封返回 503 且封禁仍在，再截断恢复 → 出块后在线 `backup` → 停机，`verify` 原库 → `import` 到新路径并 `verify`，取得快照链头 → 切换到恢复的库并启动，检查链头高度不低于快照链头、能读到快照链头块、继续出块，封禁在重启后仍在，再解封 → 停机 `prune --retain 128` → 用测试辅助函数 `TestDrillWriteLegacyFormat`（`storage/drill_test.go`）写出原库的格式 4 副本，确认未迁移时被拒绝，`migrate` 后 `verify`，迁移后链头与源库相同。任何一步不符合预期，脚本即以非零码退出并保留目录。
