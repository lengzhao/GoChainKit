# GoChainKit

基于 Go 和 PluginKit 的模块化区块链开发框架，目标是通过配置装配模块，快速构建一条新链。

单链可通过 CLI 装配 single、PoW 或签名 PoA，使用 libp2p 同步。账户、UTXO、原生 Bitcoin 和 London EVM 可按预设选择。同链多模型需要额外的组合插件。

分片账户链支持按需建片、成员选举和直接邻片转账。使用 `account-batchbft` 可启用检查点终局。合约开发支持 Go VM 和原生系统合约，应用可通过网关、钱包和 Explorer 接入。

接口分层采用稳定的 `core` 与可演进的 `cap/<能力>`；领域实现和插件通过类型化 Deps 组合。先读 [架构与组合原则](docs/architecture.md)，再查 [能力分层与实现状态](docs/capabilities.md)。

[功能矩阵与验收范围](docs/feature-matrix.md) · [钱包接入与迁移](docs/wallet/gochainkit.md) · [原生 SPC 示例](examples/gck/README.md)

## 数据格式与升级

**本次升级需要重新生成平台配置和创世，使用独立数据目录。** 停写后备份原目录、配置和密钥，保留旧程序用于回退。节点、网关、钱包和演练工具同步升级。没有旧格式回退或自动迁移。详见[部署与回退](docs/production-deployment.md#82-协议或链规则变更)。

- 平台身份域为 `platform/v2`，系统激活规则绑定检查点周期，组合协议显式绑定状态承诺方案。启用 VM 的分片账户链还绑定[入站合约再次发送](docs/sharding/contracts.md#入站调用再次发送)规则 `+inbound-send/v1`。
- 使用 [GoVM v0.6.0](docs/contract-vm.md#版本与装配) 重新编译合约并核对地址。Asset 管理账户余额，VM 管理[具名 Object 余额和租期](docs/contract-vm.md#具名-object-的余额与租期)。
- [建片载荷](docs/sharding/root-management.md)只包含 `ID` 和 `Burn`。拓扑文件必须带版本号，同步响应必须携带高度。交易池恢复遇到替换冲突时返回错误。

账户交易 v1 使用 [统一合约调用](docs/sharding/system-contracts.md)。本片转账调用 Asset.Transfer，部署调用 ContractManager.Deploy。所有调用显式指定方法和 GasLimit，MaxFee 限制总费用，Allowance 限制本次授权收款。详见[钱包](docs/sharding/wallet.md)和[交易格式](docs/sharding/data-structures.md)。

节点间通信、区块、交易、回执和内部持久化记录使用二进制。除专用格式外，内部结构使用[确定性 CBOR](common/wirecodec/codec.go)。HTTP 和 CLI 保留 JSON，配置文件仍用 JSON 或 YAML。对外的 `data`、`raw` 等字节字段仍是 Base64，解码后按对应的二进制格式读取。邻片 HTTP 同步显式请求 `application/cbor`，默认响应仍为 JSON。

## 开发

需要 Go 1.26.1，与当前 PluginKit 版本要求一致。

```sh
go test ./...
go test -race ./...
go vet ./...
go test ./tests/integration -v
```

## 三节点 Docker 货币网络

```sh
docker compose up -d --build --wait
python3 scripts/devnet-smoke.py
```

自动生成三个独立节点的加密 P2P 身份和矿工钱包，持续挖矿、传播交易、同步及持久化。UTXO 货币支持签名转账、找零、手续费、确定性 coinbase 系统输出、奖励成熟期、减半和难度调整；按累计工作量选链并处理分叉重组。

API 默认位于本机 8081–8083，钱包命令为 `gochainkit-wallet`。启动、转账、开发参数与完整验收步骤见 [三节点 Docker 网络](docs/docker-devnet.md)。这是采用自身交易/网络格式的独立开发链。

## 文档导航

| 任务 | 入口 |
|---|---|
| 确认支持范围 | [功能矩阵](docs/feature-matrix.md) · [待验收事项](TODO.md) |
| 开发插件 | [架构](docs/architecture.md) · [接口](docs/interfaces.md) · [开发规范](docs/development-conventions.md) · [依赖边界](docs/dependency-boundaries.md) |
| 选择执行与存储方式 | [执行模型](docs/execution-models.md) · [原生链](docs/native-chains.md) · [交易池](docs/block-production.md) · [存储](docs/storage.md) · [引用式正文](docs/reference-bodies.md) |
| 运行网络 | [三节点 Docker](docs/docker-devnet.md) · [网络与共识](docs/network-consensus.md) · [分片协议](docs/sharding/protocol.md) · [BatchBFT](protocol/composed/batchbft/README.md) |
| 发布和调用合约 | [Go VM](docs/contract-vm.md) · [系统合约](docs/sharding/system-contracts.md) · [源码开发网](docs/source-shardnet.md) · [源码和 ABI 查询](docs/source-query.md) |
| 接入应用 | [HTTP API](docs/api.md) · [钱包 CLI](docs/sharding/wallet.md) · [本地 Web 钱包](docs/wallet/localhost-wallet.md) · [Explorer](cmd/explorer/README.md) · [历史索引](docs/history-index.md) |
| 部署与排障 | [单链部署](docs/production-deployment.md) · [密钥](docs/key-management.md) · [指标](docs/operations.md) · [故障验证](docs/testing/fault-validation.md) · [性能](docs/performance.md) · [安全审查](docs/security-review.md) |

## 状态承诺与旧数据

状态以共享子树的不可变状态树存储，历史版本只增不删。状态根方案由协议配置 `stateCommitment` 决定：默认使用 `state-tree/v1` 增量计算，显式指定 `flat/v1` 时全量计算。方案属于链规则，见 [状态承诺方案](docs/interfaces.md#状态承诺方案)。

切换状态承诺会改变创世。指定 `flat/v1` 无法恢复旧组合协议的链身份。

协议化接口与旧固定格式 API 不兼容。Bolt 使用格式 5（状态树，分支账本带链接与高度索引），并核对协议与创世绑定。数据库和快照只支持格式 5，详见[持久化存储](docs/storage.md)和[生产部署手册](docs/production-deployment.md#8-升级与迁移)。[UTXO 模型](model/utxo/README.md)的基础版本为 `1/owner-index`（所有者索引属于共识状态），此前的 UTXO 链需要新链或协调迁移。

## 启动开发链

```sh
go run ./cmd/gochainkit --config presets/single.yaml
# 有界运行后自动关闭；数据库位于进程工作目录的 data/chain.db
go run ./cmd/gochainkit --config presets/single.yaml --run-for 5s
```

默认配置使用 PluginKit v0.2.1 的普通 `main` 插件入口：`node/application` 运行节点并打印监听地址，`node/default` 负责账本与资源的启动、回滚、关闭和任务监督。二进制通过 `app.Main` 启动，命令行解析也由启动插件提供。重复启动命令会打开原账本并继续出块。客户端提交已经签名的协议交易；受理不代表确认。自定义程序可自行选择插件包，不必导入全部内置实现。详见 [节点运行](docs/node-runtime.md) 和 [外部 API](docs/api.md)。

## PoW 开发网络

```sh
go run ./cmd/gochainkit --config presets/pow.yaml
```

启动后打印可用于种子连接的完整节点地址。为其他节点复制配置，使用独立数据目录、密钥保存目录和监听端口，并将该地址加入 network 的 seeds。设置共识配置 mining: false 可只同步不挖矿。详见 [网络操作与验证边界](docs/network-consensus.md)。

PoW 预设使用加密身份，运行前须通过环境提供 `GOCHAINKIT_KEYSTORE_PASSWORD`；口令不写入 YAML。旧明文 identityPath 不会自动迁移，保留原 PeerID 的导入方式见 [密钥保存](docs/key-management.md)。single 配置不需要口令。

领域包布局、kind 与 network 配置迁移见 [GCK-22 迁移说明](docs/package-layout.md)。
