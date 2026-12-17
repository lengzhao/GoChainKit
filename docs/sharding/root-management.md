# 根片管理合约与动态扩片

2026-12-16 · 分片 12/16 · 依据 [架构设计](2026-12-16-architecture.md) §1、§4

根片（1 号片）的管理合约受理创建请求，把新分片登记在根片状态里。各节点从根片登记中采纳新拓扑，在约定激活槽启动新片。已有分片的创世、签名域和交易 ID 都不变。

**兼容范围**　签名域稳定性适用于同一个 v4 网络内的扩片。v3 与 v4 的平台标识算法不同，已有 v3 网络无法通过直接替换清单保留原签名域。本次未提供 v3 数据迁移。

## 1. 稳定签名域与动态拓扑

| 内容 | 归属 | 加片后是否变化 |
|---|---|---|
| 名称、创世时间、槽长、引用延迟、拓扑规则、容量限制、合约运行时、管理规则 | `PlatformID`（清单 v4，`gochainkit/shard/platform/v4`） | 不变 |
| 各片成员、初始分配、费率、激活槽 | 该片自己的创世（成员集 ID、状态根、模型版本、`Layout.Binding`） | 只影响新片 |
| 哪些分片存在、何时激活、各片创世 ID | 动态拓扑：清单 `shards` 列表、`Layout.Chains` | 变化，但不进入任何签名域 |

- 清单 v4 去掉了 `shardCount`，分片按 ID 升序稀疏列出。`PlatformID` 不再哈希分片列表。
- `cap/shard.Layout` 的激活表改为 `Chains map[uint64]Chain{Activation, Genesis}`。`ValidateTable` 要求 0 号不存在，根片 1 号在 0 槽激活，其余分片的父片存在且激活不晚于子片。
- 交易签名域仍是该片创世绑定 `Domain(chain)`，交易 ID 仍是 `sha256(… ‖ chain ‖ JSON)`。拓扑不在其中，所以加片前签名的交易加片后照样有效，ID 也不变。
- 只启用根片的分片网络也绑定 Layout，因此从单根片扩出第一个子片时，根片创世不变。
- 新片的本地高度 h 对应全局槽 `Activation + h`，创世时间为 `GenesisTime + Activation × SlotSeconds`。PoA 规则、邻片校验器和网关查询都按这个关系换算。

## 2. 管理合约

交易类型 `KindCreateShard = 6`，只由根片执行：

```go
Transaction{Kind: 6, Shard: 1, Nonce, Amount /* 销毁额 ≥ createFee */, Fee,
    Create: &CreateShard{Parent, Right, Activation, Members: []ShardMember{{ID, Key}}}}
```

| 校验 | 失败处理 |
|---|---|
| 越权：`Shard` 不是 1 → 拒绝，不是 WrongShard；`Shard: 1` 的请求发到别的片 → 421 WrongShard；单链或无管理配置的根片 → 拒绝 | 无效交易 |
| 零号：`Parent = 0` | 无效交易 |
| 溢出：`Parent ≥ 2⁶³`（深度 63）无法表示子片；`2⁶³−1` 的右子片是 `2⁶⁴−1` | 无效交易 |
| 父片在当前槽已激活（初始片，或激活槽已到的登记片） | 执行时拒绝 |
| 目标编号空闲，包括已登记但尚未激活的编号 | `ErrShardExists` |
| `Activation ≥ 当前槽 + publicitySlots`，等于边界时接受，加法溢出时拒绝 | 执行时拒绝 |
| `Amount ≥ createFee`，费用和销毁额都计入 `Supply.Burned` | 执行时拒绝 |
| 成员数等于平台成员数；ID 和密钥在请求内唯一；密钥未被初始片或已登记片使用 | 执行时拒绝 |
| 加入新片后每片的最坏入站量不超过 `maxInboundMessages`，总片数不超过 `MaxShards` | 执行时拒绝 |

交易池按下一块的槽位提前执行同样的状态校验，不合规的请求直接返回 422。

根片状态写入以下键：

- `shard/registry/<be64 id>`：`Registration{ID, Parent, Activation, Members, Requester, Burned, Slot, Tx}`
- `shard/topology`：已登记分片的 `(id, activation)` 有序表，执行时据此做容量检查
- `shard/member-key/<key>`：已占用的成员密钥

收据为 `0x07 ‖ be64(id)`，由 `account.CreatedShard` 解码。管理规则（费用、公示期、成员数、容量、初始片和初始成员密钥）进入根片模型版本，即根片创世。登记片不在其中，所以登记后根片重启得到同一个创世。

