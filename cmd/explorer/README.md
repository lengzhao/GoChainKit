# BatchBFT 本机只读浏览器

在本目录运行（Apple Silicon，Gateway 为 host.docker.internal:31900，默认分片 1，需空闲容器名及端口）。

```sh
dir=$(mktemp -d) && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$dir/gckweb" . && docker build -q -t gck18-explorer:local -f Dockerfile "$dir" && docker run -d --name gck18-explorer -p 127.0.0.1:18727:8080 gck18-explorer:local
```

打开 http://127.0.0.1:18727/ 。交易、区块、地址直链分别为 /tx/{id}、/block/{hash}、/address/{address}。搜索按交易、区块、地址依次识别 64 位十六进制输入。网关可能对不存在的地址返回零。

从网关的 `/v1/shards` 读取可切换分片。通过 `/?shard=2` 打开分片 2，搜索、交易、地址、区块和合约链接保留所选分片。切片从新片概览开始，不复用原片区块锚点。片号必须为正整数，查询失败不会回退到根片。

[历史索引](../../docs/history-index.md)追平后可查任意规范高度，首页及地址历史每页显示 50 笔。同步期间可通过节点按锚点读取指定高度，旧节点无法提供时最多回查 512 块，地址列表回查 4096 块。容器默认内存索引，持久化请挂载可写目录并配置 GCK_INDEX_DB。通过分片网关的 `chain/finality/{height}` 查询最终高度、区块、交易包含块和合约快照的终局状态。核对片号、高度和区块 ID，缺失或不匹配时显示未知。跨片交易的本地包含块终局不代表目标片已到账。
GCK_GATEWAY sets the gateway origin (default http://host.docker.internal:31900). Signature labels follow the native account public key format.

## 源码合约

从导航进入 /contracts，输入分片号和合约地址。查看最新状态会获取新锚点，原文、ABI 和调用固定在详情锚点。参数逐项输入 JSON（字符串带双引号），结果保留 JSON 类型。仅 Active 且有 ABI 时显示只读入口。

双片回归按 docs/source-shardnet.md 操作，init 增加 --shards 2，在 TestSourceNetwork 通过后保持网络运行。以下命令从仓库根目录分终端执行，浏览器测试需要本机 Chrome 和可由 Node 加载的 playwright-core。

    "$SHARDNET_BIN/gochainkit-shard" gateway --network "$SOURCE_NETWORK" --listen 127.0.0.1:38888
    GCK_LISTEN=127.0.0.1:38889 GCK_GATEWAY=http://127.0.0.1:38888 go run ./cmd/explorer
    node cmd/explorer/contracts.cjs

完成后停止 Explorer、网关并执行 net stop。

## 钱包联动

地址页的「向该地址转账」和已激活源码合约的「在钱包中调用最新合约」链接到本机钱包站点（localhost:18725）。内嵌浏览时回到顶层钱包，独立浏览时在当前标签打开钱包。只传地址和必要的分片号。钱包重新查询当前 ABI，金额和参数由用户填写，浏览器不代为签名。历史详情中的链接也只打开最新合约。

## 测试网合约列表

统一站点的「合约」对应 /contracts。浏览器与钱包共用当前分片的公开列表，包含所有发布账户的记录。无需连接钱包即可点击源码合约地址，详情默认展开源码。钱包选中合约时展示同一快照的源码和接口。按链头的父哈希回查所选分片，只收录成功发布的源码。按部署高度倒序，每页 10 条。只在回执的交易 ID 和区块 ID 均匹配时计入，源码状态固定在本次链头查询。待激活和被拒绝的发布都会标明状态。列表不表示交易最终性。

进程内索引按网关和分片隔离，按区块哈希续接。重启、分叉或长时间未访问后可能需要回查。每次最多补查 2048 个历史块，时间上限 2 秒。界面显示已覆盖范围，刷新可继续，网关未保留的数据无法列出。其他分片的源码合约可按分片号和地址查找。

## 与钱包联调原生 SPC

统一站点由 本仓库的 `examples/gck` 提供。GoChainKit 的 Explorer 负责公开查询，钱包负责准备交易和请求设备确认，节点按[执行片的 SPC 规则](../../docs/execution-models.md#gck-本地合约-spc)验签。浏览公开页面和调用只读方法均无需打开钱包。首次创建钱包只注册一个 SPC 支付凭据，无需额外登录。

### 启动条件

使用[隔离源码开发网](../../docs/source-shardnet.md)，为根片初始化时指定 `--source --spc-contract-shard 1`，并配置固定镜像的编译环境。若要验证子片本片转账，初始化时再加 `--shards 2 --spc-transfer-shard 2`。这些开关影响创世身份，请勿在已有网络上直接切换。

以下示例假定测试网网关已在 `127.0.0.1:31900` 运行，两个终端均在 GoChainKit 仓库根目录运行。若需领币，先在第二个终端按 [钱包示例说明](../../examples/gck/README.md) 设置指向同一测试网的 `GCK_SCRIPT`。

```sh
GCK_LISTEN=127.0.0.1:18727 GCK_GATEWAY=http://127.0.0.1:31900 go run ./cmd/explorer
```

```sh
GCK_EXPLORER=http://127.0.0.1:18727 GCK_DEV_SPC=1/PUBLISH,1/CALL scripts/gck-spc.sh run
```

钱包默认构建包含原生合约 SPC。上例的钱包白名单只开放根片源码发布和调用。钱包配置不能替代链上能力。请在浏览器打开 [统一入口](http://localhost:18725/)，设备确认绑定这个来源。

### 验收路径

1. 未打开钱包时访问 `#explorer/contracts`。打开已激活的源码合约，核对分片和锚点，下载 ABI，调用只读方法。历史详情转入钱包时只带入分片和地址，钱包应重新获取最新 ABI。
2. 在 `#wallet` 创建或打开钱包，确认执行片和余额。使用计数器示例发布源码，核对源码、账户和最大扣款，先取消一次并确认没有广播，再重新准备并确认。保存交易 ID 和合约地址。发布回执成功后仍需等待合约激活。
3. 激活后读取 `Count()`，应为 0。通过钱包调用 `Incr(1)`，按原执行片查询回执。执行成功后重新打开最新详情，读取 `Count()` 应为 1。旧锚点上的查询仍应返回旧值。
4. 若开启子片转账，在两个分片分别核对余额、nonce 和回执。从回执进入交易详情，确认执行片号和交易 ID 一致。在合约列表与地址记录之间切换，检查链接保留片号。

记录网络、分片、交易 ID、执行状态和查询锚点。回执不能单独证明最终性。虚拟认证器测试与实体设备验收分开记录，真机还需核对浏览器、设备、金额精度、长地址显示和取消行为。

## Explorer 查询响应

独立访问默认返回 HTML。统一入口使用相同的 GET /、/search、/block/{id}、/tx/{id}、/address/{id}、/contracts 和 POST /contracts，显式发送 `Accept: application/json`。每次请求只查询一次。分片参数为正整数，省略时选择 1。

JSON 顶层包含 `Version`（当前为 2）、`Kind` 和 `Data`。普通查询的 Kind 为 `page`，合约为 `contracts`。两者都包含 Data.Shard、IDs、Title 和 Error。客户端应核对响应版本、种类与请求分片。数值高度按 uint64 解析，余额和金额按展示字符串读取。

- 区块摘要使用 TxCount，交易列表仅出现在顶层 Data.Txs。普通页提供 Blocks、Txs、Block、Tx 或地址余额。Partial 表示仅有部分历史结果。
- 合约页提供 Catalog 或 Contract。列表按 Callable 决定调用入口。系统合约使用 Systems 和 Native，只有 Read 为真的方法可以公开查询。只读表单仅使用 Views，提交时保留 address、shard 和 at。HasABI 表示可下载 ABI。
- 查询错误保留 HTTP 状态及 Data.Error。请求格式错误可能返回纯文本。下载 ABI 时返回原始 JSON 附件，不包裹页面数据。

系统合约单独列出，地址和方法来自浏览器构建版本的 Go 原生注册表，不计入分片部署记录。点击名称或按固定地址查询可查看注册方法及仓库 main 分支的实现。目录不代表当前分片已启用所有功能。

统一站点右上角选择器使用 localStorage 的 `gck.currentShard` 记录分片编号。显式分片链接优先，刷新后重新获取可用分片。帮助入口为 [#help](http://localhost:18725/#help)。系统合约的 BalanceOf 使用账户快照，其他只读方法调用分片原生查询接口。资产转账需要钱包确认。

系统合约目录保留全部内置条目。浏览器按 ABI 的 RootOnly、Requires 和所选分片的在线状态标注不可用方法，治理写入由已登录的钱包核对账户。金额按 Output 语义精确转换成 GCK，原始结果和查询锚点可用于复核。1 GCK 等于 10^18 个最小单位。
