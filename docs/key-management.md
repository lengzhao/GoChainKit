# 密钥保存与身份适配

密钥保存、签名和链规则分层。`cap/keystore` 面向需要本地保存、可导出机密的消费者；`cap/signer` 面向签名消费者，不要求实现导出私钥。远程或硬件签名设备可以直接提供 Signer，无需实现本地 Store。

已实现最小保存能力、libp2p 身份消费及独立的 Ed25519 共识签名适配；具体套件和插件见 [GOVM 基础能力](govm-foundation.md)。本层不包含交易构造、HD 派生、自动轮换或 HTTP 密钥管理入口；基础 UTXO 钱包是独立命令 `gochainkit-wallet`，复用同一加密文件格式。

## WalletKit 迁移与兼容性

GoChainKit 直接依赖 WalletKit v0.2.0。独立构建无需同级源码目录、go.work 或本地 replace。

- `cap/keystore` 和 `cap/signer` 保留原导入路径，后者将 WalletKit 的签名域绑定到 `core.ID`。原 PluginKit 注册名、配置字段和节点装配入口不变。
- WalletKit 实现内存与加密文件存储、环境口令读取、密钥生成、Ed25519 签名及本地验签。旧密钥和地址无需转换。账户签名失败时不写入部分签名结果。
- GoChainKit 负责链 ID、费用、分片、规范交易编码、SPC 展示规则、证明检查和交易 ID。节点无需钱包服务或浏览器。原生 SPC 仅需支付凭据，设备直接确认交易。拒绝和取消均终止本次操作。
- 运行 `go test ./keystore/... ./wallet/account` 检查旧文件、交易与协议向量、外部签名插件和 SPC 设备替换。配套钱包验证见 WalletKit 的 examples/gck/README.md。

### 共识与治理签名

PoA 出块、检查点投票、超时投票和 BatchBFT 使用 `common/signing.Member` 绑定排班或委员会指定的算法和公钥。WalletKit 按原签名域调用设备，使用注入的验签器检查结果。PoA 先持久化防双签位置，验签失败也不释放该位置。BatchBFT 先记录投票意图，在日志事务中核对待签内容后调用设备。恢复时仍按原协议验证日志。

候选人授权支持 `SignCandidateWithVerifier`。自定义算法应传入配套验签器。旧的 `SignCandidate` 和只提供排班能力的外部出块规则仍支持原签名接口。它们用内置套件就地检查 Ed25519 签名，其他算法只核对设备公钥，完整验签由协议执行。

### UTXO 和 KV 签名

外部设备用 `signing.Raw{PublicKey: pub, Signer: device}` 绑定可信 Ed25519 公钥。设备实现 WalletKit 的 `Signer[[]byte]`，直接签署链端已编码的字节，不重复添加签名域。WalletKit v0.2.0 的域签名套件会增加前缀，因此旧私钥接口通过本地 Ed25519 适配器保留原格式。密钥加载和校验使用 WalletKit。

- UTXO 的 `Transaction.SignWith` 按输入顺序接收设备，固定所有公钥后生成同一份交易载荷。全部签名通过本地验证后才写回交易。
- 钱包的 `BuildTransferWith` 和 `SignEncodedWith` 复用同一设备。CLI 用 `wallet.Open` 打开本地签名器，命令结束时清除借用的密钥。
- KV 的 `Transaction.SignWith` 保持 `tx-sign/v1` 字节格式。原有的 `Sign`、`BuildTransfer` 和 `SignEncoded` 仍可使用。

## 组合边界

- Store 按显式 ID 读取、独占创建和删除机密；返回数据为调用方拥有的副本。
- SecretSource 提供文件加密口令；配置只保存来源信息，不保存口令文本。
- 加密文件实现负责认证加密、受限文件访问与完整独占发布；不理解区块链交易或 libp2p 协议。
- libp2p 身份适配器负责生成、校验和取得该网络所需的私钥编码，通过 Store 持久化。
- network/libp2p 只接收身份能力、构造网络连接；不直接管理密钥文件。
- keystore/signer 只消费指定 keyID，使用时读取并校验标准私钥材料；不隐式创建或替换共识密钥。验签插件只消费公钥，不依赖 Store。

构造函数不读取环境、不打开文件、不生成密钥。只有实际读取或创建时调用 SecretSource；缺少机密来源、错误口令或损坏记录必须失败，不能重新生成身份覆盖错误。

