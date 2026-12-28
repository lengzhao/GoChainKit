# 单机 BatchBFT 根片

在无空格路径的仓库根目录执行。需要 Bash、Go、Python 3、OpenSSL、curl。新目录只初始化一次，保留 data/c1-local 全目录，勿上传密码、签名库或节点数据。同一时间只运行一个管理命令。

```bash
L=scripts/c1-local.sh
$L init
$L start
$L status
curl -fsS http://127.0.0.1:31900/v1/shards
grep stage=installed data/c1-local/net/nodes/s1-v00/node.log | tail
B=$(python3 -c 'import json; print(json.load(open("data/c1-local/net/network.json"))["shards"][0]["faucet"]["accounts"][1]["address"])')
$L wallet balance --shard 1 --key account-000
$L wallet transfer --shard 1 --key account-000 --to "$B" --amount-gck 10000 --wait
# 将返回的交易 ID 赋给 TX，等包含交易的检查点 installed 后复查
$L wallet receipt --shard 1 --id "$TX"
$L restart
$L wallet receipt --shard 1 --id "$TX"
for k in account-000 account-001; do $L wallet balance --shard 1 --key "$k"; done
# 完成后用 $L stop
```

API 31600–31620，P2P 31700–31720。内部沿用全互联，对外提供 v00、v01 两个 seed。另开终端执行
`scripts/c1-join.sh --run-for 100s`，仅使用 data/c1-local 下的 net/platform.yaml 和 seeds 加入，独立生成身份，API 31690、P2P 31790。核对 observer=true 和 stage=installed。只读观察者不占验证席位，不由 stop 管理。回环地址仅适合同机，异机需另行提供可达的两个 P2P 入口并保留 peer ID。

本地域名模板用 `C1_DOMAIN=gateway.test caddy run --config deploy/c1/Caddyfile`，需要 Caddy 及本地 443 监听权限。使用内部 CA，客户端指定其根证书及 `curl --resolve gateway.test:443:127.0.0.1 --cacert "$ROOT_CA" https://gateway.test/v1/shards`。未配置公网 DNS 或公有证书。

新网每个创世账户 1000000000 GCK。水龙头每次转 10000 GCK，另扣手续费。钱包来源 http://localhost:18725，浏览器 http://localhost:18727，容器内设置 C1_GATEWAY=http://c1:31900（需容器网络可达）。
账户 CLI 的 --amount-gck 为正十进制，最多 18 位小数。旧 --amount 和 --fee 的纯整数均为最小单位，带 coin 后缀表示 GCK。JSON 中 balance、amount、fee 保留最小单位，balanceGCK、amountGCK、feeGCK 和本片转账 totalGCK 为十进制 GCK 字符串。

## 旧网络 2026-12-25 本机实测（最小单位，不代表新网）

Darwin arm64，Go 1.27.3，基线 0d912c2。21 个节点先后安装 23、47、71，全停重启恢复 F=71 后 21 个节点均安装 95。独立观察节点也安装到 95。
交易 f6572a4c5a8138d1d0f077cf56846d3e962d72249f1bb922f89f06b912491499 金额 100，费用 1。重启前后回执 success，区块 4eeb5e9f412daa9808a2606965386e676a5343175ac29b01623fdb173f67d879，余额分别为 999999999899 和 1000000000100，nonce 分别为 1 和 0。仅本机测试资产。未实测 Caddy、异机和公网。

## 本地网 SPC 显示名称升级

默认构建沿用原 SPC 支付工具名称。仅限可协调停机的隔离开发网，先备份链数据，再用 -tags gckdisplay 同步构建全部验证节点、网关和交易客户端。WalletKit 对应开关为 GCK_SPC_DISPLAY=1。该选项会改变 SPC 交易的接受范围，不能混用两种节点，协议标识不会自动检测此差异。

新版为转账和合约生成 GCK 名称，并按原始签名数据验证历史 C1 名称。旧版无法验证新名称。新交易上链后不能直接用旧节点读取升级后的数据卷。恢复升级前备份会丢失备份后的交易，优先保留兼容版节点。
