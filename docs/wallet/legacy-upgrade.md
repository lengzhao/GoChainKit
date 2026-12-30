> 迁移前的历史记录，路径和版本仅适用于当时的 WalletKit 仓库。当前入口见 [钱包接入](gochainkit.md)。

# 升级与回滚

根模块和 GoChainKit 适配器分别发布。根模块标签为 `vX.Y.Z`，适配器标签为 `chains/gochainkit/vX.Y.Z`。在消费方模块目录操作。先保存可回滚的代码提交、`go.mod` 和 `go.sum`，记录当前解析结果。

```sh
GOWORK=off go list -m all | grep 'github.com/lengzhao/'
```

## 使用正式版本

以下示例使用已发布的 WalletKit v0.5.0。仅在应用使用适配器时执行第二条命令。

```sh
export GOWORK=off
go get github.com/lengzhao/WalletKit@v0.5.0
go get github.com/lengzhao/WalletKit/chains/gochainkit@v0.5.0 github.com/lengzhao/GoChainKit@v0.5.0
go mod tidy
go mod verify
go list -m all | grep 'github.com/lengzhao/'
go test ./...
```

检查输出中的版本和本地替换。适配器自 v0.4.0 起已包含 `Gateway.Track` 和 `TransferOf`。

## 多模块检查

从 WalletKit 根目录执行。使用 Node 22+，静态检查还需要 `go install honnef.co/go/tools/cmd/staticcheck@v0.8.2`。脚本自动发现各独立模块，忽略调用环境的 Go 工作区，拒绝本地路径 replace。

| 命令 | 覆盖范围 |
| --- | --- |
| `scripts/check.sh static` | gofmt、模块校验、Vet、Staticcheck、离线签名和密钥模块依赖边界 |
| `scripts/check.sh test` | 各模块 Go 竞态测试、离线转账示例、Node 测试 |
| `scripts/check.sh all` 或 `scripts/check.sh` | 上述两项，CI 分开运行 |
| `scripts/check-combination.sh released` | 各消费模块独立执行 Go 测试，使用正式依赖，GOWORK=off |
| `scripts/check-combination.sh source ../GoChainKit` | 临时 go.work 联合当前源码，编译链、测试链端签名与 Explorer 及 WalletKit 全部模块，退出时清理 |

浏览器与真实网络演练另行执行，见 [GoChainKit 验证](gochainkit.md)。组合验证不改写正式版本，也不要求发布构建具备同级源码。

## 依赖升级顺序

1. 各模块 go.mod 记录直接依赖的最低版本，实际构建由 Go 的模块选择决定。仓库标签同步发布不要求所有内部依赖同步升版。只有消费方需要新版能力时才提升下限。
2. 先跑 released 验证基线，再用 source 检查开发中的接口变化。源码组合通过不能代替正式依赖验证。
3. 根模块提供新能力时先发布 WalletKit 根模块，再在 GoChainKit 中升级。链新增接口时先发布 GoChainKit，再升级 chains/gochainkit 与两个示例。示例依赖新适配器时先发布适配器，再更新示例。
4. 在受影响模块目录用 `GOWORK=off go get 模块路径@版本` 和 `GOWORK=off go mod tidy` 更新，核对 go.mod 和 go.sum，重复两种组合与常规检查。不要提交本地工作区或本地替换。

## 验收和回滚

- 在隔离环境核对签名器公钥、密钥库重开、授权单次消费和原生 SPC 展示。链端与钱包端须使用匹配的交易协议。跨片交易分别确认源片回执和目的片到账。
- 回滚时恢复先前的应用构建和锁定的模块文件，重新验证依赖及测试。保留现有密钥库和凭据，先在副本上确认旧版本能读取。停止新授权并处理未完成的会话，不能沿用已消费的授权。已提交交易先按原分片及交易 ID 查证，避免重复提交。
