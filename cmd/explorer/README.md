# BatchBFT 本机只读浏览器

在本目录运行（Apple Silicon，Gateway 为 host.docker.internal:31900，分片 1，需空闲容器名及端口）。

```sh
dir=$(mktemp -d) && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$dir/gckweb" . && docker build -q -t gck18-explorer:local -f Dockerfile "$dir" && docker run -d --name gck18-explorer -p 127.0.0.1:18727:8080 gck18-explorer:local
```

打开 http://127.0.0.1:18727/ 。交易、区块、地址直链分别为 /tx/{id}、/block/{hash}、/address/{address}。搜索按交易、区块、地址依次识别 64 位十六进制输入。网关可能对不存在的地址返回零。

从当前链头按父哈希最多回查 512（地址列表 4096） 块（不含创世块），内存缓存最多 8192 个按哈希读取的区块。高度搜索及地址列表受此窗口限制。哈希和交易直查取决于网关留存。只解码普通本分片转账金额和接收方。最终高度与交易最终性无直接证据时显示未知。
GCK_GATEWAY sets the gateway origin (default http://host.docker.internal:31900). Signature labels follow the native account public key format.

## 源码合约

从导航进入 /contracts，输入分片号和合约地址。查看最新状态会获取新锚点，原文、ABI 和调用固定在详情锚点。参数逐项输入 JSON（字符串带双引号），结果保留 JSON 类型。仅 Active 且有 ABI 时显示只读入口。

双片回归按 docs/source-shardnet.md 操作，init 增加 --shards 2，在 TestSourceNetwork 通过后保持网络运行。以下命令从仓库根目录分终端执行，浏览器测试需要本机 Chrome 和可由 Node 加载的 playwright-core。

    "$SHARDNET_BIN/gochainkit-shard" gateway --network "$SOURCE_NETWORK" --listen 127.0.0.1:38888
    GCK_LISTEN=127.0.0.1:38889 GCK_GATEWAY=http://127.0.0.1:38888 go run ./cmd/explorer
    node cmd/explorer/contracts.cjs

完成后停止 Explorer、网关并执行 net stop。

## 钱包联动

地址页的「向该地址转账」和已激活源码合约的「在钱包中调用最新合约」链接到本机 WalletKit 站点（localhost:18725）。内嵌浏览时回到顶层钱包，独立浏览时在当前标签打开钱包。只传地址和必要的分片号。钱包重新查询当前 ABI，金额和参数由用户填写，浏览器不代为签名。历史详情中的链接也只打开最新合约。

## 测试网合约列表

统一站点的「合约」对应 /contracts。按链头的父哈希回查分片 1，收录成功发布的源码及部署成功的合约包。按部署高度倒序，每页 10 条。只在回执的交易 ID 和区块 ID 均匹配时计入，源码状态固定在本次链头查询。待激活和被拒绝的发布都会标明状态。列表不表示交易最终性。

进程内索引按区块哈希续接。重启、分叉或长时间未访问后可能需要回查。每次最多补查 2048 个历史块，时间上限 2 秒。界面显示已覆盖范围，刷新可继续，网关未保留的数据无法列出。其他分片的源码合约可按分片号和地址查找。
