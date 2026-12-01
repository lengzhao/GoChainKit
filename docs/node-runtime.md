# 节点运行与配置

命令行入口为 cmd/gochainkit，默认读取 presets/single.yaml。宿主仅调用 `app.Main(startup.Profile())`；`startup/gochainkit` 插件解析 `--config`、`--run-for` 与帮助参数，加载插件图并调用 PluginKit 的 `launch.RunMain`。信号与进程退出归 PluginKit 宿主管理。

新版配置直接使用 PluginKit 实例图，默认根实例为 `main`。应用入口也是普通插件：

```yaml
main:
  use: app/gochainkit
  deps: {node: node, apis: [api], networks: [network]}
```

`node` 可引用任意实现 `Run(context.Context) error` 的插件；`apis`、`networks` 是可选的地址提供者列表，分别打印 `API:`、`Listening:`，每个提供者就绪后输出一次。入口不扫描注册表或装配结果，也不重复启动依赖。自定义服务（如 transactions 预设）同样可以作为 node 依赖。

`assembly.Decode` 与 CLI 共用 PluginKit 严格解析器，配置大小上限 1 MiB，拒绝重复键、非字符串键和多文档输入。插件内部配置约束由 PluginKit 与各构造函数处理。已有 `root: <id>` 加 `plugins: {...}` 格式仍可加载，旧格式不能混入其他顶层字段；它按原 root 执行，地址输出需显式配置上述 main 插件。devnet 和 authority 初始化器新生成的文件使用平铺实例图；已有 devnet 文件及 manifest 无需重写。

node/default 依赖同一账本 owner 的 Ledger、BoundHost 和 Consensus，可选 resources 与 workers。Ledger 若实现 Lifecycle 会先启动；resources 按配置声明的依赖顺序启动，同一可比较实例只启动一次。资源应使用稳定指针身份，Start 失败须清理该资源自身的部分初始化；根节点逆序停止此前成功启动的资源。

额外资源或 worker 若实现 LedgerBound，也必须绑定根节点的同一 LedgerIdentity。协议描述符相同不代表两个数据库是同一账本。

Run 是单次调用的阻塞运行入口。共识与所有 worker 均受监督；主动取消会通知全部任务并等待它们返回，任务提前返回或报告内部错误会取消其他任务，错误返回调用者。所有任务必须遵守 context 取消契约，运行器无法强制终止不合作的 goroutine。任务退出后才关闭资源，避免后台任务访问已关闭数据库。

提交成功后的交易池清理使用独立的 5 秒预算，不被原请求取消中断；若清理仍失败，返回 CommittedError 并保留已提交事实。

停止使用独立 context，默认总预算 5 秒，可配置 shutdownTimeout。Stop 必须遵守该预算；错误会聚合上报。生命周期回调不在运行器内部锁中调用。账本由运行器拥有时，调用方不得同时手工启动或关闭它。

默认开发配置在没有交易时仍产生空区块以验证链头推进。HTTP API 通过 api/query 与 api/http 插件提供交易受理和查询；API 必须同时加入 resources 与 workers，关闭请求后再释放账本。CLI 打印实际监听 URL，详见 [外部 API](api.md)。未配置 API 的自定义配置仍可运行，程序也可通过装配结果获取 Mempool 提交交易。单节点共识不提供拜占庭容错、分布式共识或生产安全保障。

```sh
go run ./cmd/gochainkit --config presets/single.yaml --run-for 5s
```

相对数据库路径基于进程工作目录；重复运行会恢复已有账本。接收到中断或终止信号时正常关闭。正常结束、帮助、限时运行及信号取消退出码为 0，参数错误为 2，加载、构造、业务及资源关闭错误为 1；取消不会掩盖业务或清理失败。

自定义程序可导入所需插件包，通过 `assembly.Decode` 取得图和 root，再调用 `launch.RunMain`（传入借用的输入输出流）或 `app.Run`（无需命令行输出）。它们管理 PluginKit Prepare/Close 作用域；节点的 Start/Stop 仍由 node/default 单独管理。`assembly.Load` 保留为不自动 Prepare/Close 的构图接口，返回的 Node 可直接运行。
