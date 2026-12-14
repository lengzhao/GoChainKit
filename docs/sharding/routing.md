# 多分片组网、状态隔离与交易路由（分片 08）

日期：2026-12-14。接口约定见 [分片协议](protocol.md)（分片 01）的 D1–D8，单片组网见 [单分片网络](network.md)（分片 02）。本文交付：

- 账户交易 v2 与错片判定（D4–D6）；
- 多分片的数据、网络和身份隔离（D2、D3、D8）及其验证；
- 无状态路由网关 `gochainkit-shard gateway` 和按片查询；
- 多进程验收脚本与实测结果。

## 1. 账户交易 v2

`model/account.Transaction` 直接替换为 v2，不保留 v1：

```go
type Transaction struct {
    Kind                 uint8   // 1 transfer；2–5 预留给跨片消息与合约（09、06），目前拒绝
    Shard                uint32  // 执行分片 = home(sender)
    Nonce                uint64
    To                   [32]byte
    Amount, Fee          uint64
    GasLimit             uint64  // transfer 必须为 0
    Payload              []byte  // transfer 必须为空
    PublicKey, Signature []byte
}
```

- **签名**：`ed25519/gck-domain-v1`（`cap/signer`），签名域为 `Domain{Chain: ShardChainID, Purpose: "account/tx", Version: "2"}`，载荷为去掉 Signature 的规范 JSON。`account.Domain(chain)` 和 `Transaction.SigningPayload()` 供钱包使用；`Transaction.Sign(ctx, signer, chain)` 接受任意 `cap/signer.Signer`，`keystore/ed25519.Key` 是持有原始私钥的内存实现。
- **交易 ID**：`sha256("gochainkit/account/tx/v2\0" ‖ ShardChainID ‖ 含签名的规范 JSON)`。`account.Wrap(t, chain)` 只做结构检查并计算 ID，验签由引擎在解码和校验时完成。
- **链 ID 从哪里来**：ShardChainID 是 composed 协议的 genesis binding，而 binding 包含模型的创世状态，因此不能作为模型构造参数。`protocol/composed.New` 算出 binding 后，对实现了 `BindChain(core.ID) error` 的模型调用一次；`model/account.Engine` 只接受一次绑定，未绑定时拒绝所有交易。客户端从节点的 `GET /v1/node` 读取：`protocol.version` 为 `"1/<hex binding>"`，并核对 `protocol.network` 等于清单推导的 `gck-shard/<PlatformID>/<ShardID>`。
- **装配**：`model/account` 插件新增 `config.shard`、`config.shardCount` 和必需依赖 `deps.verifier`（`keystore/ed25519/verifier`）。不配置分片时为 1 片中的 0 号片，行为与单链相同。创世分配的地址必须属于本片。

## 2. 错片判定（D6）

引擎对每笔交易按以下顺序检查，先判路由再验签，所以误投的交易报告它所属的分片，而不是签名错误：

| 顺序 | 条件 | 结果 |
| --- | --- | --- |
| 1 | 结构不合法、Kind 不是 transfer | 无效交易（422/400） |
| 2 | `Shard != home(sender)` | 无效交易：任何分片都不会接受 |
| 3 | `home(sender) != 本片` | `WrongShardError{Shard: 本片, Expected: home(sender)}` → HTTP 421 |
| 4 | transfer 且 `home(To) != 本片` | 无效交易：跨片必须用 xtransfer（09） |
| 5 | 签名在本片 ShardChainID 下验证失败 | 无效交易 |

`WrongShardError` 满足 `errors.Is(err, core.ErrInvalidTransaction)`，所以现有的拒绝路径全部生效，**三处都拒绝**：

1. **交易池准入**：`DecodeTransaction` / `ValidateTransaction` 拒绝，HTTP 提交返回 `421 {"error":{"code":"wrong_shard","message":"Misdirected Request","expected":k}}`（错误体沿用节点 API 统一的 `error` 对象，`expected` 放在其中）。
2. **构块**：`Execute` 对无效交易返回 `TransactionError{Rejected}`，`builder/basic` 把它丢弃后继续构块；`composed.Draft` 也会拒绝。
3. **导入**：区块体里的每笔交易都经 `DecodeTransaction` 解码，含错片交易的区块在解码阶段即失败，不会执行或落盘。

按片查询同样隔离：`GET /v1/accounts/{addr}` 在非归属分片返回 421 和 `expected`，而不是返回一个看似为空的账户。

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
| `GET /v1/accounts/{addr}` | 转发给 `home(addr)` 所在分片 |
| `GET /v1/transactions/{id}` | 交易 ID 不含分片信息：带 `?shard=k` 时只查 k，否则并发查询所有分片，返回第一个 200 |
| `GET /v1/shards` | 每片的 network、ShardChainID、可达性和链头 |
| `GET /v1/shards/{id}/{path...}` | 按片查询：原样转发到该片的 `/v1/{path}`，例如 `/v1/shards/1/receipts/<id>` |

同一分片内只在传输失败时切换到下一个成员，并记住上次可用的成员；节点的 HTTP 应答（含 4xx）原样透传，响应头 `X-Shard` 标明处理的分片。整片不可达时该片请求返回 502 `shard_unavailable`，其他分片不受影响。钱包也可以不经网关、按 `home(sender)` 直接连接对应分片（分片 07）。

## 5. 验收工具

