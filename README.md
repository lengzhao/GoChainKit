# GoChainKit

基于 Go 和 PluginKit 的模块化区块链开发框架，目标是通过配置装配模块，快速构建一条新链。

当前支持配置驱动的独立节点 CLI、单节点出块、事务落盘与重开恢复。内置 single、PoW 与签名 PoA 开发共识，通过 libp2p 组成多节点开发网络；预设可分别选择账户或 UTXO 模型。同链多模型需要额外的组合插件。

接口分层采用稳定的 `core` 与可演进的 `cap/<能力>`；领域实现和插件通过类型化 Deps 组合。先读 [架构与组合原则](docs/architecture.md)，再查 [能力分层与实现状态](docs/capabilities.md)。

[钱包接入与迁移](docs/wallet/gochainkit.md) · [原生 SPC 示例](examples/gck/README.md)

## 数据格式与升级

账户交易 v1 使用 [统一合约调用](docs/plans/2026-12-20-account-contracts.md)。本片转账调用 Asset.Transfer，部署调用 ContractManager.Deploy。所有调用显式指定方法和 GasLimit，MaxFee 限制总费用，Allowance 限制本次授权收款。详见[钱包](docs/sharding/wallet.md)和[交易格式](docs/sharding/data-structures.md)。

节点间通信、区块、交易、回执和内部持久化记录使用二进制。原有专用二进制格式继续使用，原先用 JSON 编码的内部结构统一使用[确定性 CBOR](common/wirecodec/codec.go)。HTTP 和 CLI 保留 JSON，配置文件仍用 JSON 或 YAML。对外的 `data`、`raw` 等字节字段仍是 Base64，解码后按对应的二进制格式读取。邻片 HTTP 同步显式请求 `application/cbor`，默认响应仍为 JSON。

本次变更影响创世绑定、签名和 ID。请同步更新节点、钱包及演练工具，重新生成创世和节点配置，使用独立的新数据目录。没有旧格式回退或自动迁移，请保留旧目录及密钥备份。

## 已实现

- 格式无关的交易、区块、ID 和状态承诺接口，以及可注入的协议编解码、构造与验证能力。
- 默认 KV 协议的签名、ID 和状态根算法，隔离在 protocol/kv。
- 不透明收据载荷与通用确认交易记录，不强制默认区块头或账户模型。
- 有界内存交易池及 PluginKit 注册，支持去重和复制隔离；builder/selector/fifo 子插件负责预算选取。
- 构块插件、单节点定时共识和提交协调器。
- 最小键值执行器、内存状态/区块/回执存储，支持链头推进。
- 真实插件图装配与出块集成测试。
- 可选 PoW 协议、分支存储与累计工作量选链，支持原子重组及重开恢复。
- libp2p 网络：持久身份、种子重连、有界消息及协议/创世隔离。
- bbolt 持久化插件：区块、状态、已确认交易、回执和链头在同一事务落盘，支持重开恢复。
- 可组合 HTTP API：协议交易受理、链/区块/确认交易/回执查询、节点信息，以及按需装配的账户与 UTXO 查询。
- BTC/ETH 原生组件薄封装：交易编解码、BTC 脚本验证、ETH 发送者恢复，见 [原生交易库](docs/native-components.md)。
- XNO 原生组件薄封装：Nano 状态区块编解码、`nano_`/`xrb_` 地址校验与 raw 金额解析，见 [原生交易库](docs/native-components.md)。
- 原生 BTC UTXO 与 London EVM 执行模型：支持真实交易执行、合约、状态查询、出块、落盘、分叉重组及多节点同步，见 [原生模型完整自定义链](docs/native-chains.md)。
- 事务型 KV 后端：通用账本通过 Deps 选择内存或 Bolt；密钥保存与网络身份独立装配，支持加密文件及环境口令来源。
- 版本化 Ed25519 签名/验签、静态成员、PoA 轮值规则、独立封印与选链插件；观察节点无需共识私钥。
- 有界执行局部 Journal、嵌套 LIFO 回滚和窄快照适配，为独立 Runtime 提供 KV 隔离基础。
- 消息 Router、独立交易正文归档、composed 可选引用体与本地/远端补齐，覆盖分支恢复。
- 可选锚定高度查询及 HTTP 路由，支持历史和侧链头；分支账本使用持久化 canonical 高度索引。
- 运维：独立的令牌鉴权管理入口（健康/就绪探针、Prometheus 指标、peer 断开与持久封禁、审计）、告警规则与 Alertmanager 示例；在线一致性快照备份与校验恢复、全量审计与手动裁剪；侧链准入与交易池状态化准入。见 [生产部署手册](docs/production-deployment.md)。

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

## 设计文档

- [当前 TODO 与推进顺序](TODO.md)
- [消息路由、引用式正文与锚定高度查询](docs/reference-bodies.md)
- [架构草图](docs/plans/2026-10-17-gochainkit-design.md)
- [编程与模块接口规范](docs/development-conventions.md)
- [实现计划](docs/plans/2026-10-17-gochainkit-implementation.md)
- [持久化存储](docs/storage.md)
- [性能基线与扩展瓶颈](docs/performance.md)
- [密钥保存与身份适配](docs/key-management.md)
- [模块与协议接口](docs/interfaces.md)
- [外部 API、插件装配与资源限制](docs/api.md)
- [libp2p 与 PoW 开发网络](docs/network-consensus.md)
- [架构评估与下一步建议](docs/archive/architecture-review.md)
- [GOVM 功能差距与源码依据](docs/govm-feature-map.md)
- [GOVM 能力接口与插件组合草案](docs/plans/2026-10-20-govm-cap-design.md)
- [GOVM 基础插件与 PoA 运行](docs/govm-foundation.md)
- [生产就绪度与安全审查](docs/security-review.md)
- [生产部署手册](docs/production-deployment.md)（演练脚本 `scripts/production-drill.sh`）
- [运维探针与指标](docs/operations.md)
- [故障验证](docs/testing/fault-validation.md)
- [三节点 Docker 网络](docs/docker-devnet.md)

状态以共享子树的不可变状态树存储，历史版本只增不删。状态根方案由协议配置 `stateCommitment` 决定：内置预设、devnet 与 authority-init 生成的配置使用 `state-tree/v1`（增量计算，每块开销与状态规模无关）；未配置时为 `flat/v1`（全量计算，兼容此前的链）。方案属于链规则，见 [状态承诺方案](docs/interfaces.md#状态承诺方案)。

> 2026-12 起预设默认 `state-tree/v1`，创世随之改变：此前用预设生成的本地开发数据（如 `data/chain.db`）会因协议/创世不匹配被拒绝，需要删除后重新生成，或在配置中显式写回 `stateCommitment: flat/v1` 继续使用。永久无效交易会从池中驱逐，暂不可执行交易保留并跳过；链头冲突会重试，内部执行与存储错误仍向运行器报告。

协议化接口与旧固定格式 API 不兼容。Bolt 使用格式 5（状态树，分支账本带链接与高度索引），并核对协议与创世绑定。数据库和快照只支持格式 5，详见[持久化存储](docs/storage.md)和[生产部署手册](docs/production-deployment.md#8-升级与迁移)。UTXO 模型协议版本为 `3/owner-index`（所有者索引属于共识状态），此前的 UTXO 链需要新链或协调迁移。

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
