# Go 合约运行时（contract/vm）

`contract` 包把 [github.com/lengzhao/vm](https://github.com/lengzhao/vm) 的 Go 合约虚拟机接成 `cap/contract.Runtime`。合约代码、部署记录和合约状态都写在调用方传入的 `cap/state.Journal` 里，是否提交、何时回滚只由链决定。

## 版本与装配

| 组件 | 版本 | 说明 |
| --- | --- | --- |
| github.com/lengzhao/vm | v0.1.0（e3a5767） | go.mod 固定正式版本，无 `replace ../vm` |
| github.com/lengzhao/pluginkit | v0.2.1 | vm 声明 v0.1.6，按 MVS 统一到 v0.2.1；vm 在 v0.2.1 下 build/vet/全量测试通过 |
| github.com/tetratelabs/wazero | v1.12.0 | 由 vm 引入 |

`RuntimeID` = `vm/wasip1/<ArtifactRuntimeVersion>/<ArtifactGasVersion>`。升级 vm 时如果运行时或计费规则版本变了，RuntimeID 也会变，链必须在配置里明确选用新版本。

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

地址由 vm 的 `DeriveAddress(ChainID, Sender, Nonce, Salt, manifest)` 计算，不读时钟。按 [分片协议](sharding/protocol.md) D3/D7，`ChainID` 取该分片的 `Network` 字符串（各分片互不相同），因此不同分片不会派生出相同地址；分片归属由钱包搜索 Salt 满足，链上只校验。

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

## 已知限制（交给后续任务）

- 分片协议 D17 / 待定 P2：产物包约 3 MB，超过单笔交易上限。目前 `contract/code/` 存的是完整产物包，部署交易怎么携带代码正文（分块或专用正文路径）由 06 决定，本包的 `Deploy` 只接收已组装好的产物包字节。
- 部署/调用交易格式、签名域、nonce、intrinsic gas 与费用结算属于 [分片 06]。本包只提供 Runtime、Deploy 和 Gas 用量。
- Journal 的资源上限（条目数、字节数）会以 STATE_FAILURE 的形式返回为本地故障。共识配置下需要由 Gas 或交易规则保证不会触达上限，或者在 06 中把它定义成确定性失败。
- wazero 内存上限触发时 vm 报 PROCESS_FAILURE，目前按本地故障处理，偏保守；如果要改成确定性失败，需要 vm 区分这类错误码。
- vm 的交易失败判定函数未导出，本包镜像了同一规则。vm 导出后应直接复用。
