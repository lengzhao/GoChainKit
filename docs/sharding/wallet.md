# 分片账户钱包（分片 07）

`gochainkit-wallet account` 是分片平台的账户钱包，支持账户 v2 的创建、离线签名、余额与 nonce 查询、转账，以及合约的编译、部署、调用和回执查询。交易只签名一次：钱包按发送方归属分片的 `ShardChainID` 签名，再经网关（`gochainkit-shard gateway`）按交易的 `Shard` 字段路由提交。原有的 `gochainkit-wallet create|send|...` 命令仍服务 UTXO 节点，保持不变。

## 安全约束

- **私钥不离开钱包**：密钥保存在加密 keystore 中，口令通过 `GOCHAINKIT_KEYSTORE_PASSWORD` 提供。签名经 `keystore/signer` 完成：每次签名时临时解密，签完即清除。CLI 不提供导出私钥的命令，输出中也不含私钥。
- **签名域**：`Domain{Chain: ShardChainID(home(sender)), Purpose: "account/tx", Version: "2"}`（协议 D4）。同一笔交易在其他分片或其他平台都无法通过验签。
- **归属分片**：`home(addr) = uint64be(addr[0:8]) mod N`，钱包按平台信息自行计算，不依赖网关。

## 命令

| 命令 | 作用 |
| --- | --- |
| `create` / `address` | 在 keystore 新建密钥，或显示地址和归属分片 |
| `platform [--out f]` | 从网关读取分片数、各片 Network 和 ShardChainID；`--out` 保存为离线签名用的平台文件 |
| `balance [--address a]` | 查询归属分片上的余额和 nonce |
| `transfer --to --amount [--fee]` | 收款方在本片时生成 `transfer`，在他片时生成 `xtransfer` |
| `compile --source f --out pkg` | 把 Go 合约源码编译成合约包（链下工具，节点不编译） |
| `deploy --package pkg --gas [--fee]` | 搜索 Salt，使合约地址落在发送方分片（协议 D7），并在提交前输出该地址 |
| `call --contract a --function f [--arg type:value]... --gas [--fee] [--result type]` | 调用本片合约；`--result` 按类型解码返回值。合约在他片时直接报错，不签名 |
| `submit --file f` | 提交离线签好的交易 |
| `tx --id [--shard]` / `receipt --id --shard [--wait]` | 查询交易状态和回执（转账回执，或合约的 status、gasUsed、fee、refund、events、output） |

通用参数：`--keystore`、`--key`、`--api`（网关地址）、`--wait`（等待确认并打印回执）。合约交易的 `--fee` 是费用上限，默认等于 `gas × 1`（默认 GasPrice）；结算后多出的部分退还。

**离线签名**：`transfer|deploy|call --offline --platform platform.json --nonce n` 只签名、打印已签交易，不访问网络。之后可在联网机器上执行 `submit --file`。不加 `--offline` 时，nonce 取网关返回的账户 nonce + 1。

## 节点侧配合

- `gochainkit-shard init --contracts` 把 `contracts.runtime: contract/vm` 写入平台清单。各节点图会因此装配 `contract/vm` 和 `storage/journal`，并把 API 请求上限放宽到 5 MiB。清单只接受空值或 `contract/vm`。
- 开启合约后，模型版本会纳入运行时身份和 Gas 表，所以 `Bindings()` 推导链 ID 时也会打开同一运行时。这样离线推导出的 ShardChainID（跨片验证器和钱包都要用）与节点实际签名用的链 ID 一致，由 `TestInitWithContracts` 覆盖。
- 网关请求体上限从 64 KiB 提到 5 MiB，足以容纳 base64 编码后的 3 MiB 部署交易。

## 可执行示例

```sh
scripts/shard-wallet-demo.sh            # DEMO_DIR=data/wallet-demo SHARDS=2 VALIDATORS=4
```

脚本会：构建程序；初始化并启动 2 分片 × 4 节点、开启合约的网络；启动网关；逐条打印并执行钱包命令；任一结果不符合预期即失败退出。报告写到 `$DEMO_DIR/reports/wallet-demo.json`。2026-12-14 在本机（macOS，基线 cb66cf6 + 本分支）运行，10 项检查全部通过：

| 检查 | 结果 |
| --- | --- |
| 平台、地址、余额、nonce | 地址归属分片 0；余额和 nonce 与创世一致 |
| 同片转账（一次签名，按发送方路由） | 确认；余额减少 amount+fee，nonce 变为 1 |
| 离线签名后提交 | 签名阶段不访问网络；提交后确认 |
| 重复提交已确认交易 | 节点按幂等处理（200 confirmed），钱包报告 `duplicate transaction ... not executed again` 并以非零状态退出 |
| 复用 nonce 的另一笔交易 | 422 `invalid_transaction` |
| 篡改 `Shard` 字段（不重新签名） | 400：`Shard` 与发送方归属分片不一致，非法 |
| 原交易直接投给他片节点 | 421 `{"code":"wrong_shard","expected":0}` |
| 用他片 ShardChainID 签名（错片签名） | 400：本片验签失败 |
| 跨片转账 | `xtransfer` 在源片确认并扣款（到账见下文差距） |
| 合约 | 编译 4.8 MB 合约包；部署成功，链上地址与钱包预先算出的一致，且落在发送方分片 1；`Incr(5)` 返回 5；`Fail(99)` 回滚（revert，只扣已用 gas）；之后 `Count` 仍为 5；回执与 `tx` 查询正常；从分片 0 调用分片 1 的合约在签名前即被拒 |

单元测试（`go test ./cmd/gochainkit-wallet ./cmd/gochainkit-shard ./shard`）覆盖：
- 签名只在归属分片有效，他片返回 `WrongShardError`；
- 伪造 `Shard` 字段或用他片链签名都会被拒；
- 签名结果中不含私钥；
- Salt 搜索得到的地址落在发送方分片，且与节点派生的地址一致；
- 离线签名时不发请求，`--offline` 缺少 `--platform` 或 `--nonce` 时报错；
- 重复提交报错；
- 跨片调用在签名前即被拒；
- 开启合约后 init、装配与 Bindings 一致。

## 与新协议（S6）的差距

2026-12-14 起，任务要求改为配合新跨片协议（`codex/shard-neighbor-design` 分支的 development-plan.md：固定槽位、邻片引用、取消 Relay 和 Claim）。本钱包已满足其中“保留”的部分：账户、离线签名、余额和 nonce、转账、部署、调用、回执，以及按发送方路由、一次签名提交。

以下几项依赖节点侧的 S4–S6，目前还没有接口可接：
- 按源片和原交易 ID 查询各跳的块哈希、到账与终局；
- 区分“已包含 / 已到账 / 已终局”；
- 重组撤销旧到账、重放后状态更新；
- 邻片和多跳到账。

现在的 `xtransfer` 仍走分片 09 的 Outbox 和 Claim 路径，钱包只确认源片扣款。待 S6 提供逐跳查询和到账、终局接口后，在 `tx` 和 `receipt` 中补充逐跳状态，并在示例脚本里增加到账、终局和重组的演练。