身份首次创建可能有竞争。创建必须是独占发布；落败者读取已经完整发布的身份，不能覆盖胜出者，也不能返回自己未保存的另一身份。

## 加密与记录

使用版本化记录，固定且有界的 scrypt 派生成本和 AES-GCM 认证加密。随机 salt、nonce 每次创建重新生成，认证数据绑定版本与记录 ID，避免把另一记录复制过来当成本记录。文件解析先检查格式及大小，不接受记录自行指定任意 KDF 工作量。

格式 1 使用 scrypt N=131072、r=8、p=1，派生 32 字节 AES 密钥；记录为版本字节、16 字节 salt、12 字节 nonce 和 GCM 密文。内置 Store 的机密上限 64 KiB，ID 上限 120 字节，文件名为 ID 原始字节的十六进制加 `.key`。这些是具体实现的限制，身份适配器只要求非空引用，不把文件名限制强加给其他 Store。同一加密文件 Store 串行执行 KDF，等待期间遵守 context；KDF 本身不可中断，固定成本限制单次工作量。

派生密钥与口令用完后尽力清理；Go 运行时和第三方库可能产生额外副本，这不构成受保护内存或硬件隔离的保证。返回私钥编码属于显式可导出身份能力，不扩散成所有 Signer 的公共方法。

文件内容完全写入、同步并关闭后才发布最终名称。新目录和文件分别限制为 0700、0600；非法 ID、路径逃逸及超大记录被拒绝。错误消息不得包含口令或私钥。不会自动重写用户已有文件。

加密算法 API 依据：[Go scrypt](https://pkg.go.dev/golang.org/x/crypto/scrypt)、[Go AEAD/GCM](https://pkg.go.dev/crypto/cipher#NewGCM)。协议格式、参数和行为以本仓库实现及测试为准。

## 现有数据边界

含网络的内置预设（pow、pow-account、pow-utxo、pow-reference、native-bitcoin、native-evm）和 devnet 模板采用以下依赖链，保存目录分别为 `data/pow-keys`、`data/pow-account-keys`、`data/pow-utxo-keys`、`data/pow-reference-keys`、`data/native-bitcoin-keys`、`data/native-evm-keys`（devnet 由 `gochainkit-devnet init` 改写为各节点的数据卷目录）。`gochainkit-authority-init` 生成的配置使用同样的 `keystore/secret/env` 和 `keystore/encrypted-file`，目录为 `<directory>/keys`：初始化时创建共识密钥 `consensus`（由 `keystore/signer` 使用），P2P 身份 `p2p` 在首次启动时创建；初始化本身也需要 `GOCHAINKIT_KEYSTORE_PASSWORD`。

```yaml
key-secret:
  use: keystore/secret/env
  config: {environment: GOCHAINKIT_KEYSTORE_PASSWORD}
keys:
  use: keystore/encrypted-file
  config: {directory: data/pow-keys}
  deps: {secret: key-secret}
identity:
  use: network/identity
  config: {keyID: p2p}
  deps: {store: keys}
network:
  use: network/libp2p
  config: {listen: [/ip4/127.0.0.1/tcp/19001], seeds: []}
  deps: {protocol: protocol, identity: identity}
```

运行前通过运行环境提供 GOCHAINKIT_KEYSTORE_PASSWORD。缺失口令只在实际使用时失败；不含网络的 single 配置不要求口令。既有保存目录权限也必须仅允许所有者访问，不会自动收紧用户目录权限。`keystore/memory` 仅用于临时开发与测试，退出后不保留身份。

机密保存与链规则、账本磁盘格式无关。生产环境中口令的注入方式、备份要求与共识密钥的使用限制见 [生产部署手册](production-deployment.md#3-密钥与口令)。旧版 network 的明文 identityPath 文件不会自动转成加密记录或被覆盖。已有网络身份需要显式导入后再切换配置；没有导入时，新保存位置生成的是新 PeerID，原种子地址不能据此视作同一身份。本轮不提供隐式迁移。

导入由应用程序完成：读取旧文件的 libp2p 私钥编码，验证编码后调用新 Store.Create(ctx, "p2p", material)。目录、口令来源与运行配置保持一致，导入成功后启动节点核对 PeerID。Create 不覆盖已有记录；不要为了导入先删除未知的现有密钥。

保存目录与口令来源需要分别备份与恢复。删除记录仅删除文件，不承诺在日志文件系统或备份介质上物理擦除密钥。