清单新增 `management`：`createFee`（默认 1,000,000）、`publicitySlots`（默认 24 小时，2 秒槽为 43,200）、`fees`（新片初始费率）。登记片必须没有初始分配，费率等于 `management.fees`。

## 3. 采纳与上线

```text
gochainkit-shard create --network net.json --parent 1 [--right] [--extra-slots N]
    # 生成新成员目录和密钥，用根片测试账户签名请求，提交后等待收据
gochainkit-shard expand --network net.json
    # 读取 GET /v1/shards/registry，Adopt 到清单（PlatformID 不变），
    # 为新成员补充 network.json，重写所有成员配置（新增邻片端点）
shardnet.sh stop && shardnet.sh start   # 在激活槽之前全员重启
gochainkit-shard registry --manifest m.yaml --root URL [--out]   # 只导出扩展后的清单
```

`Adopt` 可重复执行。如果同一编号的激活槽或成员与登记不一致，或者清单里有根片未登记的非初始片，`Adopt` 报错。

重启校验链头时，只有所有底层错误均为依赖未就绪才重试。若同时出现磁盘读取失败等其他错误，节点立即返回完整错误，保持存储关闭。

## 4. 验证

运行 `GOMAXPROCS=2 SHARDS=3 PARENT=2 VALIDATORS=4 LOCALS=3 CONTRACTS=1 EXTRA=45 DELAY_SECONDS=60 bash scripts/shard-create-demo.sh` 可演练从三片扩到四片。每片包含一个全验证节点和三个局部验证节点。脚本核对新片作为接收方和发送方时的合约执行结果。出站承诺使用全局槽位，网关按本地高度读取区块。

| 项 | 位置 |
|---|---|
| 越权、零号、溢出、重复（初始片、待激活、已激活）、公示边界、费用、成员、密钥复用、容量、片数上限、交易池预检 | `model/account/management_test.go` |
| 清单 v4：稀疏 ID、父片约束、登记片形状、`PlatformID` 只随稳定参数变化 | `shard/manifest_test.go` |
| 根片登记 6 和 13 后，`PlatformID`、1–3 号片的网络名、创世绑定和 Layout 绑定都不变；加片前签名的交易在重建的 2 号片上验证通过且 ID 不变；新片创世时间、3↔6 边在激活槽和激活槽 + K 时的状态；新片节点配置可生成；`Adopt` 规则 | `cmd/gochainkit-shard/registry_test.go` |
| 多进程演练：单根片 4 节点起步 → 链上拒绝（公示期、未激活父片、重复）→ 登记 2 号片 → expand → 全员重启（4 个根片节点的链绑定和登记一致）→ 加片前离线签名的交易重启后被接受 → 2 号片按时出块 → 1→2 转账 50 入账，网关按 `本地高度 = 槽 − 激活槽` 追踪 | `scripts/shard-create-demo.sh` |

2026-12-17 按上述配置完成 16 节点演练。第 70 槽激活 4 号片，2→4 转账 50 入账。2→4 和 4→2 均执行 Pong(11)，新片本地高度分别为 107 和 109，对应全局槽位 177 和 179。

每片三个全验证节点和一个局部验证节点时，60 秒引用延迟下曾观察到部分节点停滞，网关命中的落后节点尚未处理消息，其他两个节点已执行成功。网关已改为继续查询其他节点，明确的引用冲突仍直接返回。该配置尚未在修复后重新验收，节点停滞原因仍待排查。

4 秒引用延迟下曾出现源片换叉，目标片仍引用旧块的情况。网关返回 `incomplete` 和冲突原因。详见[联动回滚限制](2026-12-16-architecture.md)。60 秒演练不覆盖这种故障恢复。

## 5. 未做与待定

- **沿途逐级传递指令未实现。** 节点直接从根片状态采纳登记，等同于全验证模式下读取根片。中间片转发、父片单独登记激活槽留待局部验证模式。
- **采纳靠运维操作。** 运行中的节点不会自动加载新拓扑，必须在激活槽之前全员采纳并重启。如果部分节点没有采纳，激活槽之后它们对邻片链接的判断会和已采纳的节点不同。公示期要覆盖根片终局和运维窗口，默认 24 小时。后续可以改为按已终局的根片状态自动切换。
- 异议、取消和退款机制，以及新片初始资产来源（目前为零，资金经父片跨片转入）仍待定。销毁额计入 `Supply.Burned`。
- 节点 API 不返回拒绝原因，只返回 422，各项原因由模型测试断言。
- 钱包和网关已按稀疏 ID 查找分片。`isolation`、`probe` 工具仍假定 1..N 稠密编号，只用于 init 生成的初始网络。
