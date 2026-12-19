# 分片账户钱包（分片 07，账户 v9）

`gochainkit-wallet account` 是分片平台的账户钱包。按账户 v9（[protocol.md](protocol.md) D4）：每个分片都是独立的链，同一密钥在每条链上各有一个独立账户，余额、nonce 和合约状态互不相干。

- 每笔交易都由用户显式指定执行链（`--shard`），跨片转账另外指定目的链（`--dst-shard`）。
- 费用按执行链的费表报价。
- 跨片转账由目的链按块自动入账（S4），不需要 Relay、Claim，也不需要收款方签名。
- 钱包不从地址推导分片。合约地址只由代码决定，各链相同（[contracts.md](contracts.md)）。

原有的 `gochainkit-wallet create|send|...` 命令仍服务 UTXO 节点，保持不变。

## 在 Go 中复用账户钱包

- 用 `client/gateway` 的 `Gateway{BaseURL: url, HTTP: client}` 查询平台。签名域、费表和签名信封定义在 `cap/query/account`。离线加载快照后先调用 `Platform.Validate()`。
- 向 `wallet/account` 的 `accountwallet.New(ctx, signer)` 传入 `cap/signer.Signer`。用 `Transfer`、`Deploy` 或 `Call` 构造交易，用 `accountwallet.Quote` 估算费用，或直接用 `QuoteAndSign` 报价并签名。费用覆盖值传 `nil` 时使用最低报价。
- 用 `accountwallet.DecodeSigned` 检查离线签名交易。在线提交时调用 `Gateway.Submit`，用 `Wait` 等待源链确认，再用 `client/account` 的 `accountclient.DecodeReceipt` 解码回执。跨片转账用 `Track` 按交易 ID 跟踪，跨片委托用 `accountclient.WaitVote` 获取结果。

UTXO 钱包由 `client/utxo` 查询余额和提交交易，`wallet/utxo` 根据已取得的可用输出离线构造并签名，返回交易 ID 和编码后的数据。

## 安全约束

- **私钥不离开钱包**：密钥保存在加密 keystore 中，口令通过 `GOCHAINKIT_KEYSTORE_PASSWORD` 提供。签名经 `keystore/signer` 完成：每次签名时临时解密，签完即清除。CLI 不提供导出私钥的命令，输出中也不含私钥。
- **签名域**：`Domain{Chain: ShardChainID(--shard), Purpose: "account/tx", Version: "8"}`（v4 起金额为 uint128 带引号十进制）。签名覆盖 `Shard`、`DstShard`、`Amount` 和 `Fee`。签名后修改任一片号、删除 `Shard`，或用其他链的 ID 签名，链都会拒绝。
- **片号必须显式给出**：`balance`、`fees`、`transfer`、`deploy`、`call`、`receipt` 缺少 `--shard` 时直接报错，从不默认为 0；超出平台范围的片号同样报错。
- 不给 `--dst-shard` 就是链内转账。跨片转账必须指定相邻目的片，例如 `--shard 1 --dst-shard 2`。分片编号使用 uint64，从 1 开始，0 专用于纯单链。
- **非法片号提前拒绝**：显式负值（如 `--shard -1`、`--dst-shard -2`）一律拒绝，`deploy`、`call` 带 `--dst-shard` 也拒绝。这些检查都在任何请求、签名或广播之前完成。`--dst-shard` 必须不同于 `--shard`，目的地址可以是自己。

## 费用

每条链有独立费表（S4 的 `account.FeeTable`，按本链高度分版本），包含：

- `transfer`：链内转账最低费；
- `crossTransfer`：跨片转账最低费；
- `gasPrice` 为合约 Gas 单价。为 0 时采用运行时价格，标准分片节点与钱包默认使用 1。

网关的 `GET /v1/fees?shard=k` 返回该链清单中的初始项。`platform` 会把各链费表一并写入平台文件，离线签名也能按链报价。

钱包报价与节点准入共用 `account.MinimumFee` 的计费规则。系统调用按注册的方法和目的分片定价，无法解码的系统调用会返回错误。自定义节点若修改了运行时 Gas 单价，应在清单中显式填写相同的非零单价，或在集成 SDK 时向 `account.MinimumFee` 传入实际单价。离线钱包无法从零值推断自定义价格。

