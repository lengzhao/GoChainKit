# 单分片 3 节点网络（分片 02）

> 本文记录已有实现和测试，未覆盖新协议的连续槽位和邻片依赖。目标行为见[分片协议](protocol.md)。

日期：2026-12-13。接口约定见 [分片协议](../archive/protocol-v1.md)（分片 01）。本文交付：
- 由平台清单可重复生成独立身份、统一创世、轮值和网络配置的工具；
- 本机多进程启动脚本；
- 观测出块、漏块、漂移、轮值、重启追块和状态根一致性的探针，以及实测结果；
- 待定选型 P1（交易传播）的结论，以及交易池、构块参数。

## 1. 工具

| 工具 | 作用 |
| --- | --- |
| `gochainkit-shard init` | 一台机器上生成 N 个分片 × n 个成员：每个成员一个独立的加密 keystore（`consensus` 出块密钥 + `p2p` 身份），平台清单 `platform.yaml`，每个成员的 `node.yaml`，以及记录端口和 PeerID 的 `network.json` |
| `gochainkit-shard keygen` | 多机部署时由各运营方自己生成成员密钥，只输出公钥和 PeerID |
| `gochainkit-shard config` | 按清单为一个成员生成 `node.yaml`，并校验本地 keystore 的出块公钥与清单一致；多片平台默认全验证（`--follow` 给出其他各片的监听地址），局部验证用 `--verify local --neighbor ... --trusted ...`，见 [验证模式](verification-modes.md) |
| `gochainkit-shard audit` | 停机后用 `--config node.yaml --manifest platform.yaml` 核验单个全验证节点的各片签名，或用 `--net <网络目录>` 核对多成员一致性。可加 `--out report.json` 保存结果。 |
| `gochainkit-shard-test modes`、`scripts/shardnet-modes.sh` | 全验证/局部验证检查：跨模式状态根、签名人、可信核对、全节点追块 |
| `gochainkit-shard-test probe` | 观测运行中的分片，输出 JSON 报告；可选按速率发送转账 |
| `scripts/shardnet.sh` | 本机网络的 `build/init/start/stop/kill/restart/status/probe` |
| `scripts/shardnet-verify.sh` | 验收：稳态观测，然后在观测中 kill -9 一个成员、正常停止另一个，再分别重启 |

```sh
export GOCHAINKIT_KEYSTORE_PASSWORD=...      # 不设时脚本使用开发口令
scripts/shardnet.sh init                     # 默认 1 个分片 × 3 个成员，2 秒 slot，创世 = 现在 + 30 s
scripts/shardnet.sh start
scripts/shardnet.sh status
STEADY=10m scripts/shardnet-verify.sh        # 报告写入 data/shardnet/reports/
scripts/shardnet.sh stop
```

`init` 的常用参数：`--shards`、`--validators`（PoA 默认 3，BatchBFT 固定 21）、`--slot-seconds`（默认 2）、`--genesis-time` 或 `--genesis-delay`、`--host`、`--p2p-port`/`--api-port`（分片 s 的成员 i 使用 `base + 100·s + i`）、`--accounts`/`--balance`（每个分片的测试账户数与创世余额）、`--fee shard:gasPrice`（固定单价）、`--dynamic-fee shard:initial:min:max`（[每 60 块独立调价](dynamic-fees.md)，同一片不能重复配置）、`--contracts`（在清单中写入 `contracts.runtime: contract/vm`，所有分片启用 Go 合约；节点图装配 `contract/vm` 与 `storage/journal`，缓存目录为 `<成员目录>/contract-cache`，并把 `api-query` 交易上限放宽到 3 MiB、API 请求上限放宽到 5 MiB。合约开关进入模型版本，因而进入创世绑定，`Bindings()` 按同一运行时推导；清单只接受空值或 `contract/vm`）。输出目录必须不存在；任何已有材料都不会被覆盖。

