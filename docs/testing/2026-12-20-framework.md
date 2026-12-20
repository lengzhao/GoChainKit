# 框架与节点验收记录

2026-12-20 在 macOS 本机，从 `e979f02` 加工作区修改分阶段验证。演练各自从新目录建网，分片均采用全量验证、2 秒槽和 K=2。下列结果用于功能回归，不能外推为吞吐、跨片联动回滚或不可逆终局保证。

## 自动检查

| 范围 | 检查与结果 |
| --- | --- |
| V01 装配 | `go build ./...`、`make dependencies`、`go test ./node/assembly ./node/devnet/... ./cmd/gochainkit-shard/platform ./api/...` 通过。预设装配、重开、开发网配置及模块路由分别检查。无回执历史时仍提供账户查询，跨账本历史拒绝装配，返回错误锚点时关闭快照 |
| V02 名单与锚点 | [父块分支测试](../../protocol/composed/poa/governed_test.go)用两个提供方按相反顺序在同高度分支间切换，校验名单、集合 ID、锚点和缓存隔离。`go test ./replication/neighbor` 覆盖缺页等待重试、混合分支拒绝和换叉后重新定位。迟到与换叉通过受控测试注入，未在选举网络中人为制造全网分叉 |
| V03 入站消息 | [账户邻片测试](../../model/account/neighbor_test.go)分别从分片 2 的父片 1、左片 4、右片 5 送入同一消息两次。首次增加 7，重放失败，原余额保持 7。网关回退和目标侧证据冲突由 `go test ./cmd/gochainkit-shard/gateway ./client/gateway` 验证 |
| V04 归档 | `go test ./storage -run 'Test(ReferenceLedgerArchiveReopenAndMissing|OnlineSnapshotRestore|RestoreRejects)'` 和 `go test ./storage/archive` 覆盖账本与独立正文库恢复、侧链正文、空归档及错误快照。引用正文预设另跑生产与重启测试 |
| V05 交易链路 | `go test ./tests/integration -run 'Test(API|ReferencePreset|ProductionGraph|PersistentProductionGraph|PresetsExport|SinglePreset|PoWPreset)'`、`go test ./wallet/... ./client/... ./cmd/gochainkit-wallet`。核对账户与 UTXO 签名、提交、交易定位、回执、历史查询和重启。网关拒绝其他交易的响应和位置变化的回执。详见[支持范围](../api.md#预设sdk-和钱包的适用范围) |

## 本机多进程演练

在仓库根目录运行。每次使用新目录，顺序执行可避免端口重叠。脚本会自行停止所建网络。选举脚本用环境变量 `TERM_SLOTS` 指定届长，默认 90，不读取终端类型 `TERM`。

```bash
work=$(mktemp -d)
TERM_SLOTS=90 DRILL_DIR="$work/election" bash scripts/shard-election-drill.sh
DEMO_DIR="$work/activation" bash scripts/shard-auto-activate-demo.sh
DRILL_DIR="$work/join" API_PORT=12100 P2P_PORT=13100 FOLLOW_API_PORT=22100 FOLLOW_P2P_PORT=23100 GATEWAY_LISTEN=127.0.0.1:22555 bash scripts/shard-newcomer-drill.sh
DEMO_DIR="$work/wallet" FULL_CHECK=1 API_PORT=14100 P2P_PORT=15100 bash scripts/shard-wallet-demo.sh
bash scripts/shard-wallet-demo-negative.sh
GCK_DRILL_DIR="$work/production" bash scripts/production-drill.sh
```

- **选举**　2 片各 5 个成员。第 45 高度冻结第 1 届，第 90 高度开始按新名单出块。v02 缺席后 v03 在第 2 届入选。全网重启后同一锚点状态一致，两片供应总额守恒。离线审计中两片各自的副本分别一致到确认高度 203、202。
- **激活与晚加入**　3、7 号片分别在槽 46、102 激活，12 个节点拓扑一致。父片槽 45、46 的右引用全零，槽 48、54 分别等于 3 号片高度 0、6 的块哈希。1 → 3 转账到账 50，离线节点重启后追平。另建的 2 片各 4 人网络中，新成员在高度 80 首次签名，任期内出块 20 个，160 起为 0。任前、任内、落选后均重启，冒用同名的另一密钥未签名。
- **钱包**　1 → 2 与 2 → 1 分别到账 18446744073709551616 和 20 个最小单位，源端手续费分别为 1、2。停掉目标片后报告证据不足，恢复及重启后处理块和余额不重复变动。离线反例检查覆盖读取失败与撤销的区别。
- **生产恢复**　单成员 PoA 使用独立的密钥、签名位置与投票锁副本。丢失密钥、损坏位置或锁三种配置均在就绪前退出。缺少历史锁文件由恢复预检拦截。导入高度 5 的快照后读回原块并继续至高度 7，审计和裁剪通过。详见[恢复材料](../storage.md#恢复材料与就绪判断)。
- **UTXO 钱包**　单独运行 `pow-utxo`，把 producer 设为钱包新建地址并使用独立数据库及端口。余额出现可花费奖励后用 `send --amount 7 --fee 1` 向新地址付款，`transaction --id` 和 HTTP 回执均返回该交易。新地址当前可花费 7，按发送前的区块 ID 读取为 0。

## 单片故障恢复

只对本脚本新建的临时网络实施故障注入。该检查独立于多片转账。

```bash
(
  set -e
  work=$(mktemp -d)
  export SHARDNET_DIR="$work/net" SHARDNET_BIN="$work/bin"
  scripts/shardnet.sh init --shards 1 --validators 6 --accounts 8 --genesis-delay 10s --slot-seconds 2 --delay-seconds 4 --api-port 16200 --p2p-port 17200
  trap 'scripts/shardnet.sh stop' EXIT
  scripts/shardnet.sh start
  sleep 17
  STEADY=40s TX_RATE=1 DOWN=3 CRASH=s1-v02 STOP=s1-v04 bash scripts/shardnet-verify.sh
)
```

稳态 35 笔、重启期 68 笔提交均入块。分别比对 24、40 个高度和 2742、4565 个状态根样本，均无分叉或状态根差异。
