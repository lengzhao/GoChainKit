# 分片账户钱包（分片 07，账户 v1）

`gochainkit-wallet account` 是分片平台的账户钱包。使用[账户交易 v1](data-structures.md)。每个分片都是独立的链，同一密钥在每条链上各有一个独立账户，余额、nonce 和合约状态互不相干。

- 每笔交易都由用户显式指定执行链（`--shard`），跨片转账另外指定目的链（`--dst-shard`）。
- 费用按执行链的费表报价。
- 跨片转账由目的链按块自动入账（S4），不需要 Relay、Claim，也不需要收款方签名。
- 钱包不从地址推导分片。合约地址只由代码决定，各链相同（[contracts.md](contracts.md)）。

原有的 `gochainkit-wallet create|send|...` 命令仍服务 UTXO 节点，保持不变。

## 在 Go 中复用账户钱包

- 用 `client/gateway` 的 `Gateway{BaseURL: url, HTTP: client}` 查询平台。签名域、费表和签名信封定义在 `cap/query/account`。离线加载快照后先调用 `Platform.Validate()`。
- 向 `wallet/account` 的 `accountwallet.New(ctx, signer)` 传入 `cap/signer.Signer`。用 `Transfer`、`Deploy` 或 `Call` 构造交易，用 `accountwallet.Quote` 估算费用，或直接用 `QuoteAndSign` 报价并签名。费用覆盖值传 `nil` 时使用默认授权上限。
- 用 `accountwallet.DecodeSigned` 检查离线签名交易。在线提交时调用 `Gateway.Submit`，用 `Wait` 等待源链确认，再用 `client/account` 的 `accountclient.DecodeReceipt` 解码回执。跨片转账用 `Track` 按交易 ID 跟踪，跨片委托用 `accountclient.WaitVote` 获取结果。

UTXO 钱包由 `client/utxo` 查询余额和提交交易，`wallet/utxo` 根据已取得的可用输出离线构造并签名，返回交易 ID 和编码后的数据。

## 安全约束

- **私钥不离开钱包**：密钥保存在加密 keystore 中，口令通过 `GOCHAINKIT_KEYSTORE_PASSWORD` 提供。签名经 `keystore/signer` 完成：每次签名时临时解密，签完即清除。CLI 不提供导出私钥的命令，输出中也不含私钥。
- **签名域**：`Domain{Chain: ShardChainID(--shard), Purpose: "account/tx", Version: "1"}`（金额为 uint128 带引号十进制）。签名覆盖 `Shard`、`DstShard`、`Amount` 和费用、授权上限。签名后修改任一片号、删除 `Shard`，或用其他链的 ID 签名，链都会拒绝。
- **片号必须显式给出**：`balance`、`fees`、`transfer`、`deploy`、`call`、`receipt` 缺少 `--shard` 时直接报错，从不默认为 0；超出平台范围的片号同样报错。
- 不给 `--dst-shard` 就是链内转账。跨片转账必须指定相邻目的片，例如 `--shard 1 --dst-shard 2`。分片编号使用 uint64，从 1 开始，0 专用于纯单链。
- **非法片号提前拒绝**：显式负值（如 `--shard -1`、`--dst-shard -2`）一律拒绝，`deploy`、`call` 带 `--dst-shard` 也拒绝。这些检查都在任何请求、签名或广播之前完成。`--dst-shard` 必须不同于 `--shard`，目的地址可以是自己。

## 费用

