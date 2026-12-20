# 多分片组网、状态隔离与交易路由（分片 08）

> 当前账户交易使用 [v9 结构](data-structures.md)。下文的地址归属、账户 v2 与选片限制记录已有实现。[新协议 D4–D8](protocol.md) 允许同地址在各链独立持有账户，交易显式指定执行片，跨片另指定目的片，各链独立计费。

> 本文记录已有实现和测试，未覆盖新协议的连续槽位和邻片依赖。目标行为见[分片协议](protocol.md)。

日期：2026-12-14。基线：main `3a3aa99`（已含分片 02、03、09）。接口约定见 [分片协议](protocol-v1.md)（分片 01）的 D1–D8，单片组网见 [单分片网络](network.md)（分片 02）。本文交付：

- 账户交易与错片判定（第 1、2 节已按 v9 更新，其余实测记录保留历史环境）；
- 多分片的数据、网络和身份隔离（D2、D3、D8）及其验证；
- 无状态路由网关 `gochainkit-shard gateway` 和按片查询；
- 多进程验收脚本与实测结果。

## 1. 账户交易 v9

字段与验签规则见[数据结构](data-structures.md)。交易只有 Transfer、Deploy、Call 三种，本片转账用 Transfer，跨片转账调用 CrossShard.Transfer。

## 2. 错片判定

分片链要求显式签名的 Shard。节点先判断执行片，再按本片链 ID 验签。发错片返回 WrongShardError，HTTP 421。目的片在调用参数中指定，执行时根据当前拓扑判断是否可达。非分片链省略 Shard。

## 3. 隔离

| 维度 | 做法 | 验证 |
| --- | --- | --- |
| 身份 | 每片 `Network = gck-shard/<PlatformID>/<ShardID>`，binding 再绑定成员集和创世状态；交易、区块、p2p 信封都绑定 binding | T-ID-1（`shard` 单元测试）；多进程演练中 2×21 个成员各自只服务本片的 network，两片 chain 不同 |
| 数据 | 每个成员一个 bolt 库（`nodes/<member>/chain.db`），meta 校验 protocol 与 genesis | T-ID-2：分片 0 的协议打开分片 1 的库失败（`tests/integration`） |
| 网络 | 每个成员只把同片成员配置为 seed；即使跨片连通，信封的 binding 校验也会拒绝 | T-ID-3：两片节点互连后各自只存本片区块（`tests/integration`）；演练中 42 个成员目录互不共享 |
| 交易 | 签名域与交易 ID 绑定 ShardChainID | T-RP-1/2（`model/account` 单元测试）；演练中把分片 1 的已签交易改写 `Shard=0` 投给分片 0，返回 400 |
| 故障 | 分片之间没有任何运行时依赖 | 停掉分片 1 的全部 21 个成员后，分片 0 继续出块、处理片内转账（见 §6） |

## 4. 路由网关

`gochainkit-shard gateway --network network.json --listen 127.0.0.1:8000` 读取平台清单和每片成员的 API 地址，自身不持有密钥或状态：

| 路由 | 行为 |
| --- | --- |
| `POST /v1/transactions` | 解析交易的 `Shard` 字段并转发给该片成员；节点若仍返回 421（例如钱包用了旧清单），按 `expected` 重路由一次 |
| `GET /v1/accounts/{addr}?shard=k` | 账户按链独立（protocol.md D4）：必须带 `shard`，缺省、空值或非十进制返回 400 `shard_required`/`invalid_input`，不默认 0；未知片 404。同一地址在不同片是不同账户，余额与 nonce 互不推断 |
| `GET /v1/fees?shard=k` | 返回该片清单中的初始费表 `{"shard","from":0,"fees":{"transfer","crossTransfer","gasPrice"}}`，同样必须显式指定片号 |
| `GET /v1/transactions/{id}` | 交易 ID 不含分片信息：带 `?shard=k` 时只查 k，否则并发查询所有分片，返回第一个 200 |
| `GET /v1/shards` | 每片的 network、ShardChainID、可达性和链头 |
| `GET /v1/shards/{id}/{path...}` | 按片查询：原样转发到该片的 `/v1/{path}`，例如 `/v1/shards/1/receipts/<id>` |

提交请求体上限为 5 MiB，可容纳 base64 编码后最大 3 MiB 的合约部署交易，超出时返回 413，不转发。同一分片内只在传输失败时切换到下一个成员，并记住上次可用的成员；节点的 HTTP 应答（含 4xx）原样透传，响应头 `X-Shard` 标明处理的分片。整片不可达时该片请求返回 502 `shard_unavailable`，其他分片不受影响。钱包也可以不经网关、按交易签名的 `Shard` 直接连接对应分片（分片 07）。

## 5. 验收工具

| 工具 | 作用 |
| --- | --- |
| `scripts/shardnet.sh init --shards 2` | 2 片 × 21 成员，复用分片 02 的单片配置生成器；分片 s 的成员 i 端口为 `base + 100·s + i` |
| `gochainkit-shard-test isolation` | 对运行中的网络和网关逐项检查：每片成员身份一致、两片 chain 不同、数据目录不共享、网关可达性、错片交易与错片查询返回 421、跨片重放被拒、经网关的片内转账在各自分片确认（查 receipt）、观察窗口内各片独立出块且成员落后不超过 2 个块；`--stopped k` 表示 k 片被有意停掉 |
| `scripts/shardnet-multi-verify.sh` | 完整演练：启动网关 → 所有分片并发稳态探针（各自带转账负载）→ `isolation` → 停掉 `STOP_SHARD` 的全部成员 → `isolation --stopped` 并对其余分片做负载探针 → 重启并探测恢复 |