## 2. 生成内容

```
data/shardnet/
  platform.yaml          平台清单：全部共识参数的唯一来源，所有成员逐字节一致
  network.json           本机布局：每个成员的目录、监听地址、API、PeerID；测试账户
  faucet/keys/           测试账户私钥（加密）
  nodes/s0-v00/
    keys/                成员自己的加密 keystore：consensus、p2p
    node.yaml            插件图
    chain.db, node.log, node.pid   运行时产生
```

- **独立身份**：每个成员单独生成 ed25519 出块密钥和 libp2p 密钥，加密保存在自己的 keystore 里。清单里只有公钥，按出块顺序排列。全平台的公钥和成员 ID 必须唯一。
- **统一创世**：`genesisTime`、`slotSeconds`、`stateCommitment` 和各分片的初始分配都来自清单。分片的 `network` 为 `gck-shard/<PlatformID>/<ShardID>`（D2）。同一份清单生成的所有节点得到相同的 genesis binding；清单的任何字段变化都会改变 PlatformID，因此不同清单的节点无法互通。
- **轮值**：slot `s = (t − genesisTime) / slotSeconds`，出块者是 `members[(s−1) mod n]`。缺席的 slot 直接跳过，下一个 slot 的出块者照常出块。
- **网络**：每个成员把同一分片的其他 20 个成员都配置为 seed（全连接），只连接服务于本片的端点。多片全验证网络还会分配本片跟随端点作为反向连接种子，详见[全验证出块与收敛检查](verification-modes.md)。传输层每秒重连一次 seed，所以重启的节点会自动回到网络。
- 测试账户的地址都满足 `home(addr) = 所在分片`（D5），只用于观测和压测。

`node.yaml` 里只有 `shard`、成员、路径和端点是本地的；其余参数由清单推导，文件头注明了来源清单。多机部署的流程是：
1. 各运营方运行 `keygen --dir <成员目录>`，把输出的公钥交给平台方；
2. 平台方把各成员的公钥按出块顺序写进清单，然后带外分发清单；
3. 各运营方运行 `config --manifest platform.yaml --shard k --member <ID> --dir <成员目录> --p2p ... --api ... --seed ...`。

## 3. 节点参数

按 [协议](../archive/protocol-v1.md) §13 的容量估算：1,000 TPS × 2 s = 2,000 笔/块，预留 2 倍余量。

| 组件 | 参数 | 值 | 说明 |
| --- | --- | --- | --- |
| `builder/basic` | `maxTransactions` | 清单 `limits.maxBlockTransactions`（4000） | 本次新增的笔数上限 |
| `builder/basic` | `maxTransactionBytes` | 清单 `limits.maxBlockBytes`（3 MiB） | 小于 4 MiB 区块解码上限 |
| `mempool/memory` | `maxTransactions` / `maxBytes` | 4 × 区块笔数（16000）/ 32 MiB | 至少容纳 4 个满块 |
| `mempool/memory` | `maxPerSender` / `nonceWindow` | 256 / 256 | |
| `replication/sync` | `interval` | 100 ms | 拉取链头和交易的周期 |
| `consensus/authority` | `interval` | 100 ms | 出块调度 tick |
| `keystore/signer`（出块） | `unlocked` | true | 见 §5.3 |

这些都是本地策略。块内笔数上限目前不是导入时的有效性规则：拜占庭出块者可以打出更大的块，但仍受 4 MiB 解码上限约束。

## 4. P1 结论：交易传播

结论：**保留同步轮询夹带交易，不引入 pubsub，但改为每条链路去重。**

旧机制每轮把整个可执行交易池发给每个对等节点，接收方逐条验签。21 节点全连接、100 ms 周期下，单节点每秒发送 20 × 10 × 2 次全池，开销约为 O(对等节点数 × 池大小)。实测 10 TPS 就让全部节点 CPU 饱和、链停滞。

