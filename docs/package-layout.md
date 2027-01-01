# 领域布局与配置迁移（GCK-22）

在 GCK-21 的注册同包规则之上，取消 `plugins/` 并按使用领域归并。
顶层按领域组织，公共契约见 [架构与组合原则](architecture.md)。`shard` 是分片平台的领域包（平台清单与身份推导，见 [分片协议](sharding/protocol.md)），[账户配置](../shard/account/profile.go)负责选择交易池等组件。生成密钥和节点配置的组合代码在 `cmd/gochainkit-shard`。`contract` 是 Go 合约运行时领域（见 [Go 合约运行时](contract-vm.md)）。

- storage 包保留原子提交 owner；后端、管理服务、归档和 journal 是其子包。
- composed 的 PoW 规则归入 `protocol/composed/pow`；PoA 规则、成员、选链和本地封印归入同一 `protocol/composed/poa` 包，分别使用 `New`、`NewMembers`、`NewChoice`、`NewSealer` 构造。通用工作量策略也被 powkv 使用，放在 `protocol/work`。
- network 包旁放 identity/router；replication 包旁放正文获取与补齐；builder/selector 保留可替换策略边界。
- api 包旁放高度查询、metrics 和通用 HTTP transport；node 包旁放 application/startup、assembly、devnet；[钱包适配器](../wallet)供独立 Go 包使用，命令行位于 [cmd/gochainkit-wallet](../cmd/gochainkit-wallet)。[Explorer](../cmd/explorer)使用独立的[历史索引](history-index.md)。
- 注册与实现同包。二进制显式 import 所需实现，不增加聚合包或路径别名。

## Network 的唯一来源

PluginKit 中 `model/account`、`model/utxo`、`model/bitcoin`、`model/evm` 返回 `cap/model.Factory`，模型 config 只包含该模型的参数。`protocol/composed` 的 `config.network` 传入工厂并创建独立 engine；每个协议持有自己的实例，不修改共享模型。需要读取运行中的 engine 时，可通过协议的 `cap/model.Provider.ExecutionModel()` 访问。组合模型也可以为查询路由显式注入 reader。

```yaml
model: {use: model/account, config: {}, deps: {signatures: verifier}}
verifier: {use: keystore/ed25519/verifier}
rule: {use: protocol/composed/pow}
protocol:
  use: protocol/composed
  config: {network: example, genesisTime: 1700000000}
  deps: {model: model, rule: rule, choice: rule}
```

直接调用 Go 库的 `New(Config{Network: ...})` 仍显式提供 network；配置的序列化和协议身份算法保持原语义。此变更不保留旧插件 kind 或重复 network 字段，旧配置会在严格解析或装配时失败，请与二进制一起更新配置。

## Kind 迁移

`protocol/composed/pow-protocol` 已并入 `protocol/composed`，工作量能力由传入的 WorkRule 决定。

实例 ID 与 kind 无关，原 ID 可保留。所有随仓 preset、devnet 模板/生成器、运维脚本已同步。

| 原 kind | 新 kind |
| --- | --- |
| `protocol/composed-pow` | `protocol/composed` |
| `importer/branch` | `replication/importer` |
| `sync/chain` | `replication/sync` |
| `rules/pow` | `protocol/composed/pow` |
| `rules/poa` | `protocol/composed/poa/rules` |
| `validator/static` | `protocol/composed/poa/members` |
| `choice/authority` | `protocol/composed/poa/choice` |
| `seal/authority` | `protocol/composed/poa/sealer` |
| `executor/composed` | `protocol/composed/executor` |
| `executor/kv` | `protocol/kv/executor` |
| `executor/powkv` | `protocol/powkv/executor` |
| `selector/fifo` | `builder/selector/fifo` |
| `secret/env` | `keystore/secret/env` |
| `app/gochainkit` | `node/application` |
| `startup/gochainkit` | `node/startup` |
| `backend/memory` | `storage/backend/memory` |
| `backend/bolt` | `storage/backend/bolt` |
| `archive/transactions` | `storage/archive` |
| `state/journal` | `storage/journal` |
| `identity/libp2p` | `network/identity` |
| `message/router` | `network/router` |
| `observe/metrics` | `api/metrics` |
| `query/height` | `api/height` |
| `api/height` | `api/http/height` |
| `api/account` | `api/http/account` |
| `api/utxo` | `api/http/utxo` |
| `api/native-bitcoin` | `api/http/bitcoin` |
| `api/evm` | `api/http/evm` |
| `api/ops` | `api/http/ops` |
| `api/admin` | `api/http/admin` |
| `transactions/bitcoin` | `model/bitcoin/adapter` |
| `transactions/ethereum` | `model/evm/adapter` |
| `body/local` | `replication/materializer/local` |
| `body/fetch` | `replication/materializer/fetch` |
| `body/remote` | `replication/body/remote` |
| `body/server` | `replication/body/server` |
| `signer/ed25519-verifier` | `keystore/ed25519/verifier` |
| `signer/ed25519-keystore` | `keystore/signer` |

`model/*`、`storage/{memory,kv,admin}`、`network/libp2p`、`builder/basic`、`mempool/memory`、`consensus/*`、`node/{default,coordinator}`、`api/{query,http}`、`keystore/*` 和 protocol 自身的 kind 按所属包保持。HTTP URL 路由与存储事务语义保持。

## 账户合约的公共边界

- [cap/query/account](../cap/query/account/call.go) 定义 Call、Receipt、Event 和 CallReader，HTTP 路由仅读取这一能力。执行上下文和授权留在模型层。
- [common/contractabi](../common/contractabi/input.go) 供账户模型、合约运行时、账户客户端和钱包共用。外部依赖限于类型协议和二进制编解码，不加载 VM 运行时或编译器。原 contract/codec 路径已移除。
- [依赖检查](../scripts/check-dependencies.py) 校验包的导入方向。[文档检查](../model/account/documentation_test.go) 随账户包测试核对版本、方法表和文件链接。
