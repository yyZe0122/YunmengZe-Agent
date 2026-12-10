# 会话存储

持久 TUI 和轮次 CLI 使用 `<config>/platform/v2/trees/` 下的任务树。Core 换代时从树日志重放运行状态与生效绑定。Core 的 Native Store 位于 `<config>/platform/v2/native-sessions/<sha256_hex(session_id)>/`，按绑定的私有会话 ID 恢复模型上下文。此目录名由完整会话 ID 的小写 SHA-256 得出。[Core 生命周期](architecture.md#core-生命周期)

`starscode tui --session T` 按当前工作区打开 v2 根树视图并等待输入；`starscode run --session T "任务"` 则在该工作区的已有根树上直接发起新轮。TUI 的会话选择器显示工作区最近活跃的最多 50 棵根树。指定轮次可用 `/resume T R` 查看，或用 `starscode attach T R` 跟随。子会话由原父节点通过 `task_id` 续接。[CLI 与 TUI 使用说明](usage.md)

旧命令 `starscode sessions` 与 `starscode sessions check` 读取 `<config>/sessions/<sha256_hex(session_id)>/` 中的 v1 文件。旧列表最多显示 200 条主会话，按更新时间倒序排列，时间相同时按 ID 升序。Native Store 与旧 Store 使用下述会话文件格式。

| 文件 | 用途 |
| --- | --- |
| `events.jsonl` | 权威追加日志，每行是 UTF-8 JSON，包含格式版本 `v: 1`、事件和事件内容的 CRC32C。 |
| `meta.json` | 可重建的缓存。保存会话小元数据、最后消息 ID、已覆盖字节偏移和边界 CRC、最近摘要和锚点偏移。缓存自身也有 CRC32C。 |
| `turn.lock` | 会话运行和配置更新使用的互斥锁。 |
| `io.lock` | 追加、截断和测量读取边界时短暂持有的锁。 |

日志记录创建、配置、消息和摘要事件。每个会话的消息 ID 从 1 严格递增，消息保存正文、工具调用、提供方回放块与用量。空标题取首条非空用户正文的前 80 个 Unicode 码点。创建、配置和消息使用 UTC RFC3339Nano。追加消息和配置变更推进列表时间。通用压缩记录文字摘要和锚点，原生压缩还保存完整回放窗口。摘要更新保留列表时间和原消息。

## 临时会话

`starscode tui --ephemeral` 和 `starscode run --ephemeral` 各有一个进程内 Native Core，树日志和 Native Store 均在内存中。临时模式只读现有配置，不创建树目录、会话目录、端点锁或运行日志，退出时释放内存且无接管提示。临时 TUI 的 `/new`、`/sessions`、`/resume` 共用该实例。临时 TUI 启用根任务和子任务的 `ask_user`，临时 CLI 默认关闭。工作区工具权限由 `--mode` 控制。[内存树日志](../../internal/session/tree_memory.go) · [内存会话存储](../../internal/session/memory.go) · [临时 Core](../../internal/core/ephemeral.go)

## 写入、恢复与检查

文件存储和内存存储在写入前校验文本的 UTF-8 以及回放数据的 JSON，文件存储还会校验编码后的事件行。新会话先在临时目录写入并同步日志和锁文件。Linux 和 macOS 准备会话根目录时从内到外同步新建目录和最近已存在的祖先目录，根目录已存在时同步自身和父目录。重命名发布前同步临时会话目录，发布后再次同步会话根目录。Windows 使用带 `MOVEFILE_WRITE_THROUGH` 的 `MoveFileEx` 在会话根目录内重命名发布目录。

上述断电耐久性要求单机本地文件系统正常执行同步，且配置根目录及其祖先目录已经稳定落盘。首次新建多级配置目录（如嵌套 `STARSCODE_HOME`）后随即发生整机掉电时，首个会话目录项可能丢失。

写入先追加并同步日志。上下文仍有效时，再通过同目录临时文件原子发布缓存。缓存缺失或失配时从日志重建内存视图。缓存落后且边界有效时只重放后续记录。缓存发布失败或跳过时，已同步的记录可继续读取。完整摘要和回放保存在日志中，按缓存偏移读取。

写者持有 `io.lock` 排他锁，直到追加并同步成功，或完成失败后的截断和同步。修复无换行的尾部片段也在此锁下进行。读者持共享锁测量到最后一个完整换行，随后释放锁并读取该范围。缺少 `io.lock` 的旧会话仍可只读检查，首次追加或截断时创建锁文件。

读取遇到完整坏行、CRC32C 失配或越序消息时返回会话和字节偏移。`starscode sessions check` 只读扫描全部会话，校验事件版本、CRC32C、JSON、消息顺序、摘要锚点与缓存偏移，并报告残缺尾行。缺失缓存或一致但落后的缓存可由日志恢复，完整性检查通过。

Native 主循环按消息 ID 读取摘要锚点后的历史。TUI 通过 `root_view` 取得根轮状态和有界回复节选，再从 `head_seq` 订阅提交后的事件。[首屏回放与确认](#首屏回放与确认)

## 会话锁与工具结果恢复

Linux 和 macOS 使用 `flock`，Windows 使用 `LockFileEx`。同一会话的运行和模式或模型更新互斥。运行中的追加和摘要写入须携带当前锁持有人的 token。关闭 Store 会中断正在等待 `io.lock` 修复尾行的取锁操作，释放 `turn.lock` 后才返回。正常结束时释放锁，进程崩溃时由内核回收。

主循环取得锁后，从摘要锚点之后倒查尾部工具批次，按原调用顺序为缺失 ID 补写 `outcome_unknown`。恢复中断后再次运行时继续补写剩余 ID。`outcome_unknown` 表示外部副作用未知。因前序保存失败而跳过的调用记录为 `not_executed`。日志保留实际追加顺序。常规模型请求和 Responses 原生压缩在请求视图中按原调用顺序配对工具结果。[请求视图](../../internal/contextpack/repair.go)

## v2 树事件日志

内部 `session.TreeLog` 按树存储事件。持久 CLI 的 Core 用 `OpenTreeLog(configDir)` 打开 `<config>/platform/v2/trees/<tree_id>/`，构造和打开重放时均无需创建目录。临时 Core 用 `NewMemoryTreeLog()` 启用进程内存储。

| 文件 | 格式或用途 |
| --- | --- |
| `events.jsonl` | 每行以 LF 结束，外层为 `{"v":2,"crc":"…","event":{"seq":1,"at":"…Z","type":"example","payload":null}}`。事件序号从 1 连续递增，时间使用以 Z 结尾的 UTC RFC3339Nano。 |
| `commit.json` | 提交标记为 `{"v":2,"crc":"…","head":{"seq":N,"end":B}}`。已提交事件为序号 1 至 N，B 是第 N 行换行后的字节偏移。 |
| `io.lock` | 固定的单树跨进程锁文件。Linux 和 macOS 使用 `flock`，Windows 使用 `LockFileEx`。 |

两个 CRC32C 都是八位小写十六进制，分别覆盖落盘的 `event` 或 `head` 的原始 JSON 值字节。固定字段区分大小写且各出现一次。树 ID 为 32 位小写十六进制字符串，事件类型匹配 `^[a-z][a-z0-9_.-]{0,63}$`。载荷须为一个 UTF-8 JSON 值，可以是 `null`。原始载荷和最终事件行各限 256 KiB，行长含 LF。

`Append` 每次写入一条事件，预期序号须等于当前提交序号，建树时须为 0。`AppendEvent` 返回同一次追加的事件序号、时间戳、类型与实际载荷。首条事件、提交标记和锁文件在同级临时目录中同步，再整体发布。写者核验已提交前缀，在排他锁下复核提交边界和预期序号。如有未提交尾部，先截断并同步，再追加并同步事件，最后原子发布已同步的临时提交标记。Linux 和 macOS 首次发布时同步目录直到配置根，发布后同步 `trees/`，替换标记后同步树目录。Windows 用同卷写穿重命名逐级发布缺失的父目录，再发布树目录。追加时也用同卷写穿重命名替换提交标记。磁盘耐久性依赖配置根及其祖先已稳定落盘、文件系统兑现同步。发布后目录同步失败时返回 `ErrTreeCommitUnknown`。Core 用 `ConfirmEvent` 重读候选行并确认目录发布，成功后才推进 IPC 游标。

`OpenReplay` 在共享锁下读取提交标记并打开只读日志句柄，释放锁后流式校验已提交范围。缺树返回 `fs.ErrNotExist`。正式树缺文件、标记失效或已提交日志损坏时，返回树 ID 和字节偏移，保留文件原样。锁等待服从调用方的取消和截止时间，单次最多 3 秒。各树独立取锁。

`OpenReplay` 从指定序号之后读取，允许游标从 0 至快照的提交序号。每次 `Next` 可请求 1 至 64 条，单页读取最多 16 MiB。后续追加只在更新的快照中可见。取消后保留原游标。内存后端同样校验事件并按预期序号提交，持有自己的载荷副本，打开和分页均为进程内操作。源码见[树事件日志](../../internal/session/tree_log.go)和[磁盘存储](../../internal/session/tree_file.go)。

### 最近树查询

Core 只将首条事件为 `run.started` 的 v2 树纳入最近根查询。它按续接使用的实际目录身份匹配工作区，符号链接和目录别名可指向同一工作区。原址重建和搬迁后另一路径均与原记录失配。最新根按末条已提交事件的 UTC 时间选出，同一瞬间取字典序较小的树 ID。子任务和交接的提交也能推进所属树的活动时间。[工作区匹配](../../internal/core/latest_root.go) · [IPC 查询](architecture.md#最近根查询)

磁盘后端分批枚举正式树目录，按树在现有共享锁下取得提交标记和只读日志句柄，然后释放锁。查询先校验首行，再从提交偏移前最多读取 256 KiB 加一个分隔字节定位匹配树的末行。单行树复用首行并核对提交偏移，偏移之后的尾部不参与。内存后端按树在同一提交边界取得首末行引用，释放锁后解码。同一轮查询内各树的快照独立取得。`latest_root` 只保留当前最佳树，IPC 1.7 的 `list_roots` 共用扫描并保留最近的最多 50 棵健康匹配树。[查询选优](../../internal/session/tree_log.go) · [磁盘读取](../../internal/session/tree_file.go) · [内存读取](../../internal/session/tree_memory.go)

缺失或空的树根目录正常返回无匹配。正式树缺文件、提交标记失效或用到的首末行损坏时，查询继续寻找健康匹配并按 IPC 约定报告损坏。查询全程只读。`OpenReplay` 和追加仍校验完整提交前缀。[提交与回放](../../internal/session/tree_file.go)

`list_roots` 先用首条 `run.started` 核验根的工作区身份。有效首行已排除的树，其末行损坏不计入该工作区。列表的 `partial` 表示存在无法排除的坏树，`truncated` 表示健康匹配超过 50 棵。[列表协议](architecture.md#工作区根列表查询)

### 首屏回放与确认

IPC 1.7 的 `root_view` 按工作区身份和树 ID 查询同一已提交边界上的根轮投影。目录别名可命中，搬迁和原址重建均失配。持久冷树或需同步的空闲树沿用 `status` 的回放路径，校验已提交前缀并忽略标记后的未提交尾部。打开冷树回放时发现提交前缀损坏，直接返回 `storage_error`。Core 用 `ConfirmEvent` 核对最后一条已提交事件，Unix 同步已有的发布目录。确认失败同样返回 `storage_error`，订阅头停留在之前已确认的位置。[首屏查询](architecture.md#根线程首屏查询) · [回放实现](../../internal/core/tree.go)

确认后，Core 用 `Seed` 建立冷树的订阅起点，或用 `Publish` 发布空闲树新增的已确认事件。后续订阅可从查询返回的 `head_seq` 开始。查询只读日志与已有目录，不追加事件，也无需打开 Native Engine 或后端会话。临时 Core 在独立的内存树日志上提供同一查询。[确认实现](../../internal/session/tree_log.go) · [Core 查询实现](../../internal/core/root_view.go)

### 根历史寻址

IPC 1.7 的可选能力 `root_history` 从已提交的 v2 树事件投影根历史。Core 先用首条 `run.started` 核对工作区身份。冷树使用首屏的回放、确认和订阅发布路径。确认后的固定树头可连续翻页，查询期间提交的新轮留给更新的树头。[历史协议](architecture.md#根线程历史查询) · [Core 历史查询](../../internal/core/root_history.go)

磁盘后端在完整校验前缀时建立进程内稀疏索引，记录第 1、65、129 行等行首字节偏移。追加成功后推进索引边界，进入新段时添加行首偏移。已确认树头的每页读取在共享 `io.lock` 下获取只读句柄和提交边界 `(N, B)`，随后从最近索引项定位，在锁外校验事件行的 CRC32C、序号和 LF。最多跨过 63 条定位行并读取 64 条候选事件，固定树头的后续翻页无需全前缀扫描。损坏或取消使整页失败，提交标记后的尾部不可见。内存后端在短锁内取得不可变日志切片，释放锁后按序号直接寻址，临时模式全程在内存中完成。[稀疏索引与分页](../../internal/session/tree_page.go) · [磁盘提交](../../internal/session/tree_file.go) · [内存快照](../../internal/session/tree_memory.go)

### 轮次绑定与规则记录

Core 在根节点的 `run.started` 和子任务的 `driver.event`（`event.type` 为 `task_start`）载荷中写入非敏感 `selection`。它记录 `driver`、`provider`、`model`（完整引用）、`role`、`requested_mode`、`effective_mode`、`effective_permission`（数值掩码）和 `backend_ref`（续接标识）。[选择记录](../../internal/driver/selection.go)

Codex 与 Claude 的宿主 `tree_id` 和子节点 `task_id` 由 Core 分配，`backend_ref` 分别保存独立的官方线程或会话 UUID。新建官方子节点的 `task.admitted` 中 `backend_ref` 为空字符串，随后用 `task_start` 确认实际 UUID 并将子调用投影为 `running`。续接沿用已提交的实例、模型、UUID 和工具权限，官方实例保存模型上下文。冷重放从树日志恢复绑定、用量、规则状态和终态，官方后端身份按 `(driver, provider, backend_ref)` 确定。[官方绑定](../../internal/core/tree_handoff.go) · [子节点起始校验](../../internal/core/tree_scheduler.go) · [冷重放](../../internal/core/tree.go)

ACP 同样使用宿主分配的 `tree_id`。`selection.backend_ref` 原样保存后端会话 ID，须含 1–4096 字节、有效 UTF-8 且无控制字符。具名 ACP 的 `run.started` 另有 `acp_profile` 对象，存放 `name` 和 `version`，当前为 `{"name":"kimi-code","version":"2.9.1"}`。冷重放核验 profile、版本和同一绑定的记录一致性，并从已提交的规则摘要恢复该会话是否始终使用空规则。续接时 Core 核对当前 profile 与已绑定的记录。[会话标识校验](../../internal/driver/acp/driver.go) · [ACP profile 冷重放](../../internal/core/tree_acp.go) · [规则来源投影](../../internal/core/tree_handoff.go) · [普通续轮](../../internal/core/turn.go)

冷重放按已提交的起始事件与交接回执恢复根节点的生效绑定，按子节点的记录恢复初始权限上限，并校验节点绑定、角色、模式及父子权限。部分字段缺失、已记录的选择在后续起始事件中消失，或绑定与权限违反约束时，Core 返回 `storage_error`。[树记录校验](../../internal/core/tree_selection.go)

早期 Core（M1.3）记录可以整体缺少 `selection`。状态查询可直接重放旧树日志，首次实际续接从同工作区的 Native 私有根会话读取已存模式、模型和角色，并在新提交的 `run.started` 补齐选择。[旧根续接](../../internal/core/turn.go)

当前 `run.started` 和子任务的 `driver.event`（`task_start`）在 `selection` 旁保存 `rules` 摘要，上限 64 KiB。`sources` 按层级记录 `level`、作用域内相对路径 `file`、合并后码点数 `merged_runes` 和保留码点数 `kept_runes`。`overrides` 按覆盖顺序记录 `name`、`from`、`to`、`cleared`。`truncated` 标记是否截断，`bytes` 和 `sha256` 取自最终规则文本，`delivery` 记录 `method` 与 `state`。树日志中的规则摘要只含这些字段。[摘要结构](../../internal/driver/rules.go)

Native 的 `delivery.method` 为 `native_system_prompt`，Codex、Claude 和 ACP 为 `driver_input`。非空规则包的初始状态为 `prepared`，空包为 `empty`。非空包的 `rules.applied` 回执记录 `run_id`、`task_id`、`start_seq` 和 `sha256`。提交后，`turn_rules` 将该次起始记录的顶层 `state` 投影为 `applied`，摘要仍反映起始时的 `delivery`。官方轮次的普通输出与宿主任务准入要求规则就绪，Claude 的审批与提问及 ACP 审批也受此约束。[查询与回执校验](../../internal/core/tree_rules.go) · [输出校验](../../internal/core/tree.go) · [交互归属](../../internal/core/tree_interaction.go)

`kimi-code@2.9.1` 的非空规则摘要保持 `prepared`，Core 拒绝该 profile 的 `rules.applied`。空包记录为 `empty`。只有当前绑定的所有已提交起始记录都为空包时，冷重放才可恢复空规则证明。即使非空规则轮未进入推理，只要起始记录已提交，之后的空包也无法恢复这份证明。[空规则证明](../../internal/core/tree_handoff.go) · [规则就绪校验](../../internal/core/tree_rules.go)

M1.3 的历史起始记录可同时缺少 `selection` 和 `rules`，M2.1 的历史记录带 `selection` 但没有 `rules`。两类记录均可冷重放，`turn_rules` 返回 `unrecorded` 状态。从首个带规则摘要的根轮起，根及其子任务的每条起始记录都须带完整摘要。

冷重放从已提交日志验证 CRC32C。Core 在提交和重放时共用校验，检查摘要字段、层级与覆盖链、码点预算、截断标记、字节数和哈希格式，并将回执与当次起始事件的运行、节点、序号和哈希核对。摘要残缺、格式回退及错绑或重复回执均返回 `storage_error`。历史校验只使用当时已提交的记录。[树记录重放](../../internal/core/tree.go)

### 轮次交接记录

交接轮的 `run.started.selection` 记录目标选择及新 `backend_ref`。同条事件的 `handoff` 对象保存源绑定 `source`（`seq` 和 `selection`）、启动前的树头 `base_seq`、正文长度 `bytes`、正文散列 `sha256` 及确认散列 `confirmation_sha256`。`source.seq` 指向源绑定生效的事件，`base_seq` 指向启动前最后一条提交。树日志中的序号为 JSON 整数。[起始记录](../../internal/core/turn.go) · [交接元数据](../../internal/core/tree_handoff.go)

`handoff.applied` 记录 `run_id`、根 `task_id`、对应 `run.started` 的 `start_seq`、目标 `backend_ref` 和正文 `sha256`。热提交与冷重放都校验源绑定、序号与确认散列，并拒绝目标复用已记录的根或子节点后端标识。每次交接只接受一条匹配活动根调用的投递回执，且非空规则包须先有 `rules.applied`。回执的提交序号成为目标绑定的生效序号。若本轮结束时仍无回执，则源绑定继续生效。[回执校验](../../internal/core/tree_handoff.go) · [根绑定投影](../../internal/core/tree.go)

Core 的树事件、快照及 `get_turn_handoff` 对交接只承载元数据。正文经 `prepare_handoff` 响应、确认请求和当轮内存传递至目标后端。Native 将合成用户消息按普通消息保存到目标私有会话，再检查首个请求的窗口准入。Codex 正文随 `turn/start` 进入目标官方线程的输入历史，Claude 正文随 `user` 帧进入新官方会话并以匹配的回显确认投递。交接轮的 `run.finished.error` 使用固定错误码或空值，例如 `handoff_context_overflow`、`handoff_delivery_unconfirmed` 和 `handoff_turn_failed`。[Native 消息保存](../../internal/agent/loop.go) · [Codex 首轮输入](../../internal/driver/codex/turn.go) · [Claude 首轮输入](../../internal/driver/claude/turn.go) · [交接轮终态](../../internal/core/scheduler_turn.go)

重放已提交的起始、回执和终态即可重建该轮的投递状态。后续普通轮沿用生效的 Native 私有会话、Codex 线程或 Claude 会话。官方根节点按后端绑定分别累计用量，并保留首次生效的工具注册权限。历史子节点继续按自己的绑定与父边续接。[绑定与用量](../../internal/core/tree_handoff.go) · [普通续轮](../../internal/core/turn.go) · [IPC 交接查询](architecture.md#轮次交接请求)

### 任务树准入与重放

`run.started` 保存 `scheduler_version=1`、冻结的 `tree_limits`（`max_depth`、`max_tree_nodes`）和本轮根 `budget`。根节点初始投影为 `queued`，轮级状态在 `run.finished` 前投影为 `running`。预算记录用 `duration_ns` 保存整数纳秒，省略 `steps` 时步数不限，可选 `deadline` 使用以 `Z` 结尾的 UTC RFC3339Nano。Claude 和 ACP 根轮始终要求 `interaction_version=1`，官方根轮和子任务均要求不限步数。冷重放拒绝 ACP 子节点及涉及 ACP 的交接记录。[根轮记录](../../internal/core/tree.go) · [预算格式](../../internal/core/tree_budget.go) · [子节点校验](../../internal/core/tree_tasks.go) · [交接校验](../../internal/core/tree_handoff.go)

每次子节点准入提交一条 `task.admitted` 并投影为 `admitted`。`run_id`、`task_id`、`parent_task_id`、`parent_seq` 和 `depth` 记录运行、节点和父边。`op` 为 `create` 或 `resume`，当前 `source` 为 `host`，旧 Native 同步叶子记录为 `native_sync`。`selection` 保存本次选择和有效权限。`sampled_at`、`remaining`、`budget` 分别保存 UTC 采样时间、采样余量和有效预算。节点首次获准显式绝对截止时另记 `first_deadline`。[准入记录](../../internal/core/tree_tasks.go)

`task.state` 用 `admission_seq` 标识当次调用，根调用用 `run.started` 的序号。`task.state(waiting)` 用 `children` 列出当批获准子任务的准入序号，同一条事件将父节点转为 `waiting`、子节点转为 `queued`。Codex 和 Claude 的每个等待批次只含一个子调用。根首次获槽及父节点重新获槽时写 `task.state(running)`。Native、Codex 和 Claude 子任务首次 `running` 由实际启动的 `driver.event`（`task_start`）投影。[调度状态投影](../../internal/core/tree_scheduler.go)

已启动的子任务以带 `event.state` 的 `task_end` 收口，值为 `completed`、`failed` 或 `cancelled`。启动前结束的子任务使用 `task.state(failed)` 或 `task.state(cancelled)`。最后一个子项结算时，在同一投影中将仍有效的等待父节点转为 `queued`。`task.cancel_requested` 记录首次封住的调用及原因，在同一投影中关闭该次调用及后代的人工待项。`run.finished` 最后确定根节点和轮次终态。[调度记录](../../internal/core/tree_scheduler.go) · [子任务结算](../../internal/core/scheduler_turn.go)

官方根节点的 `run.finished` 与已启动子节点的 `driver.event`（`task_end`）均记录 `reclaim_scope`，按实测结果取 `tree`、`root_only` 或 `unconfirmed`。ACP 根轮在 Driver `Close` 返回后读取 `ReclaimScope` 并写入终态。`root_only` 和 `unconfirmed` 必须记录 `reclaim_error`，存在回收错误的调用不能记为 `completed`。调用错误分别写入 `error` 或 `event.text`，各错误字段限 1024 UTF-8 字节。[轮次收尾](../../internal/core/scheduler_turn.go) · [终态校验](../../internal/core/tree.go) · [回收范围](architecture.md#受管子进程启动与回收)

官方后端主动中断记为 `cancelled` 并带 `backend_interrupted=true`。调用须已启动且规则就绪，交接轮须有投递回执。取消标记的 `reason` 为 `backend_interrupted`。仍在 `running` 且没有活动子节点和人工待项的根调用可直接提交终态。已启动子节点的终态标记须与当次取消原因一致。[取消标记与终态](../../internal/core/tree_scheduler.go) · [根轮取消记录](../../internal/core/scheduler.go)

Claude 每次调用至多提交一条用量增量。普通结果的用量写在 `driver.event`（`usage`）。官方中断携带的用量随根轮的 `run.finished.usage` 或子节点的 `task_end`（`event.usage`）一起提交。冷重放拒绝增量重复、中断前已提交普通用量、非中断终态附带用量、负数、累计溢出及非零费用。总 token 数须等于输入、输出、缓存读和缓存写之和。[Claude 用量投影](../../internal/driver/claude/projection.go) · [用量与终态校验](../../internal/core/tree.go)

ACP 的 `usage_update` 是上下文窗口快照。Core 不写入该 Driver 的逐轮计费 `usage` 事件或终态用量，重放也拒绝这些记录。[ACP 用量处理](../../internal/driver/acp/projection.go) · [用量与终态校验](../../internal/core/tree.go)

新格式的子任务 `driver.event` 以 `admission_seq` 绑定本次 `task.admitted`，同一节点续接后使用新的序号。`task_start` 保存实际启动时的 `selection` 和 `rules`，`rules.applied.start_seq` 指向该条 `task_start`。`TreeView.TreeState` 投影本轮节点，`ParentTaskID` 对应实际父节点。[树状态投影](../../internal/core/tree.go) · [规则回执校验](../../internal/core/tree_rules.go)

热提交与冷重放共用结构和状态转移校验，只发布已确认的连续日志前缀。重放逐条核验根与父链、父边绑定、深度、节点数以及权限和预算的收窄。`sampled_at` 用于核对绝对截止，有效预算须在采样余量内，采样余量须在祖先上限内。调用进入终态后，晚到的输出、回执、派发或唤醒均被拒绝。日志中出现终态回退、取消标记后向该次子树新增派发、错绑准入序号或结构字段非法时，返回 `storage_error`。[结构校验](../../internal/core/tree_tasks.go) · [调度校验](../../internal/core/tree_scheduler.go)

M1.3–M2.3 的已提交历史按原格式冷重放，包括仅有 `task.admitted` 的旧节点。原父节点可通过宿主续接旧 `native_sync` 子任务，沿用节点 ID、绑定、首轮权限和已记录的预算上限，权限继续排除 `Task`。缺少选择记录的旧叶子在实际续接时核验私有会话，首次按新格式准入时建立预算上限。旧树首次绑定结构上限时，历史深度或节点数超限会分别返回 `tree_depth_limit` 或 `tree_node_limit`，旧树头仍可查询。缺少 `run.finished` 的旧轮查询返回 `run_unresolved`，冷查询直接读取日志。[历史投影](../../internal/core/tree.go) · [续接准入](../../internal/core/tree_tasks.go) · [旧树查询](../../internal/core/turn.go)

### Worktree 绑定与分配

新根轮的 `run.started` 记录 `worktree_version=1`。`task.admitted` 的 `worktree_mode` 为 `inherit` 或 `isolated`。首次独立准入的 `worktree` 对象固定目录键 `key`、目标仓顶层 `repo_root` 及其身份 `repo_id`、规范化的 `common_dir` 及其身份 `common_id` 和完整基线 `base_commit`。共享节点通过已提交的父边继承工作区，续接沿用首次绑定。[根轮记录](../../internal/core/turn.go) · [准入记录](../../internal/core/tree_tasks.go) · [Worktree 元数据](../../internal/core/tree_worktree.go)

`worktree.allocated` 用 `run_id`、`task_id` 和 `admission_seq` 指向当次准入，记录目录键 `key`、实测 `oid`、`directory_id` 和 `registration_id`。确认提交后，Core 才在内部节点状态中记为已保留（`retained`），供后续调用及重放使用。IPC 快照用 `TreeNode` 投影任务状态，分配元数据由树事件承载。[分配记录校验](../../internal/core/tree_worktree.go) · [事件投影](../../internal/core/tree.go)

热提交与冷重放共验版本、父链、键的由来、完整 OID、分配唯一性及续接绑定。字段缺失或为 `null`、嵌套或重复分配、准入序号错配及续接改绑均返回 `storage_error`，只发布合法且已确认的日志前缀。M1.3–M2.4 的合法历史按共享工作区解释，当时的节点续接沿用原归属。历史只读查询只用已提交日志，即使工作区已删除也不会调用 Git 或重新创建目录。实际续接时才复核磁盘上的目录和 Git 登记。[提交与重放](../../internal/core/tree.go) · [续接核验](../../internal/core/worktree.go)

### 人工交互账本

新根轮的 `run.started` 记录 `interaction_version=1`。`interaction.requested` 与 `interaction.answered` 只记录归属和状态元数据，共有字段为 `run_id`、`task_id`、`kind`、`id` 和完整 `lineage`。审批请求另记 `effects`，消费时记 `decision`。问答请求另记 `option_count` 和 `multiple`，应答事件本身记录已答事实。[账本事件](../../internal/core/tree_interaction.go)

账本的审批摘要、题面、选项标签和问答正文只经本代内存与 IPC 详情或应答通道传递。Claude 的 `can_use_tool` 与 `AskUserQuestion`，以及 ACP 的 `session/request_permission` 均使用同一账本，官方请求 ID 和单次回包由 Driver 在内存中处理。ACP 根轮只写入审批项，冷重放拒绝其问答项。Core 为 Native `ask_user` 追加 `tool_start` 和 `tool_end` 通用事件前清空承载原始参数与结果的 `text`，包括工具校验失败的事件。Engine 按私有 Native 会话格式保存模型工具调用和结果，供模型上下文续接。[内存详情与应答](../../internal/core/interaction.go) · [Claude 回包](../../internal/driver/claude/interaction_loop.go) · [ACP 回包](../../internal/driver/acp/permission.go) · [交互重放](../../internal/core/tree_interaction.go)

从带交互版本的轮次起，冷重放对 `driver.event` 的内部事件及其用量和费用对象严格解码，拒绝未知、重复、缺失必填或为 `null` 的字段。热提交与冷重放共用投影校验，核对版本、完整父链、人工等待、单次消费和终态。请求将调用投影为 `waiting` 并加入占位，应答移除占位并将该调用投影为 `queued`。`ErrTreeCommitUnknown` 由 `ConfirmEvent` 核实，同一树只发布已确认的连续日志前缀。无效记录返回 `storage_error`。提交无法确认时，Core 封住该树并返回同一错误。[解码与确认](../../internal/core/tree.go) · [交互投影](../../internal/core/tree_interaction.go)

M1.3–M2.5 的已有树按各自的历史格式重放。旧代轮次缺少 `run.finished` 时，保留日志重放得到的待项占位，详情查询与应答返回 `run_unresolved`。冷重放只读取已提交的日志，活动详情和消费均须匹配本代运行租约与原调用。[历史日志读取](../../internal/core/tree.go) · [待项归属检查](../../internal/core/interaction.go)

## v1 历史与续写分支

下列 API 是仓库中保留的内部历史实现。当前 Core TUI 和轮次 CLI 按工作区查询与续接 v2 根树。

内部 `session.History` 在打开时只解析路径。`ListV1` 按工作区列出最多 200 条根会话，按更新时间倒序排列，同一时间按原 ID 升序。`ReadV1` 从权威日志还原会话、摘要、回放和全部消息，也可浏览子会话或按锚点读取冻结前缀。`NewMemoryHistory` 复制调用方提供的 v1 文件字节，并在内存中读历史和追加 v2 事件。源码见[历史读取](../../internal/session/v1_history.go)。

旧 ID 按原样匹配。恰为 32 位小写十六进制时，v2 候选树沿用该 ID，否则使用原 ID 的 SHA-256 十六进制值的前 32 位。`ResolveRoot` 只读定位旧根会话、已发布分支或原生 v2 树。`ResumeRoot` 首次续写时持有旧 `turn.lock` 的共享锁，以预期序号 0 提交一条 `v1.branch`。该事件保存原 ID、会话元数据、末条完整事件的字节边界和包含末尾 LF 的前缀 SHA-256。消息正文、摘要和回放保存在原 v1 日志。

首次发布前从头校验日志，并核对现存缓存声明的覆盖位置。缺失或一致但落后的缓存可以接受。坏缓存、坏行、残缺尾行、旧写者占锁和身份冲突都会阻止发布。历史和定位操作保留 v1 文件原样。并发续写以序号 1 的事件确定唯一分支，旧源捕获失败时复查唯一候选树。续接已有分支时重新核验冻结前缀，后续 v1 追加不会推进锚点。磁盘端重试和首建竞争输家在 Linux 和 macOS 上须同步父目录 `trees/` 才确认耐久，同步失败返回 `ErrTreeCommitUnknown`。Windows 首次发布使用同卷写穿重命名。Win32 在普通用户进程中没有可跨目录项同步父目录的 `fsync` 原语。Windows 重试和竞争输家核验冻结前缀与首事件后确认分支，期间不创建额外临时文件。断电后的目录项耐久性依赖首次发布的写穿语义和 NTFS 日志恢复。源码见[分支认领](../../internal/session/v1_bridge.go)。

## 备份

退出使用该配置目录的客户端并等待持久 Core 空闲退出后，复制整个配置目录，包括 `platform/v2/trees/`、`platform/v2/native-sessions/`、已有的 `sessions/`，以及配置、规则和技能。

## 从旧版迁移

从旧版 `YunmengZe-Agent`（`ymz`）切换时，`events.jsonl` 和 `meta.json` 格式兼容。用 `STARSCODE_HOME` 沿用旧配置目录，或把配置目录和 `sessions/` 一起迁到 `~/.starscode`。操作步骤见[安装与启动](installation.md#从旧版迁移)。

Core TUI 和轮次 CLI 的 `--continue` 均按 v2 根树查询当前工作区，`--session T` 核对目标树与当前工作区的身份。可用 `starscode sessions` 列出旧会话，用 `starscode sessions check` 检查 `sessions/` 下的旧文件。[最近根查询](architecture.md#最近根查询) · [首屏查询](architecture.md#根线程首屏查询)

源码入口 [会话 Store](../../internal/session/store.go)、[文件日志](../../internal/session/file.go)、[元数据缓存](../../internal/session/meta.go)、[会话锁](../../internal/agent/lease.go)。