```sh
export SHARDNET_DIR=/tmp/shard08/net SHARDNET_BIN=/tmp/shard08/bin
scripts/shardnet.sh build
scripts/shardnet.sh init --shards 2
scripts/shardnet.sh start
STEADY=3m OUTAGE=2m TX_RATE=10 scripts/shardnet-multi-verify.sh   # 报告写入 $SHARDNET_DIR/reports/multi-*.json
scripts/shardnet.sh stop
```

`probe` 改为只加载 `max(8, ⌈tx-rate⌉)` 个测试账户（每个账户每秒一笔，远在交易池 nonce 窗口内），并把 keystore 解密并发限制为 4：每次解密是一次 128 MiB 的 scrypt，42 个节点同机时 32 路并发解密会让探针在观测期内无法开始发送。最后一个测试账户留给 `isolation`，两者可以先后运行而不冲突 nonce。

## 6. 实测结果

环境：一台 10 核 macOS 机器，2 片 × 21 成员共 42 个节点进程、网关和探针同机运行，同机还有其他任务；演练期间 load average 在 25–50 之间。全新网络（平台 `fa21cfb3…`，2026-12-14 12:18 创世），节点图启用分片模式（历史配置）。负载为每片 10 笔/s 转账（每片 10 个测试账户）。复现：`STEADY=3m OUTAGE=2m TX_RATE=10 scripts/shardnet-multi-verify.sh`，结果 `ALL PASS`。

**稳态（两片并发 3 分钟）**

| 项目 | 分片 0 | 分片 1 |
| --- | --- | --- |
| slot | 90：出块 90，漏块 0，孤块 0 | 90：出块 90，漏块 0，孤块 0 |
| 平均出块间隔 | 2.000 s | 2.000 s |
| 轮值 | 0 错误，21 个成员都出过块 | 0 错误，21 个成员都出过块 |
| 首次可见 / 全网可见 p95 | 713 ms / 1,248 ms | 623 ms / 1,243 ms |
| 一致性 | 94 个高度 0 分叉；38,462 次状态根采样 0 不一致 | 94 个高度 0 分叉；38,210 次采样 0 不一致 |
| 转账 | 提交 1,236，拒绝 0，入块 1,236 | 提交 1,223，拒绝 0，入块 1,223 |

**隔离检查（`isolation`，11 项全部通过）**

| 检查 | 结果 |
| --- | --- |
| 身份 | 每片 21/21 个成员服务本片 network；两片 ShardChainID 不同（`acfb9d3a…` / `ec3b37e2…`） |
| 数据 | 42 个成员目录，各自一个 chain.db，无共享 |
| 错片交易 | 分片 1 的已签转账直接投给分片 0 的成员：`421 {"code":"wrong_shard","expected":1}` |
| 错片查询 | 在分片 0 成员上查分片 1 的账户：`421 expected=1` |
| 跨片重放 | 同一交易改写为 `Shard=0` 投给分片 0：`400 invalid_input` |
| 路由 | 经网关提交的片内转账分别在分片 0、1 确认（2.5 s 内出现 receipt），收款方余额 +1；不带 `?shard` 的按 ID 查询也找到 |
| 独立出块 | 10 s 窗口内两片各推进 11 个高度，所有成员落后链头不超过 2 个块 |

**单片停机（停掉分片 1 的全部 21 个成员）**

| 项目 | 结果 |
| --- | --- |
| `isolation --stopped 1` | 通过：分片 1 的 0/21 个成员可达，网关显示 `1:false`；分片 0 的身份、错片 421、跨片重放、路由转账、出块全部正常 |
| 分片 0 负载探针 2 分钟 | 60 个 slot 出块 60，漏块 0；首次可见 p95 245 ms；64 个高度 0 分叉、0 状态根不一致；提交 1,136 笔、入块 1,136 笔 |

**恢复（重启分片 1 的全部成员）**：分片 1 从停机前的高度继续出块。等网关重新看到分片 1 后探测 90 s：45 个 slot 出块 45、漏块 0，轮值 0 错误，0 分叉、0 状态根不一致，845 笔转账全部入块。

**负载尖峰**：此前在旧版代码上的一轮演练中，同机其他测试把 load average 推到 150，两片在同一时刻（同一组 slot）各漏 2 个块（2.2%），分叉和状态根仍为 0。漏块同时出现在两片，来自整机卡顿，而不是分片之间相互影响。

## 7. 测试

| ID | 测试 |
| --- | --- |
| T-ID-1 | `shard/manifest_test.go` `TestPlatformIdentity` |
| T-ID-2、T-ID-3、T-WS-1（HTTP）、T-WS-4、单片停机 | `tests/integration/shard_isolation_test.go` `TestShardIsolationAndRouting`：进程内启动同一平台的两个分片 |
| T-WS-1/2/3、未知 Kind、非分片链的 Shard 字段 | `model/account/routing_test.go` `TestWrongShardRejected` |
| T-RP-1/2、篡改 Shard、重复绑定、未绑定 | `model/account/routing_test.go` `TestCrossChainReplayRejected` |
| 节点图的分片模式、离线 binding 与装配结果一致 | `cmd/gochainkit-shard/platform/init_test.go` |
| 邻片自动入账 | `protocol/composed/poa/credit_test.go` |
| 网关路由、按片查询、故障切换、整片下线、421 重路由 | `cmd/gochainkit-shard/gateway/gateway_test.go` |

## 8. 后续调整

`cb66cf6` 已适配合约签名与分片校验。钱包按用户指定的执行片路由并签名一次。新协议下，节点按邻片区块哈希取数并自动执行，网关只转发提交和查询。节点图需要补齐邻片只读连接、投票与依赖校验，具体见[开发计划](development-plan.md)。
