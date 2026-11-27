# YunmengZe Agent Wiki

当前代码的简明使用与实现说明。功能变更时直接更新对应页面；每页提供源码入口，不保留旧版说明、历史 ADR 或升级记录。

双击 `docs/wiki/index.html` 可离线阅读和搜索。在仓库根目录运行 `start-wiki.cmd` 或 `python scripts/serve_wiki.py` 可本地预览。

| 页面 | 内容 |
| --- | --- |
| [安装与启动](installation.md) | 发布包、构建、安装目录和首次配置 |
| [CLI 与 TUI](usage.md) | 命令、参数、快捷键、会话和事件输出 |
| [配置与模型](configuration.md) | 配置字段、功能开关、启动校验、模型角色和 MCP |
| [工具](tools.md) | 全部工具、参数、启用条件和模式限制 |
| [规则、技能与模板](skills.md) | 规则路径、技能加载和 slash 模板 |
| [记忆](memory.md) | 用户偏好、证据、自然过期、纠正、遗忘和低频整理 |
| [架构与上下文](architecture.md) | 依赖方向、可选能力的拆卸范围、执行流程、子会话和压缩 |
| [Provider 协议](provider-protocols.md) | 协议、凭证快照、认证、路径和媒体支持 |
| [数据库](database.md) | 当前表、会话租约、迁移和备份 |
| [Wiki 使用与维护](wiki.md) | 离线阅读、本地预览和内容更新 |

其他入口：[执行边界](../../SECURITY.md) · [贡献指南](../../CONTRIBUTING.md) · [发布流程](../release.md) · [当前审核与优化待办](../backlog/current.md)。Wiki 描述已实现行为，尚未实施的修复和模块优化只列在待办中。
