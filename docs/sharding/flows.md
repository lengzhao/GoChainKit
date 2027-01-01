# 多分片正常流程图

2026-12-19 · [系统合约](system-contracts.md) · [已实现的数据结构](data-structures.md) · [设计正文](2026-12-19-normal-path.md)

S 为全局槽，A 为激活槽，K 为邻片引用延迟。各页从左上角沿箭头阅读。图 3、4 以普通分片 PoA 为例。检查点终局见 [BatchBFT](../../protocol/composed/batchbft/README.md)。

## 1　全验证节点如何运行多条链

![全验证节点如何运行多条链](flows/overview.svg)

全局槽 S · 激活槽 A · 邻片引用延迟 K · 全验证模式

## 2　出块前准备输入，出块后准备邻片输出

![出块前准备输入，出块后准备邻片输出](flows/block.svg)

按哈希准备输入 · 确定顺序执行 · 按块复用输出

```mermaid
flowchart TD
    A[源片交易提交发送配额] --> B[按顺序校验并编码一次]
    B --> R[Receipt.messages]
    B --> O[BlockOutput 三个方向]
    R --> L[源片账本]
    O --> C[按包含执行根的块哈希缓存]
    T[目标片检查引用和邻片头] --> H[Hub 核对源账本收录和高度]
    H --> Q{源片输出缓存命中}
    C --> Q
    Q -->|是| D[读取下一跳消息]
    Q -->|否| F[按块批量取回执]
    L --> F
    F --> V[核对父块和回执根并重建三个方向]
    V --> D
    D --> P[准备有序跨片输入]
    S[共享不可变拓扑快照] --> P
```

就绪检查和构块共用最近一次成功预计算。槽位、拓扑或任意方向引用发生变化就重新准备。验证时仍核对源块是否在规范链上。

## 3　从根片登记到新片首次引用

![从根片登记到新片首次引用](flows/create.svg)

登记 → 普通签名确认 → 采纳 → 激活 → 固定槽差引用

## 4　用后续区块的普通签名计算确认进度

![用后续区块的普通签名计算确认进度](flows/finality.svg)

按不同成员计数 · 不按质押权重计数 · 成员集变化后重新计数

```mermaid
flowchart LR
    A[已验证的链头] --> B{窗口是否可用}
    B -->|同一块| Z[读取确认点]
    B -->|直接子块| C[检查成员集并更新最近签名顺序]
    B -->|冷启动或分支变化| D[沿父哈希分段重建]
    C --> E{同组签名者达到 Q}
    E -->|是| F[取最近 Q 名中最早签名块的父块]
    E -->|否| G[保留当前链已有确认点]
    D --> Z
    F --> Z
    G --> Z
```

## 5　实时维护前 2N 名，届中锁定前 N 名

![实时维护前 2N 名，届中锁定前 N 名](flows/election.svg)

实时前 2N 名 → 锁定前 N 名 → 下届启用

## 6　应用如何衔接两次邻片调用

```mermaid
sequenceDiagram
    participant A as 片 2
    participant B as 片 1
    participant App as 应用
    participant C as 片 3
    A->>B: 消息 M1
    B->>B: 消费消息并记录结果
    App->>B: 核对 M1 结果和终局状态
    App->>B: 提交独立交易
    B->>C: 新消息 M2
    C->>C: 记录独立执行结果
```

每次调用都只发往直接邻片。应用决定是否继续，详见[非邻片业务](cross-shard.md#非邻片业务)。

## 7　跨片合约调用立即返回 MessageID

![跨片合约调用立即返回 MessageID](flows/contract.svg)

Send → MessageID → 源交易提交 → 目标执行 → 按 ID 查询

## 8　跨片转账、投票与 VM 调用共用 Send

```mermaid
flowchart TD
    T[本片 Transfer] --> L[本片账户更新]
    X[Call CrossShard.Transfer] --> A[源片扣款并构造 Receive]
    E[Call Election.Delegate] --> B[跨片委托构造 ReceiveStake]
    V[VM 合约] --> C[指定目标合约与 Gas]
    A --> S[Send 分配 Seq 并返回 MessageID]
    B --> S
    C --> S
    S --> Q[交易成功后提交配额并将消息写入统一 Receipt]
    Q --> P[按槽位、拓扑和源块哈希准备输入并解析一次 Call]
    P --> D{目标合约}
    D -->|05| R[验证 CrossShard 来源并入账]
    D -->|02| W[验证 Election 来源并记入投票]
    D -->|普通地址| M[执行目标 VM 合约]
    R --> Z[按 MessageID 写入 MessageResult]
    Q --> I[从规范链回执建立本地消息索引]
    I --> G
    W --> Z
    M --> Z
    Z --> G[网关按 ID 核对源回执、区块引用和目标结果]
    G --> H[分别显示执行结果和确认进度]
```

[系统合约与消息分发](system-contracts.md#跨片转账与消息分发) · [消息字段](data-structures.md#3-跨片消息)
