# C1 独立验证 · 2026-12-25

macOS arm64，Node 22.17.1，Chrome 159.0.8154.113。WalletKit b11ab4f 与 GoChainKit d54e394。
仅在指定隔离网启动后从 GoChainKit 根目录执行。每轮使用新配置目录和新地址，申请一次水龙头，自动模式会发五笔测试交易。可见模式需要 macOS 录屏与辅助功能授权，仅供人工核对，进程退出码不能证明显示正确。

```sh
go build -mod=readonly -o probe/cli ./cmd/gochainkit-wallet
node probe/decimal.mjs
bash probe/run.sh
swiftc -module-cache-path probe/cache probe/windows.swift -o probe/windows
VISIBLE=0.000000000000000001 bash probe/run.sh
VISIBLE=123.456789012345678901 bash probe/run.sh
```

钱包 http://localhost:18725/ ，浏览器 http://localhost:18727/tx/{id} ，网关 http://127.0.0.1:31900/v1/shards 。
平台 d986bbc860ff0943c03fd238d107ed41bd405a6add70f1f686d8c9e4dd96e929 单根片 1。部署与节点存活由父任务核验。

前端 6 正例含 uint128 最大值，11 反例含第 19 位为零。实链界面拒绝全部 11 反例。CLI account transfer --api bad 在请求前拒绝零、负数、指数、19 位、溢出及双参数。--amount 1 明示最小单位及换算值。
链端 model/account/spc.go 校验 payment.get、来源、链绑定挑战、金额、货币、费用标识和签名，account.go 版本含 18725-gck18/v2。钱包 examples/c1/app.mjs 直接调用 PaymentRequest，未见普通签名回退。

真实 Chrome SPC + CDP 虚拟认证器，自动拒绝后余额及 nonce 不变。自动接受五笔均成功，逐笔核对回执、收发余额差、nonce、钱包刷新和浏览器双单位。每笔费 1 最小单位，nonce 0 → 5，余额 10000 → 9873.943210987654321093 GCK。随机测试收款地址无保留私钥，仅用于验证入账。
      from: '556128e88b3ad69870ac00a61b0bd4610c41d21523b85ede62023ca016b0a222',
      to: '426035dfece72b37c5c442035df67833a22fd74785176acce8c00a75b8cd369d'
    confirmed 3208e34a7e789c844342b86412ddbad964031c5c4e36f0db0ced08c0e6e127e1
    转账金额　0.1 GCK
    合计扣除　0.100000000000000001 GCK
    confirmed 18791f8a0279a0327c4ae35f7be9cd5806c7165b4928255cc86820503936f348
    转账金额　1.25 GCK
    合计扣除　1.250000000000000001 GCK
    confirmed 7ae7fbf11b553853ef0b5f2c60e54f7678c03783d6d3db963075620fc572036a
    转账金额　0.000000000000000001 GCK
    合计扣除　0.000000000000000002 GCK
    confirmed 983d18ae12be4e27b43775fde2595c7b130ca45c5110caada020f71781e9ce69
    转账金额　123.456789012345678901 GCK
    合计扣除　123.456789012345678902 GCK
    confirmed 796ac3d777b292fdcc59051681efc01dc3b9b9567a8b162fab5f72bca89b1878
    转账金额　1.25 GCK
    合计扣除　1.250000000000000001 GCK
    confirmed ed32db2626fc1178530161c7bebd49eac4318dd0a8709efc92a3769f1b8133d9


首笔为水龙头，末笔输入 1.250000000000000000。另开有界面 Chrome 验证钱包内历史跳转和返回，再分别请求最小单位及 18 位混合金额。页面保持处理中，macOS 窗口截图失败，辅助功能 AXWindows 返回 -25211。原生弹窗可见位数、费用截断、真机生物认证均未验证。自动模式只能证明精确值通过原生签名与链端校验。
