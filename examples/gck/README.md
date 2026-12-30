# GCK Explorer 与原生 SPC 测试钱包

默认构建使用当前 GoChainKit 源码，凭据解析与原生交易准备见 [webauthn](../../wallet/account/webauthn/payment.go)。仅供隔离的本地测试网使用。启动独立测试网后，从 http://localhost:18725 打开。服务监听 127.0.0.1:18725，网关固定为 http://127.0.0.1:31900。单独运行钱包服务时，在同一网络命名空间内执行

```sh
GCK_SCRIPT=/native/scripts/gck-local.sh scripts/gck-spc.sh run
```

脚本必须指向独立测试网。水龙头运行 bash "$GCK_SCRIPT" wallet transfer --key account-000 --shard SHARD --to ADDRESS --amount-gck 10000，要求返回 admission.id。未配置时禁用。全局间隔 10 秒，同地址 60 秒。

1. 首次使用时创建一个设备 SPC 支付凭据。浏览器站点数据仅保存用户句柄、凭据 ID、COSE 公钥和备份资格标志。请保留站点数据和设备凭据。每个浏览器配置文件只支持一个本地钱包，清除站点数据后无法恢复。刷新后直接打开钱包，不再单独登录。本站数据只用于选择公开账户，无法证明账户所有权。任何能使用此浏览器的人均可查看账户，所有签名交易仍须逐笔通过原生 SPC 确认。
2. 领取测试币，等回执成功后输入 64 位小写十六进制收款地址和正十进制 GCK 金额（最多 18 位小数，1 GCK = 10¹⁸ 最小单位）。核对执行片、链 ID、nonce、手续费及总额，再用 SPC 确认。取消或不支持时不会提交。提交后若响应丢失，先核对交易 ID、余额和 nonce。
3. 地址由 ES256 未压缩公钥派生。PrepareSPC 生成交易挑战和展示字段。服务核对凭据 ID，Finish 将原始认证数据、客户端数据和 DER 签名封入交易，节点验证。普通登录不能代替支付。

离线执行 go test -count=1 -v . 和 go vet ./...。TestWeb 使用 Node 22、临时回环端口、模拟 DOM 和虚拟认证器。显式设置 GCK_LIVE=1 运行 TestFlow 或 GCK_WEB=1 运行 TestWeb 会使用真实网关和水龙头，需串行并遵守限流。真机 SPC 需另验。

统一入口 http://localhost:18725/ 默认打开链上概览。「合约」和「钱包」分别对应 #explorer/contracts 和 #wallet。支持分享 `#explorer/tx/{id}?shard=2` 和 `#explorer/contracts?shard=2`。切换分片后，钱包同步选择执行片，清空旧回执和余额显示。打开 `#send/{address}?shard=2` 只预填收款方和分片，金额需重新输入。钱包单独运行时可直接打开 http://localhost:18725/#wallet 。

统一浏览入口需要提供 JSON v2 的 Explorer 服务（含 TxCount 区块摘要）。先更新 Explorer，再更新钱包页面。钱包通过服务端请求 `Accept: application/json`，浏览器按版本、页面类型和分片核对结果，使用本地组件展示。旧版 HTML 服务无法用于该入口。

GCK_EXPLORER 指定只读 Explorer 服务的内部地址，默认 http://127.0.0.1:18727 。Docker Compose 中设为 http://explorer:8080，Explorer 设置 GCK_GATEWAY=http://localnet:31901，无需发布 18727 端口。统一入口仅代理浏览器公开查询、ABI 下载和合约只读表单。

## 双分片本片转账

默认构建支持根片和已启用 SPC 的子片。初始化隔离网络时追加 `--shards 2 --spc-transfer-shard 2`，并为两片的水龙头账户分别配置充足余额。该开关独立于合约签名。现有单片网络不能原地启用。余额区统一选择领币、转账和合约使用的分片。回执查询仍可单独指定交易执行片。直接修改钱包片号会取消未签署的预览，浏览其他分片不会改写待确认交易。子片支付弹窗应显示 GCK S2 和费用。每笔转账的收付款账户位于同一片。

双片自动化演练使用 Node 22 虚拟认证器和真实本地节点。网络使用 `--fee 1:1 --fee 2:2`，各片水龙头至少准备 10,001 GCK。将 GCK_SCRIPT 指向该网络的命令包装脚本，在 GoChainKit 根目录运行以下命令。测试会在每片各领币一次，等待水龙头冷却，并核对取消、转账、精确余额和回执。

    GCK_WEB=1 GCK_WEB_DUAL=1 GCK_TEST_GATEWAY=http://127.0.0.1:31900 scripts/gck-spc.sh test

## 原生 SPC 合约开发网

