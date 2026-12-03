# 规则、技能与模板

参阅[规则](../../internal/providerconfig/agents.go)、[技能发现](../../internal/skillcatalog/catalog.go)、[技能工具与目录额度](../../internal/agent/feature_skills.go)和[命令展开](../../internal/agent/commands.go)。

## 运行规则

把通用偏好和工作习惯写入 `<config>/AGENTS.md`，把项目专用规则写入 `<workspace>/.starscode/AGENTS.md`。每次运行开始按此顺序读取两份文件，每份读取最多 128 KiB、注入最多 8000 字符。`starscode` 只自动创建缺失的 `<config>/AGENTS.md`。仓库根目录的 `AGENTS.md` 不会自动加载。

启动准备时，已有的 `<config>/AGENTS.md` 为目录、符号链接等非普通文件会报错并中止启动。每轮读取时，非普通文件、直接符号链接、越界路径、读取或指令扫描失败的规则会被跳过。规则不改变 plan 的工具限制。

## 文件技能

用户技能在 `<config>/skills/<id>/SKILL.md`，项目技能在 `<workspace>/.starscode/skills/<id>/SKILL.md`；项目同 ID 优先。只发现一层目录，目录名就是调用 ID。最小示例：

```markdown
---
name: Review
description: Review the current change for correctness
---
Read the changed files and report concrete defects.
```

`name`、`description` 必填，元数据采用单行 `key: value`。发现阶段只读元数据。无效技能被跳过，运行 info 事件和 TUI `/skills` 会显示路径与原因。一次运行的工具、提示词目录及 slash 展开共用同一份发现结果。

系统前缀按 ID 升序列出能放下的完整 ID 和描述。已知窗口时，用扣除输出、留白和工具定义后的初始输入预算，取八分之一，向下取整并限制在 0 至 1024 tokens。未知窗口时使用 1024 tokens。额度包含标题、分隔符和省略提示，在本轮固定。装不下全部技能时，保留能与省略提示一起放下的最长连续前缀。额度很小时可能只显示省略提示，或省去整个目录。额度仅作用于系统前缀。下列入口均基于完整已发现目录，其中工具返回另受工具输出上限约束。

发现阶段限制 frontmatter 总读取量为 1 MiB，技能 ID、名称和描述经过现有文本扫描。无效 UTF-8、隐藏控制字符或超出扫描预算的文本会被拒绝，可疑指令词只产生诊断。正文仍在明确加载时读取。

| 入口 | 用法 |
| --- | --- |
| `/skills` / `skills_list` | 查看技能目录 |
| `/<id> [参数]` | 把技能正文与参数展开为用户消息；CLI 可用 `starscode run "/review 当前修改"` |
| `skill_view` | `{"id":"review"}` 读取去掉 frontmatter 的正文；加 `"file_path":"references/checklist.md"` 读取目录内文件 |

关联文件必须是技能目录内的相对普通文件，不要求预先登记。拒绝越界、目标符号链接及 `SKILL.md`、`SKILL.md.draft`、`SKILL.md.bak.*`；技能目录和 SKILL.md 的直接符号链接也被跳过。正文与关联文件经过文本校验；可疑指令词只产生诊断，不因普通文本中出现 system 等词自动拒绝。模式限制和路径包含检查由代码独立执行。

技能编辑后，下次发现或读取即使用新内容。TUI 补全列表在初始化、加载会话和 `/new` 时重建，`/skills` 可重新查看目录。正文读取检查整个 SKILL.md 最多 1 MiB，关联文件也最多 1 MiB；传入文本扫描的正文或关联内容另受 200000 字符限制。`skill_view` 受工具输出上限限制，slash 展开不受该上限限制。

`chat.skills.enabled=false` 会跳过技能目录扫描、提示词目录、技能工具、技能补全和技能展开。手动输入 `/skills` 会提示禁用。运行规则和 `chat.commands` 模板仍可用。

## Slash 模板

在 `chat.commands` 中添加模板项，设置可选 `description` 和必填 `template`，例如：

```json
{"explain": {"description":"解释代码", "template":"解释以下代码：$ARGUMENTS"}}
```

名称只含字母、数字、`_`、`-`，不能与内置命令重名；模板非空且最多 8000 字符。描述和模板经过指令扫描。输入 `/explain internal/agent` 即生成消息，不执行脚本。

模板优先替换 `$ARGUMENTS`，其次替换 `$0`。没有占位符时，参数在一个空行后追加。TUI 先处理内置命令。公共命令入口用首词查找配置模板，先精确匹配，再尝试忽略大小写。命中模板后始终使用其展开结果。模板未命中时，优先按首词查找技能。首词未命中技能时，匹配命令开头最长的技能 ID。技能 ID 可以含空格，ID 和参数之间用空格分隔。首条输入展开后为空白时提示 `message is required`，运行中排队的空展开直接跳过。非空展开保留原字节。
