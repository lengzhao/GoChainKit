# 性能基线

## 运行方法

在项目根目录运行 `make bench-smoke` 执行 CI 使用的小规模单次冒烟；`make bench` 执行完整基准。也可按需选择：

```sh
GCK_BENCH_HEIGHTS=1000 GCK_BENCH_STATES=1000,10000 GCK_BENCH_SIDES=0,10,100 go test ./tests/bench -run '^$' -bench 'Benchmark(ChainHeight|Branches|Restart)$' -benchmem -timeout 0
GCK_BENCH_DISK_STATE=10000 GCK_BENCH_WRITES=1,10,100,1000 GCK_BENCH_BLOCKS=50 go test ./tests/bench -run '^$' -bench '^BenchmarkDiskGrowth$' -benchtime=1x -timeout 0
```

完整默认规模：高度 1,000/10,000；主链高度 1,000、侧链数 0/10/100（每条 3 块）；恢复状态 1,000/10,000/100,000 键；磁盘增长以 10,000 键初始状态、每块 1/10/100/1,000 次写入、50 块采样。可用 `GCK_BENCH_BASE`、`GCK_BENCH_HEIGHTS`、`GCK_BENCH_SIDES`、`GCK_BENCH_STATES`、`GCK_BENCH_DISK_STATE`、`GCK_BENCH_WRITES`、`GCK_BENCH_BLOCKS` 调整。构造大规模夹具耗时很长，基准间复用夹具；磁盘增长是单次统计，必须使用 `-benchtime=1x`，文件大小受 Bolt 页面分配和空闲空间影响，逻辑字节更适合比较。

基准使用真实 Bolt 文件和生产插件栈，linear 对应 single/kv，branch 对应 pow/powkv。高度实验每块 10 笔交易，循环更新约 1,000 个键；同步不包含网络 IO。重启只计账本 Start，文件处于温缓存，不包括冷盘和整个进程启动。磁盘的逻辑字节为 bucket 内键值长度之和，不包括页、空闲空间等。运行期间的写入签名和夹具构造不计入部分计时，详见各 benchmark 注释。

状态值为每次写入唯一的 64 字节伪随机数据，避免全零叶子去重低估 nodes 存储。旧 partial/smoke 日志保留为历史记录，其中磁盘数据已被 unique-partial 日志取代。

## 初始观测

2026-12-11，本机 macOS arm64、Apple M4；单机观测，不是跨机器性能承诺。以下来自 [唯一值重跑日志](benchmarks/2026-12-11-m4-unique-partial.txt) 的部分运行；恢复状态规模数据见 [唯一值恢复日志](benchmarks/2026-12-11-m4-unique-restart.txt)，高度恢复仍来自旧单次运行，未完成全部默认规模；重复采样和不同机器的数据仍需补充。

| 场景 | 结果 |
| --- | ---: |
| linear 高度 1,000 / 10,000 出块 | 16.9 / 21.2 ms/块 |
| branch 高度 1,000 出块 / 导入 | 47.7 / 42.7 ms/块，约 60 MB 分配/次 |
| branch 高度 1,000 查创世 / tip-10 | 308 / 3.29 ms |
| branch 高度 1,000 同步冷启动 / 热分页 | 318 / 10.2–10.4 ms（32 块页） |
| 1,000 主链、0 / 10 / 100 条侧链时侧块导入 | 41.4 / 41.9 / 43.9 ms |
| 同条件下 4 块深重组 | 53.9 / 54.7 / 56.7 ms |
| 重启：linear / branch 高度 1,000，温缓存，单次 | 41.6 ms / 3.73 s |
| 重启：状态约 1,000 键，linear / branch，温缓存，单次 | 35.0 / 149 ms |
| 重启：状态约 10,000 键，linear / branch，温缓存，单次 | 95.1 ms / 2.20 s |
| 重启：状态约 100,000 键，linear / branch，温缓存，单次 | 407 ms / 16.9 s（branch 分配 4.68 GB） |
| 每块 10 次写入，linear / branch 逻辑增长 | 13,951 / 24,954 B/块 |
| 每块 100 次写入，linear / branch 逻辑增长 | 120,783 / 216,570 B/块 |

在这些磁盘样本中 branch 的 `branches` bucket 占新增逻辑字节约 43–44%，10 或 100 次写入时总量约为 linear 的 1.8 倍。它的记录包含与 blocks、transactions、receipts、results 重叠的数据；`branches-dup` 是 bucket 字节与这些 bucket 总量的比值，不是逐字节去重测量。侧链数测试的每侧块逻辑增长约 44–55 KB；其文件增长受 Bolt 空间复用影响较大。

## 优化方向和缺口

1. 优先检查 branch 导入/出块的随高度增长和内存分配，目标是消除每块对历史数据的线性扫描或复制；以同机器的高度 1k/10k 曲线、ns/op 和 B/op 为对照。修正唯一值后的 10k branch 重跑中断，不能给出 10k 数值或量化承诺。首轮（全零值，未入日志，仅作量级参考）观测：branch 10k 夹具建链约 48 分钟，表明建链为 O(H²)；10k 高度 branch 出块约 480 ms/块、每块分配约 570 MB，是 1k 的约 10 倍；branch 10k 重启约 37 s、分配约 19.9 GB；linear 重启与高度基本无关。
2. 检查 branch 记录与其他 bucket 的重复存储，评估引用式存储及迁移兼容性；目标是在保证重组和恢复正确性的前提下显著降低每块逻辑增量。
3. 高度查询从 head 遍历，冷同步构建索引也遍历历史；可评估持久化高度索引与读取时重复签名验证的成本。目标是缩短远距离查询和冷同步，保持校验边界不变。
4. 补齐 10k branch、冷盘恢复与多次独立采样，再根据实际服务目标设置数值 SLO；本次数据不足以断言生产容量。
