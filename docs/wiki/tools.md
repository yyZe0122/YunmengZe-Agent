# 工具

`Registry.Definitions` 和 `Registry.Execute` 共用同一权限判定。有效掩码的 `FileWrite` 控制 `write` 和 `edit`，`Shell` 控制 `shell`，`MCP` 控制 `mcp_*` 的列举和调用，`Task` 控制 `task`。缺少对应位的工具从列表中滤除，直接调用也会在处理器执行前被拒绝，包括 MCP 建连和连接复用。`plan` 禁用前三类效果。[工具注册表](../../internal/tools/registry.go)

一般工具调用的外层超时为 10 分钟。`ask_user` 直接继承调用的取消与截止时间。文本结果最多 64000 字节，普通 JSON 超限时保留首尾并包裹 `truncated: true`。必填、未知字段和 null 在执行前校验。

可选能力按[配置开关](configuration.md)注册，禁用后执行入口也无法找到对应工具。标记 `RootOnly` 的工具只向根会话列出并允许调用。

下表列出 Native 内置工具，括号内为可选参数，其余为 schema 必填字段。「两者」指 plan 和 agent。Codex 经 app-server 调用 Core 的宿主 `task`。[Codex 宿主子任务](architecture.md#codex-宿主子任务)

## 文件、命令与网页

| 工具 | 参数 | 模式 | 行为 |
| --- | --- | --- | --- |
| `read` | `path`（可选 `offset`、`limit`、`page_only`、`offset_bytes`） | 两者 | 流式读取 UTF-8 普通文件，支持按行或原始字节分页 |
| `write` | `path`、`content`；（`expected_sha256`） | agent | 排他新建或经哈希校验后替换，最多 8 MiB。新建时自动创建父目录，返回新哈希和有界差异预览 |
| `edit` | `path`、`old_text`、`new_text`；（`expected_sha256`、`all`） | agent | 经哈希校验后精确替换。`old_text` 不能为空，零匹配或多匹配且未设 `all` 时失败。匹配兼容 LF / CRLF，保留 BOM 和未修改区域的换行 |
| `glob` / `grep` | `pattern`；（`path`、`limit`、`respect_gitignore`） | 两者 | 仅搜索会话工作区，默认遵循 `.gitignore`。glob 支持 `*`、`?`、`**`，grep 使用 Go 正则 |
| `shell` | `command`；（`timeout_seconds`） | agent | 工作目录内运行命令；默认 120 秒、最多 600 秒，返回合并输出和退出码 |
| `web_search` | `query`；（`limit`） | 两者；web 启用 | DDG / SearxNG / Tavily 搜索，默认 8 条、最多 20 条 |
| `web_extract` | `url` | 两者；web 启用 | HTTP(S) 获取网页并提取文字，不执行页面脚本 |

普通工作区中的 `read`、`write`、`edit` 以会话工作区解析相对路径，绝对路径可在工作区外，由 OS 权限决定。文件证明按规范化的目标目录项记录，父目录符号链接的别名共用证明。读取跟随末级符号链接，替换发布到链接所在的目录项，因此链接名和目标名各自取证。

对独立 worktree 节点和共享该目录的后代，`read`、`write`、`edit`、`glob`、`grep` 仅可访问该目录内的用户文件。这些工具要求工作区相对路径，拒绝绝对路径、`..`、`.git` 以及链接指向的仓外或受保护目标。隔离调用的有效权限清除 `Shell` 和 `MCP`，注册表过滤对应工具并拒绝直接调用。宿主准入请求显式要求这些权限会返回 `permission_unsupported`。[路径检查](../../internal/tools/worktree.go) · [工具权限](../../internal/tools/registry.go)

修改已有文件需要同一会话中默认 `read` 完整扫描或成功 `write`、`edit` 留下的 SHA-256，或者显式提供 `expected_sha256`。提供 `expected_sha256` 时须使用 64 位十六进制字符，大小写均可，空串会报错。两种证明同时存在时，都必须与锁内重读的原始字节匹配。进程重启或证明被淘汰后，重新完整读取或显式传入哈希。

带证明的目标或其父目录已删除时，修改报删除冲突并保留原证明。悬空的末级符号链接视为已有目录项。无证明且目标不存在时，`write` 以 `0644` 权限排他发布完整文件，竞争者抢先创建时调用报冲突并保留对方的内容。`edit` 要求文件存在。已有文件通过同目录临时文件替换并沿用权限。内置文件修改在进程内串行，外部编辑器和 shell 仍可在检查与发布之间改动文件。

`edit` 在构造替换结果前计算最终字节数，换行转换和 BOM 计入 8 MiB 上限。修改预览最多各 40 行删除和新增，最多 12000 字节。

### 读取与续页

`offset` 是从 1 开始的行号，默认 1。`limit` 是行数，默认且最多 2000，两个参数都接受正整数。`offset_bytes` 是从 0 开始的原始字节位置，与 `offset` 互斥。使用 `offset_bytes` 时，`page_only` 可省略或设为 `true`。正文移除文件头 BOM，将 CRLF 显示为 LF。

- **默认行页**。至多 8 MiB 的文件会从头扫描到 EOF，校验全部 UTF-8 字节，返回 `sha256`、`total_lines`、`offset` 和指定行的 `content`，并登记本会话的完整读证明。总行数等于 LF 数加一，空文件计一行，末尾换行后也计一行。正文以 LF 连接所选各行。有后续内容时，用 `next_offset` 续读整行，用 `next_offset_bytes` 从行内继续。
- **快页**。`page_only: true` 扫描到指定行，再读取一页。传 `offset_bytes` 时直接定位。快页返回 `page_only: true`、`content`、`next_offset_bytes` 和 `eof`，省略哈希和总行数并保留已有证明。以 `offset_bytes: 0` 开始，逐页传回 `next_offset_bytes` 直到 `eof: true`，可直接拼接正文，页面包含已消费的换行。文件大小处的游标返回空终页，超出文件或落在 BOM、UTF-8 字符、CRLF 内部的游标会报错。
- **超大文件**。超过 8 MiB 时，默认从文件头返回快页。扫描时增长并超过该上限也会切为快页，显式行号大于 1 时须改用 `offset_bytes: 0` 开始翻页。

每页的最终 JSON 最多 16 KiB，并受注册表输出上限约束。路径、转义和续读字段计入预算。预算无法容纳元数据或推进页游标时会报错。

### 工作区搜索

`path` 省略或为空串时取 `.`，可指定工作区内的目录或文件。越界路径、不存在的起点以及途经符号链接或 Windows junction 的路径会报错。遍历按实际条目名称排序后深度优先进行，跳过链接、junction 和特殊文件。`.git`、`.cache`、`node_modules` 目录始终剪枝，包括显式路径及其工作区内祖先。

`respect_gitignore` 默认 `true`，设为 `false` 即关闭规则加载。规则从工作区根开始逐层生效，目录进入后才加载该层 `.gitignore`。模式区分大小写，带首部或中部 `/` 时相对规则目录锚定，其余按文件名匹配，尾部 `/` 仅匹配目录。支持 `*`、`?`、`**`、字符类、`[!x]`、`\` 转义和 `!` 否定。同层最后匹配的规则生效，子层可覆盖祖先规则，被剪枝目录内的文件无法通过否定规则恢复。超 1 MiB、非 UTF-8、含 NUL、链接或不可读的规则文件整份跳过，畸形模式逐行跳过。每份坏规则文件计一次 `ignore_errors`。规则只读取 `.gitignore`，Git 索引、全局规则和 `.git/info/exclude` 不参与。

glob 的模式相对搜索起点匹配，单文件起点的相对名为 `.`。grep 对最多 1 MiB 的 UTF-8 文本按行匹配，含 NUL 的文件会跳过，每条正文预览最多保留 1000 字节的完整 UTF-8 前缀。`matches` 中普通工作区使用绝对路径，隔离 worktree 使用工作区相对路径。grep 在路径后附上行号与正文，格式为 `路径:行号:正文`，行号从 1 开始。零命中返回 `null`。

报告始终返回所有计数。`scanned_files` 统计通过过滤的普通文件，`skipped_ignored` 将每个剪枝目录计为一条，`skipped_non_regular` 统计链接和特殊文件，`skipped_unreadable` 统计取元数据、列目录或读正文失败的条目。`skipped_oversized` 和 `skipped_non_text` 分别统计 grep 跳过的超大文件与非文本文件。

`limit` 默认 100，接受 1–1000 的整数，越界回到默认。达到命中上限立即记录 `match_limit`，遇到第 10001 个合格文件时停止并记录 `scan_limit`。最终 JSON 超过输出上限时从尾部减少命中，保留计数和已有原因，并记录 `output_limit`。`truncated` 表示 `truncation_reasons` 非空，结果完整时原因为 `[]`。零命中和正常截断均返回成功报告，参数、路径边界、工作区打开失败及取消走错误通道。

### 命令与网页

shell 在 Windows 优先用 pwsh，回退 powershell.exe；其他系统用 sh。合并输出保留开头 / 结尾各 24000 字节，中间截断；运行中最多每 250 毫秒发送一次有界进度，非零退出码作为结果返回，超时 / 取消附加 error。网页请求超时 30 秒，搜索 / 提取响应上限为 2 / 4 MiB，提取正文最多 24000 字符；URL 必须是无 userinfo 的绝对 HTTP(S) 地址。

shell 的 `timeout_seconds` 只结束当次调用。整轮取消时，shell 在运行树共享的 3 秒宽限内尝试终止进程树、排空输出并回收进程。返回值会说明终止范围及清理失败原因。[取消和收尾](architecture.md#错误与取消)

HTTP 读取超限会返回明确错误，搜索响应必须完整。web_extract 允许提取已读取的网页前缀，响应超限或正文被裁剪时返回 `truncated: true`；这是提取结果的一部分，与 Registry 对最终工具输出的限额分别生效。

源码见[文件读取](../../internal/tools/read.go)、[文件修改](../../internal/tools/files.go)、[工作区搜索](../../internal/tools/search.go)、[忽略规则](../../internal/tools/gitignore.go)、[shell](../../internal/tools/shell.go)、[网页](../../internal/tools/web.go)、[网页搜索后端](../../internal/tools/web_helpers.go)和 [HTTP 请求](../../internal/tools/http.go)。

## 技能、问答与子任务

| 工具 | 参数 | 模式 / 注册条件 | 用途 |
| --- | --- | --- | --- |
| `skills_list` | 无 | 两者；skills 启用 | 列出技能 ID、描述和来源 |
| `skill_view` | `id`；（`file_path`） | 两者；skills 启用 | 读取[技能正文或目录内文件](skills.md) |
| `ask_user` | `question`（`options`、`multiple`） | 两者，Native 调用提供 `Ask` | 同步向用户提问，最多 12 个选项 |
| `task` | 非空白 `prompt`（`kind`、`model`、`task_id`、`independent`、`worktree`） | 两者，需启用 task 且当前节点有 `Task` 权限 | 新建或续接子任务，默认 `kind=general` |

`ask_user` 是经 `Registry.Execute` 执行的只读工具。Core 为根轮和每次宿主子任务分别绑定当次调用的 `Ask`，Codex 与 Claude 原生提问也用该回调。问题用发起节点及其完整 `lineage` 登记到人工交互账本，发起调用让槽后等待应答。[Core 人工交互](architecture.md#core-人工交互) · [Native 问答装配](../../internal/agent/features.go) · [子任务绑定](../../internal/agent/feature_task.go)

Core 路径的 `question` 须含非空白正文，最多 4 KiB。`options` 可省略，接受至多 12 个非 `null` 字符串，每项最多 512 字节。`multiple` 默认 `false`。有选项时也可输入自由文本。单选提交选项标签，多选按原选项顺序用 `"; "` 拼接。Core 将非空且最多 8 KiB 的 UTF-8 `answer` 原样交给发起调用。[题面与答复校验](../../internal/core/interaction.go)

直连 TUI 按队列显示子任务问题及其来源。方向键选择，空输入时可按 Space 勾选多选项，Enter 提交且手输正文优先。开始等待时暂停共享的有效耗时，最后一个问题结束后恢复。根问题可等待超过 10 分钟，子问题受外层 `task` 的 10 分钟截止约束。Esc、Ctrl+C 和 Engine 关闭会取消等待。[TUI 问答](../../internal/tui/tui.go)

Core 中的 Native、Codex 和 Claude 父节点使用同一组 `task` 参数。有效权限含 `Task` 且当前深度小于 `max_depth` 的子节点可继续委派。Core 先提交准入，再在子节点获槽并绑定工作区后打开 Native 私有会话、Codex 官方线程或 Claude 官方会话。`starscode run` 使用 Core 的任务树。直连 TUI 的 `task` 使用 `RootOnly`，同步执行 Native 叶子子会话。[Core 任务树准入](architecture.md#core-任务树准入) · [Native 子会话](../../internal/agent/feature_task.go)

`worktree` 是可选布尔值。新建时省略或传 `false` 继承父任务的实际目录。Native、Codex 或 Claude 父节点可传 `true`，为 Native 子节点向持久化 Core 申请同级 worktree。首次分配要求父任务有 `Task` 且子节点的有效权限含 `FileWrite`。Native 的 `plan` 模式和 `explore` 角色可共享已有目录。Codex 和 Claude 子节点要求使用非隔离工作区。`--ephemeral` 和无宿主回调的直连调用对 `true` 返回 `worktree_requires_persistent_host`。续接时省略 `worktree` 沿用已绑定工作区，显式改变模式返回 `worktree_binding_mismatch`。[Core 同级 worktree](architecture.md#core-同级-worktree)

新子任务的 `kind` 可选 `general`、`explore` 或 `roles` 配置的自定义角色。`web` 的创建和续接均要求启用 web。`model` 使用完整 `provider/model` 引用，Core 按首个 `/` 前的实例选择 Driver。子任务权限受父轮和角色约束，`explore` 始终只读。[模型默认值与任务角色](configuration.md#模型角色) · [子节点模型选择](architecture.md#core-任务树准入)

Core 分配宿主 `task_id`，仅允许原父节点续接同树中没有活动调用的子节点。显式传入 `kind` 或 `model` 时须与已绑定值一致。续接受子节点首次获准权限及父轮有效权限约束。Codex 和 Claude 分别恢复已提交 UUID 对应的官方线程或会话，曾注册宿主工具的节点须继续具备 `Task` 权限。直连 TUI 的 `task_id` 必须属于当前父会话，并与无选择记录的旧 Native 会话一样从已存模式和角色恢复限制。[续接准入](../../internal/core/tree_tasks.go) · [Codex 线程续接](architecture.md#codex-宿主子任务) · [Claude 宿主子任务](architecture.md#claude-宿主子任务)

子任务共享根轮的预算。Core 下每次调用还受本节点及祖先链的有效预算约束。Core 若已为节点记录首次显式绝对截止，续接也须遵守该截止。`task` 的外层超时只约束当次调用。[预算计量](../../internal/agent/budget.go) · [截止记录](../../internal/core/tree_tasks.go)

子任务同步返回 `result`、获准后的 `task_id` 和可选 `error`，子会话消息独立保存。子结果文字最多 10000 字节。绑定已确认 worktree 的调用还返回 `worktree_key` 和 `base_commit`，可在 `<config>/platform/v2/worktrees/<worktree_key>` 找到成果。Codex 将这些字段编码为单个 `inputText` JSON 结果，以 `success` 表示工具是否成功；Claude 将同组字段编码为 `mcp__starscode__task` 的文本 JSON 结果，以 `isError` 标识失败。[Codex 工具结果](../../internal/driver/codex/tasks.go) · [Claude 工具结果](../../internal/driver/claude/tasks.go)

Native 可为目标独立且修改文件不重叠的任务设置 `independent=true`。连续的独立任务组成一批。Core 通过全局 FIFO 执行槽调度，直连 TUI 的独立批次最多使用两个 worker。Native 结果按声明顺序保存，整批结算后才继续后续工具。取消后优先保存已完成的真实结果，再为确定未执行的项补写 `not_executed`。收尾补写和文件会话 `io.lock` 等待使用运行树的截止时间。Codex 和 Claude 即使收到 `independent=true` 也按到达顺序逐项派发，每项在父节点重新获槽后回包。[宿主调度](architecture.md#core-执行槽调度) · [Native 工具执行](../../internal/agent/execution.go)

源码见[装配入口](../../internal/agent/features.go)、[技能](../../internal/agent/feature_skills.go)和[子会话](../../internal/agent/feature_task.go)。

## ACP 工具与审批

`kimi-code@2.9.1` 在 `default` 权限模式下使用官方工具。默认策略可直接放行部分只读 Shell 命令、满足条件的 POSIX Git 工作区内 `Write` 和 `Edit` 调用及内建 `Agent` 工具。StarsCode 的人工审批只覆盖实际发出且经核验归属本轮的 `session/request_permission`，无额外的操作系统级沙箱或对直接放行路径的强制拦截。[ACP 原生审批](architecture.md#acp-原生审批)

权限审批核对活动会话和工具调用证据。Kimi Code 的 `Read`、`Glob` 和 `Grep` 对应只读审批，`Write`、`Edit` 对应 `FileWrite`，`Bash` 对应 `Shell`。客户端通过 Core 的 `answer_approval` 作单次批准或拒绝。`tool_start` 和 `tool_end` 仅投影工具类别，审批摘要使用工具名与目标路径或工作目录，原始命令及文件差异不作为账本正文。ACP 没有宿主 `ask_user` 入口。[审批分类](../../internal/driver/acp/permission.go) · [摘要与归属](../../internal/driver/acp/approval.go) · [事件投影](../../internal/driver/acp/projection.go) · [Core 人工交互](architecture.md#core-人工交互)

ACP 根轮须具备 `FileWrite | Shell | MCP`，启动请求发送 `mcpServers: []`。StarsCode 的 `mcp.servers` 和宿主 `task` 工具均不注入 ACP，实例认证根的 `mcp.json` 会阻止启动。内建 `Agent` 的调用属于 Kimi Code 自身。Core 只接收 ACP 根轮，宿主 `task` 若选择 ACP 子节点会返回 `permission_unsupported`。[Kimi Code 实例配置](configuration.md#kimi-code-acp-实例) · [Core 任务树准入](architecture.md#core-任务树准入)

## MCP

| 工具 | 参数 | 模式 / 注册条件 | 用途 |
| --- | --- | --- | --- |
| `mcp_<服务名>` | （`tool`、`arguments`） | agent；MCP 启用且配置对应服务 | 省略 tool 列出远端工具，否则调用工具；arguments 默认 `{}` |

MCP 在首次调用时连接，初始化限时 15 秒。健康连接按会话和服务缓存，子任务正常结束后保留，使用同一 `task_id` 可续接原进程和服务端状态。调用失败后关闭失效连接。运行取消时，正在调用的 stdio 连接在共享宽限内关闭管道、尝试终止进程树并等待回收。Engine 关闭时先封住新连接发布，再在缓存锁外并发关闭已缓存连接。启动与握手也在缓存锁外执行。stdio 在会话工作区启动并应用配置的 env，远端支持 HTTP / SSE。Plan 不请求 MCP 工具列表。

stdio 消息和远端 JSON 响应最多 8 MiB；SSE 单行最多 4 MiB，单个事件的 data 行累计最多 8 MiB。响应按请求 ID 匹配，成功结果与远端错误必须明确区分；缺少结果、null 结果或错误与结果同时出现时返回协议错误。旧式 SSE 断流后，等待事件响应的调用优先接收已排队的匹配结果，否则立即返回断流原因；关闭连接会中断阻塞读取，不自动重连。

源码见 [MCP 复用](../../internal/agent/mcp.go)、[MCP stdio](../../internal/mcp/stdio.go)和 [MCP 远端](../../internal/mcp/remote.go)。