改动（`replication/sync`）：
- 每个对等节点记录已经互相发送过的交易 ID，同一条交易在同一条链路上 10 s（`ResendAfter`）内最多发一次；
- 10 s 后交易仍在本地池中就重发一次，以恢复对端丢弃的条目（对端池满、重启）；
- 交易离开本地池，或对端断开一轮，相应记录就清除。

全连接时交易一跳到达全部成员，延迟不超过一个同步周期。是否还需要专用推送路由，由分片 04 在 1,000 TPS 下实测决定。

## 5. 21 节点暴露的问题与修复

以前只测过 3 个成员。下列问题在 21 节点上都会直接造成停链或大量漏块，均已修复并补了单元测试。

1. **出块调度每 tick 解密一次 keystore。** `keystore/signer.PublicKey()` 每次都做一次 scrypt（N=2^17，约 128 MiB 内存、0.2–1 s），而 PoA sealer 在每个 100 ms tick 都会调用它。结果 21 个节点空闲时就占用约 7.5 核，链停在高度 5。修复：公钥不是秘密，keystore 也不会替换密钥，所以首次读取后缓存。修复后空闲总 CPU 约 2.2 核。
2. **同步每轮重发整个交易池**，见 §4。
3. **交易池每次列出都重新解码并验签全部条目。** 同步为每个对等节点、每一轮都要列池。修复：池内保存已解码的交易（`core.Transaction` 约定不可变），列出时直接共享。
4. **重复导入。** 每个新块会被 20 个对等节点各送一次，导入器先做验签、执行和整块验证，最后才由账本发现重复。修复：导入前先查账本，已存储的块（都已完整验证过）直接返回 `ErrAlreadyCommitted`。
5. **出块签名每次解密密钥。** 解密耗时计入出块者自己的 slot，负载下首次可见延迟 p50 约 1.4 s，漏块率 15%–19%。修复：`keystore/signer` 新增可选的 `unlocked`，首次成功读取后私钥常驻进程内存。分片节点的出块签名器启用该项；其他配置默认不变。轮值出块者每个 slot 都可能签名，这与签名时本来就要在内存中解密私钥的暴露面相同。

## 6. 探针指标

`probe` 每 100 ms 并发轮询全部成员的 `/v1/chain/head`，结束后沿每个节点的规范链回溯并比对。

| 指标 | 定义 |
| --- | --- |
| produced / missed | 观测区间内规范链上有块的 slot / 没有块的 slot（漏块按清单记到应出块成员名下） |
| orphaned | 曾经是某个节点链头、但不在最终规范链上的块 |
| rotation wrong | 出块者不是 `members[(slot−1) mod n]` 的块 |
| first seen | 任一节点把该块作为链头的最早时刻 − slot 起点 |
| all seen | 所有可达节点高度都 ≥ 该块高度的时刻 − slot 起点 |
| timestamp skew | 区块时间戳 − slot 起点（秒级时钟） |
| forked heights | 各节点规范链在同一高度的块 ID 或状态根不同 |
| root mismatches | 同一高度同一块，各节点本地账本报告的状态根不一致，或与区块头不一致 |
| catch-up | 节点重新可达，到其高度 ≥ 全网最高高度所用的时间 |
| transfers | 提交数、被拒数、在观测结束后 20 s 内入块的数量 |

漂移包含 100 ms 的轮询粒度。发送转账时每个测试账户固定连一个节点（与钱包一致）；节点不可达时切换到下一个节点，并把高于链上 nonce 的未确认交易全部重发，因为交易池在内存中，崩溃会丢失尚未转发的条目。

## 7. 实测结果

环境：一台 10 核 macOS 机器，21 个节点进程与探针同机运行；同机还有其他任务，load average 在 15–50 之间波动。负载为 32 个测试账户共 20 笔/s 转账。

