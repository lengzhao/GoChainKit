# Go 合约运行时（contract/vm）

本文描述产物包部署。启用源码发布时，按[源码开发网](source-shardnet.md)配置编译服务，再通过[源码和 ABI 查询](source-query.md)核对激活状态与只读结果。

[账户模型 v1](sharding/data-structures.md) 允许同一代码地址在各片独立持有状态。账户交易 v1 通过签名指定执行片，各片独立计费。

`contract` 包把 [github.com/lengzhao/vm](https://github.com/lengzhao/vm) 的 Go 合约虚拟机接成 `cap/contract.Runtime`。合约代码、部署记录和合约状态都写在调用方传入的 `cap/state.Journal` 里，是否提交、何时回滚只由链决定。

## 合约引擎边界

账户模型的 contracts 依赖为 `cap/contract.Engine`。部署和调用使用同一个引擎。可在外部包中把多种引擎包装成一个 Engine，保持 Identity 非空，按需实现 `DepthLimit` 声明共享调用深度。类型与地址路由规则见 [架构与组合原则](architecture.md#多种合约运行时)。本文后续的包格式和版本只描述内置 VM。

## 版本与装配

| 组件 | 版本 | 说明 |
| --- | --- | --- |
| github.com/lengzhao/vm | v0.5.0 | go.mod 固定正式版本，无 `replace ../vm` |
| github.com/lengzhao/pluginkit | v0.2.1 | VM 与 GoChainKit 使用相同版本 |
| github.com/tetratelabs/wazero | v1.12.0 | 由 vm 引入 |

VM v0.5.0 采用 Object v2 存储和计费规则。合约使用 `contractapi.OpenObject("")` 访问默认对象，宿主通过 `callcontext.FrameAddress(ctx)` 获取当前执行帧的合约地址。升级时需重新编译合约，旧版产物和对象状态不提供兼容读取。

`RuntimeID` = `vm/wasip1/<ArtifactRuntimeVersion>/<ArtifactGasVersion>`。升级 vm 时如果运行时或计费规则版本变了，RuntimeID 也会变，链必须在配置里明确选用新版本。`Runtime.Identity()` 在其后追加共识参数 `/leases=v2/crosschain=v1/maxGas=…/memoryMB=…/maxCallDepth=…`，模型把它写进创世 binding，配置不同的节点无法互连。

`Open` 只装配 vm 的执行图：

- `policy/artifact` 校验允许的策略 ID、确定性保证及 wasip1/wasm 目标
- `gas/meters` + `execution.NewKernel`：开启 Gas 计量，单次调用不超过 `maxGas`
- `runner/wazero`：进程内 Wasm 执行，不提供文件系统、网络、时钟或随机源
- `contract/vm/code`：本包实现的合约读取器，从当前调用的 Journal 读代码和部署记录

[contract/vmpreset](../contract/vmpreset/preset.go) 复用 VM 的 `CompilerConfig` 和 `ExecutionConfig`，两端共用目标和确定性要求。只有编译端装配 `policy/go`。源码链接和预览使用 `gosource`，ABI v3 数据使用 `cap/abi`。升级后请重新构建合约产物。宿主负责注册实现。编译端通过 PluginKit 的 `WithRoot` 管理单次编译，返回前完成清理。执行端通过 `BuildInto` 装配类型化服务，VM 图按依赖逆序停止实例。跨链包装器只借用内部 Runner，多层包装也只由图释放一次。

节点程序（`cmd/gochainkit`）已 import 本包，`contract/vm` 插件名可直接在配置里使用：

```yaml
contracts:
  use: contract/vm
  config:
    cacheDir: data/contract-cache   # 本地缓存，可删除，按需从链状态重建
    crossSendGas: 20000         # 每次 VM Send 的固定开销，另扣目标执行预算
    crossByteGas: 0             # 每字节 Gas，默认不另收
    crossMaxInput: 768          # 方法名和参数编码后的字节上限，最大 952
    maxGas: 10000000            # 共识参数：单次调用 Gas 上限
    memoryMB: 128               # 共识参数：Wasm 内存上限
    maxCallDepth: 8             # 共识参数：跨合约调用深度
    timeout: 30s                # 本地保护，不影响链上结果
```

非默认发送参数按 crossSendGas、crossByteGas、crossMaxInput 的顺序写入运行时身份。显式指定默认值与省略配置的身份一致。分片网络统一通过[平台清单](sharding/contracts.md#配置-vm-发送开销)配置。

### 替换读取器与物化器

`contract.OpenWithDeps` 和 `contract/vm` 接收相同的 `contract.Deps`。省略 reader 时用 `contract.NewReader` 读取当前调用的 Journal，省略 materializer 时用 cacheDir 创建默认磁盘缓存。显式装配时可以让读取、部署、检查共用一个物化器。

```yaml
disk:
  use: contract/vm/materializer
  config: {directory: /var/lib/gochainkit/contract-cache}
journal-reader:
  use: contract/vm/code
  deps: {materializer: disk}
contracts:
  use: contract/vm
  deps: {reader: journal-reader, materializer: disk}
```

原先直接给 `contract/vm/code` 设置 directory 的配置需将该字段移到物化器。只使用 `contract/vm` 和 cacheDir 的配置保持不变。注入的插件由外层图管理生命周期。

读取包装器实现 VM 的 `ContractReader`，必须透传调用上下文，保留源码激活证明和跨合约调用绑定。物化器实现 `contract.ArtifactMaterializer`，必须验证规范编码和可执行文件完整性，区分确定性拒绝和本地故障。部署与执行共用 VM 的产物校验策略。仅保持相同链语义的本地替换可以沿用运行时身份。外部包的两层包装示例见 [replacement_test.go](../contract/replacement_test.go)。

## 链状态布局

| key | 值 |
| --- | --- |
| `contract/code/<manifest sha256>` | 规范产物包，由魔数、4 字节元数据长度、CBOR 元数据和 Wasm 模块组成，见[编码器](../contract/artifact/package.go) |
| `contract/deploy/<address>` | VM 部署记录，使用确定性 CBOR |
| `contract/state/<address>/<key>` | 合约对象状态 |

地址只由代码决定：vm 的 `DeriveAddress` 使用固定输入 `{ChainID: "gochainkit/contract-code/v1", Sender: "code", Nonce: 0, Salt: 0}`，因此只哈希产物 manifest 摘要（覆盖 Wasm、ABI 与 gas profile）。链、分片、部署者、nonce 与初始状态都不参与。`Deploy(ctx, journal, pkg)` 与离线的 `contract.Address(pkg)` 得到同一地址。同一链上同一代码只能部署一次，无升级或替换。分片规则见 [sharding/contracts.md](sharding/contracts.md)。

`cacheDir` 只存按 manifest 摘要校验过的可执行文件。删掉或换一台机器后，第一次调用会从链状态里的产物包重新生成，所以链上结果不依赖本机路径。

## 调用语义

- `Request.Contract`：vm 地址。`Request.Caller`：已认证的发送方。`Request.Code`（可选）：期望的产物摘要，不匹配返回 Revert。
- 签名交易使用 `Request.Method` 和 `codec.EncodeArgs(args...)`。跨片 VM 输入使用 `codec.EncodeCall(function, args...)`，此时 Request.Method 为空。两者都使用确定性 CBOR 包装带类型的二进制值，见[执行入口](../contract/execute.go)。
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

内置系统方法随账户模型装配，具体可用性取决于分片配置。通过 Go API 配置 `ContractConfig{Native: methods, Journals: factory}` 即可运行 Go 扩展。仅 VM 部署及 VM 字节码调用需要 Runtime。纯 Go 模式默认深度 8，可用 MaxCallDepth 设置。混合模式与运行时使用相同深度，配置冲突会拒绝启动。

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

[账户交易 v1](sharding/data-structures.md) 显式携带 Contract、Method 和 Args。调用使用钱包 Call 构造参数，部署使用 ContractManager.Deploy，Args 为 DEFLATE 压缩包。每笔交易均要求正数 GasLimit 且 MaxFee 至少覆盖 GasLimit × GasPrice。

### 执行与结算

每笔 VM 交易依次执行以下步骤。Go 方法按[注册费率](sharding/system-contracts.md#gas-计量)计费。

1. nonce 校验同转账：已用过的拒绝，有空洞的延后。
2. 余额不足以预扣 `GasLimit × GasPrice`，或加入该交易后全块账户交易声明的 GasLimit 总和超过 blockGas 时暂缓，不收费。
3. 预扣 `GasLimit × GasPrice`、nonce 加 1。这一步在 checkpoint 之外，失败也保留。
4. 开 checkpoint，计固有 Gas，再执行：
   - 调用：`callGas + byteGas × (len(Method) + len(Args))`，剩余的 Gas 作为 Runtime 预算。
   - 部署：先计 `deployGas + byteGas × len(Code)`；解压后再加 `storeByteGas × len(产物包)`；然后调用 `Deploy`，地址 = 代码地址（只由产物摘要决定）。
   - 固有 Gas 超过 `GasLimit`：OutOfGas。解压失败、产物被拒绝（`ErrRejected`）：Revert。
5. Success 时保留状态并收下事件；Revert / OutOfGas 时回滚 checkpoint，状态与事件一起丢弃。
6. 收取 `GasUsed × GasPrice`，退还剩余预扣款。OutOfGas 收取完整预扣款。分片链通过 [Treasury](../model/system/native_treasury.go) 累计手续费和建片销毁额。

本地故障（存储、取消、超时、Journal 限额等）直接让整块执行返回 error，不产生回执，也不会部分提交。

分片链（配置了 `Shard`）上交易由签名的 `Shard` 选链，地址不隐含分片：同一代码地址在各片各有独立状态。相邻片合约调用见 [sharding/contracts.md](sharding/contracts.md)。合约手续费与转账手续费一样计入 `shard/supply` 的 burned。

嵌套调用：vm 中任一子调用失败会让整棵调用树失败，调用方无法捕获，所以子调用失败等于整笔交易回滚，包括调用方此前的写入、其他子调用已成功的写入和事件。同一块里其他交易不受影响。

### 回执

所有本片交易共用[统一回执](sharding/data-structures.md#receipt)。链内 Data 使用确定性 CBOR，由 `account.DecodeReceipt` 解码。通用 HTTP API 将原始字节表示为 Base64，钱包展示解码后的 JSON。下例是一笔成功转账的部分字段。

```json
{"status":"success","gasUsed":1,"fee":"1","refund":"0"}
```

contract 为可选地址，系统方法、Go 扩展和部署成功时都可能返回。output 的格式由方法决定，VM 的类型化结果用 `contract.DecodeOutput` 解码。失败时不发布事件及出站消息。

### Gas 参数（共识规则）

| 参数 | 默认 | 说明 |
| --- | --- | --- |
| `maxGas` | 20,000,000 | 单笔 `GasLimit` 上限 |
| `blockGas` | 30,000,000 | 每块所有账户交易声明的 GasLimit 总和上限 |
| `gasPrice` | 1 | 费表未指定时的默认单价。分片可按高度调整价格 |
| `callGas` | 21,000 | 调用固有 Gas |
| `deployGas` | 100,000 | 部署固有 Gas |
| `byteGas` | 4 | VM 调用的方法名和参数，或部署时的压缩代码，每字节计价 |
| `storeByteGas` | 1 | 每字节解压后的产物包（写入链状态） |

参考合约（4.8 MB）部署约 10.2M Gas。`RuntimeID` 和Go 方法表、深度和完整 Gas 表的哈希写进模型描述符版本（`13+contract/<sha256>`），从而进入创世 binding：参数不同的节点无法互连。调用的执行 Gas 另受 `contract/vm` 的 `maxGas`（默认 10M）限制，超出按 OutOfGas 处理、收取整个 `GasLimit`。

### 测试

`go test ./model/account`（编译真实合约）：

- 同块部署后调用、读区块高度、事件；部署地址与 `contract.Address` 离线计算一致；部署 Gas 精确
- Revert、Runtime OutOfGas、固有 Gas 不足、未部署、未知函数、嵌套失败：不留合约状态、不发事件、照扣费并推进 nonce，同块转账不受影响；嵌套成功的对照用例两边都提交；删除写入能提交
- 产物损坏、非 DEFLATE、Gas 不足的部署：不写 `contract/` 任何 key
- 余额不足、nonce 空洞、超出 blockGas 延后；nonce 已用拒绝；交易池准入同样按预留判断；格式错误和未启用合约时拒绝
- 代码地址与部署者、nonce、链无关；同链重复部署回滚；地址双向映射
- 分片链：同一份代码可在各片同地址部署，状态独立；未在本片部署时本地调用回滚；合约手续费计入 supply burned
- 从创世用新运行时（空缓存）重放三块，结果、回执、状态逐字一致；在第一块后换新运行时继续，结果一致
- 转账编码和执行结果与未启用合约时完全相同；Gas 参数不同则模型版本不同

`go test ./tests/integration -run TestContractNode`：pow-account 预设节点启用合约，经 HTTP API 提交部署和调用，回执与余额正确；重启节点并换空缓存后继续调用，状态延续。

## 已知限制（交给后续任务）

- Journal 的资源上限（条目数、字节数）仍以本地故障返回。`blockGas` 按默认 Journal 限额（64 MiB）设定，正常不会触达；调大 `blockGas` 时要同步调大 Journal 限额。
- wazero 内存上限触发时 vm 报 PROCESS_FAILURE，目前按本地故障处理，偏保守；如果要改成确定性失败，需要 vm 区分这类错误码。
- vm 的交易失败判定函数未导出，本包镜像了同一规则。vm 导出后应直接复用。

## 调用原生合约

VM 通过 `go:编号` 调用[系统方法](sharding/system-contracts.md)和已注册的 Go 扩展。`asset` 是 `go:6` 的别名。系统查询示例为 `contractapi.CallAs[[]byte]("go:3", "GetSupply")`，结果为规范 CBOR。治理、分片管理及选举写方法在 VM 边界传一个规范 CBOR 参数包。部署和候选人注册仅接受顶层交易。

Go 扩展通过 `account.TypedMethod[A, R]` 注册方法，使用 `account.CallAs[R]` 直接传值。A 和 R 支持布尔、字符串、固定宽度整数及由它们组成的数组和结构体。指针、映射和切片不能用作此类扩展的参数或返回类型。注册表将类型签名计入执行身份。

子调用失败时，运行时保留调用前累计用量与子调用用量之和作为已用 Gas 下限，避免重复计费。合约即使忽略错误也无法提交失败调用树的写入。


## 具名 Object 的余额与租期

账户模型通过 `contract/object` 提供具名对象。原有 `contractapi.OpenObject("")` 默认存储跟随合约，不参与租赁，不能存币。具名对象使用当前合约地址和非空 ID 定位。创建者是当前帧的直接调用方，Owner 必须是可接收本片基础币的地址，跨片来源标识不能直接作为 Owner。

```go
package contract

import (
    "github.com/lengzhao/GoChainKit/contract/asset"
    "github.com/lengzhao/GoChainKit/contract/object"
)

func Issue(id, amount string) (uint64, error) {
    o, err := object.CreateObject(id)
    if err != nil { return 0, err }
    if _, err = asset.Collect(amount); err != nil { return 0, err }
    if _, err = asset.DepositToObject(o.ID(), amount); err != nil { return 0, err }
    return o.ExpireHeight()
}

func Extend(id string, blocks uint64) error {
    return object.OpenObject(id).Renew(blocks)
}
```

- 创建时统一预付一年（365 天）。任何调用者都可通过合约开放的方法代付续期。`Renew(blocks)` 要求正数，从原到期高度累加，距当前高度最多 1,825 天。按 `gas.objectBlockSeconds` 向下换算成整块，独立账户链默认 1 秒，分片自动使用平台 `slotSeconds`。按高度执行，实际停块期间不会经过租期。
- 计费容量为 256 字节基础开销加每字段 64 字节及字段名、值的字节数。`gas.objectGasPerKiBDay` 默认 1000。每次按容量、区块数和区块秒数的乘积折算 KiB·天，乘单价后向上取整。增长补缴剩余租期，缩小和提前销毁不退款。租金与 VM 消耗在同一调用预算内结算，超限回滚。租金不从对象余额扣除。
- 每个对象最多 128 个字段，字段名和值合计最多 1 MiB。字段名 `\x00gck/expiry`、`\x00gck/renew` 保留给 SDK 的租约操作。空 ID 仍用原 VM API。
- `asset.ObjectBalanceOf(id)` 查询余额，`asset.DepositToObject(id, amount)` 从合约账户存入，`asset.WithdrawFromObject(id, to, amount)` 仅允许当前 Owner 授权提取。金额是最小单位十进制字符串。底层提取方法名为 `ObjectWithdraw`。对象由当前合约自身持有时可由该合约控制。合约应自行限制业务入口。转让不改变租期或余额，主动销毁退还当前 Owner。
- 每个区块在入站消息和交易前，按当前高度的索引自动退还到期余额、删除字段及元数据。每个到期高度最多容纳 64 个对象、512 个字段、2 MiB 计费容量，写入、创建或续期超出对应桶的预算会回滚。到期即不可读写、删除、续期或转账，`Exists()` 返回 false。允许同名重建，不保留墓碑，旧 ID 引用会指向新对象。需要永不复用标识的业务应自行分配唯一 ID。
- 租约版本和费表进入共识身份，升级需协调所有节点。旧 VM 产物的 `contractapi.Object` 不会自动多出方法，请使用 `contract/object` 并重新编译。节点本地[历史状态裁剪](storage.md)不影响到期判断和退款。
