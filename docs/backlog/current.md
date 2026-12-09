# 当前优化待办

待办表仅记录尚未实施的事项，完成后移除。当前行为以 [Wiki](../wiki/README.md) 和链接的源码为准。以下优化应逐项确认范围，保持具体类型、小函数和显式组合。

## 本机平台演进

M3.1–M4.2 已交付，M4.3 根轮接入已实现。生产 Driver 为 `native`（默认）、`codex`、`claude` 和 `acp`。

M3.1 增加官方实例声明、认证目录和最小子进程环境装配。M3.2 增加交互式 stdio 托管和 Core 自有 Git 命令的整树回收。M3.3 支持 Codex app-server 生命周期、版本与策略核验、官方线程绑定、规则投递和事件投影。[官方实例环境与认证隔离](../wiki/architecture.md#官方实例环境与认证隔离) · [受管子进程启动与回收](../wiki/architecture.md#受管子进程启动与回收) · [Codex app-server 驱动](../wiki/architecture.md#codex-app-server-驱动)

M3.4A 将 Codex 原生审批和提问接入 Core 账本与 IPC 1.4，并在新建和续接时核验完整沙箱策略。[Codex 原生审批与提问](../wiki/architecture.md#codex-原生审批与提问) · [Core 人工交互](../wiki/architecture.md#core-人工交互)

M3.4T 接入 Codex 宿主子任务和等待让槽，支持原节点续接及单槽 `Native → Codex → Native` 三层混合任务树。[Codex 宿主子任务](../wiki/architecture.md#codex-宿主子任务) · [Core 执行槽调度](../wiki/architecture.md#core-执行槽调度)

M4.1 通过本机 IPC 1.5 支持在空闲根轮边界确认交接摘要并切换后端。[根轮交接与后端切换](../wiki/architecture.md#根轮交接与后端切换)

M4.2 接入 Claude Code 官方本机 CLI，支持隔离启动、会话续接、规则投递、根轮交接、原生审批和提问。SDK MCP 宿主任务支持原节点续接、单槽混合任务树及 Native 子节点的同级 worktree。[Claude Code 官方 CLI 驱动](../wiki/architecture.md#claude-code-官方-cli-驱动) · [Claude 原生审批与提问](../wiki/architecture.md#claude-原生审批与提问) · [Claude 宿主子任务](../wiki/architecture.md#claude-宿主子任务)

M4.3 接入本机 ACP v1 根轮，支持 Kimi Code CLI `2.9.1` 的隔离启动、模型与权限模式核验、空规则会话续接、单次审批和冷重放。[ACP 官方本机实例驱动](../wiki/architecture.md#acp-官方本机实例驱动) · [Kimi Code 实例配置](../wiki/configuration.md#kimi-code-acp-实例)

M1.9 通过本机 IPC 1.6 提供按工作区查询最近活跃 v2 根线程的只读接口 `latest_root`。[最近根查询](../wiki/architecture.md#最近根查询)

M3.5C 已提供 IPC 1.7 的 `root_view`。客户端可按工作区和树 ID 读取当前已提交首屏，并从其树头直接订阅。[根线程首屏查询](../wiki/architecture.md#根线程首屏查询)

M3.5E 已提供 IPC 1.7 的独立能力 `list_roots`。客户端可只读查询工作区最近活跃的最多 50 棵已提交 v2 根树。[工作区根列表查询](../wiki/architecture.md#工作区根列表查询)

M1.4 已实现 CLI 的 Core 接入，包括按需后台启动、`run` 的 v2 最近根续接、`attach`、`cancel` 和 Native 临时内存 Core。CLI 可观察人工待项。[CLI 使用说明](../wiki/usage.md#cli)

| 范围 | 待实现 |
| --- | --- |
| TUI Core 接入（阶段 3） | 将 TUI 接入本机线协议，支持按需启动 Core、订阅并接管活动轮次，以及查看和应答人工待项。[IPC 人工交互能力](../wiki/architecture.md#本机-ipc-线协议) |
| TUI 根线程入口（M3.5） | 将默认 TUI 入口切换到 Core，启用最近根查询、会话列表和从首屏 `head_seq` 衔接的订阅。 |
| ACP 交接（M4.3H） | 接入 ACP 根轮双向交接，包括转出、转入、同实例换模与跨实例切换。 |
| ACP 宿主子任务 MCP（M4.3T） | 接入 ACP 宿主子任务 MCP，核验任务派发及 ACP 子节点准入。 |
| Windows 桌面端 | 用 Tauri 2 提供桌面薄壳，通过本机 IPC 查看活动轮次并应答人工待项。桌面端与 TUI 可接管同一轮次。 |

CLI 拆分、超时与退出码及 TUI 会话分页可独立评估，暂缓项的行为变更逐项确认。

## 可独立评估的精简

| 范围 | 最小方案 | 完成边界 |
| --- | --- | --- |
| [CLI](../../cmd/starscode/main.go) | 按入口职责将会话列表、完整性检查及其旧别名移到同包文件。单独评估轮次超时和脚本退出码。 | 保留离线操作与现有命令入口。超时语义和退出码约定在实施前确认。 |
| [TUI 会话恢复](../../internal/tui/tui.go) | 用 `Store.PageBefore` 先加载最近一页，上翻时增量加载旧消息 | 保留消息、思考和工具结果的显示顺序及折叠行为。 |
| [Agent 装配](../../internal/agent/engine.go)、[主循环](../../internal/agent/loop.go) | 收拢可选能力的初始化、提示、运行结束与关闭接入点 | 使用具体结构体和显式调用；保留执行、持久化和压缩顺序。 |

## 本机平台首版后评估

| 项目 | 待评估内容 | 约束 |
| --- | --- | --- |
| [MCP 子会话连接](../../internal/agent/mcp.go) | 决定子任务结束后是否释放连接 | 当前保留至 Engine 退出，支持 task_id 续接时复用服务端状态；提前回收会丢失临时状态，实施前确认。 |
| [模型缓存选择](../../internal/modelcatalog/refresh.go) | 评估是否按更新时间选择模型缓存 | 当前按条目数与内嵌目录比较。调整前确认缓存优先规则。 |
| [Provider 传输](../../internal/providers/) | 评估 SSE 流式读取复用，梳理 Prompt 缓存和用量字段。 | 仅归并相同机制。按各协议处理事件、错误、缓存用量、思考签名、消息回放和兼容回退。 |
| [工具输出](../wiki/tools.md) | 评估工具输出溢出处理和渐进披露。 | 结合现有工具结果的保存与回放机制。 |

后续代码变更在同批直接同步相关 Wiki 和必要的 README，保留用户数据。测试执行、测试代码修改和真实服务验证按用户明确要求安排。
