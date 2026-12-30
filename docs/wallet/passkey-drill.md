# Passkey 真机演练脚本

对应验收标准 2。演练用 `examples/passkey`，在内存中的 GoChainKit 两分片平台上签账户 v1 交易，密钥只在内存里，进程退出就清空。SPC 原生确认的演练见 [历史 SPC 演练](legacy-spc.md#真机演练rock)。

## 准备

1. 桌面（Chrome）：`cd examples/passkey && go run .`，打开 http://localhost:8080 （端口被占用时用 `-addr localhost:8790 -origin http://localhost:8790`）。localhost 被浏览器视为安全上下文，不需要 HTTPS。
2. 手机（iOS Safari / Android Chrome）需要 HTTPS 域名，用任意 TLS 隧道把 8080 暴露出去，例如：
   ```sh
   cloudflared tunnel --url http://localhost:8080      # 得到 https://xxx.trycloudflare.com
   go run . -rpid xxx.trycloudflare.com -origin https://xxx.trycloudflare.com
   ```
3. 每个平台单独跑一次。页面底部的日志带时间戳，演练结束后整段复制进记录。

## 步骤与预期

| # | 操作 | 预期 |
|---|---|---|
| 1 | 点「注册普通 passkey」，按系统提示完成生物识别 | 绿色 `registered`；凭据表出现 1 条，signCount 0 |
| 2 | 普通 WebAuthn 区点「批准并签名」（默认收款地址 / 10 / 默认执行片和目的片均为列表第一片） | 设备弹出验证；返回 `signed`、`payloadSHA256`、`txID`、`nodeAccepted: true`；signCount 增加 |
| 3 | 在系统弹窗点取消 | 红色 `NotAllowedError`，服务端无签名 |
| 4 | 点「重放上一次断言」 | 红色 `403 … unknown or used ceremony` |
| 5 | 点「批准后服务端篡改金额」并完成验证 | 红色 `403 … Error validating challenge`，没有签名 |
| 6 | 错误来源：用 `-origin http://localhost:9999` 重启服务后在 8080 页面重复第 2 步 | 红色 `403 … Error validating origin`（演示完再用正确参数重启并重新注册） |
| 7 | 点「注册备用 passkey」（未批准） | 红色 `403 … requires approval from an existing passkey` |
| 8 | 点「批准添加备用 passkey」，用第 1 个 passkey 验证；再点「注册备用 passkey」，选另一认证器（安全密钥、另一台设备或“使用其他设备”扫码） | 先 `approved`，后 `registered`；凭据表 2 条 |
| 9 | 在第 1 条凭据上点「Revoke」，用备用 passkey 完成验证（撤销需要 passkey 批准）；然后「批准并签名」，选择被撤销的 passkey | 红色 `403 … not owned by the user` 或浏览器不再提供该凭据 |
| 10 | 再次「批准并签名」，用备用 passkey | 绿色 `signed`，完成恢复 |

## 记录模板

```
平台 / 系统版本 / 浏览器版本：
认证器（iCloud 钥匙串 / Google 密码管理器 / Windows Hello / YubiKey 型号）：
GoChainKit commit：
步骤 1-10 结果（通过/失败 + 日志片段）：
截图：系统验证弹窗、页面日志
```

自动化对照：`cd examples/passkey && go test -v -run TestDrillOverHTTP .` 用软件认证器跑同一套 HTTP 流程（第 3 步除外）。
