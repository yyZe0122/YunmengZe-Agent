# CLI 与 TUI

[CLI 入口](../../cmd/starscode/main.go) · [CLI 轮次命令](../../cmd/starscode/turn_command.go) · [TUI 入口](../../cmd/starscode/tui.go) · [TUI 按键与命令](../../internal/tui/core.go)

## CLI

| 命令 | 用途 |
| --- | --- |
| `starscode` / `starscode [TUI flags]` / `starscode tui [flags]` | 打开 Core TUI |
| `starscode run [参数] "任务"` | 在本机 Core 发起一轮并跟随输出 |
| `starscode attach [--json] T R` | 跟随树 `T` 的活动轮 `R`，或直接报告该轮已提交的终态 |
| `starscode cancel T R` | 显式请求取消指定轮次，受理后可用 `attach` 查看最终状态 |
| `starscode sessions` | 以 JSON 数组列出 `sessions/` 中匹配启动目录的 v1 主会话，最近优先，最多 200 条 |
| `starscode models [refresh]` | JSON 列出主模型、角色模型及 provider 目录模型，去重后按 ID 排序；refresh 先刷新模型元数据缓存 |
| `starscode config validate` | 补齐缺失模板，校验主模型与已启用功能依赖，报告其他模型不可用原因，检查在本地完成 |
| `starscode sessions check` | 只读检查 `sessions/` 中的 v1 日志和缓存，成功时输出 `sessions OK` |
| `starscode paths` | JSON 输出 config、sessions、workspace 路径 |
| `starscode version` | 版本、提交、构建日期 |
| `starscode help` / `starscode --help` / `starscode -h` | 帮助 |

会话列表和完整性检查为只读操作，无需模型凭证。会话目录缺失或为空时，列表输出 `[]`，检查通过。`starscode db check` 是检查命令的旧别名，弃用提示写入 stderr。`config validate` 不验证远端凭证、模型能力或逐个实例化适配器；主模型和已启用功能依赖通过时返回成功，其他不可用模型的原因写入 stderr。

### 持久轮次

