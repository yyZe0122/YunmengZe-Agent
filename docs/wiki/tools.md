# 工具

模型工具的列表过滤和执行入口都检查模式。工具调用的外层超时为 10 分钟，`ask_user` 直接继承调用的取消与截止时间。文本结果最多 64000 字节，普通 JSON 超限时保留首尾并包裹 `truncated: true`。必填、未知字段和 null 在执行前校验。见 [Registry.Execute](../../internal/tools/registry.go)。

可选能力按[配置开关](configuration.md)注册，禁用后执行入口也无法找到对应工具。RootOnly 元数据同时控制列表与执行入口，阻止子会话创建下一层任务。

下表括号内为可选参数，其余为 schema 必填字段。「两者」指 plan 和 agent。

## 文件、命令与网页

| 工具 | 参数 | 模式 | 行为 |
| --- | --- | --- | --- |
| `read` | `path`；（`offset`、`limit`） | 两者 | 完整读取最多 8 MiB 的 UTF-8 普通文件。返回指定行范围、总行数和原始字节 SHA-256。`offset` 从 1 开始，`limit` 默认且最多 2000 行 |
| `write` | `path`、`content`；（`expected_sha256`） | agent | 排他新建或经哈希校验后替换，最多 8 MiB。新建时自动创建父目录，返回新哈希和有界差异预览 |
| `edit` | `path`、`old_text`、`new_text`；（`expected_sha256`、`all`） | agent | 经哈希校验后精确替换。`old_text` 不能为空，零匹配或多匹配且未设 `all` 时失败。匹配兼容 LF / CRLF，保留 BOM 和未修改区域的换行 |
| `glob` / `grep` | `pattern`；（`path`、`limit`、`respect_gitignore`） | 两者 | 仅搜索会话工作区，默认遵循 `.gitignore`。glob 支持 `*`、`?`、`**`，grep 使用 Go 正则 |
| `shell` | `command`；（`timeout_seconds`） | agent | 工作目录内运行命令；默认 120 秒、最多 600 秒，返回合并输出和退出码 |
| `web_search` | `query`；（`limit`） | 两者；web 启用 | DDG / SearxNG / Tavily 搜索，默认 8 条、最多 20 条 |
| `web_extract` | `url` | 两者；web 启用 | HTTP(S) 获取网页并提取文字，不执行页面脚本 |

`read`、`write`、`edit` 的相对路径基于会话工作区，绝对路径可在工作区外，由 OS 权限决定。文件证明按规范化的目标目录项记录，父目录符号链接的别名共用证明。读取跟随末级符号链接，替换发布到链接所在的目录项，因此链接名和目标名各自取证。

修改已有文件需要同一会话中成功 `read`、`write` 或 `edit` 留下的 SHA-256，或者显式提供 `expected_sha256`。提供 `expected_sha256` 时须使用 64 位十六进制字符，大小写均可，空串会报错。两种证明同时存在时，都必须与锁内重读的原始字节匹配。`read` 的行范围只裁剪返回正文，哈希始终覆盖整个文件。进程重启或证明被淘汰后，重新读取或显式传入哈希。

带证明的目标或其父目录已删除时，修改报删除冲突并保留原证明。悬空的末级符号链接视为已有目录项。无证明且目标不存在时，`write` 以 `0644` 权限排他发布完整文件，竞争者抢先创建时调用报冲突并保留对方的内容。`edit` 要求文件存在。已有文件通过同目录临时文件替换并沿用权限。内置文件修改在进程内串行，外部编辑器和 shell 仍可在检查与发布之间改动文件。

`edit` 在构造替换结果前计算最终字节数，换行转换和 BOM 计入 8 MiB 上限。修改预览最多各 40 行删除和新增，最多 12000 字节。

### 工作区搜索

`path` 省略或为空串时取 `.`，可指定工作区内的目录或文件。越界路径、不存在的起点以及途经符号链接或 Windows junction 的路径会报错。遍历按实际条目名称排序后深度优先进行，跳过链接、junction 和特殊文件。`.git`、`.cache`、`node_modules` 目录始终剪枝，包括显式路径及其工作区内祖先。

