# 分片账户钱包（分片 07，账户 v3）

`gochainkit-wallet account` 是分片平台的账户钱包。按账户 v3（[protocol.md](protocol.md) D4）：每个分片都是独立的链，同一密钥在每条链上各有一个独立账户，余额、nonce 和合约状态互不相干。每笔交易都由用户显式指定执行链（`--shard`），跨片转账另外指定目的链（`--dst-shard`）。钱包不再从地址推导分片，也不为合约地址搜索 Salt。原有的 `gochainkit-wallet create|send|...` 命令仍服务 UTXO 节点，保持不变。

## 安全约束

- **私钥不离开钱包**：密钥保存在加密 keystore 中，口令通过 `GOCHAINKIT_KEYSTORE_PASSWORD` 提供。签名经 `keystore/signer` 完成：每次签名时临时解密，签完即清除。CLI 不提供导出私钥的命令，输出中也不含私钥。
- **签名域**：`Domain{Chain: ShardChainID(--shard), Purpose: "account/tx", Version: "3"}`。签名覆盖 `Shard` 和 `DstShard`：签名后修改任一片号、删除 `Shard`，或用其他链的 ID 签名，都会被拒绝。
- **片号必须显式给出**：`balance`、`transfer`、`deploy`、`call`、`receipt` 缺少 `--shard` 时直接报错，从不默认为 0；超出平台范围的片号同样报错。是否跨片只看参数是否出现，不看取值：不给 `--dst-shard` 就是链内转账，给出 `--dst-shard 0` 就是以链 0 为目的链。显式负值（如 `--shard -1`、`--dst-shard -2`）一律拒绝，`deploy`、`call` 带 `--dst-shard` 也拒绝，这些检查都在任何请求、签名或广播之前完成。`--dst-shard` 必须不同于 `--shard`；目的地址可以是自己。

## 命令

| 命令 | 作用 |
| --- | --- |
| `create` / `address` | 在 keystore 新建密钥，或显示地址（所有链相同） |
| `platform [--out f]` | 从网关读取分片数、各链 Network 和 ShardChainID；`--out` 保存为离线签名用的平台文件 |
| `balance --shard k` / `balance --all` | 查询一条链或所有链上的余额和 nonce（经网关 `/v1/shards/{k}/accounts/{addr}`） |
| `transfer --shard k --to a --amount n [--fee f] [--dst-shard d]` | 不带 `--dst-shard` 时是链内转账；带上则是跨片转账，在 k 扣款，在 d 入账 |
| `compile --source f --out pkg` | 把 Go 合约源码编译成合约包（链下工具，节点不编译） |
| `deploy --shard k --package pkg --gas g [--fee f] [--salt hex32]` | 在链 k 部署，提交前即输出该链派生的合约地址。同一包在不同链部署得到不同地址 |
| `call --shard k --contract a --function f [--arg type:value]... --gas g [--fee f] [--result type]` | 在链 k 调用合约；`--result` 按类型解码返回值 |
| `submit --file f` | 提交离线签好的交易（按签名中的 `Shard` 路由） |
| `tx --id [--shard k]` / `receipt --id --shard k [--wait]` | 查询交易状态和回执（转账回执，或合约的 status、gasUsed、fee、refund、events、output） |

通用参数：`--keystore`、`--key`、`--api`（网关地址）、`--wait`（等待确认并打印回执）。合约交易的 `--fee` 是费用上限，默认等于 `gas × 1`；结算后多出的部分退还。

**离线签名**：`transfer|deploy|call --offline --platform platform.json --shard k --nonce n` 只签名、打印已签交易，不访问网络。之后可在联网机器上执行 `submit --file`。不加 `--offline` 时，nonce 取网关返回的该链账户 nonce + 1。

## 可执行示例

```sh
scripts/shard-wallet-demo.sh     # DEMO_DIR=data/wallet-demo SHARDS=2 VALIDATORS=4
```

脚本会：构建程序；`init --contracts` 初始化并启动网络；启动网关；逐条打印并执行钱包命令；任一结果不符合预期即失败退出。所有测试账户使用同一组密钥，在每条链上都有创世余额。报告写到 `$DEMO_DIR/reports/wallet-demo.json`。

