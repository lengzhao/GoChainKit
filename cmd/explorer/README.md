# C1 本机只读浏览器

在本目录运行（Apple Silicon，Gateway 为 host.docker.internal:31890，分片 1，需空闲容器名及端口）。

```sh
dir=$(mktemp -d) && CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o "$dir/c1web" . && docker build -q -t gck-native-explorer:local -f Dockerfile "$dir" && docker run -d --name gck-native-explorer -p 127.0.0.1:18717:8080 gck-native-explorer:local
```

打开 http://127.0.0.1:18717/ 。交易、区块、地址直链分别为 /tx/{id}、/block/{hash}、/address/{address}。搜索按交易、区块、地址依次识别 64 位十六进制输入。网关可能对不存在的地址返回零。

从当前链头按父哈希最多回查 512（地址列表 4096） 块（不含创世块），内存缓存最多 8192 个按哈希读取的区块。高度搜索及地址列表受此窗口限制。哈希和交易直查取决于网关留存。只解码普通本分片转账金额和接收方。最终高度与交易最终性无直接证据时显示未知。
C1_GATEWAY sets the gateway origin (default http://host.docker.internal:31890). Signature labels follow the native account public key format.