`respect_gitignore` 默认 `true`，设为 `false` 即关闭规则加载。规则从工作区根开始逐层生效，目录进入后才加载该层 `.gitignore`。模式区分大小写，带首部或中部 `/` 时相对规则目录锚定，其余按文件名匹配，尾部 `/` 仅匹配目录。支持 `*`、`?`、`**`、字符类、`[!x]`、`\` 转义和 `!` 否定。同层最后匹配的规则生效，子层可覆盖祖先规则，被剪枝目录内的文件无法通过否定规则恢复。超 1 MiB、非 UTF-8、含 NUL、链接或不可读的规则文件整份跳过，畸形模式逐行跳过。每份坏规则文件计一次 `ignore_errors`。规则只读取 `.gitignore`，Git 索引、全局规则和 `.git/info/exclude` 不参与。

glob 的模式相对搜索起点匹配，单文件起点的相对名为 `.`。grep 对最多 1 MiB 的 UTF-8 文本按行匹配，含 NUL 的文件会跳过，每条正文预览最多保留 1000 字节的完整 UTF-8 前缀。`matches` 分别返回绝对路径或 `绝对路径:行号:正文`，行号从 1 开始，零命中返回 `null`。

报告始终返回所有计数。`scanned_files` 统计通过过滤的普通文件，`skipped_ignored` 将每个剪枝目录计为一条，`skipped_non_regular` 统计链接和特殊文件，`skipped_unreadable` 统计取元数据、列目录或读正文失败的条目。`skipped_oversized` 和 `skipped_non_text` 分别统计 grep 跳过的超大文件与非文本文件。

`limit` 默认 100，接受 1–1000 的整数，越界回到默认。达到命中上限立即记录 `match_limit`，遇到第 10001 个合格文件时停止并记录 `scan_limit`。最终 JSON 超过输出上限时从尾部减少命中，保留计数和已有原因，并记录 `output_limit`。`truncated` 表示 `truncation_reasons` 非空，结果完整时原因为 `[]`。零命中和正常截断均返回成功报告，参数、路径边界、工作区打开失败及取消走错误通道。

### 命令与网页

shell 在 Windows 优先用 pwsh，回退 powershell.exe；其他系统用 sh。合并输出保留开头 / 结尾各 24000 字节，中间截断；运行中最多每 250 毫秒发送一次有界进度，非零退出码作为结果返回，超时 / 取消附加 error。网页请求超时 30 秒，搜索 / 提取响应上限为 2 / 4 MiB，提取正文最多 24000 字符；URL 必须是无 userinfo 的绝对 HTTP(S) 地址。

HTTP 读取超限会返回明确错误，搜索响应必须完整。web_extract 允许提取已读取的网页前缀，响应超限或正文被裁剪时返回 `truncated: true`；这是提取结果的一部分，与 Registry 对最终工具输出的限额分别生效。

源码见[文件](../../internal/tools/files.go)、[工作区搜索](../../internal/tools/search.go)、[忽略规则](../../internal/tools/gitignore.go)、[shell](../../internal/tools/shell.go)、[网页](../../internal/tools/web.go)、[网页搜索后端](../../internal/tools/web_helpers.go)和 [HTTP 请求](../../internal/tools/http.go)。

## 技能、问答与子任务

| 工具 | 参数 | 模式 / 注册条件 | 用途 |
| --- | --- | --- | --- |
| `skills_list` | 无 | 两者；skills 启用 | 列出技能 ID、描述和来源 |
| `skill_view` | `id`；（`file_path`） | 两者；skills 启用 | 读取[技能正文或目录内文件](skills.md) |
| `ask_user` | `question`；（`options`、`multiple`） | 两者；仅 TUI | 非空问题，最多 12 选项，同步等待回答，多个子任务问题在 TUI 排队 |
| `task` | `prompt`；（`kind`、`task_id`、`independent`） | 两者；task 启用且仅父会话可用 | 新建或续接叶子子会话，默认 kind=general |

`ask_user` 开始等待时暂停共享的有效耗时计时，最后一个问题结束后恢复计时。根问题可等待超过 10 分钟，子问题受外层 `task` 的 10 分钟截止时间约束。Esc、Ctrl+C 和 Engine 关闭会取消等待。

task 的 kind 可选 general / explore / web。关闭 web 后 schema 不提供 web，续接已有 web 子会话也会拒绝。explore 固定 plan，其余继承父模式。续接只能使用当前父会话的 task_id，kind 保持不变。同步返回 task_id、result 和可选 error。子会话是叶子，消息独立保存，消耗本轮共享预算。只有较大、目标独立、文件不重叠的任务才应设 independent=true。连续独立 task 最多两个并行，整段结束后按声明顺序保存，再执行后续工具。串行工具完成后立即保存。保存失败或取消时保留已执行项的真实结果，并为未派发项尝试补写 `not_executed`。子结果文字最多 10000 字节，主 Agent 统一收尾。模型选择见[配置](configuration.md)。

源码见[装配入口](../../internal/agent/features.go)、[技能](../../internal/agent/feature_skills.go)和[子会话](../../internal/agent/feature_task.go)。

## MCP

| 工具 | 参数 | 模式 / 注册条件 | 用途 |
| --- | --- | --- | --- |
| `mcp_<服务名>` | （`tool`、`arguments`） | agent；MCP 启用且配置对应服务 | 省略 tool 列出远端工具，否则调用工具；arguments 默认 `{}` |

MCP 在首次调用时连接，同一会话 / 服务复用连接；初始化限时 15 秒，调用失败后关闭失效连接；stdio 调用超时或取消会关闭管道、终止进程树并等待回收，Engine 退出时统一关闭。子任务结束后保留连接，便于 task_id 续接时继续使用服务端状态。连接缓存锁只保护缓存读写，启动、握手和关闭在锁外执行。stdio 在会话工作区启动并应用配置的 env，远端支持 HTTP / SSE。Plan 不请求 MCP 工具列表。

stdio 消息和远端 JSON 响应最多 8 MiB；SSE 单行最多 4 MiB，单个事件的 data 行累计最多 8 MiB。响应按请求 ID 匹配，成功结果与远端错误必须明确区分；缺少结果、null 结果或错误与结果同时出现时返回协议错误。旧式 SSE 断流后，等待事件响应的调用优先接收已排队的匹配结果，否则立即返回断流原因；关闭连接会中断阻塞读取，不自动重连。

源码见 [MCP 复用](../../internal/agent/mcp.go)、[MCP stdio](../../internal/mcp/stdio.go)和 [MCP 远端](../../internal/mcp/remote.go)。