- **默认报价**：不给 `--fee` 时，钱包按执行链报价：链内转账用 `transfer`，跨片转账用 `crossTransfer`，合约用 `gas × gasPrice` 作为费用上限。
- **显式费用**：给出的 `--fee` 低于报价时，在签名前拒绝（链也会拒收）；不低于报价时按给出的值签名。
- **只在执行链收费**：跨片转账只在执行链收费，目的链全额入账，中间各片也不收费。合约结算按 `gasUsed × 该链 gasPrice` 收费，余下的费用上限退还。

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
| `call --shard k --contract a --function f [--arg type:value]... --gas g [--fee f] [--result type]` | 在链 k 调用合约；`--result` 按类型解码返回值 |
| `submit --file f` | 提交离线签好的交易（按签名数据中的 `Shard` 路由；跨片时从签名数据中读取目的链、收款方和金额） |
| `tx --id [--shard k]` / `receipt --id --shard k [--wait]` | 查询交易状态和回执（转账回执，或合约的 status、gasUsed、fee、refund、events、output） |
| `track --origin k --id tx [--wait --until included\|arrived\|final]` | 按源链和原交易 ID 逐跳跟踪跨片转账（S6），见下文 |

通用参数：`--keystore`、`--key`、`--api`（网关地址）、`--wait`、`--timeout`、`--observe-timeout`、`--until`。

**两个超时**：
- `--timeout`（默认 2 分钟）：请求，以及等待执行链确认；
- `--observe-timeout`（默认 10 分钟）：执行链确认之后跨片跟踪的独立预算，`track --wait` 也用它。

两者不叠加截断：跟踪不受 `--timeout` 限制。每一跳要晚 K 个槽，以 K=30、2 秒一槽为例，四跳到达目的链需要 240 秒，再加终局延迟，所以跟踪预算默认取 10 分钟。实网脚本用 `WAIT_TIMEOUT`、`OBSERVE_TIMEOUT` 分别传入这两个值。

**等待参数先校验**：`--until`（`included`/`arrived`/`final`）和两个超时在签名、提交之前校验，拼错时不会发出任何交易。片号参数（`--shard`、`--dst-shard`、`--origin`）超出 32 位时，在转换前拒绝。

**`--wait`**：等待执行链确认，并打印回执。对跨片转账，再按 `--until`（默认 `arrived`）跟踪，在 `--observe-timeout` 内输出 `transfer` 字段（同 `track`）。网关没有 S6 接口时，退回下面的余额观察。

## 跨片转账跟踪（S6）

当前网关的 `GET /v1/transfers/{origin}/{tx}` 支持相邻片转账。`origin` 从 1 开始，`tx` 是 64 位十六进制交易 ID。网关从源片已有的执行回执读取消息，核对平台、源片、交易 ID 和目的片，并确认源块仍在规范链上。目的片在源槽 + K 的规范块必须沿正确方向引用该源块哈希。节点执行这个块时会处理该方向的整批入站消息，因此网关可以据此判断到账，无需向源片回发跨片回执。

**统一回执。** 转账、部署和调用的 JSON 均直接读取 receipt.status、receipt.fee 和 receipt.gasUsed。合约地址为 receipt.contract，原始输出为 receipt.output，指定解码类型后另有 receipt.result。

