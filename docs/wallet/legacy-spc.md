> 迁移前的历史记录，路径和版本仅适用于当时的 WalletKit 仓库。当前入口见 [钱包接入](gochainkit.md)。

# Secure Payment Confirmation（SPC）原生交易确认

普通 passkey 验证时，系统弹窗只显示站点和账户，看不到交易内容；用户核对的是网页，而网页可能被篡改。SPC（[W3C Secure Payment Confirmation](https://www.w3.org/TR/secure-payment-confirmation/)）让**浏览器**在原生对话框里展示收款方、金额和支付工具，再用 passkey 签名，并把实际展示的内容写进 `clientDataJSON`。服务端据此验证：用户在原生弹窗里看到的内容，就是即将签名的交易。

> **状态（2026-12-15）**
> - 代码、单元测试、HTTP 演练测试已完成。
> - 真 Chrome 159（headless，虚拟平台认证器，DevTools 自动接受/拒绝 SPC 弹窗）**模拟演练**14 项全部通过（见[模拟结果](#模拟结果chrome-159)）。
> - **macOS Chrome 159 会截断收款地址**。签名绑定完整地址，但无法仅凭弹窗核对全部字符。页面应展示完整地址，不能把签名成功视为用户已核对完整地址。
> - 跟进（G4b）：演练页在批准前醒目展示完整地址与截断提示；工具行可选前置地址尾号（[评估](#收款地址截断与尾号辅助)）；金额 2^53±1 对照，区分规范原值、签名回传值、人工观察值；失败按阶段记录。尾号与大金额的**原生弹窗显示仍待 Rock 真机复核**（[复核步骤](#真机复核g4b)）。

## 流程

```
页面                       服务端（passkey.Service）                  GoChainKit
 │ 选择收款方/金额/分片 ──▶ gckpass.PaymentIntent(ad, a, tx, display)  ─────────────▶ 签名信封（执行链域 + 规范交易）
 │                         BeginPaymentConfirmation(intent)
 │ ◀── PaymentRequest 数据 （challenge = H(信封, 展示字段, nonce, 过期时间, …)）
 │ new PaymentRequest(...).show()   ← 浏览器原生弹窗 + Touch ID / Windows Hello
 │ ── payment.get 断言 ──▶ FinishAuthorization(intent 重建)
 │                         ├ type 必须是 payment.get（普通断言拒绝）
 │                         ├ payment.rpId / topOrigin / payeeName / total / instrument 逐字比对
 │                         └ challenge、origin、rpIdHash、UV、签名、计数器（go-webauthn）
 │                         Authorization{SPC: true} ─▶ Guard 只放行这一笔、一次 ─▶ keystore 签名 ─▶ 节点验签
```

## API

| 位置 | API | 说明 |
|---|---|---|
| `passkey` | `Intent.Payment *PaymentDisplay` | 原生弹窗展示内容：`PayeeName`、`PayeeOrigin`、`Currency`、`Value`、`InstrumentName`、`InstrumentIcon`。设置后进入 challenge。 |
| `passkey` | `Service.BeginPaymentRegistration` | 注册支付凭据：WebAuthn `payment` 扩展 `{isPayment: true}`，`platform` + `residentKey: required` + `userVerification: required`。批准规则同 `BeginRegistration`。 |
| `passkey` | `Service.BeginPaymentConfirmation` | 发起 SPC 仪式，返回原样交给浏览器的 `PaymentRequest`（`iconMustBeShown: true`）。 |
| `passkey` | `Service.FinishAuthorization` | 两种仪式共用。SPC 仪式只接受 `payment.get` 且展示一致的断言；普通仪式只接受 `webauthn.get`。 |
| `passkey` | `Authorization.SPC` | 是否来自 SPC。计入封存摘要，改动即失效。应用可据此要求"必须 SPC"。 |
| `chains/gochainkit/passkey` | `gckpass.PaymentIntent(ad, a, tx, gckpass.Display{Unit, Icon, PayeeTail})` | 由账户 v1 交易生成 intent：签名字节 + 展示。只支持转账与跨片转账；合约部署/调用无法无歧义展示，直接拒绝。`PayeeTail` > 0 时工具行前置收款地址末尾 N 个十六进制字符（`to …9b4d7a51 · GoChainKit shard …`），默认 0 不加；`payeeName` 始终是完整地址。 |

## 服务端校验（对应规范 §9.1）

1. 仪式类型：`BeginPaymentConfirmation` 建的仪式只能用 SPC 完成。`clientDataJSON.type` 不是 `payment.get` → `ErrUnauthorized`（"普通断言替代"被拒）。反之，SPC 断言也不能完成普通仪式（go-webauthn 要求 `webauthn.get`）。
2. 展示字段：`payment.rpId` 等于 RP ID；`payment.topOrigin` 在允许的 origin 内；`payeeName`、`payeeOrigin`、`total.currency`、`total.value`、`instrument.displayName`、`instrument.icon` 与服务端**重建**的 intent 逐字相等。
3. challenge：由即将签名的 intent（签名字节、链、账户、摘要、展示字段）+ 服务端保存的 16 字节随机数和过期时间重算，任何改动都对不上。
4. WebAuthn 其余步骤交给 go-webauthn `ValidateLogin`：challenge、origin、`crossOrigin`、rpIdHash、UP/UV、凭据归属、签名、计数器。签名覆盖原始 `clientDataJSON`。为通过库的类型检查，只在解析副本上把 type 改写为 `webauthn.get`，原始字节不变。
5. Chrome 每次 SPC 都会返回未请求的 `payment` 客户端扩展输出（以及 clientData 中的 `browserBoundPublicKey`）。这些不在 passkey 签名范围内，WalletKit 不使用浏览器绑定密钥，所以丢弃该输出。这是真 Chrome 模拟演练中发现的问题，软件认证器现在也会产生这个输出，作为回归测试。
6. 一次性：仪式记录与授权 grant 都由 `Store.TakePending` 原子删除。重放、过期、取消都得不到授权，`Guard` 拒签。

## 可见性分级（历史实测，GoChainKit 账户 v3 转账）

2026-12-15，macOS Chrome 159 真机记录。使用 Chrome 内置凭据，nonce 8 的 10 GCK 交易通过 SPC，内存节点接受。另一次 nonce 9 的截图仅证明以下字段可见，不证明该笔签名成功。同环境使用 1Password 凭据时普通 WebAuthn 成功，SPC 批准后未出现 Touch ID，返回 NotAllowedError，原因未确定。

| 字段 | 页面展示 | SPC 请求字段 | 原生弹窗实际可见 | 签名绑定 |
|---|---|---|---|---|
| 收款地址（完整 64 位 hex，无昵称） | ✅（批准前醒目展示，16 字符分组） | `payeeName` | 尾部截断（只见前缀） | ✅ |
| 收款地址尾号（可选辅助） | ✅ | `instrument.displayName` 前缀 | 待实测 | ✅（作为展示字段） |
| 金额（最小单位整数，不缩放） | ✅ | `total.value` | 11.00；2^53±1 待实测 | ✅ |
| 单位 `GCK` | ✅ | `total.currency` | GCK | ✅ |
| 手续费 | ✅ | `instrument.displayName` | fee 3 GCK | ✅ |
| 源分片 → 目的分片 | ✅ | `instrument.displayName` | shard 0 → shard 1 | ✅ |
| nonce | ✅ | `instrument.displayName` | nonce 9 | ✅ |
| 付款账户 | ✅ | — | ❌ 不展示 | ✅（签名信封含公钥） |
| 执行链 ID / 签名域 | ✅ | — | ❌ 不展示 | ✅ |
| 法币等价 | ❌ 不提供 | — | ❌ | — |

规则：

- `GCK` 是 Payment Request 允许的 3 字母代码（规范允许非 ISO 4217 代码），代表 GoChainKit 最小单位，**不是法币，不显示也不推算法币价值**。不得用 ISO 4217 法币代码表示链上资产。
- 收款方只用完整地址，不用未核实的昵称。
- 合约部署/调用的代码、输入和 gas 无法用付款字段无歧义表达，`PaymentIntent` 直接拒绝，不进入 SPC。
- 真机若发现地址被截断、金额失真或工具行被截断，结论改为"该平台无法无歧义显示"，在兼容表中标为限制，不能宣称完成可信确认。

## 收款地址截断与尾号辅助

现象：macOS Chrome 159 的 SPC 弹窗中，收款方行只显示 `b0b0…` 前缀（截图 2026-12-15 11:14:55 上海时间，nonce 9）。所以**原生弹窗不能单独确认完整地址**。

处理：

1. **签名绑定不变**：`payeeName` 仍是完整 64 位地址，challenge、clientData 逐字比对、Guard 都按完整地址校验。不用短地址或昵称替换 `payeeName`。
2. **页面批准前展示**：演练页 SPC 流程先在页面渲染红框，按 16 字符分组展示完整地址（末组高亮），并提示“不能单靠原生弹窗确认完整地址”。推荐两步操作：「① 准备 SPC 交易」先展示，核对后再点「② 调起原生弹窗批准」。这样核对时弹窗还没有遮住页面，第二次点击也提供新的用户手势。
3. **工具行尾号（评估，可选）**：`Display.PayeeTail = N` 在工具行**前部**加 `to …<末 N 位>`。放在前部是因为截断通常发生在行尾，这样被省略的是 nonce，而不是尾号。演练页默认 8 位，可选 16 位或关闭（对照）。

尾号可行性结论（模拟 + 推理，未经真机证实）：

| 项 | 结论 |
|---|---|
| 协议 | 只改展示字段，不改链协议、签名域和默认资产单位。尾号进入 challenge 与 clientData 比对，页面改动尾号会被 403 拒绝。 |
| 安全价值 | 只是**第二处核对点**。地址前缀（收款方行）加尾号（工具行）比只看前缀更难伪造，但两者都可以靠算力碰撞：8 位十六进制约 2^32 次尝试，16 位约 2^64 次。因此只能作为辅助，页面上的完整地址核对仍不可省略，也不能宣称弹窗已完成完整地址确认。 |
| 风险 | 工具行变长后可能被截断。nonce 9 截图中，约 50 字符的工具行完整可见；加上 `to …xxxxxxxx · `（15 字符）以后是否仍完整，**待真机确认**。若尾号本身被截断，就关闭该选项，记录为限制。 |
| 库默认 | `PayeeTail` 默认 0（不改变现有展示）。是否在应用中默认开启，等真机复核后再定。 |

## 金额精度：三种来源

演练页每次批准后列出三行，不混用：

| 来源 | 取自 | 能证明什么 |
|---|---|---|
| 规范原值 | 服务端保存的交易（`canonical`，十进制字符串） | 实际签名的金额与收款方 |
| 签名回传值 | 已验签的 `clientDataJSON.payment`（`signedClientData`） | 浏览器**声称**展示的字段；与请求逐字相等（否则 403）。**不是可见性证据**：截断的收款方行回传的仍是完整地址 |
| 人工观察值 | Rock 在真机弹窗上照抄后，填入演练页“原生弹窗实测记录” | 唯一能证明弹窗实际显示内容的来源。模拟/headless 不填 |

修复：此前页面上的交易表把金额作为 JSON 数字下发，浏览器解析 2^53+1 时会显示成 `…992`。签名、SPC 字段和节点均不受影响，只影响页面展示。现在 `amount`、`fee`、`nonce` 都以字符串下发，并用 2^53−1、2^53、2^53+1、2^64−6 覆盖。

## 失败阶段记录

SPC 失败时，日志记录失败阶段、错误名和原始消息，不记录断言和凭据。阶段包括：`能力检测`、`服务端 authorize/begin`、`canMakePayment`、`PaymentRequest.show（原生弹窗与随后的系统身份验证）`、`服务端 authorize/finish 校验`。注册分三步记录：已申请 payment 扩展、浏览器返回成功（附扩展输出键名）、服务端登记。凭据表另外标出该凭据是否已完成 payment.get。

错误不推断为用户意图：

- `NotAllowedError` 可能对应无匹配凭据、凭据提供方（如 1Password）未处理该请求、系统身份验证未出现或未完成、超时等多种情况，页面明确写“不能据此认定用户拒绝”。
- `AbortError` 只有在消息为 `User closed the Payment Request UI.` 时才写“弹窗被关闭”。模拟中发现：认证器里没有该凭据时，Chrome 159 返回的是 **AbortError**（消息为 WebAuthn 的 “timed out or was not allowed”），而不是 NotAllowedError。所以其余 AbortError 也写“不能认定为用户取消”。

## 兼容表

来源：规范编辑稿 2026-11-30 <https://w3c.github.io/secure-payment-confirmation/>、Chrome 文档 <https://developer.chrome.com/docs/payments/secure-payment-confirmation>、<https://developer.chrome.com/docs/payments/register-secure-payment-confirmation>、<https://developer.chrome.com/docs/payments/authenticate-secure-payment-confirmation>、Payment Request CRD 2026-11-17 <https://www.w3.org/TR/payment-request/>。"模拟"指上面的 headless Chrome 演练，"实测"指真机。

| 平台 / 浏览器 | SPC | 认证器 | 文档结论 | 模拟 | 实测 |
|---|---|---|---|---|---|
| macOS Chrome（Apple Silicon / T2） | 支持 | Chrome 配置文件内的 Touch ID 凭据（不是 iCloud 钥匙串，不跨设备同步） | 支持 | Chrome 159.0.8154.59 headless，14/14 通过 | Chrome 内置凭据通过，收款地址截断 |
| Windows Chrome / Edge | 支持 | Windows Hello | 支持 | — | 待 Rock（可选） |
| Android Chrome | 支持 | Google Play 服务 / 密码管理器（同账号同步） | 支持；无 Play 服务时 `unavailable-unknown-reason` | — | 待 Rock（需 HTTPS 隧道） |
| Linux / ChromeOS Chrome | 不支持 | — | `unavailable-feature-not-enabled` | — | — |
| Safari（macOS / iOS）、Firefox、iOS 上任何浏览器、Android WebView | 不支持 | — | 无 SPC | — | 演练页应显示明确的不支持提示 |

已知行为（文档 + 模拟）：

| 项 | 结论 |
|---|---|
| 普通 passkey 能否用于 SPC | 规范文本允许，但现有实现只接受带 `payment` 扩展注册的凭据。演练页没有支付凭据时直接报"不可用"，不降级。 |
| 能力检测 | `PaymentRequest.securePaymentConfirmationAvailability()`：`available` / `unavailable-*`。模拟中为 `available`。`canMakePayment()` 不透露凭据是否存在，只在图标加载失败时为 false。 |
| 取消 | 关闭弹窗或生物识别失败 → `AbortError`（模拟 `autoReject` 得到 `AbortError: User closed the Payment Request UI.`）。 |
| 无匹配凭据 | 浏览器显示"无匹配凭据"对话框后 → `NotAllowedError`。 |
| 退出 | `showOptOut` 下用户选择退出 → `OptOutError`（模拟 `autoOptOut` 得到）。 |
| 其他错误 | 缺用户手势或 `payment` 权限策略 → `SecurityError`；图标加载失败 → `NotSupportedError`；非法币种代码 → `RangeError`。 |
| clientData 实样（模拟） | `{"type":"payment.get","challenge":…,"origin":"http://localhost:8790","crossOrigin":false,"payment":{"rpId":"localhost","topOrigin":"http://localhost:8790","payeeName":"b0b0…b0","paymentEntitiesLogos":[],"total":{"value":"10","currency":"GCK"},"instrument":{"icon":"http://localhost:8790/spc-icon.png","displayName":"GoChainKit shard 0 → shard 1 · fee 3 GCK · nonce 1"},"browserBoundPublicKey":"pQEC…"}}` |
| 大金额 | 2^53−1、2^53、2^53+1、2^64−6 在请求、clientData、页面展示中均原样保留（模拟）；弹窗显示待实测。页面按字符串提交和接收金额，避免 JS 数字丢精度。 |
| 凭据缺失 | 服务端有凭据，认证器里没有时，Chrome 159 在 `show()` 阶段返回 `AbortError`（模拟，消息 “The operation either timed out or was not allowed”）。 |

## 自动化测试

| 命令 | 覆盖 |
|---|---|
| `go test ./passkey` | SPC 成功且只签一次；页面改展示（金额/币种/收款方/工具/图标/payeeOrigin）、`payment.rpId`/`topOrigin` 错误、缺 `payment` 成员；批准后改签名字节（金额/收款方）或改展示；普通断言冒充 SPC、SPC 断言冒充普通仪式；重放；错误 origin；无 UV；过期；取消后无授权；伪造 `SPC` 标记；展示字段校验；注册选项 |
| `cd chains/gochainkit && go test -run SPC ./...` | 账户 v1 跨片转账：展示内容；改收款方/金额/分片展示被拒；批准后改收款方/金额/目的片/手续费被 Guard 拒绝；节点引擎接受；二次使用被拒；合约调用拒绝 |
| `cd examples/passkey && go test ./...` | HTTP 层：普通演练（原有）+ SPC 演练（注册支付凭据、2^53+1 金额、重放、页面篡改、服务端篡改金额/收款方、普通断言冒充） |
| `scripts/spc-e2e.sh` | 真 Chrome headless + 虚拟平台认证器 + `Page.setSPCTransactionMode`：见下 |

### 模拟结果（Chrome 159）

2026-12-15，macOS，Google Chrome 159.0.8154.59 headless，`scripts/spc-e2e.sh`。第一次运行（PR #8）使用演示服务独立端口 8790、DevTools 9333，结果如下：

```
PASS  capabilities                         spcAvailability = available, platformAuthenticator = true
PASS  SPC without an SPC credential        要求 SPC，但当前环境不可用：尚未注册支付凭据…不会降级为普通 passkey。
PASS  register SPC credential
PASS  SPC approve + sign                   spc=true, nodeAccepted=true
PASS  clientDataJSON from Chrome           type=payment.get, payment{rpId, topOrigin, payeeName, total, instrument, browserBoundPublicKey}
PASS  replay SPC assertion                 403 unknown or used ceremony
PASS  page changes displayed amount        403 displayed total 1 GCK differs from the transaction
PASS  server changes amount after          403
PASS  server changes payee after           403
PASS  ordinary assertion as SPC            403 secure payment confirmation required, got a "webauthn.get" assertion
PASS  amount 2^53+1                        spc=true, nodeAccepted=true
PASS  user cancels                         AbortError: User closed the Payment Request UI.
PASS  user opts out                        OptOutError: User opted out of the process.
PASS  ordinary WebAuthn (control)          spc=false, nodeAccepted=true
all passed
```

G4b 跟进（`PORT=8792 DEVTOOLS=9335`，21/21 通过）新增：

```
PASS  amount 9007199254740991 / …992 / …993 / 18446744073709551610   非重复地址 + 尾号 8：页面、canonical、signedClientData 数字一致；红框截断提示存在
PASS  prepare, then confirm (two clicks)   ①准备后页面已显示完整地址，②再调起弹窗
PASS  payee tail off (control)             工具行无 "to …"
PASS  user cancels (stage)                 PaymentRequest.show… | AbortError: 浏览器报告支付弹窗被关闭 | User closed the Payment Request UI.
PASS  credential missing (stage)           PaymentRequest.show… | AbortError: …不能认定为用户取消 | The operation either timed out or was not allowed…
```

模拟不能证明的：弹窗渲染（headless 没有界面）、真实生物识别、真实设备上的凭据存储。模拟结果不能作为原生可见性证据。

## 真机演练（Rock）

独立端口 **8790**，不影响 8787 上正在运行的服务。全程内存平台，无网络、无真实资金。

### 准备

```sh
cd ~/code/WalletKit-spc/examples/passkey     # 或合并后的仓库
go run . -addr localhost:8790 -origin http://localhost:8790
# 打开 http://localhost:8790 （macOS Chrome，需 Touch ID）
```

Android Chrome 需要 HTTPS：`cloudflared tunnel --url http://localhost:8790`，再用 `-rpid <隧道域名> -origin https://<隧道域名>` 重启。

### 步骤

| # | 操作 | 预期 | 记录 |
|---|---|---|---|
| 1 | 点「检测浏览器 / 认证器 / SPC」 | 表格列出 `spcAvailability`、平台认证器等；无支付凭据时显示"不可用：尚未注册支付凭据" | 截图 |
| 2 | 点「SPC 批准并签名」（尚无支付凭据） | 红色"要求 SPC，但当前环境不可用…不会降级"，**没有**弹出普通 passkey | |
| 3 | 点「注册支付凭据（SPC）」，Touch ID | 绿色 `registered`，凭据表"SPC 注册 = 是" | |
| 4 | 默认收款地址、金额 10、分片 0 → 1，点「SPC 批准并签名」 | **原生弹窗**出现；核对弹窗内容与页面表格；Touch ID 后绿色 `spc:true, nodeAccepted:true` | **弹窗截图**；勾选"原生弹窗实测记录"并点"记录到日志" |
| 5 | 点「填入 9007199254740993」，再「SPC 批准并签名」 | 弹窗金额应为 9007199254740993（不能是 …992、…000、科学计数或带误导的小数） | 弹窗截图 + 记录 |
| 6 | 改一个完全不同的收款地址（64 位 hex），重复第 4 步 | 弹窗显示新地址全部 64 位 | 截图：确认是否截断 |
| 7 | 在原生弹窗点取消 | 红色"用户取消…（AbortError）。未签名。" | |
| 8 | 点「页面篡改展示金额后调起 SPC」 | 弹窗显示金额 1；批准后红色 `403 … displayed total 1 GCK differs` | 说明：页面能骗用户看错数字，但签不出来 |
| 9 | 点「SPC 批准后服务端篡改金额」/「…收款方」 | 正常弹窗，批准后 `403` | |
| 10 | 点「用普通断言冒充 SPC」 | 出现普通 passkey 弹窗，批准后 `403 … secure payment confirmation required` | |
| 11 | 点「重放上一次 SPC 断言」 | `403 … unknown or used ceremony` | |
| 12 | 对照组：「批准并签名」（普通 WebAuthn） | 普通 passkey 弹窗**不显示**金额和收款方；绿色 `spc:false` | 两种弹窗截图对比 |
| 13 | Safari（或 Firefox）打开同一地址，点检测、点 SPC | 明确的"不支持"提示，不调起普通 passkey | 截图 |

### 记录模板

```
平台 / 系统版本 / 浏览器版本：
认证器（Touch ID / Windows Hello / Android）：
WalletKit commit：
第 1–13 步结果（通过/失败 + 日志片段）：
原生弹窗：完整地址可见？ 大金额准确？ 单位显示？ 工具行（分片·手续费·nonce）完整？
截图：SPC 弹窗（10 与 2^53+1 各一张）、普通 passkey 弹窗、日志
```

实测结果填回本文"兼容表"的"实测"列与"可见性分级"的"原生弹窗实际可见"列。任何一项不能无歧义显示时，在该平台标注限制。

## 真机复核（G4b）

由 Rock 操作。使用新的独立端口 8792，不影响 8787、8788、8789、8791：

```sh
cd ~/code/WalletKit-spc2/examples/passkey   # 或合并后的仓库
go run . -addr localhost:8792 -origin http://localhost:8792
```

macOS Chrome 打开 http://localhost:8792，使用 Chrome 内置凭据：先注册支付凭据，再做下面 4 次 SPC。每次都先点 ①，在红框核对完整地址，再点 ②，并对弹窗截图。

| # | 地址 | 金额 | 尾号 | 记录 |
|---|---|---|---|---|
| A | 「填入非重复地址」 | 10 | 8 位 | 收款方行显示到哪一位；工具行是否完整显示 `to …9b4d7a51 · … · nonce N` |
| B | 非重复地址 | 2^53+1 | 8 位 | 弹窗金额是否为 9007199254740993（不能是 …992、科学计数或带误导的小数） |
| C | 非重复地址 | 2^53−1 | 关 | 对照：没有尾号时工具行的显示；金额 9007199254740991 |
| D | 非重复地址 | 2^64−6 | 16 位 | 超长金额与 16 位尾号是否被截断 |

每次都把弹窗中的收款方、金额、单位、工具行原样照抄到“原生弹窗实测记录”，点“记录到日志”。日志会把人工观察值和规范原值、签名回传值并排列出，然后复制日志。失败时把整行“失败阶段=…”贴回，不要附断言。

## 不在范围

- 跨源 iframe 中调起 SPC（商户嵌入银行页面的场景）：`topOrigin` 只接受配置的 origin。
- 浏览器绑定密钥（`browserBoundPublicKey` / `browserBoundSignature`）：Chrome 已生成，WalletKit 暂不登记、不校验。
- 法币换算、代币精度缩放、合约调用展示。
