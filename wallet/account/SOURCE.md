# 源码合约钱包

在 GoChainKit 根目录执行下列命令。开发网配置见 [启动文档](../../docs/source-shardnet.md)。

    go test ./wallet/account/...
    (cd wallet/account && go test -v -count=1 -run TestSourceCLI)
    ctx=$(mktemp -d)
    CGO_ENABLED=0 GOOS=linux go build -o "$ctx/worker" ./cmd/source-worker
    docker build --iidfile "$ctx/imageid" -f cmd/source-worker/Dockerfile "$ctx"
    GCK_WORKER=$(cat "$ctx/imageid") go test -count=1 -run '^TestSourceWorker$/^0$' ./model/account

最后一项使用开发网的本地编译镜像，直接在双分片测试中用钱包构造并签名发布交易，再经真实网关读取详情、源码、ABI 和 Read。编译镜像须与当前 VM 版本匹配，旧镜像的产物可能无法通过摘要校验。

1. 从可信的协议配置取得 account.SourceConfig，用 Preview(source, cfg) 预览地址。源码按原始字节处理。用 Gateway.Platform 获取分片费表，用 Platform.BuildPublish(shard, nonce, source, cfg) 获取交易和 Fee。窗口由链决定，默认 30 块。
2. 使用下方 SignContract、Gateway.Submit、Gateway.Wait。发布回执只说明交易执行结果。用 Gateway.Contract(ctx, shard, addr, "") 获取最新状态，后续读取固定在返回的 At。仅 Active 可交互。状态进展时重新获取快照，遇到未知锚点显式报错。
3. 只读使用 Gateway.Query(ctx, snapshot, gas, name, params...)。写入使用 Platform.BuildCall(snapshot, nonce, gas, name, params...) 后签名提交。Gas 由调用方指定，Fee 为上限。通过 snapshot.Function(name) 的 Decode 解码成功回执的 Output。
4. 参数逐个传 json.RawMessage。64 位整数推荐十进制字符串，字节切片用 base64，结构体按 ABI 字段传对象。钱包 Fee、Amount 和账户余额上限为 uint64，超出时返回错误。分片使用非零 uint64 ID。

Tx 为钱包意图，Transaction() 返回链原生交易。签名域为 account/tx v1，提交数据为 base64 编码的规范 CBOR。可信网关负责快照真实性，摘要核对无法替代共识证明。

### 专用签名确认

下例将 wallet/account/keystore 导入为 gckks，将 examples/terminal 导入为 terminal。用 gckks.Account(ctx, platform, signer) 取得 Ed25519 账户。发布时 snapshot 传 nil，写入时传 Gateway.Contract 返回的可信 Active 快照指针。可在 Write 上设置 tx.Allowance，再调用 Platform.Quote 核对最低费用。交互终端示例

    ad := gochainkit.Adapter{P: platform}
    signed, err := gckks.SignContract(ctx, ad, owner, &tx, snapshot,
        gckks.Signer{S: signer}, terminal.TerminalPrompt(os.Stdin, os.Stdout))
    if err != nil { return err }

仅成功后提交 signed。终端输入本次随机码批准，其他输入取消。自定义 ContractPrompt 必须完整展示传入文本，每次取得明确批准才返回 nil。串行处理编辑和签名，内容变化后重新发起。本节的通用 Sign 和转账授权接口不处理合约签名。设备凭据直接签署合约交易的流程见 [GCK 原生 SPC](../../examples/gck/README.md#原生-spc-合约开发网)。网关超时先按 signed.ID 查证。

## 链适配与网关兼容性

Gateway 复用 GoChainKit 的 client/gateway、client/account 和 client/httpapi。按分片查询账户和回执时，网关及代理须保留与请求一致的 X-Shard 响应头。Wait 同时核对交易 ID、区块 ID 和块内索引。调用方可用 errors.As 取得 *APIError，按状态和错误码处理，避免依赖错误文案。

签名交易指定分片时通过 wallet/account 解码并校验分片。转账、发布和写调用分别在 transfer.go、publish.go 和 write.go 中实现构造与回执检查。增加交易类型时，在 Tx.operation 中选择实现，并按需提供合约确认或支付确认能力。此处的转账确认与原生 SPC 合约签名使用不同的授权流程。