**目标执行证据。** 网关按源回执定位消息，核对目标块的源块引用、来源列表和目标片指定快照的 MessageResult。列表来自配置的节点，区块头不单独承诺方向列表根。详见[跨片查询](cross-shard.md#按-messageid-查询)。

| 情况 | 网关应答 | 钱包 |
|---|---|---|
| 源片或目的片节点不可达、消息批次读不到或与根不符 | `incomplete`，该跳 `error` | 不算撤销 |
| 源回执指向的块已不在规范链 | `incomplete`，源跳 `conflict` | 撤销此前的“已到账” |
| 源回执不存在（交易已回滚） | `unknown` | 撤销 |
| 目的块引用了另一源块，或已承诺的批次不含本消息 | `incomplete`，目的跳 `conflict` | 撤销，不算到账 |
| 交易在新分支重新上链并被引用 | `credited`，块哈希变化 | 记为重新到账 |

**存储与兼容。** 查询不新增任何共识状态或节点索引，只读取各节点本来就保存的数据：源片的交易回执索引、两片按高度的规范块、目的片存档的邻片消息批次（源片自身也能从区块和回执重建）。因此状态根不变，存储随区块线性增长，不会因查询无界膨胀；节点和网关重启后答案不变，网关本身无状态。响应格式沿用钱包已有的 `TransferStatus`。没有该接口的旧网关返回普通 404，钱包退回余额观察，只报未经验证的余额变化。

查询仍信任配置的完整节点：网关核对哈希链，但不独立验证签名和终局证书。两片各自以查询时的链头为准，快照时间可能不同。只有两个链头的现有 PoA 终局信息都覆盖相应处理块，才返回 `final=true`。当前清单中所有分片均从槽 0 激活，槽号等于高度。

**整体状态**（网关）与**钱包阶段**：

| 网关 `status` | `final` | 钱包 `stage` | 含义 |
| --- | --- | --- | --- |
| `unknown` | — | `unknown` | 源链规范链上没有这笔发出：未包含，或已被回滚 |
| `in_flight`，首跳已核验 | — | `included` | 已包含：源链已扣款，其余跳尚未处理 |
| `in_flight`，无已核验跳 | — | `in_flight` | 尚无可核验的跳 |
| `incomplete` | — | `incomplete` | 某跳读不到或记录冲突（如处于另一分支），通常是暂时状态 |
| `credited` | false | `arrived` | 已到账：每一跳都已核验，目的链已入账，尚未全部终局 |
| `credited` | true | `final` | 已终局：已到账，且每一跳的处理块在各自链上都已终局 |

**每一跳**区分两个块：
- `block`、`height`、`actualSlot`：处理这条消息的块，以及计划槽 `slot`（源槽 + i×K）；
- `at`：该链作答时的快照（链头）。

链头前进时 `at` 会变，但 `block` 不变；重组会替换 `block`。

**撤销与重新到账**：`track --wait` 和跨片 `--wait` 会轮询，并在 `history` 中记录每次阶段或处理块的变化。
- `revoked`：之前核验过的某一跳，现在读到了但不再核验，或者处理块换了。这说明之前的包含或到账已不在规范链上。只是读不到（`error`）不算撤销。
- `arrivalRevoked`：被撤销的视图之前已到账（每一跳都已核验）。只撤销了包含或部分路径时不设置。
- `recredited`：已到账被撤销之后，在新分支上再次到账（重放后的状态）。此时 `blocks` 给出新分支的处理块。如果一次轮询之间直接从旧块的到账变成新块的到账，同一事件会同时带 `revoked`、`arrivalRevoked` 和 `recredited`。旧分支只包含、从未到账时，新分支上的到账是首次到账，不标 `recredited`。

网关返回的视图必须属于所查的交易：响应里的 `origin` 和 `tx` 与请求不一致时，钱包报错，不会把另一笔交易的状态或终局当成本笔。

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

**离线签名**：`transfer|deploy|call --offline --platform platform.json --shard k --nonce n` 只签名、打印已签交易，不访问网络。之后可在联网机器上执行 `submit --file`。不加 `--offline` 时，nonce 取网关返回的该链账户 nonce + 1。

## 可执行示例

快速演示使用临时目录，启动两个分片，每片 7 个节点。测试账户每片初始余额 100 枚。用同一账户从分片 1 向分片 2 转账 2⁶⁴ 个最小单位，源片扣除 18446744073709551619（含手续费 3），目标片增加 18446744073709551616。只有源片的 nonce 递增。

```sh
QUICK=1 VALIDATORS=7 bash scripts/shard-wallet-demo.sh
```

运行结束后脚本停止节点，打印最终余额文件 `reports/balances.json` 的路径。脚本同时检查逐笔查询返回 `credited`、转账金额、目标片、双方余额和 nonce。到账后，脚本会停止全部节点和网关并在原数据上重启，要求逐笔查询返回相同的源块、目的块、金额，余额和 nonce 也不变（`RESTART=0` 可跳过）。

快速和完整演示都会在重启检查前模拟目标片读取失败。设置 `READ_FAILURE=0` 可跳过该步骤，`RESTART=0` 只跳过整网重启。

1. 等待 1 → 2 转账终局。首次读取已经是 `final` 也有效。脚本把第一次确认终局的响应保存为 `reports/transfer-1-evidence.json.final`。
2. 停掉分片 2 的全部成员。网关应返回 `incomplete`，只有目标跳带读取错误，源跳仍在原块中核验且保持终局。钱包单次读取也应为 `incomplete`，无撤销标记。停机尚未生效时，原块的相同终局结果可以重试，不能单独作为读取失败的证据。
3. 恢复分片 2 后，原处理块必须仍已终局，钱包读取为 `final`，无撤销或重新到账标记，余额和 nonce 不变。保留 `reports/transfer-1-unreadable.json`、`reports/track-1-unreadable.json`、`reports/transfer-1-recovered.json` 和 `reports/track-1-recovered.json`。

目标片恢复或整网重启时，连接失败、目标跳明确不可读可以重试。已确认终局的转账如果再出现可读的同块未终局响应，脚本立即失败并保留第一次异常。副本落后也可能产生这种现象，需结合各节点的终局检查点再判断是否发生链上回退。

完整演示还包括离线签名、反向转账和合约调用。每笔转账分别保存到账和终局证据，重启前后对照两跳的角色、槽、高度和处理块。即使设置 `RESTART=0`，仍须验证原处理块已终局。合约调用成功和失败都要核对目标执行结果，并等到两跳均终局。报告保存在 `reports/transfer-<源片>-*.json`、`reports/ping-final.json` 和 `reports/pong-failed-final.json`。

`make shard-e2e-test` 可离线运行模拟网关与重启检查的回归测试，不启动节点。

```sh
scripts/shard-wallet-demo.sh     # DEMO_DIR=data/wallet-demo VALIDATORS=4 DELAY_SECONDS=4
```

脚本会：
1. 构建程序；
2. 用 `init --contracts --delay-seconds 4 --fee 1:1:3:1 --fee 2:2:5:2` 初始化 2 条链并启动。两条链费率不同：链 1 为 1/3/gas 1，链 2 为 2/5/gas 2；邻片引用延迟 K=2 槽；
3. 启动网关；
4. 逐条打印并执行钱包命令，任一结果不符合预期即失败退出。

所有测试账户使用同一组密钥，在每条链上都有创世余额。报告写到 `$DEMO_DIR/reports/wallet-demo.json`。

> 以下为旧版零起始编号的历史结果。

2026-12-14 在本机（main 9816926 + 本分支，2 链 × 1 节点）一次跑通，10 项检查全部通过（跨片一项按修正后的“未验证观察”口径复跑）：

| 检查 | 结果 |
| --- | --- |
| 平台、费表、同一地址查询所有链 | `fees --all` 返回两链不同费表；`balance --all` 列出各链余额和 nonce |
| 链 0 转账，不给 `--fee` | 按链 0 报价收费 1；链 0 余额减少 101，nonce 变为 1；链 1 账户不变 |
| 离线签名后在链 1 提交 | 按平台文件中的链 1 费表报价收费 2；签名阶段不访问网络；提交后确认 |
| 缺少 `--shard`；`--fee` 低于执行链报价 | CLI 在签名前报错（链 1 转账给 1 低于 2；链 0 跨片给 2 低于 3） |
| 重复提交已确认交易；复用 nonce | 钱包报 `duplicate transaction`；链返回 422 |
| 签名后改 `Shard`、删 `Shard`、改 `DstShard`；用链 1 的 ID 签链 0 的交易 | 直接发给网关，均为 4xx，由链拒绝 |
| 链 0 的交易直接投给链 1 节点 | 421 `{"code":"wrong_shard","expected":0}` |
| 跨片转给自己，链 0 → 链 1，50 | 链 0 收费 3、扣 53、nonce +1；链 1 余额 +50、nonce 不变；钱包输出 `observation` = balance_increase_observed、`verified` = false |
| 跨片转给自己，链 1 → 链 0，20（显式目的链 0） | 链 1 收费 5、扣 25、nonce +1；链 0 余额 +20、nonce 不变 |
| 同一合约部署到两条链 | 地址不同，都与钱包预先算出的一致；费用上限分别为 gas×1、gas×2，回执 fee = gasUsed × 该链 gasPrice |
| 两链独立调用 | 链 0 `Incr(5)`、链 1 `Incr(7)`；链 0 `Fail(99)` revert；之后链 0 `Count`=5、链 1 `Count`=7；在链 1 调用链 0 的合约失败 |

单元测试（`go test ./cmd/gochainkit-wallet`）覆盖：
- 同一密钥签三条链，只有指定链接受，其他链返回 `WrongShardError{Expected}`；
- 改 `Shard`、删 `Shard`、改或删 `DstShard`、用他链 ID 签名都被拒；跨片转给自己可接受；
- 同一包在两条链得到不同地址，与节点派生一致，指定 Salt 会改变地址；
- 片号按是否出现判断（`TestChainFlagsByPresence`）；
- 按执行链报价（`TestFeesQuotedByExecutingChain`）：链内、跨片、合约在两链的不同报价；显式费用不低于报价时照用，低于报价时在签名前拒绝、不提交；同一地址双向跨片时只收源链费用；
- 目的链观察不误报（`TestDestinationObservationNeverClaimsArrival`）：本笔在途时的无关同额转入、到账后同块支出、观察窗口超时，三种情况都如实报告余额变化，`verified` 为 false，从不输出 credited；余额下降报为负值；
- `Quote` 对平台外片号返回错误、不 panic，Gas 乘价格溢出报错（`TestQuoteRejectsUnknownShard`）；
- `balance --all`、离线签名零请求、重复提交报错。

`go test ./cmd/gochainkit-shard` 的 `TestInitFees` 覆盖：`--fee` 写入清单和节点配置、进入链绑定，以及格式错误、重复、越界的取值在生成任何文件前被拒。

## 已知问题（不在钱包）

- **邻片引用遇到分叉时节点退出（S5）**：在 2 链 × 4 节点上运行同一示例，前 9 项通过。部署 4.8 MB 合约前后，每条链各有 2 个成员退出：
  - 链 0：`link 1: shard 1@21 references another branch of this shard at slot 19`；
  - 链 1：`link 0 reference 0@20 invalid: shard 0 block … does not extend the previous reference …`。

  即源链在槽 19、20 附近改选后，引用了旧分支的邻片块使节点直接停机，没有联动回滚。这属于 S5（跨片改选、联动回滚与恢复）。日志已附在任务卡片上。
- **合约首调超时会让节点退出**：`contract/vm` 默认执行超时 30 s，首次调用包含 4.8 MB Wasm 的编译。本机高负载（负载平均值 70–80）时曾超时；按 D18，节点进程退出，交易池里的交易丢失。本次负载约 8 时没有复现。
- **网关账户查询**：S1 之后，网关的 `GET /v1/accounts/{addr}` 需要 `?shard=`。钱包使用 `/v1/shards/{k}/accounts/{addr}`，两者等价。

## 与目标的差距

- **多跳跟踪的模拟测试**：`track` 和跨片 `--wait` 按 S6 草稿 #59（ab135d7）的 `GET /v1/transfers/{origin}/{tx}` 实现，并用模拟视图回归测试（`track_test.go`）覆盖：
  - 各阶段映射；
  - 源链回滚后重新到账；
  - 仅目的链回滚；
  - 直接换块：同一事件标撤销和重新到账，之后重复视图不再产生事件；
  - 旧分支只包含、未到账：新分支的到账（经过 unknown，或一次轮询直接切过去）都按首次到账报告，不标 `recredited`；
  - 网关返回另一笔交易（origin 或 tx 不符）时报错；
  - 跟踪预算独立于 `--timeout`；
  - 错误的等待参数和超过 32 位的片号在任何请求前被拒，`transfer`、`submit` 不广播；
  - 读不到不算撤销、冲突记录算撤销；
  - 链头前进不产生事件；
  - 命令参数和超时；
  - 无 S6 接口时回退，以及 JSON 404 不回退。

  S6（#57、#59）正式合入 main 后，再在真实多跳网络上联调，并在示例中补充多跳和重组演练。
