> 迁移前的历史记录，路径和版本仅适用于当时的 WalletKit 仓库。当前入口见 [钱包接入](gochainkit.md)。

# 路线图

## 当前阶段：GoChainKit 集成（2026-12-14 起优先）

WalletKit 中短期首先服务 GoChainKit。其他链与外部钱包只保留扩展接口，本阶段不新增相关工作；已有分支与 PR（#2 EVM、#3 Solana、#4 Bitcoin、#5 密钥库与安全评审）保留，不删除，后续按需拆分。

| # | 里程碑 | 主要交付 | 依赖 | 状态 |
|---|---|---|---|---|
| G1 | Passkey 授权修复（PR #1） | 授权以 Store 为准一次性消费（跨 Guard、并发、复制品）、过期拒绝；注册前提由 `Store.AddCredential` 原子校验（并发首次注册只成功一个，新增须有效批准者）；移植 #5 中独立的 Passkey 修复与回归测试 | — | 已合并（#1，e50b443） |
| G2 | GoChainKit 账户 v1 集成（独立 PR，对准 main） | 独立 Go 模块 `chains/gochainkit`：复用 GoChainKit `model/account` 交易编码与签名域 `Domain{ShardChainID, "account/tx", "1"}`、`keystore/signer`；显式分片签名、按执行链报价、节点引擎验签、网关提交与回执核对；片号、费用、nonce 篡改拒绝；Passkey 作为可选授权层；见 [gochainkit.md](gochainkit.md) | G1 | 已合入主线 |
| G4 | SPC 原生交易确认（独立 PR） | `passkey` 支付凭据注册与 SPC 仪式（`payment.get` 与展示字段逐字校验、禁止普通断言替代）；`chains/gochainkit/passkey` 的 `PaymentIntent`；`examples/passkey` 改为独立模块，同页对比普通 WebAuthn 与 SPC；真 Chrome 模拟演练脚本；见 [spc.md](legacy-spc.md) | G1、G2 | 代码与模拟完成；macOS Chrome 真机通过，地址尾部截断 |
| G4b | SPC 真机反馈跟进（独立 PR） | 页面批准前展示完整地址并提示原生弹窗截断；`Display.PayeeTail` 工具行尾号辅助（可选）；金额 2^53±1 对照，区分规范原值、签名回传值和人工观察值；失败阶段记录，不把 NotAllowedError/AbortError 认定为用户拒绝；见 [spc.md](legacy-spc.md#收款地址截断与尾号辅助) | G4 | 代码与模拟完成（21/21）；尾号与大金额原生显示待 Rock 真机复核 |
| G3 | 跨片终局验证 | 按交易 ID 绑定规范块的逐跳状态（已包含 / 已到账 / 已终局）、重组撤销 | GoChainKit client/gateway | 已接入，双片演练验证到账，终局与重组待实网演练 |

### 依赖方向

```
github.com/lengzhao/WalletKit                     核心 + passkey（标准库与 go-webauthn）
        ▲
github.com/lengzhao/WalletKit/chains/gochainkit   独立模块
        │
        ▼
github.com/lengzhao/GoChainKit                    model/account、keystore、cap/signer
```

GoChainKit 不导入 WalletKit，WalletKit 核心也不导入 GoChainKit。只有需要 GoChainKit 的应用才引入 `chains/gochainkit` 模块。

### 授权与链上签名

- **链上签名**：GoChainKit 账户密钥（`ed25519/gck-domain-v1`），由 GoChainKit keystore 持有并签名，节点按执行链的 ShardChainID 验签。
- **授权（可选）**：Passkey 批准的是签名字节，其中包含签名域（执行链 ID、用途、版本）和完整交易（片号、目的片、费用、nonce、金额）。`passkey.Guard` 只放行这一笔，且只放行一次。不用 Passkey 时直接使用 keystore 签名器。

## 暂缓：v1.0.0 多链钱包（原计划）

以下子任务保留编号和已完成的交付，暂停新增工作。GoChainKit 集成完成后，由负责人决定是否恢复：

| # | 子任务 | 主要交付 | 状态 |
|---|---|---|---|
| 1 | 文档梳理 | docs/ 下架构、授权模型、兼容矩阵、演练脚本、路线图 | PR #1 |
| 2 | 核心接口 + Passkey 交易授权 | `walletkit` 错误分类、`passkey` 包、`examples/passkey`、自动化测试 | PR #1 |
| 3 | EVM / MetaMask 适配 | `chains/evm`，Sepolia | PR #2，暂缓 |
| 4 | Solana / Phantom 适配 | `chains/solana`，devnet | PR #3，暂缓 |
| 5 | Bitcoin / UniSat 适配 | `chains/bitcoin`，signet | PR #4，暂缓 |
| 6 | 密钥保护与安全评审 | 加密密钥库 Signer、评审报告（其中独立的 Passkey 修复已移入 #1） | PR #5，暂缓 |
| 7 | 真机验收 | 钱包 ×3 与 Passkey 演练；真机和三网测试币不再是本阶段前置条件 | 暂缓 |
| 8 | 发布 v1.0.0 | API 文档、升级与回滚、已知限制 | 暂缓 |

代码一律走分支 + PR，由 Codex 审查合并；打 tag、发布和最终验收由 Rock Zheng 负责。
