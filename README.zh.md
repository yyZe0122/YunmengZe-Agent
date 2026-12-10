# StarsCode

用 Go 编写的纯文本终端编程 Agent。通过交互式界面或命令行，理解项目、编辑文件并执行命令。

[English](README.md) · [使用文档](docs/wiki/README.md) · [下载发布包](https://github.com/yyZe0122/StarsCode/releases) · [参与贡献](CONTRIBUTING.md)

## 功能

- **终端交互**支持切换模型、恢复任务树、编辑下一轮草稿，以及直接回答 Agent 的澄清问题。
- **两种执行模式**：使用 `plan` 阅读和规划，使用 `agent` 修改文件、运行命令。
- **工作区搜索**支持 `glob` 和 `grep`，默认遵循 `.gitignore`，并报告跳过项与截断原因。
- **自由选择模型**：支持 OpenAI 兼容 Chat Completions、Responses、Anthropic Messages 和 Gemini，也可连接兼容协议的本地服务。
- **可接管的轮次**由按需启动的本机 Core 执行。TUI 和 CLI 的持久轮都可凭树 ID 和轮次 ID 在另一个终端继续跟随。`--ephemeral` 将轮次保留在进程内存中，退出即释放。
- **可选功能**包括文件技能、MCP 服务、子任务和网页搜索，均可通过配置单独关闭。
- **单个可执行文件**：`starscode` 支持 Windows、Linux 和 macOS，无需单独启动后台服务。

会话数据保存在本地。模型调用以及启用的网页和 MCP 工具会访问所配置的服务。

## 安装

发布包支持 Windows、Linux、macOS 的 amd64 和 arm64 架构；仅从源码构建时需要安装 Go。

**Windows — [Scoop](https://scoop.sh)：**

```powershell
scoop bucket add starscode https://github.com/yyZe0122/scoop-bucket
scoop install starscode/starscode
```

**macOS — [Homebrew](https://brew.sh)：**

```sh
brew install --cask yyZe0122/tap/starscode
```

**Linux / macOS — 用户安装脚本：**

```sh
curl -fsSL https://raw.githubusercontent.com/yyZe0122/StarsCode/main/packaging/scripts/install-user.sh | sh
```

**Windows PowerShell — 不使用 Scoop 的安装方式：**

```powershell
irm https://raw.githubusercontent.com/yyZe0122/StarsCode/main/packaging/scripts/install.ps1 | iex
```

用户安装脚本下载选定版本、校验 SHA-256，并保留目标配置目录中的已有文件。安装后重新打开终端，运行 `starscode version` 确认版本。

也可以在 [Releases](https://github.com/yyZe0122/StarsCode/releases) 下载压缩包，使用 `checksums.txt` 校验后，将 `starscode`（Windows 为 `starscode.exe`）放入 `PATH`。

<details>
<summary>从源码构建</summary>

从当前源码构建需要 **Go 1.26+**。先克隆仓库：

```sh
git clone https://github.com/yyZe0122/StarsCode.git
cd StarsCode
```

Linux / macOS：

```sh
make build
./bin/starscode version
```

Windows PowerShell：

```powershell
./scripts/dev.ps1 -Action build
./bin/starscode.exe version
```

</details>

更新命令、安装目录和版本选择见[安装说明](docs/wiki/installation.md)。升级已有安装前，请先阅读[迁移说明](docs/wiki/installation.md#从旧版迁移)和对应版本的发布说明。

## 快速开始

1. 运行 `starscode config validate`，在 `STARSCODE_HOME` 补齐缺失模板。默认目录为 `~/.starscode`，Windows 对应 `$env:USERPROFILE\.starscode`。
2. 编辑 `agent.json`，选择 provider 和模型，并在 `env` 文件中填写密钥。生成的示例使用 `deepseek1/deepseek-chat`，填写前配置校验会报告缺少 `DEEPSEEK1_API_KEY`。
3. 执行 `starscode config validate` 检查本地配置，再在项目目录启动 `starscode`，输入需要完成的任务。该检查不会请求模型服务。

```sh
starscode
starscode --mode plan
starscode tui --mode plan
starscode --continue
starscode run --mode plan "解释这个项目的结构"
starscode run --continue "继续分析"
starscode run --ephemeral --mode plan "总结当前工作区的修改"
starscode run --json "总结当前工作区的修改"
```

使用 `starscode models` 列出主模型、按用途配置的模型和 provider 目录模型，不要求密钥齐全。

## 配置

持久和临时 TUI、CLI 都通过 `STARSCODE_HOME` 选取配置目录。`--config-dir` 是内部 `core serve` 的专用参数。`agent.local.json` 优先于 `agent.json`。其他 provider 和模型可参照示例填写。[配置示例](configs/agent.json.example)

`provider.<id>` 也可声明官方编程 Agent 实例，填写 `driver`（`codex`、`claude` 或 `acp`）、`executable`，以及可选的 `env` 区域设置 `LANG` 和 `LC_ALL`。ACP 另通过 `acp_profile` 选择已验证的产品。宿主按实例推导私有认证目录 `<config>/platform/v2/auth/<driver>/<id>/`，按白名单构造最小子进程环境。`<config>/env` 载入私有查找表，宿主进程环境保持原样。官方实例装配拒绝 `--ephemeral`。[官方实例](docs/wiki/configuration.md#官方-agent-实例)

生产 Driver 为 `native`（默认）、`codex`、`claude` 和 `acp`。Core 为每次 Codex 根轮或子任务调用使用本机官方 `codex-cli 0.171.0` 启动受管 stdio app-server，并绑定官方线程。Codex 要求持久化 `agent` 模式及文件修改、Shell 和 MCP 权限，声明 `StrictPlan=false` 和 `HostTasks=true`。新建和续接时，Driver 核验完整的 `workspaceWrite` 沙箱策略，包括可写范围仅限工作区、`networkAccess=false` 和临时目录排除项，同时核验 `untrusted` 审批策略、`user` 审批人、文件凭据存储、禁用内建多代理以及 MCP 审批和普通提问的功能开关。[Codex app-server 驱动](docs/wiki/architecture.md#codex-app-server-驱动)

新建 Codex 线程有 `Task` 权限时，Driver 通过 `dynamicTools` 注册宿主 `task` 工具，经 `item/tool/call` 受理调用。原父节点用 StarsCode 的 `task_id` 续接子节点。Codex 续接使用已提交的官方线程 UUID，`thread/resume` 省略 `dynamicTools`。曾注册 `task` 的线程若当轮失去 `Task` 权限，Core 拒绝续接。首次未注册的线程续接后仍无该工具。[Codex 宿主子任务](docs/wiki/architecture.md#codex-宿主子任务)

Core 以持久化 `agent` 模式通过流式 stdio 运行本机官方 Claude Code `2.1.332`。Driver 以 `CLAUDE_CONFIG_DIR` 隔离认证，为每个根或子节点绑定官方会话 UUID，并在每次调用时投递本轮规则。有 `Task` 权限时，通过 SDK MCP 提供 `mcp__starscode__task`。原父节点用 StarsCode 的 `task_id` 续接同一子节点。[Claude Code 官方 CLI 驱动](docs/wiki/architecture.md#claude-code-官方-cli-驱动) · [Claude Code 实例配置](docs/wiki/configuration.md#claude-code-实例)

Claude 驱动在原生 Windows 上启用按次官方审批。每次批准只授权当前工具调用，权限不持久化。经审批放行的 Shell 命令以当前操作系统用户权限运行。原生 Windows 侧无操作系统级文件系统或网络沙箱隔离。[Claude 原生审批与提问](docs/wiki/architecture.md#claude-原生审批与提问)

Core 通过受管 stdio 运行 ACP v1 持久化 `agent` 根轮。将 `acp_profile` 设为 `kimi-code`，并使用本平台的官方 Kimi Code CLI `2.9.1` 原生可执行文件。Driver 核验 SHA-256，隔离实例认证，并核验所选模型和 `default` 权限模式。该实例拒绝非空 StarsCode 规则，支持在 Core 重启后续接已核验未接收规则的会话。[ACP 驱动](docs/wiki/architecture.md#acp-官方本机实例驱动) · [Kimi Code 实例配置](docs/wiki/configuration.md#kimi-code-acp-实例)

StarsCode 对 Kimi Code 实际发出且归属当前轮次的权限请求逐项人工确认。Kimi Code 默认策略可直接放行部分只读 Shell 命令、满足条件的 POSIX Git 工作区内 `Write` 和 `Edit` 调用，以及内建 `Agent` 工具。StarsCode 无额外的 ACP 操作系统级沙箱。ACP 根轮拒绝交接与宿主任务派发。[ACP 原生审批](docs/wiki/architecture.md#acp-原生审批)

`AGENTS.md` 运行规则分八级。先读全局 `<config>`，再读项目 `<workspace>/.starscode`，每个作用域依次应用默认文件、Provider 实例、完整模型引用和任务角色的规则。高优先级的同名块覆盖先前定义。每次根轮或子任务调用对最终规则文本计算 SHA-256。[运行规则](docs/wiki/skills.md#运行规则)

Native 模型提示词中的技能目录只列有限数量的 ID 和描述，正文按需加载。TUI 中 `/skills` 的技能目录和 `chat.commands` 补全仅用于 Native。关闭文件技能后，运行规则和 Native 模板仍可用。[规则、技能与模板](docs/wiki/skills.md)

`chat.max_iterations` 默认为 `0`，表示不限步数。`1`–`256` 限制 Native 单次提交与子任务共享的逻辑模型请求数。Core 要求 Codex、Claude 和 ACP 调用不限步数。默认有效时长上限为 30 分钟。发起人工交互的任务等待应答及重新获槽期间，Core 暂停该任务的有效耗时计时。Native 在工具批次连续重复三次或两个不同批次交替出现三对时停止本轮。[chat 配置](docs/wiki/configuration.md#chat)

Core 在首个新格式根轮为整棵树冻结 `chat.task.max_depth`（默认 `5`，`0` 只允许根节点）及 `chat.task.max_tree_nodes`（默认 `128`，跨轮去重且包含根节点）。子节点在同一次原子准入中受这两个上限、祖先权限、剩余步数和有效耗时，以及继承的绝对截止约束。[Core 任务树准入](docs/wiki/architecture.md#core-任务树准入)

`chat.task.max_concurrency` 设置同一 Core 内所有工作区和任务树共用的执行槽数量，默认 `2`，范围 `1`–`16`。父任务等待子任务时归还执行槽，结算后进入 FIFO 队尾。Native、Codex 和 Claude 可相互委派，单个执行槽即可运行 `Native → Codex → Native`、`Native → Claude → Codex` 或 `Native → Claude → Native` 三层任务树。[Core 执行槽调度](docs/wiki/architecture.md#core-执行槽调度)

持久化 Core 中，Native、Codex 和 Claude 父节点均可通过任务工具的 `worktree: true` 为 Native 子节点申请同级 worktree。Core 在准入时固定父工作区的 Git 仓库与当前提交，在 `<config>/platform/v2/worktrees/<tree_id>-<task_id>` 以 detached HEAD 检出。内外仓各自管理 Git 登记，Core 只向已核验的目标仓登记，并拒绝从受管 worktree 再申请独立目录。隔离任务和共享该目录的后代只能用文件工具访问目录内的用户文件，`.git` 受保护，Shell 和 MCP 均禁用。分配确认后，目录在任务完成、失败、取消及 Core 重启后保留。[Core 同级 worktree](docs/wiki/architecture.md#core-同级-worktree)

Core 取消可从根任务或指定子树级联到活动后代。受影响的调用从首次有效触发起共用 3 秒收尾宽限，用于终止进程、补写记录和释放租约。会话 `io.lock` 按该截止时间等待。健康的 MCP 连接可在子任务续接时复用，Engine 关闭时并发释放。[执行与取消](docs/wiki/architecture.md#错误与取消)

`internal/platform/proctree` 通过 `StartInteractive` 托管交互式 stdio。Windows 挂起启动进程，绑定启用 `KILL_ON_JOB_CLOSE` 的 Job Object 后恢复运行。Unix 以 `Setpgid` 建立进程组，并以 `kill(-pgid, 0)` 返回 `ESRCH` 确认组已退出。`ShutdownContext` 发起优雅关闭，传入 Core 收尾上下文时遵循同一共享截止。Native Shell 与 stdio MCP 使用 `Start`。[受管子进程](docs/wiki/architecture.md#受管子进程启动与回收)

以下开关默认均为 `true`，省略时也保持启用。设为 `false` 可关闭对应能力，已有会话继续保留。

| 能力 | 配置项 |
| --- | --- |
| 文件技能 | `chat.skills.enabled` |
| 子任务 | `chat.task.enabled` |
| 网页搜索、提取及 web 子任务 | `chat.web.enabled` |
| MCP 集成 | `mcp.enabled` |
| 自动上下文压缩 | `chat.compaction.enabled` |

TUI 的 `/compact` 仅提示使用自动压缩。Native 会话日志保留原始记录，并在同一次写入中保存摘要及其覆盖的末条记录锚点。[上下文与压缩](docs/wiki/architecture.md#上下文与压缩)

Core 在首次需要解析轮次选择的操作（包括发起轮次或交接预览 `prepare_handoff`）时读取并缓存配置快照。主模型或已启用功能缺少凭证时快照加载失败；其他受影响的模型在 Core 实际解析该模型时报告错误。修改 Core 已加载的配置或凭证后需重启 Core。[配置文档](docs/wiki/configuration.md)

可选的顶层 `roles` 数组用于声明 `reviewer` 等自定义任务角色。`models` 按用途设置默认模型。[任务角色](docs/wiki/configuration.md#任务角色)

## 使用方式

| Native 模式 | 行为 |
| --- | --- |
| `agent`，默认 | 使用当前操作系统账户的权限直接运行 Native 工具，包括修改文件和运行 shell。 |
| `plan` | 允许阅读、搜索与讨论。工具注册表阻止文件修改、shell 和 MCP。 |

`read` 流式返回 UTF-8 文本，每页 JSON 最多 16 KiB。默认扫描至多 8 MiB 的文件并记录完整 SHA-256。用 `page_only: true` 快速取页，或用 `offset_bytes: 0` 开始，按 `next_offset_bytes` 翻阅大文件。

内置 `write` 和 `edit` 修改已有文件前，会校验本会话记录的 SHA-256 或显式传入的 `expected_sha256`。带证明的文件或父目录已删除时，修改会报删除冲突。新文件采用排他发布，若其他进程抢先创建则保留对方的文件。[文件工具](docs/wiki/tools.md#文件命令与网页)

### Core TUI

`starscode`、`starscode [TUI flags]` 和 `starscode tui [flags]` 均打开 Core TUI，输入和输出都须连接到终端。默认打开空白草稿，`--session T` 按 32 位小写十六进制 ID 打开当前工作区的 v2 根树，`--continue` 打开当前工作区最近活跃的树。`--model` 和 `--mode` 暂存下一轮选择。空白草稿首次发送时建树。输入 `/` 可浏览内置命令。[TUI 参数与命令](docs/wiki/usage.md#tui-操作)

| 按键或命令 | 行为 |
| --- | --- |
| `Ctrl+S` / `/sessions` / `/resume` | 列出工作区会话并切换 |
| `Ctrl+L` / `/model` | 选择下一轮的后端和模型，支持手输 `provider/model` |
| `Tab` / `/mode` | 暂存下一轮的 `agent` 或 `plan` 模式 |
| `Ctrl+O` | 浏览并展开根输出块 |
| `PgUp` / `PgDn` | 翻页滚动，滚到顶时加载更早的历史，滚到底时重取已淘汰的较新历史 |
| `F5` | 浏览多级任务树 |
| `F6` | 打开审批与提问卡片，按 `←` / `→` 切卡 |
| `F7` | 查看当前视图中该轮的交接详情 |

打开根树时，Core TUI 先用 `root_view` 返回的最多 8 KiB 根回复节选占位，同时订阅实时输出。协商到 `root_history` 时，首个历史页取回后原位替换节选。缺少该能力或首次读取失败时，保留节选及其截断提示，实时订阅继续。

可以逐页浏览已提交的根输出，窗口最多驻留 3 页。淘汰时同步释放该页的原始记录与渲染行，加载历史时保留滚动位置和输出块的折叠态。视图原先贴底时才随新输出滚底。流式正文和思考按 50 ms 定时增量绘制，收到 `assistant_end` 时将当前回复段定稿为 Markdown。[历史与实时输出](docs/wiki/usage.md#历史与实时输出)

运行期间输入保留为所属树的草稿。轮次进入终态后，按 Enter 发出草稿。`/new` 和切换会话只离开当前视图，活动轮继续运行。在空闲树上提交暂存的后端变更或官方实例、模型变更时，会打开交接确认面板。在预览中按 `e` 编辑摘要。Native、Codex 和 Claude 支持交接。[根轮交接与后端切换](docs/wiki/architecture.md#根轮交接与后端切换)

运行视图中，Esc 优先收起面板或补全候选。收起后按 Esc 发起取消当前轮的确认，再按 Esc 或 Enter 确认。持久模式下，`Ctrl+C`、`/quit` 和可捕获的关窗信号直接断开，活动轮继续运行。若当前视图有已知活动轮且 stderr 可写，TUI 退出备用屏并恢复终端后，向 stderr 输出包含完整 ID 的 `starscode attach T R` 和 `starscode cancel T R`。执行提示中的命令时使用同一个 `STARSCODE_HOME`。[TUI 退出与取消](docs/wiki/usage.md#退出与取消)

### CLI 与临时模式

脚本调用使用 `starscode run`，参数放在任务文本之前。用 `--driver native|codex|claude|acp` 选择后端。`run` 与 TUI 使用相同的 v2 会话目标参数。`run --json` 和 `attach --json` 逐行输出 JSON 事件。[CLI 使用说明](docs/wiki/usage.md#cli)

CLI 在 stderr 打印启动收据中的树 ID `T` 和轮次 ID `R`。持久模式下 Ctrl+C、SIGTERM 或输出管道关闭只结束跟随。用 `starscode attach [--json] T R` 继续跟随，用 `starscode cancel T R` 请求取消。持久 CLI 会在 stderr 提示待批或待答事项，并等待其他客户端应答。[CLI 与 TUI 使用说明](docs/wiki/usage.md)

`starscode tui --ephemeral` 和 `starscode run --ephemeral` 分别在客户端进程内运行仅支持 Native 的 Core。树和对话保存在内存中，退出时一并释放，运行数据零落盘、退出零接管和取消提示。临时 TUI 为根任务与子任务启用 Native `ask_user`，临时 CLI 默认关闭。`--ephemeral`、`--session` 和 `--continue` 两两互斥。工作区工具权限继续由 `--mode` 控制。[临时会话](docs/wiki/database.md#临时会话)

## 文档

双击 `docs/wiki/index.html` 可离线阅读 Wiki，也可在仓库根目录运行 `start-wiki.cmd` 或 `python scripts/serve_wiki.py` 本地浏览。

- [安装与启动](docs/wiki/installation.md)、[配置](docs/wiki/configuration.md)
- [工具](docs/wiki/tools.md)、[规则与技能](docs/wiki/skills.md)
- [架构](docs/wiki/architecture.md)、[Provider 适配](docs/wiki/provider-protocols.md)、[会话存储](docs/wiki/database.md)
- [贡献指南](CONTRIBUTING.md)、[发布流程](docs/release.md)

Core TUI 协商 IPC 1.7，必需 `tree` 和 `root_view`，可选 `latest_root`、`list_roots`、`turn_selection`、`human_interactions`、`turn_handoff` 和 `root_history`。`run`、`attach`、`cancel` 和临时 CLI 使用 IPC 1.6，五项必需能力为 `tree`、`turn_selection`、`turn_rules`、`human_interactions` 和 `latest_root`。[本机 IPC 线协议](docs/wiki/architecture.md#本机-ipc-线协议) · [当前待办](docs/backlog/current.md)

持久 TUI 和 CLI 会话都使用 `platform/v2/trees/` 下的树和 `platform/v2/native-sessions/` 下的 Core 私有 Native Store。TUI 的会话选择器可浏览 v2 根树。旧命令 `starscode sessions` 和 `starscode sessions check` 读取 `sessions/` 下的 v1 文件。[会话存储](docs/wiki/database.md)

Core 支持本机 IPC 1.7，提供有界 JSON 帧、版本协商、幂等命令以及可恢复的树订阅。协商 `turn_deadline` 后可用可选的 `start_turn.timeout_ms`（1–86400000 毫秒）设置服务端墙钟截止。`turn_rules` 支持分页查询已提交的规则摘要和投递状态。[本机 IPC 线协议](docs/wiki/architecture.md#本机-ipc-线协议)

协商 `latest_root` 后，可按工作区绝对路径查询最近活跃的 v2 根线程。Core 按每棵匹配树末条已提交事件的时间选根，查询只读日志边界，无需打开后端会话。[最近根查询](docs/wiki/architecture.md#最近根查询)

IPC 1.7 客户端可独立协商 `list_roots`，只读查询工作区最近活跃的最多 50 棵 v2 根树。每项包含根 ID 与末条已提交事件的时间，结果包含 `truncated` 和 `partial` 标志。[工作区根列表查询](docs/wiki/architecture.md#工作区根列表查询)

协商 IPC 1.7 和 `root_view` 后，可按工作区与树 ID 查询 v2 根线程首屏。结果包含已提交轮次、生效绑定、任务状态、人工待项及最多 8 KiB 的根回复节选。Core 在返回冷树前确认提交边界，客户端可直接从 `head_seq` 订阅。[根线程首屏查询](docs/wiki/architecture.md#根线程首屏查询)

协商 `turn_handoff` 和 `turn_selection` 的 Core 客户端可在同一棵任务树的空闲根轮边界切换 Native、Codex 或 Claude 后端。用 `prepare_handoff` 预览草稿或准备编辑后的正文，在下一次 `start_turn.handoff` 中确认，并用 `get_turn_handoff` 查询投递状态。目标打开新的后端会话，`handoff.applied` 提交后根绑定才切换。Core 在树日志中只记录交接元数据及 SHA-256 散列。[根轮交接与后端切换](docs/wiki/architecture.md#根轮交接与后端切换)

Core 用 M2.6 统一账本记录 Codex 和 Claude Code 的原生审批与提问、ACP `session/request_permission` 审批及 Native `ask_user` 问答。Claude 通过 `can_use_tool` 和 `AskUserQuestion` 接入。每个 `approval` 或 `question` 携带从根到发起调用的完整 `lineage`。混合任务树中的孙节点发起交互时，客户端可查到三段 `lineage`。Codex 审批涵盖命令执行、文件变更及可归属到当前轮的 MCP 工具调用。`allow` 只授权当前操作。通过 IPC 1.4 或更高版本协商 `human_interactions` 的客户端可用 `get_interaction` 获取待项详情，再用 `answer_approval` 或 `answer_question` 应答，实现跨端接管。Core 对每个待项最多原子消费一次。确认请求后，发起调用让槽并暂停自身的有效耗时，重新获槽时恢复计时，随后接收应答。仍在运行的兄弟调用继续计时，服务端绝对截止继续按墙钟计算。[Core 人工交互](docs/wiki/architecture.md#core-人工交互)

`internal/core` 通过本机 IPC 执行 Native、Codex 和 Claude 任务树，以及 ACP 根轮。打开或续接后端会话前，Core 确定轮次选择并校验有效工具权限。每棵树同时保有一份运行租约，由已提交的树事件推进订阅游标。Core 为 Native 调用按需装配工作区 Engine。持久 Core 将 Native 对话保存在 `platform/v2/native-sessions/`，连续空闲 60 秒后撤下端点。Core 关停共用一次 3 秒截止时间。[Core 生命周期](docs/wiki/architecture.md#core-生命周期)

内部 Windows IPC 端点按用户和规范化配置目录提供单实例命名管道。双方在交换协议帧前核对对端的 Windows 进程身份。[Windows 本机 IPC 端点](docs/wiki/architecture.md#windows-本机-ipc-端点)

内部 Linux 和 macOS IPC 端点按有效 UID 和规范化配置目录提供单实例 Unix 域套接字。双方在交换协议帧前核对对端的有效 UID。[Linux 与 macOS 本机 IPC 端点](docs/wiki/architecture.md#linux-与-macos-本机-ipc-端点)

Wiki 对应当前检出的代码；使用发布包时，应查看对应 Git 标签下的文档。

## 许可证

[Apache License 2.0](LICENSE)。