支持固定价和[分片动态费率](dynamic-fees.md)。动态片每 60 块独立调价，默认授权上限在当前预扣基础上增加 25% 并受最高价约束。钱包按 GasLimit × GasPrice 计算预扣，交易的 `--fee` 指定 MaxFee。高于报价的部分不预扣。跨片仅在执行链收费。普通转账使用 1 Gas，注册候选人使用 4 Gas，委托使用 2 Gas，建片使用 4 加成员数。详见[系统合约计费表](system-contracts.md#gas-计量)。

调用合约可用 `--allowance` 指定本笔授权。普通转账无需授权，跨片、质押和建片命令按本金构造授权。SDK 的 QuoteAndSign 保留传入的 Allowance。

## 命令

| 命令 | 作用 |
| --- | --- |
| `create` / `address` | 在 keystore 新建密钥，或显示地址（所有链相同） |
| `platform [--out f]` | 从网关读取分片数、各链 Network、ShardChainID 和费表；`--out` 保存为离线签名用的平台文件 |
| `fees --shard k` / `fees --all` | 显示一条链或所有链的费表 |
| `balance --shard k` / `balance --all` | 查询一条链或所有链上的余额和 nonce；`balance` 为最小单位十进制字符串，`balanceCoins` 为整币展示 |
| `transfer --shard k --to a --amount n [--fee f] [--dst-shard d]` | 不带 `--dst-shard` 时是链内转账；带上则是跨片转账，在 k 扣款，在 d 全额入账。`n`、`f` 为最小单位整数（1 枚 = 10¹⁸），或带 `coin` 后缀的整币如 `1.25coin`；无后缀的小数直接拒绝 |
| `compile --source f --out pkg` | 把 Go 合约源码编译成合约包（链下工具，节点不编译） |
| `deploy --shard k --package pkg --gas g [--fee f]` | 在链 k 部署，提交前即输出代码地址。同一包在每条链上地址相同、状态各自独立；同链重复部署同一代码会回滚 |
| `call --shard k --contract a --function f [--arg type:value]... --gas g [--fee f] [--allowance n] [--result type]` | 在链 k 调用合约；`--result` 按类型解码返回值 |
| `submit --file f` | 提交离线签好的交易（按签名数据中的 `Shard` 路由；跨片时从签名数据中读取目的链、收款方和金额） |
| `tx --id [--shard k]` / `receipt --id --shard k [--wait]` | 查询交易状态和回执（转账回执，或合约的 status、gasUsed、fee、refund、events、output） |
| `finality --shard k --height h` | 查询该高度规范块和已安装的终局检查点 |
| `track --origin k --id tx [--wait --until included\|arrived\|final]` | 按源链和原交易 ID 跟踪相邻分片转账，见下文 |

通用参数：`--keystore`、`--key`、`--api`（网关地址）、`--wait`、`--timeout`、`--observe-timeout`、`--until`。

**两个超时**：
- `--timeout`（默认 2 分钟）：请求，以及等待执行链确认；
- `--observe-timeout`（默认 10 分钟）：执行链确认之后跨片跟踪的独立预算，`track --wait` 也用它。

两者不叠加截断：跟踪不受 `--timeout` 限制。当前仅支持直接邻片。普通 PoA 在 K=30、2 秒一槽时延迟 60 秒。[BatchBFT](../../protocol/composed/batchbft/README.md#新链时序)默认延迟 300 秒。跟踪预算默认 10 分钟，需给同步和终局留出时间，超时后可继续按 ID 查询。实网脚本用 `WAIT_TIMEOUT`、`OBSERVE_TIMEOUT` 分别传入这两个值。

**等待参数先校验**：`--until`（`included`/`arrived`/`final`）和两个超时在签名、提交之前校验，拼错时不会发出任何交易。片号参数（`--shard`、`--dst-shard`、`--origin`）使用 uint64，超出范围时由参数解析器拒绝。

**`--wait`**：等待执行链确认，并打印回执。对跨片转账，再按 `--until`（默认 `arrived`）跟踪，在 `--observe-timeout` 内输出 `transfer` 字段（同 `track`）。网关没有 S6 接口时，退回下面的余额观察。

## 跨片转账跟踪

当前网关的 `GET /v1/transfers/{origin}/{tx}` 支持相邻片转账。`origin` 从 1 开始，`tx` 是 64 位十六进制交易 ID。网关从源片已有的执行回执读取消息，核对平台、源片、交易 ID 和目的片，并确认源块仍在规范链上。目的片在源槽 + K 的规范块必须沿正确方向引用该源块哈希。节点执行这个块时会处理该方向的整批入站消息，因此网关可以据此判断到账，无需向源片回发跨片回执。

**统一回执。** 转账、部署和调用的 JSON 均直接读取 receipt.status、receipt.fee 和 receipt.gasUsed。合约地址为 receipt.contract，原始输出为 receipt.output，指定解码类型后另有 receipt.result。

**目标执行证据。** 网关按源回执定位消息，核对目标块的源块引用、来源列表和目标片指定快照的 MessageResult。列表来自配置的节点，区块头不单独承诺方向列表根。详见[跨片查询](cross-shard.md#按-messageid-查询)。

| 情况 | 网关应答 | 钱包 |
|---|---|---|
| 源片或目的片节点不可达、源端列表或目标结果不可读 | `incomplete`，该跳 `error` | 不算撤销 |
| 源回执指向的块已不在规范链 | `incomplete`，源跳 `conflict` | 撤销此前的“已到账” |
| 源回执不存在 | `unknown` | 有此前核验记录时才可判断撤销 |
| 目的块引用了另一源块 | `incomplete`，目的跳 `conflict` | 撤销，不算到账 |
| 交易在新分支重新上链并被引用 | `credited`，块哈希变化 | 记为重新到账 |

**索引与状态。** [源片本地索引](data-structures.md#本地消息索引)从规范链回执重建，不进入状态根。网关通过源回执和源片出站列表核对消息，再读取目的片相应快照中的 MessageResult。该结果属于目的片共识状态。网关无状态，旧网关缺少接口并返回普通 404 时，钱包仅报告未经验证的余额观察。

节点 `GET /v1/chain/finality/{height}` 和网关 `GET /v1/shards/{id}/chain/finality/{height}` 返回同一结构。钱包可用 `gochainkit-wallet account finality --shard 1 --height 23` 查询。网关响应还需要匹配的 `X-Shard`。

| 字段 | 含义 |
|---|---|
| `shard`、`height`、`block` | 片号、十进制字符串高度和该高度的规范块 ID。跟踪交易时必须核对包含块 ID |
| `checkpointHeight`、`checkpoint` | 同一账本视图中已发布的终局高度和区块 ID。高度 0 且 ID 非空表示创世锚点。ID 为空表示没有外部终局记录 |
| `final` | 只有非空检查点覆盖指定规范块才为 true。高度不存在返回 404，读取失败或接口不可用时视为未知 |

查询信任配置的完整节点。节点在发布和恢复时验证决议，客户端没有独立验签。网关按每跳的分片、高度和处理块 ID 核对 `hops[].finality`，两端均终局才返回 `final=true`。两片可在不同时间读取。普通分片 PoA 的签名确认不计作终局，使用默认的 `--until arrived`。BatchBFT 可用 `--until final`。升级时先更新节点，再更新网关及客户端。
全局槽号为分片激活槽加本地高度，查询目标块时需要减去目标片激活槽。

[钱包客户端](../../client/gateway/track.go)检查 `credited` 的证据。至少需要源、目的两端，首尾片号须匹配，每跳均需 verified、found、非空处理块且无错误或冲突。到账证据矛盾时降为 `incomplete`。已验证到账但缺少终局记录时保留 `arrived`，包括仅返回布尔标志的旧网关。单次证据不足不能断定回滚。默认等待到 `arrived`，显式选择 `--until final` 才等待网关核实两端的[终局决议](finality.md)。

**整体状态**（网关）与**钱包阶段**：

| 网关 `status` | `final` | 钱包 `stage` | 含义 |
| --- | --- | --- | --- |
| `unknown` | — | `unknown` | 源链规范链上没有这笔发出：未包含，或已被回滚 |
| `in_flight`，首跳已核验 | — | `included` | 已包含：源链已扣款，尚未核实目标片入账 |
| `in_flight`，无已核验跳 | — | `in_flight` | 尚无可核验的跳 |
| `incomplete` | — | `incomplete` | 某跳读不到或记录冲突（如处于另一分支），通常是暂时状态 |
| `credited` | false | `arrived` | 已到账：目的片已入账，尚未核实两端终局 |
| `credited` | true | `final` | 已到账且两端检查点均已覆盖处理块 |

**每一跳**区分两个块：
- `block`、`height`、`actualSlot`：处理这条消息的块，以及计划槽 `slot`（源槽 + i×K）；
- `at`：该链作答时的快照（链头）。

链头前进时 `at` 会变，但 `block` 不变；重组会替换 `block`。

**撤销与重新到账**：`track --wait` 和跨片 `--wait` 会轮询，并在 `history` 中记录每次阶段或处理块的变化。
- `revoked`：之前核验过的某一跳，现在读到了但不再核验，或者处理块换了。这说明之前的包含或到账已不在规范链上。只是读不到（`error`）不算撤销。
- `arrivalRevoked`：被撤销的视图之前已到账（每一跳都已核验）。只撤销了包含或部分路径时不设置。
- `recredited`：已到账被撤销之后，在新分支上再次到账（重放后的状态）。此时 `blocks` 给出新分支的处理块。如果一次轮询之间直接从旧块的到账变成新块的到账，同一事件会同时带 `revoked`、`arrivalRevoked` 和 `recredited`。旧分支只包含、从未到账时，新分支上的到账是首次到账，不标 `recredited`。

网关返回的视图必须属于所查的交易：响应里的 `origin` 和 `tx` 与请求不一致时，钱包报错，不会把另一笔交易的状态或确认当成本笔。

`reached` 表示是否在窗口内达到 `--until` 指定的阶段；没达到时返回最后一次视图，不报错。

## S6 之前的余额观察

网关没有 S6 接口时，跨片 `--wait` **不判定到账**，只报告目的链余额的变化。提交前记下目的链上收款方的余额，源链确认后在 `--observe-timeout` 内采样，输出 `destination` 字段：
- 目的链、收款方，以及到账时应入账的全额 `amount`；
- 采样前后余额 `balanceBefore`、`balanceAfter`，以及差值 `increase`（可为负）；
- `observation`：`balance_increase_observed` 表示余额至少增加了 `amount`，`no_increase_observed` 表示窗口内没有看到；
- `verified` 恒为 `false`，`note` 说明这是未与交易绑定的余额变化。

余额不与交易绑定，所以这只是观察，不是这笔交易的到账结论：
- 本笔仍在途或已被回滚时，另一笔同额转入也会表现为余额增加；
- 到账后同块支出会让增加不可见；
- 窗口结束也不代表未到账。

有 S6 接口时，钱包按上文逐跳跟踪，不再使用余额观察。

### 并发签名、重播与手续费替换

多进程使用同一台机器上的同一私有 `--outbox` 目录，按签名链、分片和发送地址分别加锁。每个账户独立使用 Bolt 文件。队列保存可广播的交易及重播进度，不保存私钥。不要混用独立目录、未启用队列的发送进程、离线签名器或不同机器的本地副本。它们无法共享 nonce 预留。目录应仅允许钱包用户访问。

```sh
# 两次发送可以并行，共用一个账户队列
gochainkit-wallet account transfer --api "$API" --key alice --shard 1 --to "$BOB" --amount 100 --outbox "$QUEUE" &
gochainkit-wallet account transfer --api "$API" --key alice --shard 1 --to "$CAROL" --amount 50 --outbox "$QUEUE" &
wait
gochainkit-wallet account pending --api "$API" --shard 1 --address "$ALICE" --outbox "$QUEUE"

# 后台进程只需地址和队列，不读取签名密钥。省略 --watch 只检查一次
gochainkit-wallet account replay --api "$API" --shard 1 --address "$ALICE" --outbox "$QUEUE" --watch --timeout 1h

# 例如把本地仍待处理的 nonce 7 的手续费上限从 11 提至 13
gochainkit-wallet account bump --api "$API" --shard 1 --key alice --outbox "$QUEUE" --nonce 7 --fee 13
```

- 在线签名从链上 nonce 后的 64 个位置选最小空位，也可显式指定窗口内的空位。分配、签名和入队在同一数据库事务中完成，签名失败不占位。先提交队列再广播，命令报错后先查 `pending`，避免把同一笔付款作为新交易再签一次。队列模式与 `--offline`、`--platform`、`--save-signed` 互斥。
- 每次管理队列都按链上已消耗的 nonce 清理记录。网关报告的 nonce 回退时停止分配，等待可信链头追平。队列清空只代表 nonce 已消耗，请按原交易 ID 核对回执和终局状态。重组后已清理的签名不会自动恢复。
- 自动重播需要运行 `replay --watch`，默认运行两分钟，每五秒检查一次。初次等待五秒，之后最短间隔 10、20、40、80 秒，最多重播五次。只在原片返回 HTTP 404 且错误码为 `not_found` 时重发原签名，查询失败、pending 或 confirmed 均不会发送。尝试次数在发送前持久化，多个重播进程共享额度。明确的 4xx 拒绝（408、429 除外）暂停该条目。达到上限显示 exhausted，暂停显示 paused。先检查拒绝原因和链上状态，费率不足可用 bump。
- `bump` 仅适用于此队列的原生账户交易。上限至少增加 10%，不足一个最小单位向上取整。钱包重新签署相同内容，交易 ID 会改变，旧记录不再自动重播。已在其他节点传播的旧交易仍可能先上链。实际费用仍按 gas 用量和链上价格结算，提高上限不保证加速。跨片交易请使用实际被收录的 ID 跟踪。
- SDK 可以使用 `wallet/account.Outbox` 注入共享事务存储，通过 `Prepare` 预留和签名，通过 `Pending`、`Claim`、`Pause` 协调重播。调用方负责网络查询和调度。

**提交恢复**　在线签名时加 `--save-signed tx.json`，钱包会在广播前以 0600 权限新建并同步文件。文件已存在或保存失败时终止发送。文件含可广播的签名交易，请限制访问。未启用队列时默认不保存。普通模式的自动 nonce 只读取链上状态，连续发送请等待上一笔确认，或自行指定连续的 `--nonce`。

账户 CLI、账户 SDK 和 UTXO CLI 在提交超时、连接中断、HTTP 408 或 5xx 时，最多额外用 5 秒按原交易 ID 回查一次。账户交易只查原分片。查到 pending 或 confirmed 才恢复为已提交，二者都不保证执行成功或跨片结算完成。无法核实时返回 `httpapi.ErrSubmissionUnknown`，不会自动重签或重发。先按原 ID 查询，确认需要重播时使用 `gochainkit-wallet account submit --api "$API" --file tx.json --wait`。等待回执时如区块位置变化、暂缺回执或查询短暂失败，会重新读取交易位置，连续失败三次返回错误。

**离线签名**：`transfer|deploy|call --offline --platform platform.json --shard k --nonce n` 只签名、打印已签交易，不访问网络。之后可在联网机器上执行 `submit --file`。未启用队列且不加 `--offline` 时，nonce 取网关返回的该链账户 nonce + 1。

## 可执行示例

快速演示使用临时目录，启动两个分片，每片 7 个节点。测试账户每片初始余额 100 枚。用同一账户从分片 1 向分片 2 转账 2⁶⁴ 个最小单位，源片扣除 18446744073709551617（含手续费 1），目标片增加 18446744073709551616。只有源片的 nonce 递增。

```sh
QUICK=1 VALIDATORS=7 bash scripts/shard-wallet-demo.sh
```

运行结束后脚本停止节点，打印最终余额文件 `reports/balances.json` 的路径。脚本同时检查逐笔查询返回 `credited`、转账金额、目标片、双方余额和 nonce。到账后，脚本会停止全部节点和网关并在原数据上重启，要求逐笔查询返回相同的源块、目的块、金额，余额和 nonce 也不变（`RESTART=0` 可跳过）。

快速和完整演示都会在重启检查前模拟目标片读取失败。设置 `READ_FAILURE=0` 可跳过该步骤，`RESTART=0` 只跳过整网重启。

普通 PoA 演示核对 `arrived`。终局演示使用 `BATCHBFT=1 QUICK=1 bash scripts/shard-wallet-demo.sh`，每片 21 名成员，默认邻片延迟 120 秒。它要求两端均有已安装决议，并保存首次达到 `final` 的响应。

1. 停止目标片后，网关和钱包应报告 `incomplete`，源跳仍在原块中核验，目标跳报告读取错误。
2. 恢复后核对原处理块、金额、余额和 nonce。钱包应恢复到对应模式的阶段，且无撤销或重复到账。
3. 完整演示还检查离线签名、反向转账和合约调用。成功和失败调用都核对目标执行结果，BatchBFT 额外检查两跳终局。

`make shard-e2e-test` 可离线运行模拟网关与重启检查的回归测试，不启动节点。

```sh
scripts/shard-wallet-demo.sh     # DEMO_DIR=data/wallet-demo VALIDATORS=4 DELAY_SECONDS=4
```

脚本会：
1. 构建程序；
2. 用 `init --contracts --delay-seconds 4 --fee 1:1 --fee 2:2` 初始化 2 条链并启动。两条链费率不同：链 1 为 gas 1，链 2 为 gas 2；邻片引用延迟 K=2 槽；
3. 启动网关；
4. 逐条打印并执行钱包命令，任一结果不符合预期即失败退出。

所有测试账户使用同一组密钥，在每条链上都有创世余额。报告写到 `$DEMO_DIR/reports/wallet-demo.json`。

脚本以片 1 和片 2 验证本片转账、离线签名、双向跨片、停片与恢复、重复部署、同地址独立状态及目标调用回滚。片 1 和片 2 每 Gas 分别收取 1 和 2 个最小单位。跨片转账使用 1 Gas，费用只从源片扣除。

使用 `go test ./cmd/gochainkit-shard/platform -run TestInitFees` 验证初始化费表和绑定。早期演练见[历史记录](../archive/wallet-2026-12-14.md)。
