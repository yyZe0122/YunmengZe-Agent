# 架构与上下文

`starscode` 同时提供 CLI、TUI 和按需启动的本机 Core。`starscode`、`starscode [TUI flags]` 和 `starscode tui [flags]` 都进入 Core TUI，通过 IPC 1.7 操作 v2 根树。轮次 CLI 通过 IPC 1.6 操作同一 Core。持久 Core 将树日志写入 `<config>/platform/v2/trees/`。[CLI 与 TUI 使用说明](usage.md)

## 代码对应关系

| 源码 | 职责 |
| --- | --- |
| [cmd/starscode](../../cmd/starscode/main.go) | 命令入口、Core 启动、IPC 客户端、信号与 TUI 装配 |
| [internal/driver](../../internal/driver/turn.go) | 轮次接口、Driver 生命周期、能力声明与统一事件 |
| [internal/driver/native](../../internal/driver/native/turn.go) | 将 Core 的 Native 轮次句柄接入 Engine |
| [internal/driver/codex](../../internal/driver/codex/driver.go) | 装配本机 app-server、绑定官方线程、投影轮次事件，桥接原生人工交互与宿主任务 |
| [internal/driver/claude](../../internal/driver/claude/driver.go) | 装配本机 Claude Code CLI、绑定官方会话、投影流式事件，桥接原生人工交互与 SDK MCP 宿主任务 |
| [internal/driver/acp](../../internal/driver/acp/driver.go) | 托管本机 ACP Agent、核验会话与模型、投影流式事件并桥接单次权限审批 |
| [internal/core](../../internal/core/core.go) | 按需装配工作区 Engine、管理运行租约、发布已提交树事件和关闭本机端点 |
| [internal/localipc](../../internal/localipc/protocol.go) | 已连接流上的线协议、命令回执与树订阅 |
| [internal/localipc/endpoint](../../internal/localipc/endpoint/endpoint.go) | Windows 命名管道与 Linux、macOS Unix 域套接字的单实例监听、双方身份校验与拨号启动协调 |
| [internal/tui](../../internal/tui/core.go) | Core 客户端、输入草稿、会话和模型选择、输出及交互面板 |
| [internal/agent](../../internal/agent/) | 装配、模型循环、可选功能、子会话与压缩 |
| [internal/session](../../internal/session/store.go) | 会话、消息、摘要、会话锁、v1 历史读取与 v2 树事件存储 |
| [internal/tools](../../internal/tools/) | 工具注册、权限检查、文件、shell、web |
| [internal/providers](../../internal/providers/)、[pkg/providerapi](../../pkg/providerapi/) | 协议适配、统一消息、流事件、用量和错误 |
| [internal/providerconfig](../../internal/providerconfig/) | 配置、密钥、角色、规则和模板 |
| [internal/platform/agentenv](../../internal/platform/agentenv/prepare.go) | 官方 Agent 实例的程序定位、认证目录和子进程环境装配 |
| [internal/platform/proctree](../../internal/platform/proctree/managed.go) | 交互式 stdio 托管与受管进程树回收 |
| [internal/contextpack](../../internal/contextpack/) | token 估算、工具配对、上下文裁剪 |
| [internal/skillcatalog](../../internal/skillcatalog/catalog.go) | 技能发现与按需读取 |
| [internal/mcp](../../internal/mcp/) | stdio、HTTP / SSE 客户端 |
| [internal/modelcatalog](../../internal/modelcatalog/) | 内嵌模型元数据、缓存与显式刷新 |
| [internal/injectscan](../../internal/injectscan/scan.go)、[internal/platform/pathsecurity](../../internal/platform/pathsecurity/security.go) | 指令扫描、规则与技能路径检查 |
| [internal/version](../../internal/version/version.go) | 构建版本信息 |

## 模块边界与可选能力

Engine 的会话 Store 为私有成员，Core 通过 Engine 管理 Native 会话。TUI 通过本机 IPC 查询和订阅 v2 根树。`starscode sessions` 与 `starscode sessions check` 只读打开 `sessions/` 下的 v1 Store，无需模型密钥。[会话操作](../../internal/agent/sessions.go) · [会话存储](database.md)

