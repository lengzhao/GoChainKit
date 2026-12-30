# 分片历史索引

Explorer 在独立进程内运行 [indexer/history](../indexer/index.go)。它从受信任的 Gateway 同步分片账户链，索引文件不参与出块、选链、终局或账本恢复。节点和 Gateway 无需访问该文件。

## 启动与检查

从仓库根目录执行以下命令，按需替换网关地址和数据库路径。每个运行中的 Explorer 使用独立文件。

```sh
GCK_GATEWAY=http://127.0.0.1:31900 GCK_LISTEN=127.0.0.1:8080 \
  GCK_INDEX_DB=data/explorer-index.db go run ./cmd/explorer
```

```sh
curl -fsS http://127.0.0.1:8080/index/1/status
curl -fsS 'http://127.0.0.1:8080/index/1/height?value=1'
curl -fsS 'http://127.0.0.1:8080/index/1/recent?limit=20'
```

本机默认使用 Bolt 文件 `data/explorer-index.db`。设为 `:memory:` 只在进程内保留，重启需重新同步。容器默认使用内存。持久运行时将可供 UID 65532 写入的目录挂载到 `/data` 并设置 `GCK_INDEX_DB=/data/explorer-index.db`。只给索引使用独立路径，切勿指定节点账本。

## 只读 HTTP 查询

以下路径均为 Explorer 的 `GET /index/{shard}/{kind}`。片号为正整数，ID 和地址为 64 位小写十六进制字符串。查询返回 JSON。

| kind | 参数 | 结果 |
|---|---|---|
| status | 无 | scope 含片号和链身份，head 为网关链头，indexed 为已提交进度。两者高度和 ID 均相同才有 ready=true |
| height | value=高度 | 规范块和按执行顺序排列的交易，含创世块 |
| block | value=区块 ID | 规范块，换叉后旧块不在索引中 |
| tx | value=交易 ID | 包含块、高度、块内序号、发送者、执行状态、费用、事件类型和出站消息 ID |
| recent | 无 | 交易列表 |
| address | value=地址 | 按发送方或本片普通转账接收方匹配，自转账只返回一行 |
| balance | value=地址、height=高度 | 用该高度的规范块 ID 向节点查询历史余额及 nonce，并核对返回锚点。需要节点保留对应状态 |
| contract | value=合约地址 | 调用该合约或成功部署该合约的交易 |
| event | value=事件类型 | 成功回执中含此类型的交易，同一笔匹配多次也只返回一行 |
| message | value=消息 ID | 对应的源交易。目标执行结果及两端终局仍通过 Gateway 的消息跟踪接口查询 |

列表按高度、块内序号倒序。响应包含 `At`、`Rows`、`Next`。默认 50 行，`limit` 范围 1 至 100。下一页保留筛选条件并传入 `cursor=上一页的Next`。空 Next 表示到达末页。新块加入不会让游标位置偏移。游标所属块被换叉替换时返回 409，从第一页重新查询。

参数无效返回 400，记录不存在或历史快照不可用时可能返回 404。链头改变或查询冲突返回 409。网关不可用或索引尚未追平时返回 503，可先查看 status 再重试。Explorer 页面在追赶期间保留有限回查并提示同步状态。普通账户转账以外的金额可能为未知，交易列表包含失败交易，不能通过累加转账推导余额。未索引合约内部资产变化和任意代币持有人。

## 同步、验证与恢复

- 分片账户预设挂载 `api/http/height`。节点接口为 `GET /v1/chain/heights/{height}?at={head}&receipts=1`，经网关访问时使用 `/v1/shards/{shard}/chain/heights/{height}`。配置同账本的 receipts 依赖后，可同时读取整块回执。原来的无回执查询仍可用。
- 每次同步固定链头，检查路由片号、链身份、区块 ID、父块、交易承诺、回执次序和回执根。旧图缺少高度路由时，尝试按终局查询取得规范 ID 再读取区块，逐笔核对回执位置。两种高度来源都不可用时需升级节点或重新生成节点配置。索引不独立验证共识证书。
- 每个链身份和分片独立保存进度。默认每批最多 32 个新块。重启从已提交点续建。换叉时按区块 ID 二分查找共同祖先，旧后缀、所有反向索引和新批次在同一事务内更新。网络读取失败不会提交半个批次。追赶期间不把部分历史作为完整结果返回。
- 独立 Go 包可导入 `indexer`，通过 `Deps.Backend` 注入支持 `cap/storage.KeyPager` 的后端，并实现 `Source.At` 从同一锚点读取数据。宿主调用 Start、Advance、Stop。注册名为 `indexer/history`，批量范围 1 至 256。替换后端时需保留事务隔离和有序分页。
- 数据库随规范历史增长。重新构建可指定新的空文件启动，原文件保留。重建需要网关能提供完整区块和回执。节点裁剪掉的历史状态无法由本索引恢复。

回归命令为 `go test -race ./indexer ./api/http/height ./cmd/explorer`。