| 工具 | 作用 |
| --- | --- |
| `scripts/shardnet.sh init --shards 2` | 2 片 × 21 成员，复用分片 02 的单片配置生成器；分片 s 的成员 i 端口为 `base + 100·s + i` |
| `gochainkit-shard isolation` | 对运行中的网络和网关逐项检查：每片成员身份一致、两片 chain 不同、数据目录不共享、网关可达性、错片交易与错片查询返回 421、跨片重放被拒、经网关的片内转账在各自分片确认（查 receipt）、观察窗口内各片独立出块且成员落后不超过 2 个块；`--stopped k` 表示 k 片被有意停掉 |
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

环境：一台 10 核 macOS 机器，2 片 × 21 成员共 42 个节点进程、网关和探针同机运行；同机还有其他项目的测试，演练期间 load average 在 50–70 之间（另一次尝试中曾达 150，见文末）。平台 `76656755…`，2026-12-14 10:44 创世，演练前已连续运行约 75 分钟。负载为每片 10 笔/s 转账（每片 10 个测试账户），复现方式为 `STEADY=3m OUTAGE=2m TX_RATE=10 scripts/shardnet-multi-verify.sh`，结果为 `ALL PASS`。

**稳态（两片并发 3 分钟）**

| 项目 | 分片 0 | 分片 1 |
| --- | --- | --- |
| slot | 89：出块 89，漏块 0，孤块 0 | 90：出块 90，漏块 0，孤块 0 |
| 平均出块间隔 | 2.000 s | 2.000 s |
| 轮值 | 0 错误，21 个成员都出过块 | 0 错误，21 个成员都出过块 |
| 首次可见 / 全网可见 p95 | 925 ms / 1,629 ms | 815 ms / 1,588 ms |
| 一致性 | 93 个高度 0 分叉；38,337 次状态根采样 0 不一致 | 93 个高度 0 分叉；38,379 次采样 0 不一致 |
| 转账 | 提交 1,254，拒绝 0，入块 1,254 | 提交 1,210，拒绝 0，入块 1,210 |

两片高度各自推进（同一时刻分片 0 在 2,245、分片 1 在 2,158，差异来自创世后各自的漏块历史），互不影响。

**隔离检查（`isolation`，全部通过）**

| 检查 | 结果 |
| --- | --- |
| 身份 | 每片 21/21 个成员服务本片 network；两片 ShardChainID 不同（`0641fd8e…` / `fc782322…`） |
| 数据 | 42 个成员目录，各自一个 chain.db，无共享 |
| 错片交易 | 分片 1 的已签转账直接投给分片 0 的成员：`421 {"code":"wrong_shard","expected":1}` |
| 错片查询 | 在分片 0 成员上查分片 1 的账户：`421 expected=1` |
| 跨片重放 | 同一交易改写为 `Shard=0` 投给分片 0：`400 invalid_input` |
| 路由 | 经网关提交的片内转账分别在分片 0、1 确认（1 s 内出现 receipt），收款方余额 +1；不带 `?shard` 的按 ID 查询也找到 |
| 独立出块 | 10 s 窗口内两片都推进 13 个高度，所有成员落后链头不超过 2 个块 |

**单片停机（停掉分片 1 的全部 21 个成员）**

| 项目 | 结果 |
| --- | --- |
| `isolation --stopped 1` | 通过：分片 1 的 0/21 个成员可达，网关显示 `1:false`；分片 0 的身份、错片 421、路由转账、出块全部正常 |
| 分片 0 负载探针 2 分钟 | 60 个 slot 出块 60，漏块 0；首次可见 p95 191 ms；64 个高度 0 分叉、0 状态根不一致；提交 1,144 笔、入块 1,144 笔 |

**恢复（重启分片 1）**：分片 1 从停机前的高度继续出块。探针区间包含停机期间的 78 个空 slot（2271–2348，即停机时长），之后连续 45 个 slot 全部出块，轮值 0 错误，0 分叉、0 状态根不一致，439 笔转账全部入块。

**负载尖峰下的一次尝试**：前一轮演练期间同机其他测试把 load average 推到 150，两片在同一时刻（slot 2101–2104）各漏 2 个块（2.2%），说明漏块来自整机卡顿而不是分片之间相互影响；分叉和状态根仍为 0。该轮报告未作为验收结果。

## 7. 测试

| ID | 测试 |
| --- | --- |
| T-ID-1 | `shard/manifest_test.go` `TestPlatformIdentity` |
| T-ID-2、T-ID-3、T-WS-1（HTTP）、T-WS-4、单片停机 | `tests/integration/shard_isolation_test.go` `TestShardIsolationAndRouting`：进程内启动同一平台的两个分片 |
| T-WS-1/2/3、未实现的 Kind | `model/account/shard_test.go` `TestWrongShardRejected` |
| T-RP-1/2、篡改 Shard、重复绑定、未绑定 | `model/account/shard_test.go` `TestCrossChainReplayRejected` |
| 网关路由、按片查询、故障切换、整片下线、421 重路由 | `cmd/gochainkit-shard/gateway_test.go` |

## 8. 留给后续任务

- xtransfer、claim、deploy、call 四种 Kind 已在类型中预留，执行由 09（跨片）和 06（合约）实现；届时在 `check` 中补对应的 D6 行。
- 钱包（07）使用 `account.Domain`、`SigningPayload` 和 `/v1/node` 的 binding 签名，并可直接按 `home(sender)` 路由。
- 网关是无状态的单进程，可在多个实例前放负载均衡；它不缓存链状态，也不做提交重试以外的任何决策。