最终验收在全新网络上运行（平台 `e14e8336…`，创世 2026-12-13 23:46:09 +08:00）。报告由 `probe --report` 生成，复现方式为 `scripts/shardnet-verify.sh`。

**稳态（9 分钟，20 笔/s）**

| 项目 | 结果 |
| --- | --- |
| slot | 270 个（16–285）：出块 270，漏块 0，孤块 0，最大间隔 1 个 slot，平均出块间隔 2.000 s |
| 轮值 | 270 个块全部由 `members[(slot−1) mod 21]` 签名，21 个成员都出过块 |
| 漂移：首次可见 | p50 291 ms，p95 595 ms，p99 790 ms，最大 1,021 ms（相对 slot 起点） |
| 漂移：全网可见 | p50 694 ms，p95 1,112 ms，p99 1,328 ms，最大 1,501 ms |
| 时间戳偏差 | 0 s（区块时间戳都等于 slot 起点） |
| 一致性 | 274 个高度（至 287）21 个节点块 ID 和状态根全部相同；114,302 次状态根采样，0 不一致 |
| 转账 | 提交 10,438 笔，拒绝 0，入块 10,438 笔 |

**重启演练（3 分钟，20 笔/s）**：s0-v07 被 kill -9，s0-v13 正常停止，各下线约 30 s 后重启。

| 项目 | 结果 |
| --- | --- |
| 追块 | s0-v07 重启后 2.9 s 追平，s0-v13 重启后 5.0 s 追平 |
| slot | 89 个：出块 86，漏块 3（3.4%），孤块 1。其中 2 个是下线成员自己的 slot（323 号 s0-v07，350 号 s0-v13），1 个是 381 号 s0-v02，当时机器负载尖峰（首次可见最大 3.3 s），对应 1 个孤块 |
| 轮值 | 86 个块 0 错误 |
| 一致性 | 91 个高度（至 383）0 分叉，37,824 次状态根采样，0 不一致；重启的节点与其他节点一致 |
| 转账 | 提交 3,241 笔，全部入块（测试账户切换节点后会重发未确认交易） |

修复前后对比（同一台机器，21 节点）：

| 阶段 | 空闲总 CPU | 20 笔/s 下的漏块率 | 首次可见 p50 |
| --- | --- | --- | --- |
| 原始代码 | 约 7.5 核，链停在高度 5 | 链停滞 | — |
| 修复 §5.1、§5.2 后 | 约 2.2 核 | 4.7%–45%（受同机负载影响大） | 0.4–2.0 s |
| 修复 §5.3、§5.4 后 | 约 2.2 核 | 15%–19% | 1.3–1.4 s |
| 修复 §5.5 后（最终） | 约 2.2 核 | 0% | 0.2–0.3 s |

## 8. 已知限制与后续任务

- **同一发送方的连续交易。** 交易池只转发相对链头可执行的条目，同一发送方在同一个块周期内的后续 nonce 只留在接收它的节点上。单账户高速发送时，其他出块者每块只能打包该账户 1 笔，接收节点轮到自己时才会打出积压的大块。多账户负载不受影响。是否转发前驱已在池中的 deferred 条目，交给分片 04/07 决定。
- **每笔交易在导入时验签 3 次**（解码、交易校验、执行各一次），是 1,000 TPS 的主要 CPU 成本。属于 P7（并行预验证），交给分片 04。
- **本次历史演练使用内存池。** 当前[分片账户配置](../../shard/account/profile.go)使用持久池。以下描述针对旧配置。 节点崩溃会丢失尚未转发的交易，钱包需要按 nonce 重发（分片 07）。
- **没有最终性。** 本任务只验证 `included` 级别的一致性，终局由分片 03 实现。
- **清单在生成时使用，而不是运行时。** 节点配置由清单推导，运行时还没有 `shard/manifest` 插件，也不做错片校验（分片 08）。
- **`limits.maxBlockTransactions` 只是构块策略**，不是区块有效性规则。