默认构建包含原生 SPC 合约签名。在 `examples/gck` 目录执行 `go build .` 或 `go test ./...` 即可，无需Go 工作区或额外构建标签。运行时仍需目标片启用合约 SPC，并通过 `GCK_DEV_SPC` 指定允许的分片和操作。也可在 GoChainKit 根目录使用以下命令。

```sh
scripts/gck-spc.sh test
scripts/gck-spc.sh build /tmp/gck-web
GCK_DEV_SPC=1/PUBLISH,1/DEPLOY,1/CALL scripts/gck-spc.sh run
```

在新的隔离开发网中运行 GoChainKit 的 `gochainkit-shard init`，为目标片增加 `--source --spc-contract-shard 1`。源码模式需按链侧文档提供固定镜像 ID 的 GCK_WORKER。仅使用原包时将 `--source` 换为 `--contracts`。开关影响创世协议身份，不要直接替换已有网络。实际启用需要链配置与钱包的分片、操作白名单同时匹配。合约回执按提交时的分片查询。

在钱包「合约」页签选择「导入与调用」「发布源码」或「部署合约包」。地址可带 contract_ 前缀。导入后自动加载 ABI，读取方法固定在导入时的锚点，重新导入可刷新。写入会重新核对最新 ABI 并展示扣款上限，需用户确认。发布可上传 .go 文件或粘贴源码，使用开发网默认编译器和运行时。部署接受二进制压缩包。当前账户最近 20 个地址保存在浏览器本地。

浏览器地址详情可直接带入收款地址，金额始终留空。合约详情可带入分片和地址，打开钱包时重新获取最新合约。钱包侧的地址记录、合约详情和各执行片的交易详情可返回浏览器。未打开钱包时先选择本地账户。跳转本身不会签名或广播。

如需手工指定请求，展开「高级模式」。Shard 和 Gas 使用正整数，大整数 ABI 参数与 GCK 金额使用字符串。以下为字段示例，地址、源码和参数须换成目标链的实际值。

```json
{"Shard":1,"Op":"PUBLISH","Source":"源码","Compiler":"编译器地址","Runtime":"运行时地址","Gas":3000000}
{"Shard":1,"Op":"DEPLOY","Code":"压缩包十六进制","Gas":15000000}
{"Shard":1,"Op":"CALL","Target":"64位十六进制地址","Method":"Write","Params":["42"],"Allowance":"0.5","Gas":3000000}
```

源码合约须等 Active 后才能调用。原包合约可从成功部署回执点击「调用已部署的合约」，按表单填写方法、参数和 Gas。高级模式则需填写 RawDeployID。服务只缓存当前进程最近 8 笔已提交的部署候选。每次核对钱包、分片、原交易、区块位置、成功回执、压缩包和 ABI。缓存缺失时停止。未提供 RawDeployID 时只走源码路径。

合约 SPC v3 的设备弹窗显示 `方法名@完整地址`，发布和部署分别显示 `Publish`、`Deploy` 加参数包 SHA-256 摘要。请使用启用了合约 SPC v3 的开发网。确认前核对网络、片、账户、操作、目标、方法、参数、Gas 及扣款上限。原生 GCK 上限为 Allowance + MaxFee，不含代币、NFT 和长期授权的影响。编辑后须重新预览。提交超时按原片及交易 ID 查询，不自动重发。

可选测试环境变量 `GCK_TEST_CHROME` 指向 Chrome 可执行文件，用隔离配置模拟确认与取消。设置 `GCK_DEPLOY_FIXTURE` 可运行原包 Relay 样本回归，样本为 1315351 字节，SHA256 为 `221ff29bc52076a8ff790b3e614ba359cffe3037313bf5d2dfbdd445041528fa`。这些测试不代表物理认证器或真实资产验证。

## 本地测试网

使用同一版本的 GoChainKit 节点和 GCK Explorer。SPC 支付工具统一显示 GCK。启用新签名规则需要初始化新网络，浏览器使用新的钱包和合约存储空间。

## 试用计数器

进入 http://localhost:18725/#explorer/contracts ，展开「如何部署和调用合约？」。创建或打开钱包并领币后，点击「使用计数器示例」。核对源码与扣款上限后用 SPC 确认。链上合约列表会显示发布高度、结算高度和激活状态。激活后打开详情，调用 Count，初值为 0。在钱包中调用 Incr，参数 n 填 1，等待成功回执。查看最新状态并重新调用 Count，结果应为 1。

示例文件为 counter.contract，下载时保存为 counter.go。钱包也接受编译器输出的 .pkg，浏览器使用原始 DEFLATE 压缩，编译包上限为 32 MiB，压缩后上限为 2 MiB。已有的 DEFLATE 数据直接使用。合约包不提供源码只读查询。
