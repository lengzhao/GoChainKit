# 外部 API

API 分为领域服务、HTTP 传输和可选模型路由。`core` 不增加外部访问方法；应用可以替换传输层，复用同一受理与查询逻辑。

## 账户合约只读查询

账户读取器提供 CallReader、查询服务可读区块且协议提供查询上下文和解码时，使用 `POST /v1/contracts/query?at=<区块ID>`。省略 at 时锚定当前链头。请求为 [Call](../cap/query/account/call.go) 的严格 JSON，包含 Contract、Method、Args 与 GasLimit。Args 为 Base64，整个请求最多 256 KiB。接口不需要私钥、签名、Nonce 或授权。

返回 at 和 result，业务结果按回执 Status 判断。查询不收取手续费，写入会导致调用失败。Asset.BalanceOf 的参数为 CBOR 编码的账户地址，输出为 16 字节大端金额。VM 输出使用合约 ABI 解码。签名交易的字段参见[账户交易 v1](sharding/data-structures.md)。

## 领域服务

`api.Service` 在 `api` 包内注册为 `api/query`。Deps 只接收协议编解码与无状态校验、一个只读账本 owner，以及交易池。构造不打开数据库或监听端口。

提交先按协议编码和解码冻结交易对象，再做无状态校验和有界交易池受理。`accepted` 仅表示本地交易池受理，不承诺上链、最终性或永久保留；交易池配置 `ledger` 依赖时，还按当前链头做状态化准入（[接口](interfaces.md#状态化准入)）：链头上永久无效或 nonce 超出窗口返回 422 `invalid_transaction`，按发送方超额或可执行交易已占满返回 429 `capacity`；最终以执行器结果为准。已确认交易重复提交返回观察到的 `confirmed`。

`cap/query.ConfirmationReader` 在同一锁或数据库读事务中取得 canonical 交易索引、可选回执和观察链头，随后在锁或事务外解码。查询响应描述一次观察，不承诺返回后不会重组。没有回执与回执载荷为空是不同情况。

状态查询使用明确区块 ID；省略锚点时只读取一次链头，然后打开该区块的不可变快照。调用方负责关闭快照，并保留关闭错误。通用 API 不提供任意状态键或全状态扫描。

## 预设、SDK 和钱包的适用范围

| 配置 | 签名与提交 | 回执及历史状态 |
| --- | --- | --- |
| `single`、`pow` | 使用对应 KV 协议编码，通过通用 HTTP 接口提交 | 可查交易和区块。回执取决于协议，不挂载账户和 UTXO 模块 |
| `pow-account`、`pow-reference` | 按账户模型绑定的链身份签名，提交到节点。引用正文预设还要求独立归档 | 查 `/v1/receipts/{id}` 和 `/v1/accounts/{address}?at={block}`。后者的 at 为区块 ID。只有 `pow-reference` 额外挂载高度查询 |
| `pow-utxo` | [UTXO 钱包](../wallet/utxo/)选择可花费输出并签名，[客户端](../client/utxo/)提交。CLI 用 `sign` 离线签名或 `send` 构造、签名并提交 | CLI 用 `transaction --id` 查交易，`balance` 查当前余额。回执和指定历史块通过 HTTP 或 SDK 的 `Request` 查询 |
| `native-bitcoin`、`native-evm` | 使用[原生协议适配器](native-chains.md)对应的交易编码 | 使用各自模型的查询模块。不能用通用账户或 UTXO 钱包推断其签名及回执格式 |
| 分片账户开发网 | [账户钱包](../wallet/account/)和 [Gateway](../client/gateway/)按执行片签名、提交。CLI 用 `account transfer --offline`、`account submit`，或 `account transfer --wait` | `account tx`、`account receipt` 按 ID 查询。指定旧块用网关 `Query` 请求 `/v1/shards/{shard}/accounts/{address}?at={block}` |

节点通用 API 与分片网关入口不同。分片钱包依赖平台清单和执行片，不直接连接单链的 `pow-account`。历史查询用区块 ID 固定快照，交易 ID 只用于查交易和回执。查询已花费输出时，当前状态可能返回 404，交易前的可用快照仍可读。余额中的 `spendable` 与 `immature` 分开返回。

缺少查询模块时请求未挂载的路由会得到 404。装配账户模块却没有账户读取器时构造失败。提交返回 `accepted` 后仍需等待上链。网关客户端读取分片账户和交易回执时要求响应带有唯一且匹配的 `X-Shard`，代理须保留此头。账户地址也须与请求一致。网关客户端核对响应中的交易 ID，等待回执时还会比对包含块与交易序号。两次查询间发生换叉且位置改变时返回 `transaction location changed before receipt query`，应重新按交易 ID 查询，避免重复提交。

## HTTP 契约

| 请求 | 语义 |
| --- | --- |
| `POST /v1/transactions` | 接收已签名的协议交易编码；新受理返回 202，已确认返回 200 |
| `GET /v1/chain/head` | 返回一个明确链头的区块编码与状态承诺 |
| `GET /v1/blocks/{id}` | 返回指定区块的原协议编码 |
| `GET /v1/transactions/{id}` | 返回 `pending` 或 `confirmed` 及原协议编码；未知返回 404 |
| `GET /v1/receipts/{id}` | 返回回执、包含区块与观察链头；无回执或未确认返回 404 |
| `GET /v1/node` | 返回协议身份（监听地址与 peer 只在管理入口 `GET /v1/admin/node` 提供） |

提交体为严格 JSON，拒绝未知字段和额外 JSON 值：

```json
{"data":"<Base64 编码的协议交易字节>"}
```

所有 ID 和状态承诺按原始字节编码为十六进制，不要求 32 字节；协议编码和回执载荷使用 Base64。金额、序号等 uint64 值在 JSON 中使用十进制字符串，避免客户端丢失整数精度。通用响应不解析默认交易头或模型字段。

链头响应为 `{id,data,stateRoot}`，区块为 `{id,data}`。交易响应包含 `{id,data,status,index}`，已确认时另含 `blockId` 和 `head`；`index` 是块内位置字符串，pending 时不表示确认位置。回执响应为 `{id,data,blockId,index,head}`。提交响应为 `{id,status,blockId,head}`，尚未确认时后两项为空字符串。

`GET /v1/node` 只返回 `protocol:{name,version,network}`，不暴露监听地址、peer、节点私钥或本地数据路径（2026-12 GCK-7 起；此前注入网络能力时另有 `network:{addresses,peers}`）。地址与 peer 列表由令牌鉴权的管理入口 `GET /v1/admin/node` 返回，见 [运维探针与指标](operations.md#管理操作和审计)。

错误响应采用统一结构：

```json
{"error":{"code":"...","message":"..."}}
```

输入错误、未找到和容量限制与本地故障分开。混合错误中的真实故障不能因同时包含取消或未找到而被掩盖；内部错误响应不暴露数据库路径或底层错误详情。

| HTTP 状态 | error.code |
| --- | --- |
| 400 | `invalid_input` |
| 404 / 405 | `not_found` / `method_not_allowed` |
| 408 / 504 | `canceled` / `timeout` |
| 413 | `too_large` |
| 409 | `replacement_rejected`，同一账户 nonce 已占用，交易内容改变或手续费上限增幅不足 10% |
| 422 | `invalid_transaction` |
| 429 | `capacity` |
| 503 | `closed` |
| 500 | `internal`，包括响应预算超限和未知本地故障 |

协议编解码拒绝作为纯输入边界报告 400；校验器的未知错误保留为本地故障。HTTP 超时后客户端仍应按 ID 查询结果；请求取消不意味着已经完成的受理被撤销。

## 装配与资源限制

`api/http` 的 Deps 为 `query`、可选 `network`（只做协议兼容检查，不再输出到 `/v1/node`）、可选 `modules` 路由列表和可选 `observer`（`cap/observe.HTTPObserver`，按路由模板、方法、状态码记录请求，见 [运维探针与指标](operations.md)）。`cap/http.RouteProvider` 只贡献路由；服务器统一应用请求上下文、并发限制和响应预算。模型路由没有自己的监听端口。不同账本的模块或服务不能混装到同一个节点。

API 同时配置为根节点的 `resources` 和 `workers`：前者管理监听的启动与关闭，后者监督服务故障。节点取消会撤销活动请求，关闭过程等待处理函数退出后才释放账本。扩展路由必须遵守请求取消，不得自行保留请求或 ResponseWriter 启动脱离生命周期的任务。

下面是已有 protocol、ledger、pool、host、consensus 的配置图中新增的部分：

```yaml
api-query:
  use: api/query
  deps: {protocol: protocol, ledger: ledger, pool: pool}
api:
  use: api/http
  config: {listen: '127.0.0.1:8080'}
  deps: {query: api-query}
node:
  use: node/default
  deps:
    ledger: ledger
    host: host
    consensus: consensus
    resources: [api]
    workers: [api]
```

有 P2P 网络时，可给 `api` 添加 `network: network` 依赖，并保留 `resources: [network, api]`。省略 API 插件的配置仍可运行。`modules` 中不能放管理专用路由（`api/http/ops`），否则启动失败；它们只能挂在 `api/http/admin` 上。

默认监听 `127.0.0.1:8080`，CLI 打印实际 API 地址。测试或多实例可配置 `127.0.0.1:0` 由系统分配端口。

| 配置字段 | 默认值 |
| --- | --- |
| `maxRequestBytes` | 2 MiB + 1024 字节（包含 Base64 和 JSON 开销） |
| `maxResponseBytes` | 8 MiB |
| `maxIDBytes` | 4096 原始字节 |
| `maxConcurrent` | 64，超过立即拒绝 |
| `readHeaderTimeout` | 5s |
| `readTimeout` / `writeTimeout` | 15s |
| `idleTimeout` | 30s |
| `requestTimeout` | 10s，业务操作必须遵守 context |
| `shutdownTimeout` | 5s，超时后强制关闭连接 |

领域服务另有 `maxTransactionBytes`，默认 1.5 MiB；HTTP JSON/Base64 开销也计入请求预算。调整协议交易或区块尺寸时，应同步考虑交易池、构块、网络同步和 API 预算。

## 可选模型查询

### 绑定与失败行为

| 场景 | [查询接口](../api/interfaces.go)与路由的行为 |
| --- | --- |
| 配置了显式 reader | 先校验外层协议，子模型适配器自行转换快照命名空间。未配置时才从当前执行模型取能力。缺少基础读取能力或显式绑定错误会阻止该模块装配 |
| 账本身份 | 查询服务必须提供非空 `LedgerID`。显式 reader 和当前模型若声明账本绑定，必须指向同一实例，否则返回 `ErrLedgerMismatch`。只读传入快照的无账本适配器无需持有账本 |
| 消息来源 | 需同时具备 `MessageIndexer` 与回执历史。独立提供的 `BoundReceiptHistory` 必须与查询服务同协议、同账本。未提供历史就不挂载来源路由。索引从一次读取的链头沿父块更新，重组时替换分叉部分 |
| 快照与历史 | 账户、UTXO、Bitcoin 和 EVM 路由通过 `OpenSnapshot` 查状态。省略锚点时服务只取一次链头。指定旧块且快照仍可读时仍读该块，已裁剪或不存在时传递存储错误。空锚点或返回其他块时关闭快照并报错。`AnchoredHistory` 固定上下文链头，按请求 ID 校验区块视图和解码结果。失败时不改查最新块 |

### 查询入口

账户和 UTXO 路由由独立插件贡献，通用 HTTP 服务通过类型化 Deps 接收路由能力列表，不按模型名称分支。模型适配器从显式 reader 或协议当前使用的模型取得读取能力，并与查询服务绑定同一账本。

- `GET /v1/accounts/{address}`：账户余额与序号。
- `GET /v1/utxos/{transaction}/{index}`：指定输出；不存在或已花费返回 404。
- `GET /v1/addresses/{address}/utxos?at=&limit=&offset=`（`api/http/utxo`）：按所有者分页列出 UTXO 与余额，`limit` 1–256（默认 128）；使用状态中的所有者索引，只扫描该地址的输出。响应字段见 [三节点 Docker 网络](docker-devnet.md#查询-api)。

两者支持 `?at=<十六进制区块 ID>`，响应包含实际查询锚点。地址长度和输出引用格式由具体模型适配器校验，不变成通用 API 的限制。

账户响应为 `{at,address,balance,nonce}`，不存在的地址返回零余额和零序号。UTXO 响应为 `{at,transactionId,index,owner,amount}`；花费前的历史输出仍可通过旧区块锚点读取。金额、序号和输出位置均使用十进制字符串。

`api/http/account`、`api/http/utxo`、`api/http/bitcoin`、`api/http/evm` 均接收 `protocol`、`query` 和可选 `reader`。reader 需实现对应包的 Reader，声明外层协议身份，读取 query 提供的快照。若它持有账本，还要匹配同一 LedgerID。显式绑定错误直接拒绝装配。组合模型可通过 reader 适配子模型的状态前缀，无需转发每种读取接口。

公共 HTTP 服务消费 `api.PublicQuery`，管理服务只要求 `api.Bound`。基础模型查询依赖 `api.Snapshots`。同一插件可以额外暴露以下路由，缺少相应能力时不注册。

| 路由 | 附加依赖 |
| --- | --- |
| `GET /v1/messages/{id}/source` | MessageIndexer 和实际可读的 BoundReceiptHistory。api/query 只在账本支持 BlockReceipts 时提供历史。 |
| `GET /v1/addresses/{address}/utxos` | CoinReader、BlockSnapshots 和 BlockHeights。单个输出查询只需 OutputReader。 |
| `POST /v1/contracts/query`、`POST /v1/evm/call` | 对应模型的 CallReader、BlockSnapshots 和 QueryProtocol。 |

未指定 reader 时，`cap/model.Provider` 仅向模型专属适配器暴露实际执行引擎；通用 HTTP 与核心执行接口不要求这项能力。例如在账户配置图中新增：

```yaml
api-model:
  use: api/http/account
  deps: {protocol: protocol, query: api-query}
# api 的 deps 加上 modules: [api-model]
```

内置启动配置分别使用 HTTP 端口：single 8080、pow 8081、pow-account 8082、pow-utxo 8083、pow-reference 8084、native-bitcoin 8091、native-evm 8092；authority-init 生成的配置为 `127.0.0.1:0`（启动时打印实际地址）。复制配置启动多个节点时，同时调整 P2P/API 监听端口及数据库、身份路径。

启动后可直接读取链头与节点信息：

```sh
curl http://127.0.0.1:8080/v1/chain/head
curl http://127.0.0.1:8080/v1/node
```

提交时在客户端按所选协议签名并编码交易，再将编码字节转成 Base64 放入 `data`。API 不生成钱包、不接收私钥，也不把普通 JSON 业务对象自动转换成协议交易。

通用 API 不提供钱包签名、合约调用（EVM 链的 `POST /v1/evm/call` 是只读调用）、订阅或历史账户索引。管理接口（`/healthz`、`/readyz`、`/metrics`、`/v1/admin/...`）在独立的 `api/http/admin` 管理入口上，见 [运维探针与指标](operations.md) 和 [生产部署手册](production-deployment.md)。

### 分片合约查询上下文

只读合约查询使用指定区块对应的分片布局、时隙、时间和历史区块哈希。分片节点缺失上下文时返回错误。查询不能写入、转账或投递跨片消息。

## Explorer 历史查询

[历史索引接口与恢复](history-index.md)说明了分片账户链的按高度批量回执、交易、地址、合约、事件和跨片消息检索，以及游标分页和历史余额查询。
