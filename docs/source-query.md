# 源码合约在线查询

使用启用源码发布的账户链和分片 Gateway。首次读取详情，从响应取 at，后续请求固定相同分片和 at。以下命令在仓库根运行。

```sh
go run ./cmd/gochainkit-wallet account contract --api "$GW" --shard 2 --contract "$ADDR"
go run ./cmd/gochainkit-wallet account contract-source --api "$GW" --shard 2 --contract "$ADDR" --at "$AT" --out original.go
go run ./cmd/gochainkit-wallet account export-abi --api "$GW" --shard 2 --contract "$ADDR" --at "$AT" --out confirmed.json
go run ./cmd/gochainkit-wallet account view --api "$GW" --shard 2 --contract "$ADDR" --at "$AT" --function Read --gas 1000000 --params '[]'
```

节点 GET /v1/contracts/{address} 及 /source、/abi 使用十六进制地址，可附 ?at=十六进制区块ID。Gateway 将 /v1 换为 /v1/shards/{id}。source 为原文字节的 Base64，abi 为已确认 JSON。contract 内含 SHA-256 摘要，CLI 导出前核对并拒绝覆盖。非 Active 的 ABI 返回 409，未知锚点返回 404。

POST /v1/shards/2/contracts/query?at=... 的 JSON 形如
`{"address":"<64 hex>","method":"Read","gasLimit":1000000,"params":[]}`。
按 ABI 顺序传参，结构体按导出字段名，切片和数组为列表，字节切片使用 Base64。64 位整数推荐传十进制字符串，解码后返回字符串。检查 result.status，成功时读取 value 和 result.gasUsed。inactive 表示尚未激活，not_view 表示没有该只读入口。旧版 Contract/Args 二进制调用仍可用。
