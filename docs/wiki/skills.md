# 规则、技能与模板

参阅[规则](../../internal/providerconfig/agents.go)、[技能发现](../../internal/skillcatalog/catalog.go)、[技能工具与目录额度](../../internal/agent/feature_skills.go)和[命令展开](../../internal/agent/commands.go)。

## 运行规则

每次根轮或 Native 子任务调用启动时，先读全局 `<config>`，再读项目 `<workspace>/.starscode`。每个作用域依次应用默认 `AGENTS.md`、Provider 实例、完整模型引用和任务角色的规则，共八级，从低到高。项目默认级高于全局角色级。`<workspace>/AGENTS.md` 和父目录中的规则文件均不参与发现。

同一作用域的 `agents/index.json` 用 `provider`、`model`、`role` 三个可选对象映射选择值，按键精确匹配并区分大小写。映射值是符合 `^rule-[a-z0-9][a-z0-9_-]{0,47}$` 的目录别名。例如在 `model` 下配置 `"router/vendor/chat": "rule-vendor-chat"`，匹配完整模型引用后读取同一作用域的 `agents/rule-vendor-chat/AGENTS.md`。缺少默认文件、索引或匹配项时跳过对应层级。初始化配置时会补齐缺失的 `<config>/AGENTS.md`。[索引 Schema](../../configs/agents-index.schema.json) · [索引示例](../../configs/agents-index.json.example)

用独立行 `<!-- starscode:block <name> -->` 和 `<!-- starscode:end -->` 定义具名块。名称匹配 `^[a-z][a-z0-9_-]{0,63}$`。高优先级的同名块会覆盖低级定义，空白块会清除先前定义。普通行和胜出块的正文保留原顺序和位置。

覆盖完成后，八级正文合计最多保留 16,000 个 Unicode 码点。超额时从高优先级开始保留各来源的正文前缀，输出仍按低到高排列。每次根轮或 Native 子任务调用对最终规则文本的 UTF-8 字节计算 SHA-256，包含规则前言和层级标题。空规则包取空串哈希。规则用于提示，工具权限由轮次准入与 Driver 的执行策略约束。[轮次准入](architecture.md#driver-生命周期与轮次准入)

索引和单份 Markdown 各限 128 KiB，须为有效 UTF-8。索引格式错误、命中目标缺失或不可读、规则路径含符号链接或重定向、块标记无效或指令扫描拒收时，以 `rules_error` 阻断当前根轮或 Native 子任务调用。诊断包含规则层级、相对路径、原因和可用行号。

Native 将非空规则包放入 system 消息。Codex 禁用仓库规则自动发现，通过 `thread/inject_items` 投递当轮规则或清空声明。Claude 禁用外部设置来源自动发现，通过 `initialize.appendSystemPrompt` 投递当轮规则或空串。Core 确认非空包的 `rules.applied` 回执后才派发推理，客户端可查询规则摘要和投递状态。[Codex app-server 驱动](architecture.md#codex-app-server-驱动) · [Claude Code 官方 CLI 驱动](architecture.md#claude-code-官方-cli-驱动) · [规则回执](database.md#v2-树事件日志)

## 文件技能

用户技能在 `<config>/skills/<id>/SKILL.md`，项目技能在 `<workspace>/.starscode/skills/<id>/SKILL.md`；项目同 ID 优先。只发现一层目录，目录名就是调用 ID。最小示例：

```markdown
---
name: Review
description: Review the current change for correctness
---
Read the changed files and report concrete defects.
```

`name`、`description` 必填，元数据采用单行 `key: value`。发现阶段只读元数据。无效技能被跳过，运行 info 事件和 Native TUI 的 `/skills` 面板分别显示发现诊断。一次运行的工具、提示词目录及 slash 展开共用同一份发现结果。

系统前缀按 ID 升序列出能放下的完整 ID 和描述。已知窗口时，用扣除输出、留白和工具定义后的初始输入预算，取八分之一，向下取整并限制在 0 至 1024 tokens。未知窗口时使用 1024 tokens。额度包含标题、分隔符和省略提示，在本轮固定。装不下全部技能时，保留能与省略提示一起放下的最长连续前缀。额度很小时可能只显示省略提示，或省去整个目录。额度仅作用于系统前缀。下列入口均基于完整已发现目录，其中工具返回另受工具输出上限约束。

发现阶段限制 frontmatter 总读取量为 1 MiB，技能 ID、名称和描述经过现有文本扫描。无效 UTF-8、隐藏控制字符或超出扫描预算的文本会被拒绝，可疑指令词只产生诊断。正文仍在明确加载时读取。

| 入口 | 用法 |
| --- | --- |
| `/skills` / `skills_list` | 分别在 Native TUI 和 Native 工具中查看技能目录 |
| `/<id> [参数]` | 把技能正文与参数展开为用户消息；CLI 可用 `starscode run "/review 当前修改"` |
| `skill_view` | `{"id":"review"}` 读取去掉 frontmatter 的正文；加 `"file_path":"references/checklist.md"` 读取目录内文件 |

关联文件必须是技能目录内的相对普通文件，不要求预先登记。拒绝越界、目标符号链接及 `SKILL.md`、`SKILL.md.draft`、`SKILL.md.bak.*`；技能目录和 SKILL.md 的直接符号链接也被跳过。正文与关联文件经过文本校验；可疑指令词只产生诊断，不因普通文本中出现 system 等词自动拒绝。模式限制和路径包含检查由代码独立执行。

技能编辑后，下次发现或读取即使用新内容。TUI 按当前视图及下一轮后端读取候选，重新打开 `/skills` 可刷新技能目录。正文读取检查整个 SKILL.md 最多 1 MiB，关联文件也最多 1 MiB；传入文本扫描的正文或关联内容另受 200000 字符限制。`skill_view` 受工具输出上限限制，slash 展开不受该上限限制。

`chat.skills.enabled=false` 会跳过技能目录扫描、提示词目录、技能工具、技能补全和技能展开。Native 的 `/skills` 面板会提示禁用。运行规则和 Native 的 `chat.commands` 模板仍可用。

## Slash 模板

Core TUI 的 `/skills` 面板和 `chat.commands` 模板补全面向 Native，按暂存的下一轮后端或当前绑定判断。各后端均可补全内置命令。[TUI 快捷键与命令](usage.md#快捷键与命令) · [本地候选](../../internal/tui/core_skills.go)

在 `chat.commands` 中添加模板项，设置可选 `description` 和必填 `template`，例如：

```json
{"explain": {"description":"解释代码", "template":"解释以下代码：$ARGUMENTS"}}
```

名称只含字母、数字、`_`、`-`，不能与内置命令重名；模板非空且最多 8000 字符。描述和模板经过指令扫描。输入 `/explain internal/agent` 即生成消息，不执行脚本。

模板优先替换 `$ARGUMENTS`，其次替换 `$0`。没有占位符时，参数在一个空行后追加。TUI 先处理内置命令。Native 用首词查找配置模板，先精确匹配，再尝试忽略大小写。命中模板后始终使用其展开结果。模板未命中时，优先按首词查找技能。首词未命中技能时，匹配命令开头最长的技能 ID。技能 ID 可以含空格，ID 和参数之间用空格分隔。输入展开后为空白时提示 `message is required`。非空展开保留原字节。忙时输入保留为下一轮草稿，提交后才执行展开。
