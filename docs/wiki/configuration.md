# 配置与模型

源码：[类型](../../internal/providerconfig/types.go)、[启动快照](../../internal/providerconfig/snapshot.go)、[解析](../../internal/providerconfig/resolve.go)、[chat 设置](../../internal/providerconfig/settings.go)。另见[配置示例](../../configs/agent.json.example)和 [JSON Schema](../../configs/agent.schema.json)。

## 加载与密钥

- 持久和临时 TUI、轮次 CLI 都使用 `STARSCODE_HOME` 指定配置目录，默认 `~/.starscode`。相对路径基于启动目录。`--config-dir` 是内部 `core serve` 的专用参数。provider 配置只从配置目录加载。
- 优先 `agent.local.json`，其次 `agent.json`，两者不合并。JSON 解码最多读取 1 MiB，拒绝未知字段和多个顶层值。
- 可选 `<config>/env` 使用 `KEY=value`，支持行首注释、`export ` 和一层引号，不执行 shell 展开。文件内容解析为本次加载的私有查找表，宿主进程环境保持原样。解析 Native 的 Provider、MCP 和 Web 配置中的 `{env:NAME}` 时，优先采用非空进程环境值，其次查表。[env 文件加载](../../internal/providerconfig/envfile.go) · [引用解析](../../internal/providerconfig/resolve.go)
- 用 `starscode config validate` 补齐缺失的配置模板。首次启动持久 Core 或建立临时 Core 时只读检查已有配置。缺少配置时，提示在目标 `STARSCODE_HOME` 执行 `starscode config validate`。[首次启动](installation.md#首次启动)
- provider 的 `apiKey` / `headers`、MCP 的 `env` / `headers`、当前搜索后端的 `searxng_url` / `tavily_key` 支持整个值为 `{env:NAME}` 或 `{file:path}`。相对文件基于配置目录，不支持嵌入字符串，认证头的引用值应包含完整 `Bearer ...`。凭证校验分三个时点：进入 Core TUI 时只需已有可读配置文件（或直接连接已运行的 Core），即使主模型缺密钥也可进入界面查看根树；通过 `Ctrl+L` 或 `/model` 暂存选择时，缺凭证的可选 Native 模型仍可暂存合法引用；当 Core 实际加载快照或解析该模型时（如发起轮次或交接预览），主模型或已启用功能缺凭证会阻止快照加载，其他缺凭证模型则返回明确解析错误。
- Core 在首次需要解析轮次选择的操作（包括发起轮次或交接预览 `prepare_handoff`）时读取 JSON、环境和密钥引用。读取成功后，同一代 Core 的 Engine 共用快照（即使该次交接预览最终放弃），其中也保存各模型不可用的原因。修改已加载的 JSON 或密钥后需重启 Core。禁用的 web / MCP 不解析专用密钥引用，未知 JSON 字段会报错。适配器按模型引用惰性创建。已启用的技能在每次运行开始发现，正文按需读取。[Core 生命周期](architecture.md#core-生命周期) · [文件技能](skills.md#文件技能)

TUI 可先连接已有 Core。模型选择器和 Native 补全从同一配置目录只读加载本地候选，读取失败时仍可手输模型，并通过已有 Core 查看轮次、发送消息及应答已协商的待项。轮次配置由 Core 校验。[TUI 使用说明](usage.md#tui-操作)

全局 `<config>` 和项目 `<workspace>/.starscode` 各可放置默认 `AGENTS.md`，并用各自的 `agents/index.json` 配置 Provider 实例、完整模型引用和任务角色的规则。规则在每次根轮或子任务调用时读取。[运行规则](skills.md#运行规则) · [规则索引 Schema](../../configs/agents-index.schema.json)

`starscode config validate` 使用同一套启动快照规则。主模型和已启用功能依赖通过时返回成功，其他模型的不可用原因写入 stderr；这只确认本地配置解析，不验证远端认证或模型能力，也不逐个创建适配器。未使用模型的缺失凭证可以保留，但 JSON 结构错误、未知字段、非法任务角色名或模型用途槽引用格式错误仍会拒绝加载。

运行快照在构建模型列表时解析模型引用，主模型与已启用模型用途槽的校验复用同一结果。离线 `starscode models` 使用模型引用列表，涵盖主模型、用途槽模型和 provider 目录模型，无需解析密钥。用途槽模型包括仅由用途槽引用的透传模型。 [ListModelRefs](../../internal/providerconfig/load.go)

## 顶层与 provider

| 顶层字段 | 用途 |
| --- | --- |
| `$schema` | 编辑器提示，程序不下载 schema |
| `model` | 新会话默认模型 `provider/model` |
| `provider` | 按 ID 命名的 HTTP Provider 和官方 Agent 实例 |
| `models` | 可选的模型用途槽 `subagent`、`compact`、`web` |
| `roles` | 可选的自定义任务角色名数组 |
| `chat` | 运行上限、压缩、技能、子任务、模板和网页设置 |
| `mcp` | MCP 总开关与服务配置 |

模型引用只按第一个 `/` 分隔，`router/vendor/model` 对应 provider `router`、模型 key `vendor/model`。每个 `provider.<id>` 使用下列两种形状之一，同一配置可同时声明 HTTP Provider 和官方实例。

### HTTP Provider

HTTP 条目必填 `options` 对象并在其中提供 `baseURL`。`type: "claude"` 表示 Anthropic Messages HTTP 协议。HTTP Provider 的模型目录为空时透传模型段，非空时必须命中目录。

| `provider.<id>` 字段 | 含义 / 默认值 |
| --- | --- |
| `protocol`、`type` | [协议及别名](provider-protocols.md)；默认 `openai-chat`，同时填写时必须等价 |
| `options.baseURL` | 必填，绝对 HTTP(S) API 基址 |
| `options.apiKey` | 可选密钥，认证方式由协议决定 |
| `options.completionPath` | 覆盖默认请求路径 |
| `options.responseFormat` | 仅 Chat：`auto`（默认）、`json_schema`、`json_object` |
| `options.anthropicVersion` | Anthropic 版本头，默认 `2023-06-01` |
| `options.headers` | 自定义请求头，覆盖同名默认头 |
| `models` | 以下模型目录项 |

| `provider.<id>.models.<key>` 字段 | 含义 / 默认值 |
| --- | --- |
| `name`、`id` | 显示名、实际 API 模型 ID；id 省略时用引用的模型段 |
| `responseFormat` | 覆盖 provider 的 Chat 格式设置 |
| `temperature` | 0–2，省略时不传 |
| `maxTokens`、`limit.output` | 非负输出上限；maxTokens 为 0 才采用别名，均为 0 则取目录上限、16384 和窗口四分之一的最小值；目录无输出上限时用 4096 |
| `contextWindow`、`limit.context` | 非负上下文窗口；contextWindow 为 0 才采用别名，均为 0 则查模型目录 |
| `reasoningEffort` | 仅 Chat / Responses；取值由服务支持情况决定 |
| `nativeCompaction` | 默认 false；仅 Responses，确认服务支持 `/responses/compact` 后设 true |

目录查询使用实际模型 ID，未命中时窗口回退为 32768 tokens；应按服务限制显式填写。窗口用于本地估算，不发送给 API。输出上限必须小于窗口；未知模型的默认值是保守预算，不代表服务实际能力。参数映射和结构化输出限制见[协议说明](provider-protocols.md)。

主对话请求使用已解析的输出上限。文本摘要请求最多生成 2048 tokens，compact 模型有更小的正输出上限时使用该值。对已知窗口，先扣除该请求的输出上限，剩余容量记为 `A = max(0, contextWindow - MaxOutputTokens)`。默认留白为输出上限夹在 1024 到 8192 之间后与 `floor(A / 4)` 取较小值，扣除留白即可得到可用输入 `U`。本地打包按实际输入用量校准该容量。见[上下文与压缩](architecture.md#上下文与压缩)。

### 官方 Agent 实例

官方条目接受 `driver`、`executable` 和可选的 `env`，ACP 另接受 `acp_profile`。这些字段与 HTTP 条目的 `type`、`protocol`、`options` 和 `models` 互斥。官方实例 ID 须匹配 `^[a-z][a-z0-9_-]{0,63}$`，并排除 `con`、`prn`、`aux`、`nul`、`com1`–`com9` 和 `lpt1`–`lpt9`。ID 对应模型引用首段和运行规则的 Provider 键。重复 ID、混用形状、未知字段（包括 `args` 和 `auth_dir`）、缺少必填字段及官方字段的显式 `null` 均会导致 `config_error`。[实例校验](../../internal/providerconfig/official.go) · [配置示例](../../configs/agent.json.example)

| 字段 | 约束 |
| --- | --- |
| `driver` | 必填，取 `codex`、`claude` 或 `acp` |
| `executable` | 必填，本机安装的绝对路径且无 `..` 路径段。Codex 和 Claude 也分别接受固定裸名 `codex`、`claude`。ACP 必须使用绝对路径 |
| `acp_profile` | 仅 `driver: "acp"` 可填，目前唯一支持 `"kimi-code"`。省略可通过配置校验，启动 ACP 轮次前会因缺少已验证的认证目录映射返回 `config_error` |
| `env` | 可选对象，键仅为 `LANG`、`LC_ALL`。值可用字面量或完整的同名引用 `{env:LANG}`、`{env:LC_ALL}`。同名引用只读宿主启动时捕获的变量，缺少该变量时装配报错。跨名引用、文件引用和其他环境变量均被拒绝 |

裸名只在宿主启动时捕获并清洗的绝对 `PATH` 目录中查找。装配检查候选路径及链接最终目标，排除工作区、Git 工作树与管理目录、认证子树、系统桌面和临时目录。Windows 要求可直接启动的 `.exe`。Linux 和 macOS 要求可执行普通文件，脚本须使用通过核验的非 shell 解释器。装配交付解析后的绝对程序路径。[程序定位](../../internal/platform/agentenv/executable.go)

认证目录由宿主固定推导为 `<config>/platform/v2/auth/<driver>/<id>/`。`auth` 子树与工作区不得相互包含，实例目录须位于 Git 工作树、Git 管理目录、系统桌面和临时目录之外。首次装配时按需创建，复用前逐段校验目录并检查已知认证入口，拒绝链接、重定向和权限不符的条目。`--ephemeral` 模式在访问目录和探测程序之前拒绝官方实例，包括已存在登录资料的实例。[装配与认证隔离](architecture.md#官方实例环境与认证隔离)

`starscode config validate` 可接受仅声明官方实例的合法配置。程序定位和认证目录检查在装配时执行。生产 Driver 为 `native`（默认）、`codex`、`claude` 和 `acp`，Native 模型由 HTTP Provider 解析。

在 `provider` 内可声明 `"codex-work": {"driver": "codex", "executable": "codex", "env": {"LANG": "C"}}`。使用 Codex 时，在协商 `turn_selection` 的本机 IPC 连接上将 `start_turn.driver` 设为 `codex`，并通过 `model` 提供完整模型引用。若引用为 `codex-work/vendor/model`，Core 选择 `provider.codex-work`，将 `vendor/model` 交给 app-server。Codex 要求本机官方 `codex-cli 0.171.0`、持久化运行、`agent` 模式、`mcp.enabled=true` 和 `chat.max_iterations=0`。登录凭据和 MCP OAuth 凭据使用实例目录内的文件存储。[Codex app-server 驱动](architecture.md#codex-app-server-驱动)

#### Claude Code 实例

在 `provider` 内声明 `"claude-work": {"driver": "claude", "executable": "claude"}`。使用本机官方 Claude Code `2.1.332`，其登录资料由 CLI 在 `CLAUDE_CONFIG_DIR=<config>/platform/v2/auth/claude/claude-work/` 对应的实例认证目录中管理。持久化运行才可装配该实例，`--ephemeral` 返回 `config_error`。[认证隔离](architecture.md#官方实例环境与认证隔离) · [版本校验](architecture.md#claude-code-官方-cli-驱动)

在协商 `turn_selection` 的本机 IPC 连接上设置 `start_turn.driver = "claude"`，并在 `start_turn.model` 填写 `claude-work/<模型名>`。完整引用按第一个 `/` 拆分，前缀须匹配声明为 `claude` 的实例，填写 `start_turn.provider` 时也须与前缀一致。引用两段均须为非空 UTF-8，且无首尾空白。模型段不得以 `-` 开头或含控制字符，余下内容原样传给 `--model`。非法引用返回 `invalid_selection`，实例缺失或 Driver 不匹配返回 `config_error`。普通续轮用树 ID 作为 `session_id` 并沿用绑定的实例和模型，变更官方实例或模型走根轮交接。[引用校验](../../internal/driver/selection.go) · [Claude 模型名校验](../../internal/driver/claude/driver.go) · [根轮选择](../../internal/core/selection.go) · [根轮交接](architecture.md#根轮交接与后端切换)

轮次要求 `agent` 模式、Core 人工交互桥、`chat.max_iterations=0`，以及包含 `FileWrite | Shell | MCP` 的有效权限，因此须启用 `mcp.enabled`。Claude 进程的 MCP 服务限于有 `Task` 权限时注册的宿主工具。关闭 `chat.task.enabled` 或将新树的 `chat.task.max_depth` 设为 `0` 时，Claude 根轮只注册内置工具。续接时保留原工具注册权限。`chat.max_duration` 约束根轮及子任务的有效耗时，等待人工应答仅暂停发起调用的计时，`start_turn.timeout_ms` 及继承的绝对截止继续按墙钟推进。持久 TUI 可在模型选择器选择官方实例，CLI 使用 `run --driver` 指定后端。[Claude 原生审批与提问](architecture.md#claude-原生审批与提问) · [Core 人工交互](architecture.md#core-人工交互) · [TUI 使用说明](usage.md#tui-操作)

#### Kimi Code ACP 实例

在 `provider` 中加入下例的 `kimi-work` 条目，并将 `executable` 替换为本机安装的原生程序绝对路径。下例使用 Windows 路径，Linux 和 macOS 上可写成 `/opt/kimi-code/kimi-code` 这样的绝对路径。装配锁定官方 Kimi Code CLI `2.9.1`，核验 Windows、Linux 和 macOS 各自的 `amd64`、`arm64` 原生二进制 SHA-256。[配置 Schema](../../configs/agent.schema.json) · [版本与平台哈希](../../internal/platform/agentenv/acp.go)

```json
{
  "kimi-work": {
    "driver": "acp",
    "acp_profile": "kimi-code",
    "executable": "C:/Tools/kimi-code/kimi-code.exe"
  }
}
```

认证根为 `<config>/platform/v2/auth/acp/<id>/`。宿主用固定的 `acp` 子命令启动程序，将 `KIMI_CODE_HOME` 指向该目录，设置 `KIMI_CODE_NO_AUTO_UPDATE=1`，并应用最小白名单环境。装配拒绝 Kimi 可读取的机器策略和外部项目配置，包括项目 MCP、指令、Agent 与技能入口。关联的主检出及工作区相关目录也纳入检查。实例认证根内出现 `mcp.json` 也会阻止启动。[认证隔离](architecture.md#官方实例环境与认证隔离) · [启动装配](../../internal/platform/agentenv/prepare.go) · [外部配置校验](../../internal/platform/agentenv/kimi_policy.go) · [实例认证入口](../../internal/platform/agentenv/kimi_credentials.go)

用户在工作区外的中立目录复用该实例的隔离环境，独立执行 `<exe> acp --login` 完成登录。会话绑定收到 JSON-RPC `-32000` 时，Driver 返回脱敏的 `auth_required`，以实例 ID、profile、锁定版本和固定登录指引生成诊断。[登录诊断](../../internal/platform/agentenv/acp.go) · [错误映射](../../internal/driver/acp/process.go) · [绑定诊断](../../internal/driver/acp/driver.go)

在协商 `turn_selection` 的本机 IPC 连接上，将 `start_turn.driver` 设为 `acp`，`start_turn.model` 填写 `kimi-work/<模型 ID>`。模型引用只按第一个 `/` 拆分。若填写 `start_turn.provider`，须与引用的实例前缀一致。续轮以树 ID 作为 `session_id`，沿用同一实例和完整模型引用，改动任一绑定返回 `binding_mismatch`。CLI 使用 `starscode run --driver acp --model "kimi-work/<模型 ID>" "任务"` 通过本机 Core 发起 ACP 根轮。[根轮选择](../../internal/core/selection.go) · [本机 IPC 线协议](architecture.md#本机-ipc-线协议)

轮次要求 `agent` 模式、Core 审批桥、`chat.max_iterations=0` 和恰为 `FileWrite | Shell | MCP` 的有效权限。`mcp.enabled` 须为 `true`，ACP 发送空的 `mcpServers`，无宿主任务 MCP 注册。当前 profile 要求本轮解析出的 StarsCode 规则为空，续接时还须有已提交的空规则证据。[ACP 模型与规则](architecture.md#acp-模型与规则) · [ACP 工具与审批](tools.md#acp-工具与审批)

## 模型角色

顶层 `models` 按用途配置默认模型，值为 `provider/model`，空值视为未配置。主模型由顶层 `model` 指定，填写 `models.main` 会导致配置加载失败。

| key | 用途 | 未配置时 |
| --- | --- | --- |
| `subagent` | 非 web 子会话的默认模型及 web 子会话的回退 | 父会话模型 |
| `compact` | 通用摘要压缩 | 当前会话模型 |
| `web` | web 子会话 | subagent → 父会话模型 |

加载快照时解析已启用功能对应的用途槽凭证和模型设置。`models.subagent` 受 task 控制，`models.web` 需要 task 和 web 均启用，`models.compact` 受 `chat.compaction.enabled` 控制。未配置的用途槽按表回退。需要通用摘要时，配置的 compact 模型不可用会报错。

新子会话显式指定的 `task.model` 优先于用途槽。续接子会话保留已绑定模型。网页搜索后端由 `chat.web.search` 控制。CLI / TUI 模型选择规则见[使用说明](usage.md)。

## 任务角色

顶层 `roles` 是可省略的字符串数组，例如 `"roles": ["reviewer"]`。名称区分大小写，须匹配 `^[a-z][a-z0-9_-]{0,63}$`。非法名称、重复条目以及使用内置保留名 `general`、`explore`、`web` 都会导致配置加载失败，Core 返回 `config_error`。[角色校验](../../internal/providerconfig/resolve.go)

自定义任务角色可通过 Core 的 `start_turn.role` 或工具的 `task.kind` 选择，沿用所在节点的默认模型和权限计算。新根和新子任务默认 `general`，`explore` 始终只读。`web` 是子任务角色，需同时启用 task 和 web。[轮次准入](architecture.md#driver-生命周期与轮次准入) · [子任务工具](tools.md)

## chat

以下字段相对于 `chat`；均可省略，模板项的 template 除外。

| 字段 | 默认值 | 约束 |
| --- | --- | --- |
| `max_iterations` | `0` | 整数 0–256。省略或设为 0 时不限步数。正数限制 Native 本次提交共享的逻辑模型请求数，Core 对 Codex、Claude 和 ACP 调用拒绝有限步数 |
| `max_duration` | `"30m"` | Go duration 字符串，范围 1 秒至 24 小时（含边界），如 `"1.5s"`、`"1m30s"`。人工交互期间仅暂停发起调用的有效耗时 |
| `repeat_limit` | `3` | 整数 2–8。相同工具批次连续达到此次数，或两个不同批次交替达到此对数，结束当前 Native 会话运行 |
| `compaction.enabled` | `true` | 控制 Native 自动压缩和超限重试。基础上下文打包始终启用 |
| `skills.enabled` | `true` | 技能发现、有界提示词目录、工具、补全和技能 slash 展开。规则与 `chat.commands` 独立可用 |
| `task.enabled` | `true` | 子任务工具和委派提示 |
| `task.max_concurrency` | `2` | 整数 1–16。同一 Core 代次内所有工作区和任务树共用这些执行槽，由同一 FIFO 队列发放 |
| `task.max_depth` | `5` | 整数 0–8。根深度为 0，设为 0 时只允许根节点 |
| `task.max_tree_nodes` | `128` | 整数 1–256。Core 按节点 ID 跨轮去重计数，包含根节点 |
| `web.enabled` | `true` | 内置网页工具、web 子任务入口及搜索后端初始化 |
| `commands.<name>.description` | 空 | 模板说明 |
| `commands.<name>.template` | 必填 | 非空，最多 8000 字符；见[模板规则](skills.md) |
| `web.search` | `ddg` | `ddg`、`searxng`、`tavily` |
| `web.searxng_url` | 空 | searxng 必填 HTTP(S) 基址，无 userinfo；末尾追加 `/search`，勿带尾斜杠或查询参数 |
| `web.tavily_key` | 空 | tavily 必填密钥 |

省略 `chat`、使用 `chat: null` 或省略单项时使用默认值。三个运行上限字段的显式 `null` 和错型值都会报错。Native 每次用户提交新建预算，父会话、子任务和自动压缩共享。TUI 的 `/compact` 仅提示使用自动压缩。Codex、Claude 和 ACP 根轮受 `max_duration` 和已设置的 IPC 墙钟截止约束，子任务受祖先余量及更早的截止约束。[执行流程](architecture.md#执行流程) · [Core 任务树准入](architecture.md#core-任务树准入) · [本机 IPC 线协议](architecture.md#本机-ipc-线协议)

启动快照会校验 `chat.task.max_concurrency`、`chat.task.max_depth` 和 `chat.task.max_tree_nodes`，包括 `chat.task.enabled` 为 `false` 时。显式 `null`、非整数或越界值会导致配置加载失败，Core 返回 `config_error`。深度和节点数在树的首个新格式根轮冻结。执行槽数量取自本代 Core 的配置快照，重启后按新快照调度已有树的新轮次。[Core 任务树准入](architecture.md#core-任务树准入) · [执行槽调度](architecture.md#core-执行槽调度)

启用技能后，提示词目录额度由本轮初始输入预算和工具定义大小计算。完整目录可通过技能工具及显式技能命令访问。见[技能目录额度](skills.md#文件技能)。

关闭可选能力会跳过对应装配与工具注册。已有会话与迁移历史继续保留。

## MCP

`mcp.enabled` 默认为 true。设为 false 时不校验服务依赖、不解析其密钥、不注册工具或创建连接；JSON 字段和类型仍严格解码。

每个服务位于 `mcp.servers.<name>`，名称只含字母、数字、`_`、`-`。

| 字段 | 用途 |
| --- | --- |
| `type` | `stdio`、`http`、`sse`、`remote`；运行时另接受 local 作为 stdio 别名；省略时有 command 则 stdio，仅有 url 则 remote |
| `command`、`args`、`env` | stdio 的程序（必填）、参数数组、环境覆盖值 |
| `url`、`headers` | 远端必填的绝对 HTTP(S) URL、请求头 |

`http` 使用 Streamable HTTP；`sse` 使用 HTTP+SSE；`remote` 先尝试前者，仅在确认不受支持时回退。首次调用时连接，按会话 / 服务复用，失败连接失效，Engine 退出时关闭；连接初始化限时 15 秒。stdio 调用取消或超时时关闭管道、终止进程树并等待回收；下次调用重新连接。plan 禁止连接和调用，见[工具](tools.md)。

## 模型元数据

启动从 `<config>/cache/models.dev.json` 或内嵌快照读取窗口等限制，不联网刷新。内嵌快照保留模型 ID、上下文窗口和输出上限，旧版全量缓存可继续使用。缓存须能解析、大小不超过 2 MiB、条目数不少于内嵌目录。`starscode models refresh` 显式下载并尝试保存缓存，不改 provider 模型配置、不验证密钥。`starscode models` 与启动快照共用模型引用收集，按 ID 去重排序。列出模型时无需密钥，也不加载完整启动快照。 [模型引用列表](../../internal/providerconfig/load.go)

内嵌快照刷新脚本保留 `id`、`limit.context` 和 `limit.output`，校验模型 ID 和 `int64` 上限。最终目录至少有一个正上下文窗口才会原子替换快照。零窗口条目也会保留，查询未命中正窗口时回退默认值。 [刷新脚本](../../scripts/refresh-modelcatalog.sh) · [模型目录](../../internal/modelcatalog/) · [刷新运行时缓存](../../internal/modelcatalog/refresh.go)