`run`、`attach`、`cancel` 和临时 CLI 协商 IPC 1.6，要求 `tree`、`turn_selection`、`turn_rules`、`human_interactions` 和 `latest_root`。持久 CLI 使用 `STARSCODE_HOME` 定位并按需启动本机 Core。首次启动 Core 或使用临时 CLI 需要已有配置。缺少配置时，用同一个 `STARSCODE_HOME` 执行 `starscode config validate`，再填写所需配置。[配置加载](configuration.md#加载与密钥) · [本机 IPC 线协议](architecture.md#本机-ipc-线协议)

`run` 的参数必须放在任务文本前。`--session`、`--continue` 和 `--ephemeral` 只能选一个。

| 参数 | 行为 |
| --- | --- |
| `--driver native\|codex\|claude\|acp` | `run` 选择后端。新根默认 `native`，续轮默认沿用绑定 |
| `--mode agent` / `--mode plan` | 新根默认 `agent`，续轮默认沿用保存值 |
| `--model provider/model` | 新根默认使用配置的 `model`，续轮默认沿用绑定 |
| `--session T` | 续接当前工作区的指定 v2 根树，`T` 须为 32 位小写十六进制 ID |
| `--continue` | 续接当前工作区最近活跃的 v2 根树，确定无匹配时新建 |
| `--ephemeral` | 在 CLI 进程内运行一个临时 Native Core |
| `--json` | `run` 或 `attach` 输出 JSON Lines |

`--model` 只选择会话模型，不跳过全局启动快照检查；配置的主模型和已启用功能依赖仍须满足[启动条件](configuration.md)。

```sh
starscode run --continue "继续分析配置加载过程"
starscode run --ephemeral --mode plan --json "总结当前工作区的修改"
starscode attach T R
starscode cancel T R
```

Core 受理 `run` 后，CLI 在 stderr 打印启动收据中的树 ID `T` 和轮次 ID `R`。用这对 ID 接管或取消 v2 轮次，两者都须为 32 位小写十六进制。Ctrl+C、SIGTERM、连接 EOF 或输出写入失败只结束持久 CLI 的跟随。若 stderr 可写，CLI 会提示带实际 ID 的接管和取消命令。`cancel` 的成功回执表示已受理该请求，最终状态由 Core 提交。

`--continue` 遇到 `partial:true` 时在 stderr 提示存在无法排除的坏树，并续接返回的健康根。`storage_error`、`unsupported_command`、`run_busy` 和 `run_unresolved` 等错误直接报告。写请求丢失回执时仅在同一 Core 实例以原参数重取，换代时报告结果未知。

Native 任务文本可使用技能或模板，例如 `starscode run "/review 当前修改"`。TUI 内置管理命令在交互界面使用。文本模式的 stdout 输出根回复，工具开始、运行信息、待批摘要和待答问题输出到 stderr。持久 CLI 观察待项并等待其他 Core 客户端应答。[运行规则与技能](skills.md)

### 临时轮次

`run --ephemeral` 使用当前进程内的 Native Core，将树事件和会话保存在内存中，并默认关闭 Native `ask_user`。它跳过配置模板、监听端点、锁文件、认证目录和运行日志的创建。官方 Driver 和独立 worktree 要求持久 Core。临时轮的工作区工具权限仍由 `--mode` 控制。CLI 退出、收到关闭信号或输出写入失败时关闭临时 Core，不输出接管或取消命令。[临时会话](database.md#临时会话)

## TUI 操作

`starscode`、`starscode [TUI flags]` 和 `starscode tui [flags]` 使用相同的 Core TUI 入口。stdin 和 stdout 都须连接终端。任一重定向时会在探测 Core 端点或创建日志前报错，并提示脚本使用 `starscode run`。帮助可以重定向，TUI 参数后多传位置参数会报用法错误。

持久模式连接同一 `STARSCODE_HOME`（默认 `~/.starscode`）的本机 Core，需要时启动后台进程。`--config-dir` 是内部 `core serve` 的专用参数。Core TUI 协商 IPC 1.7，必需 `tree` 和 `root_view`，可选 `latest_root`、`list_roots`、`turn_selection`、`human_interactions`、`turn_handoff` 和 `root_history`。缺少 `root_history` 时保留回复节选和实时订阅。其他可选操作缺少所需能力时提示 `unsupported_command`。[能力矩阵](architecture.md#本机-ipc-线协议)

| 参数 | 行为 |
| --- | --- |
| 无会话目标 | 打开空白草稿，首次发送时建树 |
| `--session T` | 打开当前工作区的指定 v2 根树。`T` 须为 32 位小写十六进制 ID |
| `--continue` | 打开当前工作区最近活跃的 v2 根树。无匹配时打开空白草稿。查询返回 `partial:true` 时提示部分会话损坏并打开返回的健康根。查询出错时显示 Core 错误 |
| `--model provider/model` | 暂存下一轮模型，支持 `provider/vendor/model`。用 `--model=` 清除启动参数中的模型覆盖 |
| `--mode agent` / `--mode plan` | 暂存下一轮模式 |
| `--ephemeral` | 在 TUI 进程内运行临时 Native Core |

`--session`、`--continue` 和 `--ephemeral` 两两互斥。打开视图后由用户按 Enter 发起新轮。`--driver` 是 `run` 的专用参数。TUI 接受 `--json` 并保持交互界面。逐行 JSON 事件由 `run --json` 或 `attach --json` 输出。

### 快捷键与命令

| 按键或命令 | 行为 |
| --- | --- |
| `Ctrl+S` / `/sessions` / `/resume` | 列出当前工作区最近活跃的最多 50 棵根树，用 `↑` / `↓` 选择，按 Enter 打开。也可输入 `/resume T [R]` 按树 ID 或树和轮次 ID 打开。两种 ID 均须为 32 位小写十六进制 |
| `Ctrl+L` / `/model` | 打开下一轮的后端和模型选择器。可手输 `provider/model`、为选定的官方实例输入模型名，或清除暂存模型。也可输入 `/model [driver] provider/model` |
| `Tab` / `/mode` | 切换并暂存下一轮的 `agent` 或 `plan` 模式，也可输入 `/mode agent` 或 `/mode plan` |
| `Ctrl+O` | 浏览根输出块，用 `↑` / `↓` 选择可折叠块，按 Enter 展开或折叠 |
| `F5` | 浏览多级任务树，用 `↑` / `↓` 选择节点，用 `←` / `→` 折叠或展开 |
| `F6` | 打开审批或提问卡片，用 `←` / `→` 切卡 |
| `F7` | 查看当前视图中该轮的交接详情 |
| `Enter` / `Shift+Enter` 或 `Ctrl+J` | 在输入区发送消息或插入换行 |
| `PgUp` / `PgDn` | 翻页滚动，滚到顶时加载更早的历史，滚到底时重取已淘汰的较新历史 |
| `/new` | 打开空白草稿 |
| `/skills` | 查看 Native 文件技能和发现诊断。[规则、技能与模板](skills.md) |
| `/compact` | 只显示使用自动压缩的提示 |

输入 `/` 可浏览内置命令。选择候选后按 Enter 补全，再按 Enter 提交。`/skills`、文件技能及 `chat.commands` 模板补全用于 Native，按下一轮暂存的后端或当前绑定读取本地候选。

活动轮期间的文本保留为所属树的下一轮草稿。收到终态后，按 Enter 发送。模型和模式也按树暂存，由下一次提交使用。在空闲根轮边界发送时，切换后端或变更官方实例、模型会打开交接确认面板。Native、Codex 与 Claude 支持交接，ACP 的交接请求返回 `handoff_unsupported`。在交接预览中按 `e` 编辑摘要，按 Enter 重新准备，再用 `←` / `→` 选择是否确认并按 Enter 执行。[根轮交接与后端切换](architecture.md#根轮交接与后端切换)

审批和提问来自根轮或子任务。用 `↑` / `↓` 选择审批决定、问题选项或手输答案行，多选时按 Space 勾选，按 Enter 提交。已输入的答案优先于选项。[人工交互](architecture.md#core-人工交互)

### 历史与实时输出

打开根树时，TUI 先用 `root_view` 返回的最多 8 KiB 根回复节选占位，并从首屏树头订阅实时事件。协商到 `root_history` 时，TUI 异步读取截至该树头的首个历史页，成功后原位替换节选。缺少该能力或首次读取失败时，保留节选及其截断提示，实时输出继续。首次读取报错后，可用 `PgUp` 滚到顶部重试。

可以逐页浏览同一棵树各轮已提交的根回复、思考和工具记录。用 `/resume T R` 指定轮次时，历史限定在该轮。窗口最多驻留 3 页历史，淘汰时同步释放该页的原始记录和渲染行。插页时保留当前阅读位置和输出块的折叠态。停在旧页时，后台收到的新输出只保留有界尾部。原先位于最新输出底部时，视图才会随新输出滚底。

流式正文和思考通过 50 ms 定时器合并刷新，增量绘制变化的尾部和可见区域。收到 `assistant_end` 时，TUI 将当前回复段定稿为 Markdown。[TUI 历史窗口与流式绘制](architecture.md#tui-历史窗口与流式绘制)

### 退出与取消

持久模式下，`Ctrl+C`、`/quit` 和可捕获的关窗信号直接断开 TUI，活动轮继续运行。`/quit` 提交一次即可退出。`/new` 和切换树只离开当前视图。若退出时当前视图有已知活动轮且 stderr 可写，TUI 离开备用屏并恢复终端后，向 stderr 各输出一条带完整 `T R` 的 `starscode attach T R` 和 `starscode cancel T R`。使用同一个 `STARSCODE_HOME` 执行这些命令。空白页、终态轮和轮次身份未知时均无这两条提示。

在运行视图中，Esc 优先关闭面板或补全候选。收起后按 Esc 发起取消确认，再按 Esc 或 Enter 发送一次当前轮取消请求。普通 TUI 将诊断追加到 `<config>/starscode.log`，启动错误输出到 stderr。[退出实现](../../cmd/starscode/tui.go) · [按键实现](../../internal/tui/core.go)

### 临时 TUI

`starscode tui --ephemeral` 启动独立的内存 Core，显式为 Native 根任务和子任务启用 `ask_user`，可在 `F6` 卡片中应答。`/new`、`/sessions` 和 `/resume` 共用本进程的内存 Core。退出时一并释放内存状态，无接管或取消命令提示。临时 TUI 跳过运行数据和日志写入，包括 Bubble Tea 追踪和崩溃日志。可用 `--mode` 控制工作区工具权限。[临时会话](database.md#临时会话)

## JSON 事件

| type | 字段与含义 |
| --- | --- |
| `session` | `id` 为本次轮次所属的 v2 树 ID |
| `delta`、`thinking`、`info` | `text`：正文、思考或运行信息 |
| `usage` | `usage` 包含 token 与可选缓存用量。自动压缩的 `purpose` 为 `compact` |
| `assistant_end` | 当前 assistant 响应已保存，不表示任务结束 |
| `tool_start`、`tool_progress`、`tool_end` | `tool` 为工具名，`text` 为 JSON 参数或结果 / 错误观察 |
| `task_start`、`task_end` | `task_id` 标识子任务，`text` 提供开始信息或结果，`task_end` 可带终态 `state` |
| `done` | `session_id`；失败时附加 `error` |

子任务事件带 `task_id`。JSON 按顺序输出目标轮的 Driver 事件，确认终态后输出一条 `done`。Native 轮失败且 Core 未提供错误正文时，`done.error` 提供通用失败原因。准备或流传输阶段出错时可能没有 `session` 或 `done`。[Provider 协议](provider-protocols.md)

订阅历史淘汰后，文本模式仅在复查确认目标轮仍活动时显示根回复快照，并在 stderr 标注 `Truncated`。目标轮已结束时报告该轮终态。`--json` 遇到历史淘汰会报告事件流不完整并返回非零。输出写入失败时返回首次写入错误，`done` 可能无法交付。[本机 IPC 线协议](architecture.md#本机-ipc-线协议)
