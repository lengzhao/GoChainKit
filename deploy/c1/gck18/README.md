# 本地 GCK 18 位小数测试网

将 GoChainKit 和 WalletKit 并排检出到同一父目录，使用两仓 feat/gck18-spc 分支（WalletKit b11ab4f）。需要 Bash、Go 和 Docker Compose。进入本目录执行

```sh
bash build.sh
docker compose up -d --build
```

访问 http://localhost:18725/ 使用 Passkey 钱包和区块浏览器。网关端口 31900，独立浏览器端口 18727。仅限本机测试资产。预设子网 172.29.254.32/28 如与其他网络冲突请先调整。项目名和数据卷沿用本次演练，已有实例会被更新。使用 docker compose stop 停止并保留数据。

1 GCK 等于 10^18 个最小单位。CLI 使用 --amount-gck 1.25 指定 GCK，裸整数 --amount 仍按最小单位解析。
