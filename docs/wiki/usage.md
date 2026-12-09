# CLI 与 TUI

[CLI 入口](../../cmd/starscode/main.go) · [CLI 轮次命令](../../cmd/starscode/turn_command.go) · [TUI 按键](../../internal/tui/tui.go) · [TUI 命令](../../internal/tui/commands.go)

## CLI

| 命令 | 用途 |
| --- | --- |
| `starscode` / `starscode tui` | 打开交互式终端界面 |
| `starscode run [参数] "任务"` | 在本机 Core 发起一轮并跟随输出 |
| `starscode attach [--json] T R` | 跟随树 `T` 的活动轮 `R`，或直接报告该轮已提交的终态 |
| `starscode cancel T R` | 显式请求取消指定轮次，受理后可用 `attach` 查看最终状态 |
| `starscode sessions` | 从旧 TUI Store 以 JSON 数组列出启动目录的主会话，最近优先，最多 200 条 |
| `starscode models [refresh]` | JSON 列出主模型、角色模型及 provider 目录模型，去重后按 ID 排序；refresh 先刷新模型元数据缓存 |
| `starscode config validate` | 补齐缺失模板，校验主模型与已启用功能依赖，报告其他模型不可用原因，检查在本地完成 |
| `starscode sessions check` | 只读检查旧 TUI Store 的日志和缓存，成功时输出 `sessions OK` |
| `starscode paths` | JSON 输出 config、sessions、workspace 路径 |
| `starscode version` | 版本、提交、构建日期 |
| `starscode help` / `starscode --help` / `starscode -h` | 帮助 |

会话列表和完整性检查为只读操作，无需模型凭证。会话目录缺失或为空时，列表输出 `[]`，检查通过。`starscode db check` 是检查命令的旧别名，弃用提示写入 stderr。`config validate` 不验证远端凭证、模型能力或逐个实例化适配器；主模型和已启用功能依赖通过时返回成功，其他不可用模型的原因写入 stderr。

### 持久轮次

CLI 通过 IPC 1.6 连接本机 Core。首次使用时会按配置目录启动后台 Core。持久和临时 CLI 都读取已有配置。缺少配置时，先执行 `starscode config validate` 并填写所需配置。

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

任务文本可使用技能或模板，例如 `starscode run "/review 当前修改"`。TUI 内置管理命令在交互界面使用。文本模式的 stdout 输出根回复，工具开始、运行信息、待批摘要和待答问题输出到 stderr。CLI 观察待项并等待其他 Core 客户端应答。[运行规则与技能](skills.md)

### 临时轮次

`run --ephemeral` 使用当前进程内的 Native Core，将树事件和会话保存在内存中。它跳过配置模板、监听端点、锁文件、认证目录和运行日志的创建。官方 Driver 和独立 worktree 要求持久 Core。临时轮的工作区工具权限仍由 `--mode` 控制。CLI 退出、收到关闭信号或输出写入失败时关闭临时 Core。[临时会话](database.md#临时会话)

## TUI 操作

TUI 仍使用进程内 Engine，要求 stdin 和 stdout 都连接到终端。重定向时会在初始化配置、打开会话或创建日志之前报错。`tui` 支持 `--mode`、`--model`、`--session ID`、`--continue` 和 `--ephemeral`。`--session` 与 `--continue` 使用旧 Store 的主会话。临时 TUI 支持在进程内用 `/new` 新建会话或切换会话。

| 按键 | 行为 |
| --- | --- |
| Enter / Shift+Enter、Ctrl+J | 发送 / 换行 |
| Esc | 取消当前轮次；空闲时清空输入；选择器中关闭 |
| Ctrl+C | 运行中取消，空闲时退出 |
| Tab、Shift+Tab | 空闲时切换 plan / agent |
| Ctrl+L / Ctrl+S | 空闲时打开模型 / 会话选择器 |
| PgUp、PgDn / Ctrl+U、Ctrl+D | 整页 / 半页滚动 |
| `e` / `E` / `c`（输入为空） | 切换最近块 / 展开全部 / 折叠全部工具与思考 |

模型选择器标出启动时不可用的模型及原因。选择不可用模型会立即报错并保留原选择，准备新会话时亦如此。启用技能后，帮助和补全会显示技能入口。禁用时手动输入 `/skills` 会提示禁用。

选择器和 slash 补全用 ↑↓、Enter、Esc。运行中发送的消息进入最多 32 条的纠偏队列，在下次模型循环处理，不打断当前工具；结束时未消费的内容回填输入框。

| 命令 | 行为 |
| --- | --- |
| `/new` | 准备新会话，保留模式与模型；运行中先取消 |
| `/sessions [ID]`、`/resume [ID]` | 选择或加载主会话 |
| `/model [provider/model]` | 选择或设置模型 |
| `/mode plan`、`/mode agent` | 设置模式 |
| `/skills`、`/<技能 ID> [参数]`、`/<模板名> [参数]` | [发现技能或展开消息](skills.md) |
| `/compact [重点]` | 手动压缩较早的对话，Esc 可取消 |
| `/status` | 显示模式、模型、会话 ID、工作目录 |
| `/help` | 帮助 |
| `/quit`、`/q`、`/exit` | 取消当前运行并退出 |

运行中只允许内置的 `/help`、`/new`、退出命令；技能与模板可作为纠偏排队。新会话首次发送时才创建，`/new` 不删旧会话；模型与模式保存到会话，不改全局配置。子会话不在选择器中，由父会话使用 task_id 续接。

在 `<config>/AGENTS.md` 管理长期偏好和工作习惯，在 `<workspace>/.starscode/AGENTS.md` 管理项目专用规则。见[运行规则](skills.md#运行规则)。

TUI 可直接应答 `ask_user`。用 ↑↓ 选择选项，多选时空输入可按 Space 勾选，Enter 提交，手动文本优先。Esc 取消本轮，多个子任务问题排队。子任务进度独立显示，文件编辑直接显示有界差异预览。常规 TUI 将运行诊断追加到 `<config>/starscode.log`。临时 TUI 丢弃交互日志，并在启动前清除 `TEA_TRACE` 和 `TEA_DEBUG`，使 Bubble Tea 异步命令也跳过日志写入。启动错误仍输出到 stderr。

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

子任务事件带 `task_id`。JSON 按顺序输出目标轮的 Driver 事件，确认终态后输出一条 `done`。Native 轮失败且 Core 未提供错误正文时，`done.error` 提供通用失败原因。准备或流传输阶段出错时可能没有 `session` 或 `done`。TUI 汇总本轮含辅助调用的 token，金额在服务提供时可用，并使用 `steer` 事件处理纠偏。[Provider 协议](provider-protocols.md)

订阅历史淘汰后，文本模式仅在复查确认目标轮仍活动时显示根回复快照，并在 stderr 标注 `Truncated`。目标轮已结束时报告该轮终态。`--json` 遇到历史淘汰会报告事件流不完整并返回非零。输出写入失败时返回首次写入错误，`done` 可能无法交付。[本机 IPC 线协议](architecture.md#本机-ipc-线协议)