同包的 `session.TreeLog` 提供 v2 树事件的单条提交与快照分页。磁盘后端按树持有 `io.lock`，以 `commit.json` 确定 `events.jsonl` 的已提交范围。读者取得标记和文件句柄后在锁外扫描。内存后端按树校验预期序号，并保留快照打开时的提交边界。[v2 树事件日志](database.md#v2-树事件日志)

仓库保留 `session.History` 的旧日志读取与续写实现。当前 Core TUI 和轮次 CLI 使用 v2 根树。[v1 历史与续写分支](database.md#v1-历史与续写分支)

[features.go](../../internal/agent/features.go)是显式装配入口；文件和 shell 是基础工具，其余能力分别装配。关闭开关时仍保留已保存会话与 plan 的执行限制。

| 能力 | 装配与边界 | 关闭后的行为 |
| --- | --- | --- |
| 技能 | 每次运行复用一次发现结果。[feature_skills.go](../../internal/agent/feature_skills.go) | 跳过目录扫描、提示词目录、技能工具、补全和技能展开 |
| 子任务 | Core 派发 Native、Codex 和 Claude 子任务。[Native 工具](../../internal/agent/feature_task.go) · [Codex 动态工具](../../internal/driver/codex/tasks.go) · [Claude SDK MCP 工具](../../internal/driver/claude/mcp.go) | Native 跳过 task 注册和委派提示，Codex 和 Claude 的新会话跳过宿主任务工具注册 |
| Web | [feature_web.go](../../internal/agent/feature_web.go)；工具只接收自身 WebConfig | 不注册搜索 / 提取，也不创建或恢复 web 子任务 |
| MCP | [mcp.go](../../internal/agent/mcp.go)；按会话 / 服务缓存连接，由 Engine 统一关闭 | 不注册工具、不解析专用依赖或连接服务 |
| 自动压缩 | [compact.go](../../internal/agent/compact.go) 与 Native 主循环 | 跳过自动摘要和超限压缩重试，保留基础上下文打包 |

启动开关控制初始化和注册。Engine 持有 MCP 连接并负责关闭，主循环引用技能目录和 task 提示，执行器按声明顺序保存工具结果。TUI 从 `STARSCODE_HOME` 只读加载模型和 Native 补全候选，并由 Core 解析轮次选择。移除能力时需一并调整对应接入点。[Engine](../../internal/agent/engine.go) · [主循环](../../internal/agent/loop.go) · [工具执行](../../internal/agent/execution.go) · [TUI 模型选择](../../internal/tui/core_model_picker.go)

| 从源码移除的能力 | 需要同步处理的接入点 | 保留的主干 |
| --- | --- | --- |
| 技能 | feature_skills、主循环目录与前缀、slash 技能回退与补全、skills 配置 | 运行规则、[公共命令模板](../../internal/agent/commands.go)、文件工具 |
| 子任务 | Native、Codex 与 Claude 的 task 注册与执行入口、Core 派发、委派提示、subagent / web 角色依赖、子任务事件呈现 | 根会话运行与现有子会话数据 |
| Web | feature_web、tools 中搜索 / 提取实现、web 配置、task 的 web kind | shell 和 MCP 各自的联网能力 |
| MCP | agent/mcp、Engine 连接字段与关闭逻辑、internal/mcp、MCP 配置和引用值解析 | 本地工具注册与执行 |
| 自动压缩 | 主循环触发条件、超限重试、对应配置和角色依赖判断 | 基础上下文打包、已保存的消息与摘要 |

必要主干也有职责边界，但不能删除后仍保持完整 Agent 功能：CLI / TUI 负责交互，Agent 负责用例编排，session 负责会话持久化，providers 负责模型通信，tools 负责执行。替换这些实现时必须保留调用方实际使用的契约；不为“可拆卸”引入动态模块系统或为每个类型预建接口。待实施的解耦步骤见[当前审核与优化待办](../backlog/current.md)。

providers 不依赖 tools，tools 不依赖 providerconfig。session 负责会话文件、日志校验和独占锁。Agent 负责跨能力依赖的装配。web 子任务需要同时启用 task 和 web。网页搜索和提取使用有界 HTTP 请求。源码见 [HTTP 请求](../../internal/tools/http.go)。

内部依赖在构造和装配时确定。必要校验保留在用户参数、配置、文件、进程和网络响应入口。配置开关见[配置说明](configuration.md)。

## Core 生命周期

持久 TUI 和轮次 CLI 通过 `STARSCODE_HOME`（默认 `~/.starscode`）选择本机端点。首次拨号遇到 `ErrNotRunning` 时，只读检查已有配置，再通过当前二进制的内部入口 `core serve --config-dir` 启动后台 Core。缺少配置时提示在目标目录执行 `starscode config validate`。监听胜者由操作系统用户和规范化配置目录确定，每次启动生成独立实例 ID。Core 与启动方终端的生命周期独立。[连接入口](../../cmd/starscode/core_connection.go) · [按需启动](../../cmd/starscode/core.go)

启动、握手、`ping`、`status`、`latest_root`、`list_roots`、`root_view` 和 `root_history` 无需 Engine。首次需要解析轮次选择的操作（包括 `start_turn` 与 `prepare_handoff` 交接预览）会从现有配置只读加载并缓存快照，同一代的 Engine 共用该快照（即使预览后放弃交接）。实际目录相同的工作区路径共用一次 Engine 装配。缺少配置或凭证时，对应操作返回错误。会话 Store 保持在 Engine 内部，持久 Core 的 Native 会话存入 `<config>/platform/v2/native-sessions/`。[工作区装配](../../internal/core/workspace.go)

每棵树同一时间持有一份运行租约。`start_turn` 提交并发布 `run.started` 后返回树 ID 和运行 ID。Driver 事件和 `run.finished` 按树序号追加，IPC 使用已提交事件的时间戳、序号和对应快照。快照按任务投影状态及截短正文。`status` 和 `root_view` 可装载冷树并建立订阅边界。新一代看到旧轮次尚无终态时返回 `run_unresolved`，后续查询重新读取日志。取消整轮须匹配树 ID 和运行 ID，轮次在 Driver 退出且终态发布后归还租约。[运行租约](../../internal/core/turn.go) · [树发布与重放](../../internal/core/tree.go)

持久 Core 持续空闲 60 秒后停止接入并撤下监听端点。连接、待处理写请求、最近根与首屏查询、工作区装配和运行中的轮次都算活动。持久 TUI 或 CLI 断连只释放连接与订阅。空闲退出和宿主调用 `Close` 共用一次关停，从首次触发起给全部 Engine、官方 Driver 受管进程回收、终态补写和传输清理同一个 3 秒截止时间。超时返回可识别的截止错误，正在使用的存储由写者保留。[Core 关停](../../internal/core/core.go) · [轮次收尾](../../internal/core/scheduler_turn.go)

TUI 和 CLI 的 `--ephemeral` 都在客户端进程内通过 `net.Pipe` 连接独立的内存 Core。Core 使用内存树日志和 Native 内存会话，配置通过 `LoadSnapshot` 只读加载。临时 Core 跳过持久端点探测与监听、配置模板、认证目录和运行日志。临时 TUI 显式绑定调用级交互回调，为 Native 根轮及子任务启用 `ask_user`。临时 CLI 默认关闭该工具。退出时释放内存状态，无接管提示。官方 Driver 与独立 worktree 要求持久 Core。[临时 Core](../../internal/core/ephemeral.go) · [工作区装配](../../internal/core/workspace.go)

### Driver 生命周期与轮次准入

`internal/driver` 统一后端会话的生命周期。`Describe` 声明支持的模式、可强制的工具权限、`StrictPlan`、审批桥需求、宿主任务、原生续接与交接能力。`Open` 新建后端会话，`Resume` 使用句柄 `Ref()` 提供的非敏感标识续接。两者返回绑定本轮选择的句柄。Core 确认起始事件已提交并发布、根节点获槽后调用 `RunTurn`，每个成功取得的句柄都由 Core 调用 `Close`。[Driver 接口](../../internal/driver/turn.go) · [轮次调度](../../internal/core/scheduler_turn.go)

生产注册表包含 `native`（默认）、`codex`、`claude` 和 `acp`，四种 Driver 均支持原生续接。`native` 支持 `agent` 和严格 `plan`，工具调用经过 `Registry.Execute`。Native、Codex 与 Claude 声明 `HostTasks=true`，在 Core 中通过该次调用的 `TaskHooks` 交给宿主派发和等待子任务。ACP 只运行持久化 `agent` 根轮。[生产注册表](../../internal/core/selection.go) · [Native 适配器](../../internal/driver/native/turn.go) · [Codex 宿主子任务](#codex-宿主子任务) · [Claude 宿主子任务](#claude-宿主子任务) · [ACP 驱动](#acp-官方本机实例驱动)

新根默认使用 `native`、配置的主模型、`agent` 和 `general`。`model` 使用完整 `provider/model` 引用，`provider` 校验引用的实例前缀。普通续轮沿用生效绑定的 Driver、后端会话和角色，省略的选择字段从生效绑定继承。普通续轮改 Driver 或根角色均返回 `binding_mismatch`。Native 根可在空闲轮界更换完整模型引用，包括切到另一已配置的 HTTP Provider。根角色为 `general` 或自定义角色时，也可在空闲轮界显式切换 `plan` ↔ `agent`。变更须通过本轮准入。[轮次选择](../../internal/core/selection.go)

四类受控效果用 `FileWrite | Shell | MCP | Task` 表示。有效权限取祖先权限、请求权限和 Driver 能力上限的按位交集。功能开关、模式和角色可收窄请求权限，`plan` 和 `explore` 清除文件修改、shell 和 MCP 三位。`explore` 根始终以 `plan` 运行，权限受首轮记录约束。[权限准入](../../internal/driver/selection.go)

严格只读轮次在 `Open` 或 `Resume` 前要求 Driver 支持 `plan` 且声明 `StrictPlan`，否则返回 `strict_plan_unsupported`。其他无法落实的权限组合、所需审批桥缺席和不支持原生续接分别返回 `permission_unsupported`、`approval_unavailable` 和 `resume_unsupported`。[准入错误](../../internal/driver/selection.go)

根轮和子任务都按发起节点的实际工作区、模型与角色解析规则。Core 在打开或续接官方后端会话前将不可变的 `RuleBundle` 随 `TurnSpec` 交给 Driver，由 Driver 核验其投递能力。Native 子任务在打开私有会话前准备自己的规则包。显式传入的空包也是本轮结果。[规则读取顺序](skills.md#运行规则) · [规则包](../../internal/driver/rules.go) · [ACP 模型与规则](#acp-模型与规则)

### 根轮交接与后端切换

交接限于已有生效根绑定和冻结树上限的空闲根轮边界。上一轮须已提交终态并释放运行租约。源和目标 Driver 都须声明 `SupportsHandoff` 与 `NativeResume`。当前支持 `native`、`codex`、`claude` 之间切换，也支持 Codex 或 Claude 改用同一 Driver 的不同完整 `provider/model` 引用。Native 内的模型与 Provider 变更走普通续轮。ACP 作为交接源或目标均返回 `handoff_unsupported`，包括同实例换模和跨实例切换。目标沿用根角色，仍须通过本轮模式、权限和预算准入。[交接选择](../../internal/core/handoff.go) · [IPC 交接请求](#轮次交接请求)

Core 保持同一 `tree_id`，为确认后的交接分配新 `run_id`，并通过 `Open` 创建独立的后端会话。源会话和目标会话各自保存历史，交接只向目标传递用户确认的正文。`run.started` 保存候选绑定，`handoff.applied` 确认并发布后才更新生效绑定。Core 在回执之后受理 Driver 输出、人工交互和子任务准入。回执前结束的轮次保留源绑定，回执后的普通续轮使用目标绑定，包括交接轮后来失败或取消的情形。[轮次启动](../../internal/core/turn.go) · [交接记录](database.md#轮次交接记录)

Native 目标使用独立的新私有根会话 ID 作为 `backend_ref`。Engine 展开当前请求后，将原样的交接正文与请求合为一条用户消息，写入目标会话。首个模型请求以实际消息、规则、工具定义与输出预留核验已知窗口，超限时以 `handoff_context_overflow` 结束。首个请求跳过预防性压缩与溢出后的压缩重试。组装完成后先确认非空规则包的 `rules.applied`，再确认 `handoff.applied`，随后发起 Provider 请求。[Native 会话创建](../../internal/driver/native/turn.go) · [请求准入与回执](../../internal/agent/loop.go)

Codex 目标通过 `thread/start` 新建官方线程，按目标线程自己的权限注册宿主工具，按线程独立累计用量。Driver 先完成规则注入及必要回执，再把确认正文与当前请求合为新线程首轮 `turn/start.input` 的一条用户消息。收到有效的 `inProgress` 响应并核对线程、轮次及早到消息的归属后，先确认 `handoff.applied`，再处理缓冲的通知和服务端请求。启动响应无法确认时以 `handoff_delivery_unconfirmed` 收尾。回执提交失败也会停止本轮。[Codex 线程创建](../../internal/driver/codex/driver.go) · [首轮投递与回执](../../internal/driver/codex/turn.go) · [用量归属](../../internal/core/tree_handoff.go)

Claude 目标以 `--session-id=<UUID>` 新建官方会话。必要的规则回执确认后，Driver 将用户确认的正文与当前请求合为一条带 `client_composed=true` 的 `user` 帧。须在 10 秒投递窗口内收到同一会话、同一消息 UUID 和相同正文的 `isReplay` 回显，随后提交 `handoff.applied`，确认后才处理该轮输出、审批、提问与宿主子任务。投递无法确认时以 `handoff_delivery_unconfirmed` 收尾，回执提交失败也会停止本轮。[Claude 消息投递](../../internal/driver/claude/turn.go) · [回显校验](../../internal/driver/claude/process.go) · [Claude Code 官方 CLI 驱动](#claude-code-官方-cli-驱动)

交接正文只投递给本次目标根轮。子任务按各自的节点和后端绑定执行。具备 `Task` 权限的父调用可以沿原父边用 `task_id` 续接已提交的子节点，Core 复核该节点的原绑定、权限上限及当前祖先权限。历史节点和新节点计入同一棵树的冻结深度与节点上限。[子节点选择](../../internal/core/tree_tasks.go) · [Core 任务树准入](#core-任务树准入)

### 官方实例环境与认证隔离

`providerconfig` 根据 `(driver, id)` 从全局快照返回单个实例的声明副本。`agentenv.Prepare` 接收该声明、宿主配置目录、已核验的工作区和临时模式，交付一份独立的 `Launch{Path, ArgsPrefix, Dir, Env}`。程序和环境来自全局声明及宿主白名单，认证位置固定由宿主推导。向 Core 请求未注册的 Driver 会返回 `unknown_driver`，Native 解析官方条目会返回 `config_error`。[实例快照](../../internal/providerconfig/official.go) · [装配入口](../../internal/platform/agentenv/prepare.go) · [Driver 注册及选择](../../internal/core/selection.go)

装配从空白构造 `Env`。`PATH` 仅含核验过的目录，`HOME` 和 `USERPROFILE` 使用实例认证根，XDG、`APPDATA`、`LOCALAPPDATA` 和临时目录指向实例私有子目录。区域设置仅使用为该实例声明的 `LANG` 和 `LC_ALL`。Windows 另提供系统定位的 `SystemRoot`、`ComSpec` 与固定的 `PATHEXT=.EXE`。宿主 API Key、Git / SSH、代理及其他实例环境均排除在白名单外。隔离范围是同一 OS 账户下的环境零跨实例注入和官方程序的常规凭据发现。同账户进程仍能按该账户的文件系统权限访问已知路径。[子进程环境](../../internal/platform/agentenv/prepare.go) · [Windows 系统变量](../../internal/platform/agentenv/platform_windows.go)

装配按需创建 `<config>/platform/v2/auth/<driver>/<id>/` 并核验认证子树的目录和已知凭据文件元数据，保留已有登录资料。Linux 和 macOS 要求认证子树目录归当前有效 UID 所有且权限为 `0700`，凭据文件须同属该 UID 且无组或其他权限。Linux 的 POSIX ACL 有效掩码体现于组权限位，macOS 额外检查扩展 ACL 并拒绝授予访问的条目。Windows 核验当前用户 SID 所有权。目录的受保护 DACL 只含授予该 SID 完全访问的一条规则，由子文件和子目录继承。凭据文件的 DACL 也只允许该 SID 获权。[Unix 权限](../../internal/platform/agentenv/platform_unix.go) · [macOS 扩展 ACL](../../internal/platform/agentenv/acl_darwin.go) · [Windows DACL](../../internal/platform/agentenv/platform_windows.go)

装配为 Codex 设置 `CODEX_HOME`，为 Claude Code 设置 `CLAUDE_CONFIG_DIR`，为 ACP 的 `kimi-code` 实例设置 `KIMI_CODE_HOME`，各自指向实例认证根。Codex 的固定 `-c` 参数请求 `cli_auth_credentials_store="file"`。Kimi Code 的固定子命令为 `acp`，环境另设置 `KIMI_CODE_NO_AUTO_UPDATE=1`。ACP 缺少已验证映射时在启动前返回 `config_error`。临时模式在任何目录访问前拒绝官方实例装配。[认证入口](../../internal/platform/agentenv/prepare.go) · [Kimi Code 实例配置](configuration.md#kimi-code-acp-实例)

### 受管子进程启动与回收

`StartTracked(cmd)` 建立 Job 或进程组归属。`StartInteractive(cmd)` 复用该启动路径，创建并持有三组 stdio 管道，向调用方交付父端 `Stdin`、`Stdout` 和 `Stderr`。受管命令须留空 `cmd.Cancel`，交互式命令的三个 stdio 字段也须留空。调用方可分别读取 stdout 和 stderr 至 EOF 或收尾截止。`Done()` 通知根退出，`WaitContext` 返回根进程的真实退出状态和命令错误，等待者自己的超时只结束本次等待。根自然退出也会触发后代回收。Native Shell 与 stdio MCP 使用普通 `Start`。[受管启动](../../internal/platform/proctree/managed.go) · [交互管道](../../internal/platform/proctree/interactive.go) · [进程等待](../../internal/platform/proctree/process.go)

Windows 以挂起状态启动根进程，绑定启用 `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` 的 Job Object 后才恢复主线程。绑定或恢复失败时，启动方终止并回收根进程。绑定成功后，内核在最后一个 Job 句柄关闭时终止 Job 内仍存活的进程。[Windows Job Object](../../internal/platform/proctree/tracked_windows.go)

Unix 用 `Setpgid` 建立独立进程组。Linux 用 `waitid(WNOWAIT)`，macOS 用 `kqueue` 的 `NOTE_EXIT` 观察根退出。回收器保留组长身份到最后一次组信号，再由唯一等待者回收根进程，此后只用 `kill(-pgid, 0)` 探测原组。[Unix 进程组](../../internal/platform/proctree/process_unix.go)

`ShutdownContext(cleanup)` 先关闭交互进程的 stdin，让子进程收到 EOF 后有机会写完尾部输出。对未由回收层托管 stdin 的命令，Unix 向原进程组发送 `SIGTERM`，Windows 直接强停。将宽限开始时刻记为 `now`，宽限按 `min(250ms, max(0, D-now)/2)` 计算，随实时截止 `D` 收紧。宽限结束后用 `TerminateJobObject` 或组 `SIGKILL` 强停仍待回收的进程。`TerminateContext(cleanup)` 可跳过宽限，两种关闭调用共享同一次回收结果。到 `D` 时按已有证据返回，回收器仍会发起必要且安全的强停。[共享收尾](../../internal/platform/proctree/managed.go)

| `Termination.Scope` | 截止 `D` 内取得的退出证据 |
| --- | --- |
| `Tree` (`tree`) | Windows 的 Job 报告 `ActiveProcesses == 0`，且通过已持有的成员句柄确认相应进程均已退出。Unix 在根进程回收后探测到 `kill(-pgid, 0)` 返回 `ESRCH`。 |
| `RootOnly` (`root_only`) | 仅确认根进程退出。 |
| `Unconfirmed` (`unconfirmed`) | 根退出和整树退出均缺少确认。 |

`RootOnly` 和 `Unconfirmed` 附带确认失败的原因。整树退出可早于输出排空，`Tree` 也可能带有排空超时错误。截止错误可用 `errors.Is(err, context.DeadlineExceeded)` 识别。[结果取证](../../internal/platform/proctree/managed.go)

Core 的生命周期上下文和调度调用上下文通过 `WithTeardownContextSource` 携带实时收尾截止。取消、到期或关停以首次有效触发时刻加 3 秒设定 `D`。到期按预定时刻起算，后续截止只能收紧。交互进程持有者可调用 `ShutdownOnCancel(work)`，在工作取消时开始回收并解除阻塞 I/O，随后在 `Handle.Close(cleanup)` 汇合结果。宽限、整树确认、输出排空、终态补写和租约释放共用这个截止。进程层在没有上游截止时使用本地 2 秒预算。[Core 生命周期](../../internal/core/core.go) · [调度调用](../../internal/core/scheduler.go) · [轮次句柄收尾](../../internal/core/scheduler_turn.go)

### Codex app-server 驱动

Core 支持以 `codex` 执行持久化 `agent` 根轮和子任务。完整模型引用按第一个 `/` 分开，前缀选择官方实例，其余作为发给 app-server 的模型名。Codex 声明 `StrictPlan=false`、`NeedsApprovalBridge=true` 和 `HostTasks=true`。有效权限须包含 `FileWrite | Shell | MCP`，允许委派时再含 `Task`。`plan`、`explore` 和只读权限上限返回 `strict_plan_unsupported`，关闭 MCP 等导致的权限缺位返回 `permission_unsupported`。缺少审批桥返回 `approval_unavailable`，有限步数返回 `step_limit_unsupported`。这些检查在装配前完成。[实例配置](configuration.md#官方-agent-实例) · [Driver 能力](../../internal/driver/codex/driver.go) · [根轮准入](../../internal/core/selection.go) · [子节点准入](../../internal/core/tree_tasks.go)

`agentenv.Prepare` 在访问认证目录或探测版本前拒绝临时模式，为持久化实例设置 `CODEX_HOME`，并核验 `auth.json`、`.credentials.json` 等入口的文件元数据。Core 以同一程序和环境探测 `--version`，要求返回 `codex-cli 0.171.0`。启动 app-server 前检查可覆盖凭据存储的本机管理策略。Unix 检查系统要求文件，macOS 还检查托管偏好，Windows 使用 `RequirementsPath` 或系统默认要求文件。凭据须允许文件存储，冲突或无法核实策略时拒绝启动。[版本与策略探测](../../internal/platform/agentenv/codex.go) · [Windows 策略来源](../../internal/platform/agentenv/codex_policy_windows.go)

`StartInteractive` 托管 `app-server --listen stdio:// --strict-config`，stdio 每行一个省略 `jsonrpc` 的 JSON-RPC 消息。`initialize` 携带 StarsCode 版本及 `experimentalApi=true`，让 Driver 收到 `additionalPermissions` 等审批字段以核验授权范围。Driver 核对 `userAgent` 的构建版本和 `codexHome` 后发送无 ID 的 `initialized`。版本探测、握手和线程绑定共用 10 秒启动等待，受 Core 关停打断。[启动与握手](../../internal/driver/codex/driver.go) · [stdio 传输](../../internal/driver/codex/rpc.go)

新建与续接均通过 `config/read` 核验两个凭据存储项 `cli_auth_credentials_store` 和 `mcp_oauth_credentials_store` 为 `file`，以及 `project_doc_max_bytes=0`、`agents.enabled=false`、`features.multi_agent_v2=false`。MCP 审批与普通 `agent` 提问分别要求 `features.tool_call_mcp_elicitation=true` 和 `features.default_mode_request_user_input=true`。`configRequirements/read` 复核托管的凭据、审批、沙箱和功能约束。[有效配置核验](../../internal/driver/codex/driver.go)

`thread/start` 与 `thread/resume` 均请求 `workspace-write` 沙箱、`untrusted` 审批策略和 `user` 审批人。Driver 核验返回的 `approvalPolicy`、`approvalsReviewer` 和完整沙箱字段。沙箱须为 `workspaceWrite`，`networkAccess=false`，且 `excludeTmpdirEnvVar` 与 `excludeSlashTmp` 均为 `true`。`writableRoots` 须为空数组或仅含与已核验工作区匹配的一项，线程的 `cwd` 本身是隐式可写根。每个 Codex 节点绑定独立的官方线程，要求线程空闲、持久化、`parentThreadId` 为空且工作区和模型匹配。父边由 StarsCode 的任务树记录。Core 单独分配树 ID，将根节点的官方线程 UUID 写入 `run.started.selection.backend_ref`。客户端按树 ID 续接时，Core 沿用绑定的实例和模型，以该 UUID 调用 `thread/resume` 并设置 `excludeTurns=true`。任一核验失败都会阻止 `turn/start`。[线程与沙箱核验](../../internal/driver/codex/driver.go) · [核心运行记录](../../internal/core/turn.go)

起始事件提交且调用持槽运行后，Driver 先在空闲线程上调用 `thread/inject_items`。非空规则包以 `driver_input/prepared` 开始，注入的 `developer` 消息声明规则只适用于紧随的一轮并取代此前 StarsCode 规则，正文逐字节使用当前规则文本。收到成功结果 `{}` 后，Core 核对运行、任务、起始序号和 SHA-256 并提交 `rules.applied`，确认后才调用 `turn/start`。`start_seq` 指向该节点当次的 `run.started` 或 `task_start`。空包注入清空声明并记录 `driver_input/empty`，收到 `{}` 后启动推理。注入结果或必要回执无法确认时结束本轮。官方线程保存已注入正文，Core 记录规则摘要和回执。[规则注入](../../internal/driver/codex/turn.go) · [规则回执](database.md#v2-树事件日志)

stdio 按请求方向和 ID 关联消息，区分整数与字符串 ID，stderr 单独排空。早于 `turn/start` 响应的服务端请求和待投影通知合计暂存至多 256 条、2 MiB，计入 ID、方法和参数。绑定确认后按序处理，通知按 `threadId`、`turnId` 与 `itemId` 归属。正文、推理摘要、工具起止与进度、用量映射为 `delta`、`thinking`、`tool_start`、`tool_progress`、`tool_end` 和 `usage`。工具输出增量只生成进度信号。完成项只补发未流出的正文或摘要。Core 在绑定官方实例与 UUID 的节点上累计用量增量，续接时仅用该线程已提交的累计值作为 `PriorUsage`。RPC 行上限为 1 MiB，文本按 UTF-8 边界切成至多 32 KiB 的片段。落盘 JSONL 整行含转义、CRC 和 LF 至多 256 KiB，IPC JSON 载荷至多 1 MiB。[轮次绑定](../../internal/driver/codex/turn.go) · [通知投影](../../internal/driver/codex/events.go) · [树事件投影](../../internal/core/tree.go)

#### Codex 原生审批与提问

Driver 先核对当前官方线程、已确认的活动轮及所需权限和操作归属，再通过 Core 的 `Approve` 或 `Ask` 登记待项。每个原生请求保留原始 RPC ID 和类型用于回包，同一命令项可凭不同 `approvalId` 分别审批。审批摘要限制为 4 KiB，只含动作与受限目标。[请求校验与回包](../../internal/driver/codex/requests.go) · [交互账本](#core-人工交互)

| 锁定版 `ServerRequest` 方法（10 种） | 处理 |
| --- | --- |
| `item/commandExecution/requestApproval` | `approval`（`Shell`）。本机 `command` 和 `writeStdin` 须关联活动命令项，工作目录须在工作区内，`writeStdin` 还须匹配原终端。拒绝 `humanCommand`、网络审批及实际追加权限。`availableDecisions` 须提供 `accept` 和至少一种一次性拒绝决定。`allow` 回 `accept`，`deny` 优先回 `decline`，仅提供 `cancel` 作为拒绝决定时回 `cancel`，后端以 `interrupted` 结束该轮。 |
| `item/fileChange/requestApproval` | `approval`（`FileWrite`）。须匹配同线程、同轮、同 `itemId` 的活动文件变更项。摘要取操作类型、工作区内路径和移动目的地。缺少可靠目标、目标越界或发生漂移，或请求含非空 `grantRoot` 时拒绝。`allow` 回 `accept`，`deny` 回 `decline`。 |
| `mcpServer/elicitation/request` | `approval`（`MCP`）。只接收归属当前线程和轮次的空表单，要求 `_meta.codex_approval_kind="mcp_tool_call"`，`_meta.codex_requires_user_input` 省略或为 `false`，且服务、工具和环境能唯一匹配活动 MCP 工具项。含字段表单、URL/OAuth 等请求拒绝。回包的 `action` 为 `accept` 或 `decline`，`content` 与 `_meta` 固定为 `null`。 |
| `item/tool/requestUserInput` | `question`。先整组校验 1–3 道普通非秘密题、唯一非空题号、最多 4 KiB 的题面和至多 12 个选项，选项标签和说明各限 512 B。带选项的题须允许自由输入，MCP 审批和依赖安装的保留题号拒绝。逐题同步调用 `Ask`，答齐后按原题号一次性返回 `{"answers":{"<id>":{"answers":["<原文>"]}}}`。选项标签和答案原样传递，答案限 8 KiB。异步提问的消息项不登记待项。 |
| `item/permissions/requestApproval` | 请求权限的最小作用域是整轮。对归属已确认轮次的请求回 `{"permissions":{},"scope":"turn"}`，无需入账，权限增量为零。 |
| `item/tool/call` | 接收已注册的宿主 `task` 调用，按该次请求的 ID 回包。[Codex 宿主子任务](#codex-宿主子任务) |
| `account/chatgptAuthTokens/refresh`、`attestation/generate`、`applyPatchApproval`、`execCommandApproval` | 不支持的方法及未知方法均回关联原 ID 的 `-32601` RPC 错误，轮次失败并受管回收，零待项。 |

人工批准只授权本次操作。MCP 桥接信任用户自行配置的服务，锁定版本的线协议无法区分 Codex 内核与第三方 MCP 服务发出的同形空表单。错属、越权以及握手、线程绑定或注入期间的意外请求均不入账。Driver 对非法文件和 MCP 审批回 `decline`，对非法命令审批仅在对端提供 `decline` 时回该决定，否则回 `-32602`。非法提问回 `-32602`，提前请求整轮权限仍回空授权。在活动轮内，拒答前先固定失败原因。[协议拒答](../../internal/driver/codex/rpc.go) · [审批目标核验](../../internal/driver/codex/requests.go)

同轮审批、提问与 `task` 请求按到达顺序交给同一个可取消的工作协程执行同步回调。读循环持续处理通知、撤单、轮次终态和协议错误，并监听 EOF 与受管进程退出。待处理请求与暂存的投影事件各限 256 条、2 MiB，溢出导致轮次失败。等待人工应答或子任务期间，通知仍用于更新请求归属和目标，投影事件在调用重新获槽后按序发布。Driver 在回包前重新核验目标、取消状态和截止时间，并先发布暂存事件。[请求与通知缓冲](../../internal/driver/codex/interaction_loop.go) · [进程退出与管道](../../internal/driver/codex/rpc.go)

等待期间，取消、到期、Core 关停，以及后端以 `serverRequest/resolved` 撤回未决请求、崩溃、断管或提前结束轮次，均会触发收尾并唤醒等待者。`task.cancel_requested` 移除活动待项，已提交的 `interaction.answered` 保留，尚未交付的决定作废。管道写入结果未知时不重发。`turn/completed` 的 `completed`、`failed` 和 `interrupted` 分别表示完成、失败和后端中断。由后端触发的中断记为 `cancelled` 并标记 `backend_interrupted=true`。[等待期收尾](../../internal/driver/codex/interaction_loop.go) · [Core 终态](../../internal/core/scheduler_turn.go)

收尾共用首次有效触发起 3 秒的截止。活动轮 ID 已知且 stdin 可写时，Driver 限时尝试写入一次 `turn/interrupt`，随后调用 `ShutdownContext`，其余情况直接回收。轮次退出与句柄关闭汇合同一次进程树回收，Core 按取得的证据将回收范围、调用错误及排空等回收错误记入根轮的 `run.finished` 或已启动子节点的 `task_end`。截止内无法确认终态时，Core 返回相应错误。[中断与回收](../../internal/driver/codex/driver.go) · [受管子进程](#受管子进程启动与回收)

#### Codex 宿主子任务

新建且具备 `Task` 权限的线程通过 `thread/start` 的 `dynamicTools` 注册一个顶层 `task` 函数。`thread/resume` 省略 `dynamicTools`，由官方从线程历史恢复工具清单。Core 在调用 `Resume` 前按首次已提交的起始事件核验该权限。曾注册 `task` 的线程在失去 `Task` 权限后返回 `permission_unsupported`。首次省略 `task` 的线程以 `FileWrite | Shell | MCP` 权限续接。[动态工具注册](../../internal/driver/codex/driver.go) · [续接准入](../../internal/core/tree_tasks.go)

Driver 只受理已确认线程和轮次内、有权调用 `task` 的 `item/tool/call`。`callId` 须匹配已收到 `item/started` 的活动 `dynamicToolCall` 项且当轮唯一，`namespace` 只接受省略或 `null`。队列中的每个有效任务请求单独派发。父调用在子节点结算后重新获槽，确认 `running` 并复核截止与取消状态，才交付结果并处理下一请求。[请求校验与派发](../../internal/driver/codex/tasks.go) · [Core 让槽](#core-执行槽调度)

新 Codex 子节点先以 `task.admitted` 提交宿主 `task_id`、父边、选择与预算。子节点获槽并绑定工作区后，Core 打开并核验独立官方线程，在 `driver.event` 的 `task_start` 载荷中提交官方 UUID、当次 `admission_seq`、实际选择与规则摘要，同时将该调用投影为 `running`。此后才投递规则和启动推理。原父节点用宿主 `task_id` 续接同一子节点时，Core 核验节点空闲且实例、模型、角色和官方 UUID 均与已提交绑定一致，再按该 UUID 续接。首次准入后缺少已确认 UUID 的节点会拒绝续接。[子任务启动与绑定](../../internal/core/task_backends.go) · [子任务投影](../../internal/core/tree_scheduler.go)

关联撤单、动态工具项在回包前提前结束、轮次提前结束或后端断开时，Driver 结束未决调用，Core 级联收尾活动后代。若父调用由后端中断，孙节点的终态补写至多用到该父调用的收尾截止，即使更上层祖先仍有收尾时间。[撤单与提前结束](../../internal/driver/codex/interaction_loop.go) · [子任务收尾](../../internal/core/scheduler_turn.go)

### Claude Code 官方 CLI 驱动

Core 支持用 `claude` 执行持久化 `agent` 根轮和子任务。Driver 声明 `StrictPlan=false`、`NeedsApprovalBridge=true`、`HostTasks=true`、`NativeResume=true` 和 `SupportsHandoff=true`。有效权限须为 `FileWrite | Shell | MCP`，具备委派能力时再含 `Task`。`plan`、`explore` 和只读权限上限返回 `strict_plan_unsupported`，缺少所需工具权限返回 `permission_unsupported`，缺少人工交互桥返回 `approval_unavailable`。根轮要求 `chat.max_iterations=0`，子任务也须不限步数，否则返回 `step_limit_unsupported`。[Driver 能力](../../internal/driver/claude/driver.go) · [根轮准入](../../internal/core/selection.go) · [子节点准入](../../internal/core/tree_tasks.go)

每次调用在已核验工作区直接启动受管进程，使用实例专属的最小白名单环境和 `CLAUDE_CONFIG_DIR`。认证根为 `<config>/platform/v2/auth/claude/<id>/`，装配核验已有的 `.credentials.json`、`.claude.json` 和 `settings.json` 的文件元数据。`--ephemeral` 在访问认证目录或探测程序前以 `config_error` 拒绝。Driver 以同一程序和环境执行 `claude --version`，严格匹配 `2.1.332` 或 `2.1.332 (Claude Code)`，探测失败返回 `config_error`。探测、握手、会话绑定和权限核验共用 10 秒启动窗口。[环境与认证隔离](#官方实例环境与认证隔离) · [版本探测](../../internal/driver/claude/process.go) · [实例配置](configuration.md#claude-code-实例)

Driver 通过 `StartInteractive` 启动 `-p --input-format stream-json --output-format stream-json --verbose --include-partial-messages --replay-user-messages`，按行交换 UTF-8 JSON，单行上限为 1 MiB，stderr 单独排空。它使用 `--setting-sources=` 和 `--strict-mcp-config`，并以 `--permission-mode default --permission-prompt-tool stdio` 接收原生审批。`--tools` 和 `--disallowedTools` 限定工具清单，`--model` 接收完整模型引用的首个 `/` 之后的模型名。[启动参数](../../internal/driver/claude/driver.go) · [流式传输](../../internal/driver/claude/process.go)

新建时由 Driver 分配 UUID，以 `--session-id=<UUID>` 创建独立的官方会话。续接用 `--resume=<UUID>` 绑定已提交的会话。Driver 核验 `initialize` 回应中的 `claude_code_version`，通过 `SessionStart` 回调核对会话 UUID、已核验工作区及 `startup` 或 `resume` 来源，再核验有效权限规则。Core 将该 UUID 写入 `run.started.selection.backend_ref` 或子节点 `task_start` 的 `selection.backend_ref`。根轮按宿主树 ID 续接，子节点按宿主 `task_id` 续接，两者均沿用已绑定的实例、模型与工具权限。[会话绑定](../../internal/driver/claude/protocol.go) · [根轮记录](../../internal/core/turn.go) · [子节点绑定](../../internal/core/task_backends.go)

每次新建或续接均通过 `initialize.appendSystemPrompt` 传入当前规则正文，并设置 `systemPromptSnapshot=false`。空包也显式传空字符串并记录 `driver_input/empty`。非空包的起始记录为 `driver_input/prepared`，调用进入 `running` 后，Core 确认与该次起始事件和 SHA-256 匹配的 `rules.applied`，Driver 才发送用户消息。初始化、绑定或必要回执失败会终止本轮，无省略规则的重试路径。交接轮另须确认当前用户消息的回显并提交 `handoff.applied`。[初始化与规则入口](../../internal/driver/claude/protocol.go) · [回执顺序](../../internal/driver/claude/turn.go) · [根轮交接](#根轮交接与后端切换)

Driver 按会话和当前用户消息归属处理 `stream_event`、`assistant`、`user` 和 `result`。续接与交接须先收到本轮的用户消息回显。正文片段投影为 `delta`，完整消息校验已输出的前缀并补发剩余正文。归属明确的工具调用和结果投影为 `tool_start` 与 `tool_end`。用量取自 `result.usage`，按已绑定的官方会话累计。`result` 须显式提供 `is_error`。有效的官方中断结果由 Core 结算为 `cancelled`，并记录 `backend_interrupted=true`。[帧归属](../../internal/driver/claude/process.go) · [事件投影](../../internal/driver/claude/projection.go) · [终态与用量记录](database.md#任务树准入与重放)

#### Claude 原生审批与提问

Driver 用 `list_permission_rules` 核验有效规则，拒绝生效的预授权 `allow`、额外的工作区目录或缺失的委派禁用规则。轮次内核验 `system/init` 报告的工具和 MCP 服务，拒绝权限模式漂移。只有当前会话中归属明确的 `can_use_tool` 请求才可进入桥接，工具名、`tool_use_id` 和输入指纹须匹配活动调用，非法或越权请求不登记待项。[权限策略](../../internal/driver/claude/policy.go) · [请求校验](../../internal/driver/claude/requests.go)

| 工具 | Core 桥接 |
| --- | --- |
| `Bash`、Windows 的 `PowerShell` | 官方审批请求映射为 `approval`（`Shell`）。`run_in_background` 和 `dangerouslyDisableSandbox` 须省略或为 `false`。摘要只标识动作与工作区。 |
| `Write`、`Edit`、`NotebookEdit`、`Read`、`Glob`、`Grep` | 官方审批请求映射为 `approval`。修改类工具需要 `FileWrite`，读取与搜索无需效果位。审批目标及解析后的路径必须在工作区内，回包前复核目标。 |
| `AskUserQuestion` | 一组 1–4 道普通单选题，每题 2–4 个选项。Driver 整组校验后逐题调用 `Ask`，答齐后在 `updatedInput` 中一次回传原始 `questions` 和按题面索引的 `answers`。每个答案最多 8 KiB。 |
| `mcp__starscode__task` | 有效权限须含 `Task`。CLI 发出 `can_use_tool` 时按该工具调用桥接审批，需要批准的调用须先取得并交付单次授权。[Claude 宿主子任务](#claude-宿主子任务) |

Core 用 M2.6 的 `Approve` 和 `Ask` 登记人工待项。审批的 `allow` 回 `behavior: "allow"` 和原始 `updatedInput`，`deny` 回 `behavior: "deny"`。放行仅对当前工具调用生效，回包省略 `updatedPermissions`，权限不持久化。[应答回包](../../internal/driver/claude/interaction_loop.go) · [Core 人工交互](#core-人工交互)

**原生 Windows 安全边界**。在原生 Windows 上启用按次官方审批，每次授权仅在当前工具调用内有效。经审批放行的 Shell 命令以当前操作系统用户的权限运行。原生 Windows 侧无操作系统级文件系统或网络沙箱隔离。[Windows 工具注册](../../internal/driver/claude/policy.go) · [单次回包](../../internal/driver/claude/interaction_loop.go)

审批、提问和宿主任务按到达顺序由同一个可取消的工作协程调用 Core。等待期间继续读取撤单、工具状态和轮次终态，暂存需投影的事件。待处理请求和投影缓冲各限 256 条、2 MiB。发起调用重新获槽后，Driver 复核请求归属、目标、取消和截止，再发布暂存事件并回包。排队请求撤回时从队列移除，未决活动请求被撤回、工具提前结束或进程断开时结束活动调用。写入结果不明时不重发。[请求队列与回包](../../internal/driver/claude/interaction_loop.go) · [流式读取](../../internal/driver/claude/process.go)

取消路径在用户帧已开始且写入条件允许时，限时尝试一次 `control_request` 的 `interrupt`，随后调用受管进程的 `ShutdownContext` 回收 Windows Job Object 或 Unix 进程组。版本探测和轮次进程均由 `proctree` 托管。收尾遵循首次触发起的 3 秒截止或更早的上游截止，根轮与已启动子节点分别在 `run.finished` 和 `task_end` 记录回收结果。[中断与关闭](../../internal/driver/claude/turn.go) · [进程回收](../../internal/driver/claude/process.go) · [受管子进程](#受管子进程启动与回收)

#### Claude 宿主子任务

有 `Task` 权限时，Driver 用 `--mcp-config` 和 `initialize.sdkMcpServers` 注册唯一的 SDK MCP 服务 `starscode`，提供 `mcp__starscode__task`，并设置 `MCP_CONNECTION_NONBLOCKING=0`。内建 `Agent`、`Task`、`Workflow` 和 `SendMessage` 被禁用。无 `Task` 权限时不注册 SDK MCP 服务，并禁用 `mcp__*`。用户配置的外部 MCP 服务不装配到此进程。[SDK MCP 注册](../../internal/driver/claude/mcp.go) · [启动与工具策略](../../internal/driver/claude/driver.go)

Driver 通过 `mcp_message` 接收服务发现与 `tools/call`。实际派发须通过工具策略核验，并以 `_meta["claudecode/toolUseId"]` 及参数指纹匹配当轮的宿主工具调用。若 CLI 已请求该调用的审批，或有效的 `ask` 规则覆盖该工具，须先完成对应的一次性批准。每次请求只向 Core 派发一个子节点，包含 `independent=true` 的请求也逐条执行。工具墙钟上限为 10 分钟，仍受祖先预算和更早的截止约束。子节点结算后父调用重新获槽，才交付结果。[派发与截止](../../internal/driver/claude/tasks.go) · [Core 执行槽调度](#core-执行槽调度)

新 Claude 子节点先以 `task.admitted` 记录宿主节点 ID、父边、选择和预算，获槽后打开独立官方会话，在 `task_start` 记录会话 UUID、准入序号和规则摘要。原父节点使用返回的宿主 `task_id` 续接空闲子节点，Core 核验已确认的 UUID、实例、模型、角色和工具权限。尚未记录官方 UUID 的节点拒绝续接，曾注册宿主工具而当轮失去 `Task` 权限时返回 `permission_unsupported`，首次无 `Task` 权限时续接仍无该工具。[准入与续接](../../internal/core/tree_tasks.go) · [子节点启动](../../internal/core/task_backends.go)

Claude 父节点可委派 Native、Codex 或 Claude 子节点。可在持久化 Core 中用 `worktree: true` 为具备文件修改权限的 Native 子节点申请同级 worktree，仍须满足 Git 根目录和禁止嵌套的要求。分配成功后，结果携带 `worktree_key` 和 `base_commit`。Claude 或 Codex 子节点申请独立 worktree 或继承受管 worktree 时，准入返回 `permission_unsupported`。[工具结果](../../internal/driver/claude/tasks.go) · [Core 任务树准入](#core-任务树准入) · [Core 同级 worktree](#core-同级-worktree)

### ACP 官方本机实例驱动

Core 的 `acp` Driver 只接收持久化 `agent` 根轮。能力为 `StrictPlan=false`、`NeedsApprovalBridge=true`、`NativeResume=true`、`SupportsHandoff=false` 和 `HostTasks=false`。有效权限须恰为 `FileWrite | Shell | MCP`。`plan` 和 `explore` 返回 `strict_plan_unsupported`，权限掩码不符返回 `permission_unsupported`，缺少审批桥返回 `approval_unavailable`，`chat.max_iterations > 0` 返回 `step_limit_unsupported`。创建与续接请求均发送 `mcpServers: []`。[Driver 能力](../../internal/driver/acp/driver.go) · [根轮准入](../../internal/core/selection.go)

协议基线为稳定 ACP v1（`schema-v1.30.0`）。Driver 经受管 stdio 交换双向 JSON-RPC 2.0 消息，`initialize` 核验 `protocolVersion=1` 并要求原生续接能力。`session/new` 及续接绑定只传工作区与会话参数，用户输入在根轮获槽并通过核验后才用 `session/prompt` 发送。续接优先使用 `session/resume`，后端只提供 `session/load` 时排空历史重放，历史更新不投影为本轮输出。`BackendRef` 是 Agent 给出的 opaque 会话 ID，按原样保存，要求 1–4096 字节、有效 UTF-8 且无控制字符。普通续轮沿用同一实例、模型和会话。[协议协商](../../internal/driver/acp/protocol.go) · [绑定与标识校验](../../internal/driver/acp/driver.go) · [会话记录](database.md#v2-树事件日志)

轮内将助手正文、思考和当轮工具状态投影为通用事件。`usage_update` 只提供上下文窗口快照，ACP 不产生逐轮计费 `usage` 事件。后端独立返回 `stopReason: "cancelled"` 时，Core 将轮次记为 `cancelled` 并写入 `backend_interrupted=true`。Core 在 `Close` 后将实际 `ReclaimScope` 写入 `run.finished.reclaim_scope`。[事件投影](../../internal/driver/acp/projection.go) · [轮次终态](../../internal/driver/acp/turn.go) · [Core 收尾](../../internal/core/scheduler_turn.go)

#### ACP 模型与规则

Driver 从稳定的 `configOptions` 识别唯一的模型选择项并验证目标值。当前模型不同则调用 `session/set_config_option`，并核验返回的同一选择项和目标值。实时更新若显示模型漂移，本轮终止。`kimi-code` 还须在发送提示词前确认 `default` 权限模式，模式不符或后续漂移均会阻止轮次继续。[模型与模式核验](../../internal/driver/acp/model.go) · [提示词准入](../../internal/driver/acp/turn.go)

通用 ACP 的会话规则入口是 `systemPrompt`，使用 `mode: "append"`。Driver 同时核验 Agent 的能力声明和启动路径的系统级投递能力。续接如需替换或清除已有规则，还须核验相应路径。缺少所需证据时以 `rules_error` 在 `session/prompt` 前结束，已提交的非空规则摘要保持 `driver_input/prepared`。[规则投递](../../internal/driver/acp/rules.go) · [回执校验](../../internal/core/tree_rules.go)

`kimi-code@2.9.1` 固定拒绝非空 StarsCode 规则。空规则新建时记录 `driver_input/empty`，续接须证明同一实例和工作区中的会话自建立以来都使用空规则。Core 从已提交的 `acp_profile` 和规则摘要恢复此证明，支持跨 Core 重启续接。[具名实例能力](../../internal/platform/agentenv/acp.go) · [续接核验](../../internal/core/turn.go) · [冷重放规则](database.md#v2-树事件日志)

#### ACP 原生审批

Driver 核对 `session/request_permission` 的会话、当前 `session/prompt` 与工具调用证据，再把可归属的请求提交给 M2.6 账本。选项须有唯一的 `allow_once` 和唯一的 `reject_once`。宿主 `allow` 或 `deny` 只映射到相应的单次选项，持久授权选项永不选用。审批等待期间调用让槽并暂停自身的 `max_duration`，重获槽且复核后才回包。宿主取消仍在执行的提示词时尝试发送 `session/cancel`。在传输可写且仍有收尾时间时，对待项用原 JSON-RPC ID 回包，`result.outcome` 为 `{"outcome":"cancelled"}`。[权限请求与选项](../../internal/driver/acp/permission.go) · [归属和应答](../../internal/driver/acp/approval.go) · [取消回包](../../internal/driver/acp/turn.go) · [Core 人工交互](#core-人工交互)

StarsCode 对 Kimi Code 实际发出的、能核验归属的权限请求逐项人工确认。`kimi-code@2.9.1` 沿用官方 `default` 策略，部分只读 Shell、满足条件的 POSIX Git 工作区内 `Write` 和 `Edit` 以及内建 `Agent` 工具可能由官方直接放行。StarsCode 无额外的操作系统级沙箱，也不强制拦截官方直接放行的操作。[权限模式](../../internal/driver/acp/model.go) · [ACP 工具边界](tools.md#acp-工具与审批)

### Core 任务树准入

Core 在树锁内核验活动运行租约和父节点当次调用，校验归属、深度、节点数、权限和预算，再提交一条 `task.admitted`。直接父节点须处于 `running`，更上层的祖先可以处于 `waiting`。确认提交后才发布节点和推进 IPC 游标。根深度为 0，子深度为父深度加 1，父边在首次准入时固定。`max_tree_nodes` 按整棵树跨轮的不同节点计数，包含根节点。同一节点的活动调用独占准入，释放后原父节点可用新的准入序号续接，节点数保持原值。[子节点准入](../../internal/core/tree_tasks.go)

Native、Codex 和 Claude 父节点共用宿主任务参数。新子节点的 `model` 按第一个 `/` 切分，Core 按前缀对应的 Provider 声明选择 Driver。HTTP 实例由 Native 解析，Codex 和 Claude 实例收到其余的模型名，如 `work/vendor/model` 将 `vendor/model` 交给官方实例 `work`。指向 ACP 实例的子节点选择返回 `permission_unsupported`。省略 `model` 时，按 `web` 角色覆盖、`models.subagent`、父模型的顺序选择。续接沿用已绑定的模型和角色。[子节点模型选择](../../internal/core/tree_tasks.go) · [工具参数](tools.md)

父节点须具有 `Task` 权限，子节点的权限沿父链收窄，续接时还受首次获准权限约束。有 `Task` 权限的只读父节点可派生只读 Native 子节点。节点达到 `max_depth` 时清除 `Task` 位，`max_depth=0` 时根也适用。有效权限含 `Task` 且已绑定宿主派发回调的 Native、Codex 和 Claude 节点均可继续委派。[根轮选择](../../internal/core/selection.go) · [子节点准入](../../internal/core/tree_tasks.go)

步数、有效耗时和绝对截止沿祖先链收紧。Core 以祖先上限、准入时采样的实际余量及节点自身已记录的上限共同限制本次预算，显式请求可进一步收窄。Native 推理或自动压缩每次领步时，原子核验并扣减当前节点及祖先链上的有限步数。等待子批次计入有效耗时，人工等待按调用暂停计时。[预算校验](../../internal/core/tree_budget.go) · [Native 计量](../../internal/agent/budget.go)

### Core 执行槽调度

同一 Core 代次内，新根、获准子任务和恢复运行的父任务共享一个 FIFO 就绪队列，执行槽数量由 `chat.task.max_concurrency` 决定。Native 的普通 `task` 形成单项批次，连续的 `independent=true` 调用组成一批。Codex 和 Claude 的宿主任务始终按到达顺序逐条作为单项派发，包括 `independent=true` 的请求。

父任务持槽完成本批准入和拒绝。有子项获准时，Core 在一次调度决定中登记父任务等待的批次、归还父槽并将获准子项送入就绪队列。最后一个子项结算后，仍有效的父任务进入队尾，重新获槽且确认 `running` 后才能交付结果、继续推理或执行后续工具。等待期间树保留运行租约，父调用保持后端会话打开。单槽下，`Native → Codex → Native`、`Native → Claude → Codex` 和 `Native → Claude → Native` 均可由根和子节点逐级让槽，孙节点结算后逐级唤醒并返回。[执行槽与取消](../../internal/core/scheduler.go) · [批次派发与唤醒](../../internal/core/scheduler_turn.go)

### Core 人工交互

启用人工交互时，Core 为每次根或已准入的子调用绑定同步 `Approve` 和 `Ask` 回调。账本统一记录 `approval` 和 `question`。Codex 与 Claude 原生审批和提问、ACP 权限审批、Native `ask_user` 均可由 IPC 1.4 及以上且协商 `human_interactions` 的客户端查询和应答。Core TUI 在 `F6` 面板中呈现待项，可用 `←` / `→` 切卡。审批所需效果位必须在该次调用经祖先、模式、Driver 和 worktree 限制后的有效权限内。树账本记录归属和状态元数据，审批摘要、题面、选项与答案经内存中的交互详情或应答通道传递。[交互入口](../../internal/core/interaction.go) · [IPC 人工交互](#本机-ipc-线协议)

Core 从已提交父边及调用序号生成从根到发起任务的完整 `lineage`。每项为 `(task_id, admission_seq)`，其中序号以十进制字符串编码。根使用 `run.started` 的序号，子任务使用当次 `task.admitted` 的序号。混合树中的孙节点发起 Native `ask_user` 或官方审批与提问时，客户端得到根、子、孙三段 `lineage`。交互 ID 是 `interaction.requested` 提交序号的十进制字符串，在同一棵树跨轮唯一。[归属校验](../../internal/core/tree_interaction.go)

确认 `interaction.requested` 后，Core 将持槽调用投影为人工 `waiting`，登记待项并让槽。等待期间保留调用及其租约。同代客户端可按 `(tree_id, task_id, kind, id)` 应答，Core 在树锁下对待项执行单次比较并交换（CAS）。确认 `interaction.answered` 时移除占位，将仍有效的原调用送入 FIFO 队尾。应答回执可在原调用重新获槽前返回。原调用获槽、确认 `task.state(running)` 且通过取消与截止检查后，才从其回调收到应答。归属不符或已消费时返回 `interaction_not_pending`。[请求与消费](../../internal/core/interaction.go)

从请求确认并让槽到重新获槽，只暂停发起调用的 `max_duration` 计时，包含应答后在 FIFO 中排队的时间。Native 以完整 `driver.ParentRef` 定位根时钟或当次子调用配额。对无 Driver 计量的调用，Core 用相同的余量口径采样和判断到期。仍在运行的兄弟及等待子批次的祖先继续计时，祖先到期可级联取消。`timeout_ms` 固化的 `budget.deadline`、继承的祖先截止及工具绝对截止继续按墙钟推进。[按调用计量](../../internal/agent/budget.go) · [Core 调度时钟](../../internal/core/scheduler.go)

Codex、Claude 和 ACP 调用让槽时，其受管进程继续运行。原生审批回包要等到用户应答、调用重新获槽且复核通过后才交付。Codex 同轮已经并发派发的其他免审批工具可以继续运行。[Codex 原生审批与提问](#codex-原生审批与提问) · [Claude 原生审批与提问](#claude-原生审批与提问) · [ACP 原生审批](#acp-原生审批)

### Core 同级 worktree

独立 worktree 准入要求父调用的实际工作区是 Git 顶层。Core 检查目录自身的 `.git`、Git 报告的顶层和 common-dir，以及已有 linked worktree 的反向登记，再固定 `HEAD^{commit}` 的完整 OID。相互嵌套的独立仓库各用自己的 Git 管理目录，Core 只更新已核验的目标仓登记。子任务获槽后，Core 按固定 OID 执行 `git worktree add --detach`，源仓后续移动 HEAD 或修改工作区均不改变检出基线。宿主 Git 使用固定工作目录、明确的参数和最小进程环境，屏蔽继承的 Git 定位变量和凭据，禁用系统及全局配置、hooks 和网络补取，拒绝需要外部检出过滤器的提交。[仓库核验与 Git 环境](../../internal/core/worktree_git.go) · [基线与分配](../../internal/core/worktree.go)

分配目录是 `<config>/platform/v2/worktrees/` 的直接子目录，名称 `<tree_id>-<task_id>` 由宿主生成。根目录按需创建，须位于 Git 工作树、Git 管理目录、系统桌面和临时目录之外。已有 worktree 的节点及共享该目录的后代再申请独立目录时，Core 返回 `worktree_nested_forbidden`。从受管目录、子目录或其路径别名另开树申请时也会被拒绝，切换配置目录后仍可用真实路径、目录身份和 Git 双向登记识别受管检出。[目录和归属核验](../../internal/core/worktree_paths.go) · [子节点准入](../../internal/core/tree_tasks.go)

Core 核验检出 OID、工作区与 Git 登记身份并确认 `worktree.allocated` 提交后，才将目录交给 Native。子会话、文件工具、项目规则和技能使用该目录，共享后代沿用目录和权限上限。已确认的目录跨任务完成、失败、取消、空闲退出和 Core 重启保留。按原父节点续接时，Core 核验目录、目标仓及登记。目录可有未提交的改动，detached HEAD 可停留在固定基线或指向其后代提交。绑定失效时在启动子任务前报错。保存成果后，可从目标仓用 `git worktree remove` 显式清理。[分配与续接](../../internal/core/worktree.go) · [Native 子会话](../../internal/agent/feature_task.go)

Codex 和 Claude 父节点可派发隔离的 Native 子节点。Core 按需取得工作区 Engine，将 Native 子会话绑定到宿主父 `task_id` 和实际工作区。选择官方 Driver 的子节点申请独立 worktree 或继承隔离目录时，Core 在准入阶段返回 `permission_unsupported`。[隔离准入](../../internal/core/tree_tasks.go) · [Native 后端装配](../../internal/core/task_backends.go)

Core 通过 `StartTrackedWithCleanup` 启动全部自有 Git 命令，包括探查、核验和检出。检出进程启动后，根退出或工作取消即触发整树强停。Core 确认整树退出并取得 Git 根进程的等待结果后，才继续交付或定点回滚本次分配的目录及 Git 登记。提交结果不明时先用 `ConfirmEvent` 核实。取消、到期或关停时，进程回收、回滚和日志确认共用首次有效触发起 3 秒的截止 `D`。写者退出无法确认、回滚失败或提交归属无法确认时，Core 封住受影响的执行入口，报告目录键及未决状态，保留可能已交付的成果。[Git 进程回收](../../internal/core/worktree_git.go) · [日志确认与回滚](../../internal/core/worktree.go)

## 本机 IPC 线协议

每帧以 4 字节大端整数记录载荷长度，随后是 1 字节至 1 MiB 的 UTF-8 JSON 对象。`kind` 区分握手、请求、回执、快照和事件。固定字段区分大小写，事件 `payload` 保留原始 JSON 值。所有树游标在线上使用十进制字符串。[帧编解码](../../internal/localipc/frame.go)

首帧 `hello` 按连接协商版本和双方支持的能力，`hello_ack` 返回协商结果及实例 ID。当前 Core 版本为 1.7，可向后协商 1.0–1.6。握手及每次写帧限 5 秒，握手后读帧从首字节开始计时，空闲连接可以继续等待。[连接状态机](../../internal/localipc/protocol.go)

| 客户端 | IPC 版本 | 必需能力 | 可选能力 |
| --- | --- | --- | --- |
| Core TUI（含临时 TUI） | 1.7 | `tree`、`root_view` | `latest_root`、`list_roots`、`turn_selection`、`human_interactions`、`turn_handoff`、`root_history` |
| `run`、`attach`、`cancel` 及临时 CLI | 1.6 | `tree`、`turn_selection`、`turn_rules`、`human_interactions`、`latest_root` | — |

`hello` 提交必需和可选能力的并集。主版本不符时返回 `version_mismatch`，次版本过低或缺少任一必需能力时返回 `unsupported_command`，握手失败后不发业务帧。缺少可选能力时，TUI 仍可观察根树和发送不带显式选择的轮次。缺少 `root_history` 时保留节选与实时订阅。其他可选操作缺少所需能力时在发帧前提示 `unsupported_command`。[TUI 握手](../../cmd/starscode/tui.go) · [CLI 握手](../../cmd/starscode/turn_ipc.go) · [握手校验](../../internal/coreclient/client.go)

TUI 的 `--continue` 使用 `latest_root`，会话列表使用 `list_roots`，显式模型和模式使用 `turn_selection`，待项详情和应答使用 `human_interactions`。准备交接与带确认的提交要求 `turn_selection` 和 `turn_handoff`，`F7` 查询当轮交接详情只要求 `turn_handoff`。订阅和写回执恢复都只重拨已有端点，沿用原握手要求并以新 `hello_ack` 更新能力。写回执仅在同一实例以相同的请求 ID 和参数重取一次。[Core 连接](../../cmd/starscode/core_connection.go) · [交接面板](../../internal/tui/core_handoff.go)

`start_turn` 可带五个可选字符串 `driver`、`provider`、`model`、`mode` 和 `role`。客户端在写帧前、服务端在登记写请求前检查该连接是否协商到至少 1.1 且包含 `turn_selection`。未经协商使用任一新字段会返回 `unsupported_command`，显式填写默认值也适用。1.0 请求格式仍可用，新字段参与类型化参数摘要。[写请求参数](../../internal/localipc/request.go)

版本至少为 1.3 且协商 `turn_deadline` 时，`start_turn` 可带整数 `timeout_ms`（1–86400000 毫秒）。Core 首次受理根轮时在提交 `run.started` 前取时，将绝对截止写入 `budget.deadline`。根排队、等待子任务和人工交互均计入墙钟。省略该字段时使用既有预算。客户端在写帧前、服务端在登记写请求前核验协商结果，缺少该能力时返回 `unsupported_command`。原始毫秒值参与幂等签名，计时从首次受理起算。[能力协商](../../internal/localipc/protocol.go) · [写请求和签名](../../internal/localipc/request.go) · [根轮截止](../../internal/core/turn.go)

请求携带实例 ID 和请求 ID。请求 ID 使用 `[A-Za-z0-9_.:-]` 中的 1 至 64 个字符。启动轮次、取消和应答按 `(instance_id, request_id)` 保留写回执。同代以相同方法和类型化参数重试可取回原回执，复用请求 ID 并改动方法或参数会返回 `request_id_conflict`。使用旧的实例 ID 会返回 `instance_changed`。每代留存最多 4096 个写请求 ID，单份留存回执最多 1 KiB（含帧长度头）。连接协商至少 1.2 与 `turn_rules` 后，`start_turn` 的 `rules_error` 回执带有诊断 `detail`，必要时按 UTF-8 字符边界截短，使完整帧符合此上限。[请求分发与回执](../../internal/localipc/request.go) · [连接请求处理](../../internal/localipc/protocol.go)

协商至少 1.2 与 `turn_rules` 后，可调用同名只读方法查询已提交日志，包括冷树。请求带 `tree_id`、`run_id` 和 `after_seq`。每页返回下一条根或子任务调用的起始记录，含 `task_id`、`start_seq`、起始摘要 `rules`（如有记录）和截至本次查询所见树头的投递 `state`。`after_seq` 从 `"0"` 开始，后续用返回的 `start_seq` 续查，两者均为十进制字符串。相同 `task_id` 的多次调用可用 `start_seq` 区分。`[]` 表示已读完，未协商该能力时查询返回 `unsupported_command`。[查询格式](../../internal/localipc/rules.go) · [规则状态投影](../../internal/core/tree_rules.go)

树快照在 `pending` 中给出 `{kind, id, task_id}` 占位。同代任一协商至少 1.4 与 `human_interactions` 的连接都可凭占位查询和应答，发起端断连后也可接管。

| 方法 | 参数 | 成功返回 |
| --- | --- | --- |
| `get_interaction` | `tree_id`、`task_id`、`kind`、`id` | 只读结果 `{interaction: {...}}`，包含 `run_id`、完整 `lineage` 和审批或问答详情 |
| `answer_approval` | `tree_id`、`task_id`、`approval_id`、`decision`（`allow` 或 `deny`） | `{}` |
| `answer_question` | `tree_id`、`task_id`、`question_id`、`answer` | `{}` |

1.0–1.3 及未协商该能力的连接可启动、取消、查询、续订及解码占位。对这三个方法，客户端在发帧前、服务端在访问宿主或登记写回执前返回 `unsupported_command`。[交互消息](../../internal/localipc/interaction.go) · [能力门控](../../internal/localipc/protocol.go)

宿主提交树事件后提供同树、同序号的投影。订阅回执给出树头，之后按游标补发历史或发送该树头的快照，再发送连续的实时事件。每树保留最多 64 帧、4 MiB 历史，按最长合法订阅 ID 对应的完整帧计费。每连接实时队列最多 32 帧、2 MiB，另外可等待或排队发送最多 32 份控制回执。队列溢出只关闭该连接。接收端按最后完整应用的序号续订，退订回执发出后该订阅结束。[树发布与订阅](../../internal/localipc/subscription.go)

TUI 用 `root_view` 打开已提交的根轮首屏，从 `head_seq` 订阅后续事件。CLI 用 `turn_rules` 查根轮的起始序号，从该序号订阅，并按 `run_id` 过滤事件。`attach` 先查指定轮次的 `status`，以装载冷树并识别已经结束的轮次。快照缺少轮次 ID，CLI 收到后再次查询目标轮的状态。确认仍活动时才展示文本快照，已结束时报告终态。CLI 用 `get_interaction` 核对待项详情的轮次归属，只展示匹配的待项。[TUI 首屏查询](../../internal/tui/core_commands.go) · [CLI 事件跟随](../../cmd/starscode/turn_stream.go)

### 最近根查询

协商 IPC 1.6 和 `latest_root` 后，可发送同名只读请求。`params` 只含 `workspace`，须为现有目录的绝对路径。空路径、相对路径、缺失目录或普通文件返回 `invalid_workspace`，字段格式错误返回 `protocol_error`。能力由双方声明，未协商时客户端在写帧前、服务端在解析查询参数前返回 `unsupported_command`。旧实例请求返回 `instance_changed`，Core 关停时查询返回 `core_closing`。[查询协议](../../internal/localipc/request.go) · [能力门控](../../internal/localipc/protocol.go)

结果 `{"root_id":"<ID>"}` 中的 ID 是 32 位小写十六进制 v2 树 ID。干净的无匹配返回 `{"root_id":""}`。找到健康匹配且有无法排除的坏树时，结果带 `"partial":true` 和非空 `root_id`。存在无法排除的坏树且没有健康匹配时返回 `storage_error`。每次查询都读取当次所见的提交边界，相同请求 ID 可以重查且无需写回执。[根查询实现](../../internal/core/latest_root.go) · [树日志查询](database.md#最近树查询)

### 工作区根列表查询

`list_roots` 要求至少 IPC 1.7 且双方声明同名能力，与 `root_view` 独立协商。`params` 仅含字符串 `workspace`，须为现有目录的绝对路径。缺少能力时客户端在写帧前、服务端在解参数前返回 `unsupported_command`，旧实例优先返回 `instance_changed`。未知、重复、缺失或错型字段返回 `protocol_error`，非法目录返回 `invalid_workspace`。[能力门控](../../internal/localipc/protocol.go) · [查询格式](../../internal/localipc/list_roots.go)

成功结果包含 `roots`、`truncated` 和 `partial`。每项只含 32 位小写十六进制 `root_id` 与 UTC RFC3339Nano `updated_at`，按末条已提交事件时间降序排列，同刻按 ID 升序。第 51 个健康匹配使 `truncated` 为 `true`，恰好 50 个时为 `false`。有健康匹配且存在无法排除的坏树时，`partial` 为 `true`，可与 `truncated` 同时出现。无健康匹配但存在无法排除的坏树时返回 `storage_error`。干净的空结果为 `{"roots":[],"truncated":false,"partial":false}`。[树日志查询](database.md#最近树查询)

相同请求 ID 可重新读取当前提交边界，查询不占用写回执。返回结果最多含 50 个唯一 ID，最长 64 字节请求 ID 对应的整帧仍小于 1 MiB。宿主结果非法时返回 `invalid_result`，Core 关停时返回 `core_closing`。[Core 列表查询](../../internal/core/list_roots.go) · [帧编解码](../../internal/localipc/frame.go)

### 根线程首屏查询

`root_view` 要求至少 IPC 1.7 且双方声明同名能力。`params` 仅含现有绝对目录 `workspace` 和 32 位小写十六进制 `tree_id`。缺少所需能力时，客户端在写帧前、服务端在解析查询参数前返回 `unsupported_command`。旧实例 ID 优先返回 `instance_changed`。畸形字段返回 `protocol_error`，非法目录返回 `invalid_workspace`。[能力门控](../../internal/localipc/protocol.go) · [查询格式](../../internal/localipc/root_view.go)

成功响应的 `value` 只有 `root_view`。该对象中的字段来自同一个已提交树头。

| 字段 | 值 |
| --- | --- |
| `tree_id`、`run_id` | 32 位小写十六进制 ID。轮次取当前已提交的活动轮，空闲时取最近已提交轮。 |
| `start_seq`、`head_seq` | 根轮起始序号和当前树头，均为规范十进制字符串，且满足 `1 ≤ start_seq ≤ head_seq`。 |
| `state` | `running`、`completed`、`failed` 或 `cancelled`。根排队和等待人工应答仍属于 `running`。 |
| `selection` | 当前生效的 `driver`、`provider`、`model`、`role`、`requested_mode`、`effective_mode`、`effective_permission` 和原始 `backend_ref`。 |
| `handoff_state` | 交接轮的 `pending`、`applied` 或 `unconfirmed`。普通轮省略。只有提交 `handoff.applied` 后，根绑定才切换到目标。 |
| `tree_state`、`pending` | 按投影原序返回至多 256 个节点，每节点至多一个审批或提问占位。空数组编码为 `[]`。节点含 `task_id`、`parent_task_id` 和 `state`，根的父 ID 为空字符串。待项含 `kind`、`id` 和 `task_id`。 |
| `root_reply` | `{text, truncated}`，取根任务的可见正文前缀，最多 8192 UTF-8 字节并保留完整字符。无正文时为 `{"text":"","truncated":false}`。 |

查询缺树、非根记录或目录身份失配均返回无详情的 `not_found`。缺少已记录绑定的过渡树返回 `unsupported_session`。已提交的活动轮缺少本代匹配租约时返回 `run_unresolved`，包括 Core 换代后仍无终态的旧轮。日志、提交标记或目录确认失败以及已封树返回 `storage_error`。关停返回 `core_closing`。[Core 首屏查询](../../internal/core/root_view.go) · [冷树确认](database.md#首屏回放与确认)

首屏查询确认冷树并建立订阅头，客户端可直接调用 `subscribe` 并令 `after_seq=head_seq`，从下一条事件开始接收。游标超出 64 帧或 4 MiB 的历史窗口后，订阅返回快照，客户端可再次查询 `root_view` 以关联轮次与绑定。查询可复用请求 ID 读取新提交，且无需写回执。服务端在编码中计入 JSON 转义，最终结果载荷最多 1 MiB。宿主结果非法返回 `invalid_result`，超出载荷上限返回 `receipt_too_large`。[发布与订阅](../../internal/localipc/subscription.go) · [结果帧](../../internal/localipc/frame.go)

### 根线程历史查询

持久和临时 Core 均提供 IPC 1.7 独立可选能力 `root_history`。客户端在写帧前、服务端在解析专属参数前核对双方能力。缺少能力返回 `unsupported_command`，旧实例优先返回 `instance_changed`。查询可复用请求 ID，且无需登记写回执。[能力门控](../../internal/localipc/protocol.go) · [类型化查询](../../internal/coreclient/commands.go)

`params` 必含现有绝对目录 `workspace`、`tree_id` 和固定树头 `head_seq`。可选 `run_id` 限制为单轮。ID 使用 32 位小写十六进制。所有序号使用无前导零的十进制字符串。未知、重复、缺失必填字段和同时传入 `before_seq`、`after_seq` 均返回 `protocol_error`。[查询格式](../../internal/localipc/root_history.go)

默认从 `head_seq` 本条向旧读取，`before_seq` 取严格较旧的事件，`after_seq` 取严格较新的事件。可用 `after_seq="0"` 从最早事件开始。方向游标取 0 至 `head_seq`，每页只覆盖固定树头内、所选轮次中的最多 64 条物理事件。Core 先确认根的工作区归属。缺树、非根、工作区失配和固定树头内未知轮次返回无详情的 `not_found`。缺少已记录绑定的过渡树返回 `unsupported_session`，旧实例遗留且无终态的活动轮返回 `run_unresolved`。非法目录返回 `invalid_workspace`，归属核对后的越界返回 `invalid_cursor`，日志或确认失败返回 `storage_error`。[Core 查询](../../internal/core/root_history.go) · [存储与寻址](database.md#根历史寻址)

成功结果的 `value` 仅含 `root_history`，带回 `tree_id`、`head_seq`、查询指定的 `run_id`（如有）、升序 `records` 和 `has_more`。两条续页游标 `next_before_seq`、`next_after_seq` 分别取本页实际覆盖的最小和最大物理序号。若这一段全是内部或子任务记录，`records` 为 `[]`，仍返回游标。`has_more` 表示请求方向仍有物理事件。到达空端点时返回 `records: []`、`has_more: false`，并省略两条游标。Core 从离游标最近的一端加入连续记录，首条放不下的事件留待下一页。按最长 64 字节请求 ID、实际游标和 JSON 转义计量，含 4 字节头的整帧最多 1 MiB。[结果格式](../../internal/localipc/root_history.go) · [分页预算](../../internal/core/root_history.go)

记录含 `seq`、UTC RFC3339Nano `at`、`run_id` 和 `type`。投影 `run.started`、带终态 `state` 的 `run.finished`，以及根任务 `delta`、`thinking`、`assistant_end`、`tool_start`、`tool_progress` 和 `tool_end` 的展示字段。工具名 `tool` 取自本条已提交事件，缺名时省略。`ask_user` 工具记录投影类型与工具名，问答详情由人工交互 IPC 按其生命周期提供。用户原始提问不在 `run.started` 的持久记录中。[历史投影](../../internal/core/root_history.go) · [人工交互账本](database.md#人工交互账本)

#### TUI 历史窗口与流式绘制

TUI 以 `root_view` 返回的 `head_seq` 为历史树头，从该序号发起订阅，随后异步读取截至该树头的首个历史页。最多 8 KiB 的 `root_reply` 先占位，历史页返回后原位替换。实时流按树序号应用 `seq > head_seq` 的事件，与历史页接合。缺少 `root_history` 或首读失败时保留节选、截断提示和实时订阅。历史页只更新展示，订阅进度 `LastApplied`、根绑定和待项沿用各自的更新路径。[订阅接合](../../internal/tui/core_stream.go) · [历史请求与应用](../../internal/tui/core_history.go)

默认跨轮分页，显式指定旧轮时用 `run_id` 限定。向上滚到顶部时，`PgUp` 用 `before_seq` 加载旧页。向下滚到底部时，`PgDn` 用 `after_seq` 重取已淘汰的新页。窗口最多驻留 3 页、另有最多 1 页在途。窗口已满时从插入方向的另一端淘汰，同步释放该页原始记录与渲染行。回包以当时首个可见内容的树、轮次、源序号和块内位置为滚动锚点，保留输出块的折叠态。视图原先贴底时才随新输出滚底，停在旧页时只保留有界的实时尾部和最新序号。[历史分页](../../internal/tui/core_history.go) · [视口锚点](../../internal/tui/core_viewport.go)

历史回包须匹配 Core 实例、视图代次、树、轮次、固定树头、请求号和方向游标。切换树、`/new`、Core 换代或重新确定树头都会使旧请求失效。读取失败时保留当前页、锚点和可重试游标。[历史请求与应用](../../internal/tui/core_history.go)

实时正文和思考追加到活动缓冲，每个视图代次最多有一个待执行的 50 ms 绘制计时器。普通绘制只处理新增字节、受影响的尾行和可见区域，复用已定稿的 Markdown 渲染缓存。`assistant_end` 将当前回复段定稿为 Markdown，终态或中断收束余段。终端改宽、折叠和插页按影响范围更新缓存。[增量绘制](../../internal/tui/core_output_stream.go) · [输出块定稿](../../internal/tui/core_output.go) · [TUI 使用说明](usage.md#历史与实时输出)

### 轮次交接请求

以下交接接口须协商 IPC 1.5 和 `turn_handoff`。`prepare_handoff` 与携带交接确认的 `start_turn` 还须协商 `turn_selection`。缺少所需能力时返回 `unsupported_command`。[能力门控](../../internal/localipc/protocol.go)

| 方法 | 参数 | 成功返回 |
| --- | --- | --- |
| `prepare_handoff` | `workspace`、`tree_id`、目标 `driver` 和完整 `model`，可选 `provider`、`mode` 和 `body` | 只读结果含 `body`、`source`、`target`、`base_seq`、`bytes`、`sha256` 和 `confirmation_sha256` |
| `start_turn` | `workspace`、`input`、作为 `session_id` 的原树 ID、目标 `driver` 和 `model`、按准备时选择填写的可选 `provider` 和 `mode`，以及 `handoff` 对象 | `run.started` 提交后的 `tree_id` 和 `run_id` |
| `get_turn_handoff` | `tree_id`、`run_id` | `{handoff: {...}}` 含交接元数据、`state` 和 `effective_binding`。已知普通轮返回 `{handoff: null}` |

省略 `prepare_handoff.body` 时，Core 用上一轮终态、模型和根节点可见回复的至多 4 KiB 摘录生成草稿。用户编辑后应带新 `body` 再次准备。正文须为非空白 UTF-8，最多 8 KiB。确认时在 `start_turn.handoff` 传 `confirmed: true` 及准备结果中的 `base_seq`、`body` 和 `confirmation_sha256`。IPC 的 `base_seq` 与绑定的 `seq` 使用十进制字符串。[消息格式](../../internal/localipc/handoff.go) · [草稿与正文校验](../../internal/core/handoff.go) · [字节上限](../../internal/driver/handoff.go)

`confirmation_sha256` 将正文长度与 SHA-256 绑定到本代 Core、工作区身份、树 ID、确认时树头 `base_seq`、源绑定和解析后的目标选择。Core 在获租约后复核，换代或树头推进后须重新准备，修改正文或目标选择也须重新确认。一次成功提交 `run.started` 就会推进树头。同代以同一请求 ID 和相同载荷重试时，幂等回执仍返回原运行 ID。[确认摘要](../../internal/core/handoff.go) · [启动复核](../../internal/core/turn.go) · [幂等回执](../../internal/localipc/request.go)

`get_turn_handoff` 按该次运行的提交记录返回状态。回执未提交且轮次未结算时为 `pending`，已提交回执为 `applied`，已结算且无回执为 `unconfirmed`。`effective_binding` 给出该次尝试生效的绑定与序号，`applied` 取目标，其余取源。冷树查询也由已提交的树日志恢复该结果。[状态查询](../../internal/core/handoff.go) · [交接记录](database.md#轮次交接记录)

## Windows 本机 IPC 端点

端点按当前进程主令牌的用户 SID 与配置目录确定。与 Unix 端点约定一致，Windows `Resolve` 要求配置目录已存在且为真实目录，解析全程只读、零落盘。仅字面 `\\?\` 路径跳过 `GetFullPathNameW` 规范化。入口拒绝非文件系统设备路径、`pipe`、`mailslot` 和 `IPC$` 共享以及 NTFS 命名数据流。以 `OPEN_EXISTING` 只读打开目录，内核跟随重解析点与 junction。最终路径优先按 `VOLUME_NAME_GUID` 获取，卷根为 `\\?\Volume{小写带连字符的GUID}\`。SMB 共享无卷 GUID，只有收到 `ERROR_PATH_NOT_FOUND` 才回退到 `VOLUME_NAME_DOS`，并要求结果为扩展 UNC 路径，规范根为 `\\SERVER\SHARE\`。路径以 `\` 分隔，仅卷根保留尾分隔符。

各路径段按父目录的 `FileCaseSensitiveInfo` 处理。区分大小写的目录保留子项原名，其余路径段及 UNC 根使用 Win32 `LCMapStringEx(LOCALE_NAME_INVARIANT, LCMAP_UPPERCASE)` 转大写，并保留原有 Unicode 表示。SID 文本 `U` 由 `ConvertSidToStringSidW` 取得，摘要键 `K = lowercase_hex(SHA-256(UTF8(U) || 0x00 || UTF8(规范路径)))` 保留完整的 64 个十六进制字符。管道名为 `\\.\pipe\starscode-core-v1-<K>`。[端点身份与路径](../../internal/localipc/endpoint/identity_windows.go)

固定向量的 SID 为 `S-1-5-21-1-2-3-1001`，规范路径为 `\\?\Volume{11111111-2222-3333-4444-555555555555}\STARSCODE\CONFIG`，对应的 `K` 为 `20bb61b1e61f8163e6820e9743ad94dd1617d24f9f8293e67ed7d3915e22eb04`。

Windows 首个管道实例决定独占监听权。监听器先创建并登记后继实例，再交付或关闭旧句柄。每个实例拒绝远程接入，DACL 仅允许当前用户，强制标签按当前完整性级别禁止向上写入。客户端打开后在同一句柄上核对所有者和 DACL。双方在交换协议数据前分别核对对端进程主令牌的用户 SID、完整性和提升状态。身份校验范围为本地账户和令牌属性，同一 SID、完整性和提升状态下的程序可具有相同身份。[命名管道](../../internal/localipc/endpoint/pipe_windows.go)

`DialOrLaunch` 仅在端点缺席时协调启动，同一进程内的同键调用共享一次启动尝试及 10 秒预算。就绪后每个调用独立建立连接。连接支持独立的读写截止时间，取消等待以 Windows 返回的实际 I/O 结果为准。[启动协调](../../internal/localipc/endpoint/launch.go) · [连接与截止时间](../../internal/localipc/endpoint/conn_windows.go)

## Linux 与 macOS 本机 IPC 端点

端点按有效 UID 与已存在的规范化配置目录确定。Linux 保留路径字节，macOS 通过打开的目录描述符获取磁盘拼写并核对目录身份。Linux 的运行目录固定为 `/tmp/starscode-<euid>`，macOS 为 `/private/tmp/starscode-<euid>`。两者均独立于 `TMPDIR` 和 `XDG_RUNTIME_DIR`。键由十进制有效 UID、一个 NUL 分隔符及规范路径组成的字节串计算 SHA-256，`Endpoint.Key()` 保留完整的 64 个小写十六进制字符。目录中的 `core-v1-<h>.sock`、`core-v1-<h>.lock` 和 `core-v1-<h>.new` 使用键的前 32 个字符。[Unix 端点](../../internal/localipc/endpoint/endpoint_unix.go)

`Resolve` 和 `Dial` 只读，运行目录须位于配置目录树之外。监听端验证系统临时目录及其祖先，再以目录描述符操作归当前有效 UID 所有的 `0700` 运行目录。它独占锁定同主、单硬链接的 `0600` 锁文件，持锁探测已存在的同主套接字。连接被拒且目录项身份一致时才清理孤儿。监听端在 `.new` 绑定并校验 `0600`，随后原子重命名为 `.sock`。关闭时持锁核对具名锁和套接字的身份，只移除自己发布的目录项。锁文件跨关闭和崩溃保留。[监听与回收](../../internal/localipc/endpoint/endpoint_unix.go)

Linux 使用 `SO_PEERCRED` 核对对端有效 UID，macOS 使用 `LOCAL_PEERCRED` 并验证凭据版本。双方在协议握手前完成核验，成功后交付支持读写截止时间的原生 Unix 连接。单条连接核验失败后可继续接收下一条连接。只有已验证目录下的端点缺席，或连接已验证的套接字被拒，才触发 `DialOrLaunch` 的启动流程。[Linux 凭据](../../internal/localipc/endpoint/endpoint_linux.go) · [macOS 凭据](../../internal/localipc/endpoint/endpoint_darwin.go) · [启动协调](../../internal/localipc/endpoint/launch.go)

## 执行流程

[主循环](../../internal/agent/loop.go)取得会话独占锁 → 恢复尾部工具结果 → 保存用户输入 → 构建上下文 → 请求模型并检查终态 → 保存响应。只有响应完整且批次内调用 ID 唯一时才保存并执行工具调用。收到非完整终态或重复调用 ID 时，保存可展示的正文、思考及完成事件携带的用量，丢弃工具调用及原始回传块，再报告错误。终态响应保存成功后才发送 `assistant_end`。

串行工具完成后立即保存，再开始下一个。连续独立 task 并行，运行期间按调用顺序保存已完成的结果。保存失败或取消后停止新派发。取消后，在共享宽限内及时保存已完成的真实结果，即使排在前面的任务还在收尾。等待已派发任务退出后，为确定未派发的项补写 `not_executed`。到达运行树的收尾截止时间或失去租约时立即停止补写。下次取得租约后，缺少记录的尾批调用标为 `outcome_unknown`，会话恢复不会重放外部操作。

Native 根运行取锁前建立共享预算。`chat.max_iterations` 默认为 `0`，省略或设为 `0` 时不限步数。配置正数时，父会话、新建子任务及本轮续接的子任务在每次逻辑模型请求前共同领一步。自动原生压缩、实际请求摘要回退和溢出后的重新推理也分别计步。传输重试只占用时间。等待人工应答到重新获槽的时间从发起调用的有效耗时中扣除。根有效耗时到期主动取消整棵运行树，每次用户提交重新计量。[人工交互计时](#core-人工交互) · [chat 配置](configuration.md#chat)

每次会话运行独立记录最近两倍 `repeat_limit` 个完整保存的工具批次签名。按调用声明顺序比较工具名、规范化参数及结果类别和摘要，结果变化算作进展。忽略调用 ID 和结果中新生成的 `task_id`，参数中的 `task_id` 参与比较。结果截断前识别 Go 错误、shell 非零退出、`task.error` 和 MCP `isError: true`。默认遇到三个相同批次或三对交替批次，即在下次请求前结束运行。子任务检测到重复时通过 `task.error` 返回原因。[重复检测](../../internal/agent/repeat.go)

Native 的 `agent` 模式按 OS 账户权限直接执行，无审批门。`plan` 在工具列表和执行入口都禁用文件修改、shell 和 MCP，仍可保存会话、生成摘要和使用启用的网页工具。具体工具与执行边界见[工具表](tools.md)和 [SECURITY.md](../../SECURITY.md)。

Engine 在各轮重建的工具注册表之间共享一份文件证明缓存。键由会话 ID 和精确路径组成，父子、兄弟会话各自取证。已有文件的别名按实际目录项匹配。文件缺失时，按记录时的逐段大小写规则和 Windows 短名识别删除冲突。每个 Engine 最多保留 256 项，按插入顺序淘汰，更新原项保留其顺序。完整读取开始时登记票据，成功到达 EOF 后可记录原始字节 SHA-256。同会话修改同一目录项时作废其在途票据，旧读取仍可返回正文，完成后不再登记证明。Engine 重启后缓存为空，恢复的工具结果仅用于会话上下文。修改工具在进程内持锁核对并在成功发布后更新证明。源码见[文件证明](../../internal/tools/file_versions.go)和[注册表装配](../../internal/agent/features.go)。

`read` 使用固定缓冲逐块扫描，只保留当前页。默认模式同时校验 UTF-8、计算原始字节哈希和统计行数。快页读取到页满即停止，字节游标直接定位。初始大小超过 8 MiB 或默认扫描越过上限时使用快页，已有证明保持原值。返回前按完整序列化 JSON 校验页大小，保留可继续的行号或原始字节位置。源码见[文件读取](../../internal/tools/read.go)。

Native 子会话通过 `task` 执行并复用 Engine。工作目录默认继承自父会话，持久 Core 也可分配独立 worktree。子会话独立保存消息，父会话接收子任务结果。`task_id` 续接保留角色、模型及节点权限上限。Core 通过执行槽调度子任务。调用模型根据目标和修改文件是否重叠判断独立性。内置文件修改串行执行并检查哈希冲突，共享目录中的外部 shell 和编辑器可并行修改文件。[Core 同级 worktree](#core-同级-worktree) · [模型回退规则](configuration.md)

## 上下文与压缩

Native 的普通推理请求以两条 system 消息开头。第一条按顺序包含基础指令与版本、原样插入的非空 `RuleBundle.Text`、有界技能目录。版本、规则、目录和目录额度相同时，第一条消息跨轮逐字节相同。第二条包含 UTC 日期、工作区、模型、模式、已设置的角色和模式限制，具备 `Task` 权限时加入委派提示。

运行开始构造这两条消息，并用于每次工具步骤、压缩重建和超限重试。工具定义按名称排序并每轮估算一次。两条 system 消息之后依次追加旧的原生回放或文本摘要、必要的续接提示，以及按会话内 ID 增量读取的未归档记录。本地 token 估算包含原始协议状态。参阅[提示词与历史](../../internal/agent/prompt.go)和[技能目录额度](skills.md#文件技能)。

Core 中的 Native 根和子任务使用非空规则包时，在首次主推理请求组装完毕、调用 Provider 前确认 `rules.applied` 回执已提交。提交未确认时停止派发。Native 回执表明规则已进入本地请求，Codex 回执表明官方线程已接收注入，Claude 回执表明带本轮规则的初始化已通过核验。[Native 请求组装](../../internal/agent/loop.go) · [Codex 规则投递](#codex-app-server-驱动) · [Claude 规则投递](#claude-code-官方-cli-驱动) · [规则回执](database.md#v2-树事件日志)

Engine 在内存中按 Provider ID、实际模型 ID 和请求种类分别校准主对话、子对话及文本摘要。倍率初始为 1。完整终态提供正的输入用量时，用 `PromptTokens()` 除以本次实际发送的估算量，将结果限制在 1 到 2 后以精确分数替换倍率。`PromptTokens()` 汇总未缓存输入、缓存读取和缓存写入。主对话及子对话的估算包含打包后的消息和工具定义，文本摘要估算最终两条消息。原生压缩的用量只用于上报。见[用量校准](../../internal/agent/context_budget.go)。

已知窗口的消息预算为 `B = max(0, floor(U / k) - T)`，其中 `U` 是扣除输出上限和留白后的可用输入，`k` 是当步校准倍率，`T` 是本轮工具定义估算。预算耗尽时在送出推理请求前报错，恰好等于预算时可发送。见[窗口与输出上限](configuration.md#顶层与-provider)。

上下文打包先按原调用顺序配对工具结果，再截短大段正文。已知窗口超预算时，先按可节省的 token 清理较早工具输出，再从最早的段开始裁剪。可裁剪的段包括合成续接提示及其后残留的旧回复，以及较早的完整用户轮次。裁剪时按被移除内容递减估算量，确定范围后一次整理消息切片。`TrimmedBodies`、`ClearedTools` 和 `DroppedTurns` 分别统计截短正文、清理工具结果和移除实际用户轮次的数量。前导 system 消息、前置原生压缩窗口和最后一轮会保留，打包后仍超限则报错。窗口未知时执行配对和单条截短。正文截断提示按实际省略字符数生成。完整记录仍保存在会话日志中。见[上下文打包](../../internal/contextpack/pack.go)。

构建请求时，无正文和工具调用的历史 assistant 消息仅在当前 provider、协议和实际模型有可用回放块时发送。切换模型后的无效回放和 Anthropic 旧记录中的空文本块都按此规则跳过。

开启自动压缩时，原始消息估算严格超过已知消息预算的 75% 可触发预防性压缩。预防性压缩和溢出后压缩以当步消息预算的三分之一作为尾部目标。窗口未知时，溢出后压缩按未归档记录的估算量取三分之一。尾部至少保留最新的一条消息或整个工具批次，目标为零时也如此。TUI 的 `/compact` 仅提示使用自动压缩。[摘要压缩](../../internal/agent/compact.go) · [压缩配置](configuration.md#chat)

文本请求保留完整的旧摘要，最多生成 2048 tokens，并按 compact 模型自身的校准倍率约束最终系统消息和用户消息的估算量。请求选取能装入预算的最长连续前缀，按完整工具批次归档，并在缺项、游离结果或放不下的批次处停止。固定内容或首个完整单位超限时在发请求前报错。没有可归档的前缀时跳过。完整终态和非空白正文通过校验后，在同一次租约写入中更新摘要与锚点并清除旧回放。锚点指向实际送入摘要的最后一条原始记录。

Responses 模型显式开启 `nativeCompaction` 时优先处理全部未归档记录，并保留同源旧窗口或旧文字摘要。原生请求仅使用历史段。没有有效新记录时跳过。原生成功时用同一次租约写入保存校验后的完整窗口、换模用的文字备份和原始末条记录的锚点。能力不可用、服务错误、坏窗口或必保文字超出备份容量时可回退一次文本摘要。失租、取消、超时、运行预算耗尽或写入失败时结束本次压缩。

预防性压缩的一般失败会提示原因，并用旧状态继续基础打包。失租、运行预算耗尽或本轮取消会结束本轮。服务端报上下文溢出且尚未返回正文或思考时，本轮可尝试一次压缩，锚点推进后才重试推理。每次压缩请求的期限为 90 秒。

## 错误与取消

工具错误作为观察保存，供模型下一轮处理。provider 在未交付任何流事件前可进行有限重试，已输出的部分内容会在中断时保存。`StreamAccumulator` 分别累积正文与思考增量，在完成或中断时读取字符串，使用后不复制累加器。主循环会话读写失败会结束本轮。[流累加器](../../pkg/providerapi/provider.go)

持久 CLI 收到 SIGINT、SIGTERM、连接 EOF 或输出写入失败时关闭连接，活动轮继续由 Core 执行。临时 CLI 在同样的情况下关闭进程内 Core。输出通道失效时，CLI 返回首次写入错误。写请求丢失回执时仅向同一 `instance_id` 重发相同请求 ID 和参数，换代后返回 `run_unresolved`。[CLI 使用说明](usage.md#cli) · [命令回执](../../cmd/starscode/turn_ipc.go)

持久 TUI 收到 `Ctrl+C`、`/quit` 或可捕获的关窗信号时释放客户端与订阅。存在已知活动轮且 stderr 可写时，在恢复终端后输出含完整 ID 的 `starscode attach T R` 和 `starscode cancel T R`。`/new` 和切换会话只离开当前视图。在运行视图中，Esc 先收起面板或补全候选，随后须发起并确认取消才提交 `cancel_run`。[TUI 退出与取消](usage.md#退出与取消) · [退出实现](../../cmd/starscode/tui.go)

Core 的 `cancel_run(tree_id, run_id)` 取消整轮。进程内的 `Core.CancelSubtree(driver.ParentRef)` 按树、轮次、节点和准入序号取消当次子树。取消、到期和 Core 关停会封住对应范围的建项、消费和派发，移除待派项并通知非终态后代。确认 `task.cancel_requested` 后，同一次投影原子关闭该范围的全部人工待项。已消费但尚未交付的应答停止交付，日志保留已确认的消费记录。单支取消或失败时，父任务收到该支的工具错误，健康的兄弟任务继续。取消与自然完成在同一次调用上裁决一次。[级联取消](../../internal/core/scheduler.go) · [取消投影](../../internal/core/tree.go)

取消、预算到期或关停后，收尾使用首次有效触发时刻加 3 秒作为共享截止 `D`。墙钟到期以约定的截止时刻为触发时间。受影响的进程终止、取消标记、结果和终态补写、提交确认及句柄和租约释放共用 `D` 或已有的更早截止。到期仍有执行者或写者时，Core 报告 `deadline_exceeded`，保留正在使用的资源及已确认的提交边界。Core 关停负责并发关闭共享 Engine。单次工具超时约束当次调用，每次提交重新计量。[Core 关停](../../internal/core/core.go)

文件会话的 `io.lock` 等待遵循调用的取消与截止时间。写者在跨进程等锁期间释放 Store 的内部互斥锁，取得 `io.lock` 后在落盘前再次检查上下文、租约与 Store 状态。即使 `io.lock` 仍被占用，会话操作结束时也会释放自己的 `turn.lock`。主循环在持有租约时恢复未归档的尾批结果。[会话存储](database.md)

Engine 关闭先封住新运行和 MCP 连接发布，通知正在运行的任务树，并在缓存锁外并发关闭已缓存的连接。`Engine.CloseBy(D)` 接收绝对截止时间，每个任务树使用自身收尾截止与 `D` 中较早的时间。Engine 确认全部写入者在宽限内退出后才关闭 Store。若截止时仍有写入者，返回收尾超时并保留 Store。并发和重复关闭共享同一次结果。[Engine 生命周期](../../internal/agent/engine.go)

Core TUI 将已提交的事件投影为根输出块、任务树状态和人工待项。`Ctrl+O` 浏览根输出，`F5` 查看多级任务树，`F6` 查看人工待项。运行中的输入作为所属树的下一轮草稿，终态后由用户按 Enter 发送。[TUI 快捷键](usage.md#快捷键与命令) · [流事件投影](../../internal/tui/core_stream.go)
