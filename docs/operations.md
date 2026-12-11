# 运维探针与指标

插件 `api/ops` 为 `api/http` 贡献三条只读路由。它不含链内容、不接受写入，仅返回固定字符串和数值；生产中应把监听地址限定在可信网络或置于鉴权代理之后（独立管理入口仍属待办）。

| 路由 | 含义 |
| --- | --- |
| `GET /healthz` | 存活：进程在响应 HTTP，不访问任何依赖。 |
| `GET /readyz` | 就绪：已提交链头在 `probeTimeout` 内可读；若配置 `minPeers`，还要求 peer 数达标。失败返回 503 和固定原因，不回显依赖错误文本。 |
| `GET /metrics` | Prometheus 文本格式（0.0.4）。 |

## 装配

```yaml
api-ops:
  use: api/ops
  config: {probeTimeout: 2s, minPeers: 0}   # 均可省略
  deps: {ledger: ledger, pool: pool}        # network 可选，加上才有 peer 指标与 minPeers
api:
  use: api/http
  deps: {query: api-query, modules: [api-ops]}
```

`presets/single.yaml` 已启用。`ledger` 必须与 `api-query` 使用同一账本，否则启动失败。`pool`、`network` 缺省时对应指标省略，而不是输出 0。

## 当前指标

`gochainkit_up`、`gochainkit_start_time_seconds`、`gochainkit_ledger_head_readable`、`gochainkit_ready`、`gochainkit_mempool_transactions`、`gochainkit_mempool_deferred_transactions` 与 `gochainkit_mempool_bytes`（交易池实现 `core.MempoolInspector` 时，如 `mempool/memory`）、`gochainkit_network_peers`（需 network）、`gochainkit_go_goroutines`、`gochainkit_go_heap_alloc_bytes`、`gochainkit_go_gc_cycles_total`、`gochainkit_scrape_duration_seconds`。

指标在抓取时读取依赖，不在共识热路径插桩，因此不会影响出块。

## 尚未覆盖

链高度/同步差距、出块与重组计数、存储错误、HTTP 请求计数与延迟都需要在 core 之外增加事件钩子；区块高度在 core 中是不透明的，需要协议提供读取能力。这些属于后续观测工作，TODO 中保持未完成。
