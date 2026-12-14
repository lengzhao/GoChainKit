# Go 合约运行时（contract/vm）

> 下文的地址归属、账户 v2 与选片限制记录已有实现。[新协议 D4–D8](sharding/protocol.md) 允许同地址在各链独立持有账户，交易显式指定执行片，跨片另指定目的片，各链独立计费。

`contract` 包把 [github.com/lengzhao/vm](https://github.com/lengzhao/vm) 的 Go 合约虚拟机接成 `cap/contract.Runtime`。合约代码、部署记录和合约状态都写在调用方传入的 `cap/state.Journal` 里，是否提交、何时回滚只由链决定。

## 版本与装配

| 组件 | 版本 | 说明 |
| --- | --- | --- |
| github.com/lengzhao/vm | v0.1.0（e3a5767） | go.mod 固定正式版本，无 `replace ../vm` |
| github.com/lengzhao/pluginkit | v0.2.1 | vm 声明 v0.1.6，按 MVS 统一到 v0.2.1；vm 在 v0.2.1 下 build/vet/全量测试通过 |
| github.com/tetratelabs/wazero | v1.12.0 | 由 vm 引入 |

`RuntimeID` = `vm/wasip1/<ArtifactRuntimeVersion>/<ArtifactGasVersion>`。升级 vm 时如果运行时或计费规则版本变了，RuntimeID 也会变，链必须在配置里明确选用新版本。`Runtime.Identity()` 在其后追加共识参数 `/maxGas=…/memoryMB=…/maxCallDepth=…`，模型把它写进创世 binding，配置不同的节点无法互连。

`Open` 只装配 vm 的执行图：

- `policy/go` + `policy/artifact`：强制确定性源码策略，产物目标为 wasip1/wasm
- `gas/meters` + `execution/default`：开启 Gas 计量，单次调用不超过 `maxGas`
- `runner/wazero`：进程内 Wasm 执行，不提供文件系统、网络、时钟或随机源
- `contract/vm/code`：本包实现的合约读取器，从当前调用的 Journal 读代码和部署记录

节点程序（`cmd/gochainkit`）已 import 本包，`contract/vm` 插件名可直接在配置里使用：

```yaml
contracts:
  use: contract/vm
  config:
    cacheDir: data/contract-cache   # 本地缓存，可删除，按需从链状态重建
    maxGas: 10000000            # 共识参数：单次调用 Gas 上限
    memoryMB: 128               # 共识参数：Wasm 内存上限
    maxCallDepth: 8             # 共识参数：跨合约调用深度
    timeout: 30s                # 本地保护，不影响链上结果
```

## 链状态布局

| key | 值 |
| --- | --- |
| `contract/code/<manifest sha256>` | 规范产物包：`contract-artifact-v1\0`、4 字节元数据长度、元数据 JSON（不含本地路径和编译时间）、Wasm 字节 |
| `contract/deploy/<address>` | vm deployment v1 部署记录 JSON |
| `contract/state/<address>/<key>` | 合约对象状态 |

地址由 vm 的 `DeriveAddress(ChainID, Sender, Nonce, Salt, manifest)` 计算，不读时钟。`Deploy` 接收 `cap/contract.Deployment{Network, Sender, Nonce, Salt}`，`contract.Address(pkg, Deployment)` 可在部署前离线算出同一地址。按 [旧分片协议](sharding/protocol-v1.md) D3/D7，`ChainID` 取该分片的 `Network` 字符串（各分片互不相同），因此不同分片不会派生出相同地址；分片归属由钱包搜索 Salt 满足，链上只校验。

`cacheDir` 只存按 manifest 摘要校验过的可执行文件。删掉或换一台机器后，第一次调用会从链状态里的产物包重新生成，所以链上结果不依赖本机路径。

## 调用语义

- `Request.Contract`：vm 地址。`Request.Caller`：已认证的发送方。`Request.Code`（可选）：期望的产物摘要，不匹配返回 Revert。
- `Request.Input`：`EncodeCall(function, args...)` 生成的规范 JSON（函数名加 binary 类型化参数）。不是规范编码的输入返回 Revert，保证一笔调用只对应一种字节。
- `Request.Budget`：Gas 上限，实际取 `min(Budget, maxGas)`；`Used` 不会超过 Budget。
- 高度和时间从 `Host.Context()` 的 `model.HeightContext` / `model.TimestampContext` 读取。
- 每次 Execute 在 Journal 上开一个 checkpoint：
  - Success：保留状态变更，事件按 `vm/<name>` 发给 `Host.Emit`
  - Revert / OutOfGas：回滚本次调用的状态，不发事件
  - 本地故障：回滚并返回 error，不形成链上结果

分类与分片协议 D18 一致，并按 vm 自身规则补全：只有合约能确定性产生的错误码才算链上一致的失败，规则与 vm `plugins/batch` 的交易失败判定一致：合约错误、panic、未知函数、参数或编码错误、对象业务拒绝、调用深度、重入、Gas 超限，而且下面不能夹带基础设施错误。超时、取消、进程或运行器故障、存储故障都是本地故障，调用方必须放弃整块执行，不能当成 Revert 写进链。

`Deploy` 在 Journal 上是原子的。返回 `ErrRejected` 表示确定性拒绝（产物损坏或非规范、策略不接受、地址已部署、部署输入非法），其他错误是本地故障。`Compile` 是链下工具，依赖本机 Go 工具链；共识路径不编译，只校验并运行产物包。

## 验证

`go test ./contract` 编译真实合约，验证：

- 同一 Journal 内部署后立即调用、事件、区块高度
- 链提交后换空缓存重开仍能执行（代码从链状态恢复）
- 不提交即无痕回滚
- Revert / OutOfGas / 未知函数 / 未部署 / 重入 / 非规范输入 / 代码摘要不符都返回确定性结果，而且不改状态、不发事件
- 取消属于本地故障，Journal 不变
- 重复部署、篡改、截断产物包、缺链标识都被拒绝
- 两个独立运行时、独立缓存重放同一组交易，结果、Gas、事件、状态变更集完全一致
- 通过 PluginKit 按配置装配

## 合约交易（model/account）

`model/account` 通过可选依赖启用合约交易。没有配置 `contracts` 时，合约交易在校验阶段即被拒绝（`ErrInvalidTransaction`），普通转账的行为不变。

```yaml
contracts: {use: contract/vm, config: {cacheDir: data/contract-cache}}
journals:  {use: storage/journal}   # 限额是共识参数，各节点必须一致
model:
  use: model/account
  config:
    Allocations: [...]
    gas: {}                          # 留空即默认值，见下表
  deps: {contracts: contracts, journals: journals}
# 一笔部署交易编码后约 1.8 MB，需要放宽以下本地上限：
builder:   {config: {maxTransactionBytes: 3145728}}   # 每块最多一笔部署，低于网络 4 MiB 消息上限
api-query: {config: {maxTransactionBytes: 3145728}}
api:       {config: {maxRequestBytes: 5242880}}
```

### 交易格式

按分片协议 D4 使用 `Kind` 区分，在 `Transaction` 上增加可选字段 `Code`、`Salt`、`Input`、`GasLimit`。其他种类的编码、签名和交易 ID 不变（新字段 `omitempty`，显式写 0 值视为非规范编码并拒绝）：

| 种类 | `Kind` | 字段要求 |
| --- | --- | --- |
| 转账 / 跨片转账 | 0 / 2 | 与原来相同；不得带合约字段 |
| 部署 | 3（`KindDeploy`） | `Code` = `CompressCode(产物包)`（DEFLATE，解压后 ≤ 32 MiB，压缩后 ≤ 2 MiB）；`Salt` 为空或 32 字节；`To` 为零；`Amount` = 0 |
| 调用 | 4（`KindCall`） | `To` = 合约 32 字节地址（vm 地址 `contract_<hex64>`，用 `ContractAddress` / `ContractID` 互转）；`Input` = `contract.EncodeCall(...)`，≤ 128 KiB；`Amount` = 0 |

合约交易都要求 `GasLimit > 0`、`GasLimit ≤ maxGas`，并且 `Fee ≥ GasLimit × gasPrice`。`Fee` 是这笔交易最多支付的费用（对应分片协议 D19 的“费用上限”）。合约交易编码上限 `MaxContractTransactionBytes` = 3 MiB（其他种类仍是 4 KiB，claim 1 MiB）。产物包 4.8 MB，压缩后约 1.33 MB，这就是分片协议待定 P2 的处理方式：部署交易直接携带压缩正文，不另开正文路由。

### 执行与结算

每笔合约交易依次执行：

1. nonce 校验同转账：已用过的拒绝，有空洞的延后。
2. 余额不足 `Fee`，或本块合约交易的 `GasLimit` 之和将超过 `blockGas`，都延后（`TransactionDeferred`，构块时移出本块、留在交易池），不扣任何费用。
3. 扣除 `Fee`、nonce 加 1。这一步在 checkpoint 之外，失败也保留。
4. 开 checkpoint，计固有 Gas，再执行：
   - 调用：`callGas + byteGas × len(Input)`，剩余的 Gas 作为 Runtime 预算。
   - 部署：先计 `deployGas + byteGas × len(Code)`；解压后再加 `storeByteGas × len(产物包)`；然后调用 `Deploy`，地址 = vm deployment v1（网络、发送方 hex、本笔 nonce、Salt、产物摘要）。
   - 固有 Gas 超过 `GasLimit`：OutOfGas。解压失败、产物被拒绝（`ErrRejected`）：Revert。
5. Success 时保留状态并收下事件；Revert / OutOfGas 时回滚 checkpoint，状态与事件一起丢弃。
6. 结算：收费 = `gasUsed × gasPrice`，计入区块手续费 Effect（有 Economics 时记给出块者，PoA 下按现状不记账，即销毁，对应待定 P4），退款 = `Fee − 收费` 退回发送方。OutOfGas 时 `gasUsed = GasLimit`。

本地故障（存储、取消、超时、Journal 限额等）直接让整块执行返回 error，不产生回执，也不会部分提交。

分片链（配置了 `Shard`）上按 D6 校验路由：发送方必须属于本分片；调用的 `To` 必须属于本分片（无状态校验，交易池、构块、导入都拒绝）；部署地址要解码产物后才知道，所以在执行时检查，不属于本分片时整笔交易判为 Rejected（包含它的区块非法）。钱包按 D7 搜索 `Salt` 让地址落在本分片。合约手续费与转账手续费一样计入 `shard/supply` 的 burned。

嵌套调用：vm 中任一子调用失败会让整棵调用树失败，调用方无法捕获，所以子调用失败等于整笔交易回滚，包括调用方此前的写入、其他子调用已成功的写入和事件。同一块里其他交易不受影响。

### 回执

转账回执仍是单字节 `1`（`TransferReceipt`）。合约交易回执是 JSON，用 `DecodeReceipt` 解析：

```json
{"status":"success|revert|outOfGas","gasUsed":123,"fee":123,"refund":877,
 "contract":"contract_<hex64>","output":"<binary>","events":[{"kind":"vm/incr","data":"<json>"}]}
```

`contract` 只在部署成功时出现，`output` 只在调用成功时出现（用 `contract.DecodeOutput` 解码），`events` 只在成功时出现。

### Gas 参数（共识规则）

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `maxGas` | 20,000,000 | 单笔 `GasLimit` 上限 |
| `blockGas` | 30,000,000 | 每块合约交易 `GasLimit` 之和上限；同时限制单块 Journal 规模 |
| `gasPrice` | 1 | 固定单价，不能为 0 |
| `callGas` | 21,000 | 调用固有 Gas |
| `deployGas` | 100,000 | 部署固有 Gas |
| `byteGas` | 4 | 每字节 `Input` / 压缩后 `Code` |
| `storeByteGas` | 1 | 每字节解压后的产物包（写入链状态） |

参考合约（4.8 MB）部署约 10.2M Gas。`RuntimeID` 和完整 Gas 表的哈希写进模型描述符版本（`1+contract/<sha256>`），从而进入创世 binding：参数不同的节点无法互连。调用的执行 Gas 另受 `contract/vm` 的 `maxGas`（默认 10M）限制，超出按 OutOfGas 处理、收取整个 `GasLimit`。

### 测试

`go test ./model/account`（编译真实合约）：

- 同块部署后调用、读区块高度、事件；部署地址与 `contract.Address` 离线计算一致；部署 Gas 精确
- Revert、Runtime OutOfGas、固有 Gas 不足、未部署、未知函数、嵌套失败：不留合约状态、不发事件、照扣费并推进 nonce，同块转账不受影响；嵌套成功的对照用例两边都提交；删除写入能提交
- 产物损坏、非 DEFLATE、Gas 不足的部署：不写 `contract/` 任何 key
- 余额不足、nonce 空洞、超出 blockGas 延后；nonce 已用拒绝；交易池准入同样按预留判断；格式错误和未启用合约时拒绝
- Salt 改变地址；地址双向映射
- 分片链：部署地址不在本分片时拒绝，在本分片时成功；调用外片合约被拒绝；合约手续费计入 supply burned
- 从创世用新运行时（空缓存）重放三块，结果、回执、状态逐字一致；在第一块后换新运行时继续，结果一致
- 转账编码和执行结果与未启用合约时完全相同；Gas 参数不同则模型版本不同

`go test ./tests/integration -run TestContractNode`：pow-account 预设节点启用合约，经 HTTP API 提交部署和调用，回执与余额正确；重启节点并换空缓存后继续调用，状态延续。

## 已知限制（交给后续任务）

- 分片协议 D4 的签名域（`cap/signer`）和 `Shard` 字段尚未引入，交易仍按 `Network` 签名；合约字段沿用独立的 `Code`/`Salt`/`Input` 而不是单一 `Payload`。替换签名格式时一并调整。
- Journal 的资源上限（条目数、字节数）仍以本地故障返回。`blockGas` 按默认 Journal 限额（64 MiB）设定，正常不会触达；调大 `blockGas` 时要同步调大 Journal 限额。
- wazero 内存上限触发时 vm 报 PROCESS_FAILURE，目前按本地故障处理，偏保守；如果要改成确定性失败，需要 vm 区分这类错误码。
- vm 的交易失败判定函数未导出，本包镜像了同一规则。vm 导出后应直接复用。
