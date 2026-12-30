# T06 · GCK Local Test 0.1.0

只用于本地开发版 Flask 和测试币。固定 Shard 1 同片转账。没有导入、导出私钥或任意消息签名接口。账户由 Flask 的 snap_getEntropy v1 和固定 salt 派生，Snap ID 或熵源改变可能换地址。使用隔离的空白测试钱包。仅信任自己控制的本机服务。

## T07 接入

1. Node 22，在解包目录运行 `npm start` 即可提供已打包版本。用安装了 Flask 的测试配置打开 http://localhost:18706 ，点击连接并审阅权限。示例页 index.html 的 invoke 函数只用 wallet_requestSnaps 和 wallet_invokeSnap 管理和调用 Snap。未使用以太坊链 RPC。
2. 让本地原生 Gateway 在 127.0.0.1:31880 提供 /v1 接口。若 T07 端口不同，修改 index.js 与 test.mjs 中的端口，重新构建并重新连接。不要将端口映射到公网。用 `curl http://127.0.0.1:31880/v1/shards` 找到 id=1 的 chain，与本地创世配置独立核对。只接受 64 位小写 hex。账户响应需包含 X-Shard: 1、address 和十进制字符串 balance、nonce。
3. 点击查看账户，用同一 GoChainKit 网络的 CLI 或网页钱包向该地址发测试币。查询余额，记录双方初值。选 GoChainKit，输入已核对的 chain、对方地址及最小单位整数字符串。先取消一次，核对 nonce、余额未变。再逐项核对 Flask 显示的链、双方、金额、费用和 nonce 后批准。超时先查交易和账户再决定是否重试。
4. 返回 id 和 status 只代表网关响应。用 `curl "http://127.0.0.1:31880/v1/transactions/$ID?shard=1"` 和 `curl "http://127.0.0.1:31880/v1/shards/1/receipts/$ID"` 查交易和回执。用 CLI 和网页交叉核对成功回执、付款方扣款金额加实际费、nonce +1 和收款方增量。记录脱敏 ID、余额差和版本。不要记录熵、密钥或助记词。

调用参数示例（在示例页相同来源，连接后）

```js
const invokeGck = (method, params = {}) => window.ethereum.request({
  method: 'wallet_invokeSnap',
  params: {snapId: 'local:http://localhost:18706', request: {method, params}}
})
await invokeGck('account')
await invokeGck('balance')
await invokeGck('transfer', {format:'gck', chain, to, amount:'17'})
```

## 原生边界

两版地址均为 SHA-256(Ed25519 公钥)，签名帧见 keystore/ed25519/suite.go。nonce 取当前值加一。网关 POST /v1/transactions 的 data 为标准 base64。wire.js 只编码固定 Transfer 子集。

- GoChainKit 0d912c26c56d86cc74502305dcf6ad1b5b6aa278，model/account/{wire,account,fees}.go。gck 使用 account/tx 域版本 1、确定性 CBOR、资产系统合约 Transfer、16 字节大端金额、GasLimit 1、MaxFee 按 fees.gasPrice（零时默认 1）。仅适用默认 gas 配置。
- WalletKit localhost 03d27c4d89fbd82164995fcdd35abd11a59ea697，当时的适配器固定 GoChainKit 3e05f53d53b4。walletkit-v3 仅用于旧网络的分片 1，域版本 3、Go JSON、uint64 Amount/Fee、fees.transfer。旧平台从分片 0 编号。禁止混用两版签名或把旧版网关当作 GCK。T07 三端共网需网页端也使用 GCK 编码。

## 复现和证据

Node 22.17.1，npm 10.9.2，Go 1.27.3。在当前仓库的 examples/snap 执行。

```sh
npm ci --ignore-scripts
npm test
node smoke.mjs
```

npm test 重新构建并用 @metamask/snaps-utils 检查清单及校验和，在 SES compartment 中执行 dist/bundle.js。两次模拟 POST 的原始 data 经 stdin 交给各自 Go 校验器。GCK 用 DecodeSigned、TransferCall、Verifier 和 Wrap，旧版由 testdata/legacy 独立检查 JSON 编码、域版本 3 签名和交易 ID。测试固定熵仅限测试进程，绝不可充值。实测日志见 evidence.txt。

实测范围包括本机 HTTP 静态服务、真实 Ed25519、两个 Go 实现与 JS 封包互操作。模拟部分为熵、确认、余额、费率、分片发现及网关响应。未验证 Flask 实机安装、权限和 UI、扩展网络访问、节点接收、共识上链、回执或三钱包实转。检查时本机 31880 无监听，系统拒绝读取 Chrome 扩展目录，无法确认 Flask 安装情况。