2026-12-14 在本机（main 2ebe9ba + #46 + 本分支，2 链 × 1 节点）运行：

| 检查 | 结果 |
| --- | --- |
| 同一地址查询所有链 | `balance --all` 列出链 0、链 1 各自的余额和 nonce |
| 链 0 转账 | 确认；链 0 余额减少 amount+fee，nonce 变为 1；链 1 账户不变 |
| 离线签名后在链 1 提交 | 签名阶段不访问网络；提交后确认 |
| 缺少 `--shard` | CLI 报 `--shard required`，不签名 |
| 重复提交已确认交易 | 钱包报 `duplicate transaction ... not executed again` |
| 复用 nonce 的另一笔交易 | 422 |
| 签名后把 `Shard` 从 0 改为 1，或删除 `Shard` | 4xx，被拒 |
| 签名后修改 `DstShard` | 4xx，被拒 |
| 链 0 的交易直接投给链 1 节点 | 421 `{"code":"wrong_shard","expected":0}` |
| 用链 1 的 ID 签链 0 的交易 | 4xx，验签失败 |
| 跨片转给自己（0 → 1） | `xtransfer` 在链 0 确认，链 0 扣款 51，只有链 0 的 nonce 递增，链 1 nonce 不变 |
| 同一合约部署到两条链 | 两条链都部署成功，地址不同，且都与钱包预先算出的一致 |
| 两链独立调用 | 链 0 `Incr(5)`、链 1 `Incr(7)`；链 0 `Fail(99)` revert；之后链 0 `Count`=5、链 1 `Count`=7；在链 1 调用链 0 的合约失败 |

单元测试（`go test ./cmd/gochainkit-wallet`）覆盖：
- 同一密钥签三条链的交易，只有指定链接受，其他链返回 `WrongShardError{Expected}`；
- 改 `Shard`、删 `Shard`、改或删 `DstShard`、用他链 ID 签名都会被拒；跨片转给自己能被接受；
- 同一包在两条链得到不同地址，与节点派生一致，指定 Salt 会改变地址；
- CLI 缺片号报错，目的链与执行链相同报错，片号越界报错；
- 片号按是否出现判断：不给 `--dst-shard` 不签 DstShard；显式 0 会被签入；`--shard`、`--dst-shard` 为 -1 或 -2，以及合约命令带 `--dst-shard`，都在发出任何请求、签名或广播之前报错（`TestChainFlagsByPresence`）；
- `balance --all` 读取所有链；离线签名不发任何请求；重复提交报错；在线签名取所选链的 nonce。

## 已知问题

- **合约首调超时会让节点退出**：合约运行时 `contract/vm` 默认执行超时为 30 s，首次调用包含 4.8 MB Wasm 的编译。本机负载平均值 70–80（分片 04 的 21 节点压测在同机运行）时，首次调用两次超时。按 D18，`EXECUTION_TIMEOUT` 属于本地故障，节点进程会退出；交易池中的交易随进程丢失，重启后需要重新提交。示例中按此重启节点并重新提交，结果正确。这个问题属于合约运行时，建议评估是否把编译移出执行超时，或预热缓存。
- **网关账户查询**：`GET /v1/accounts/{addr}` 仍按地址归属路由，在 v3 下已无意义。钱包改用 `/v1/shards/{k}/accounts/{addr}`。该路由由网关所在的任务清理（S7）。

## 与目标的差距（依赖 S4、S6）

- **跨片到账**：`xtransfer` 目前只在源链确认扣款。目的链自动入账由 S4 实现；到账后示例将补充目的链余额校验。
- **各链费率**：S4 引入各链独立的最低费和 Gas 价格后，`balance` 和 `platform` 将展示每条链的费率，未显式给出 `--fee` 时按该链费率估算。
- **逐跳状态**：按源链和原交易 ID 查询各跳块哈希，区分已包含、已到账、已终局，以及重组撤销和重放后更新，都需要 S6 的查询接口。接口出来后在 `tx` 和 `receipt` 中展示，并在示例里补邻片、多跳和重组演练。
