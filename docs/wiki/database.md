# 数据库

`<config>/core.db` 是唯一业务数据库，使用纯 Go 的 modernc.org/sqlite。Engine 和会话 Store 共用同一个数据库句柄，最多一个连接。数据库开启 WAL、foreign_keys、5000 毫秒 busy_timeout 和 synchronous=FULL。源码见 [SQLite](../../internal/store/sqlite/db.go)。

## 当前数据结构

| 表 | 保存内容 |
| --- | --- |
| `schema_migrations` | 已执行迁移的 version、applied_at |
| `chat_sessions` | 会话 ID、父 ID、kind、标题、工作目录、模式、模型、文字摘要、完整原生压缩窗口及锚点、租约和时间 |
| `chat_messages` | 自增消息 ID、会话外键、message / usage JSON、时间 |

`mode` 只接受 agent / plan，消息 JSON 有有效性检查。`parent_id` 没有数据库外键。新写入时间为 UTC RFC3339Nano。会话表和原生压缩窗口见[迁移 030](../../migrations/core/030_local_agent.sql)和[迁移 032](../../migrations/core/032_native_compaction.sql)。

## 会话

[会话 Store](../../internal/session/store.go)按消息 ID 保存完整对话，追加消息与更新会话时间在同一事务内。首条用户消息前 80 字符用作空标题；主会话列表按启动目录筛选、最近优先，最多 200 条，隐藏子会话。

摘要只更新 summary / summary_through / summary_replay，原消息保留。TUI 恢复会话消息，模型使用摘要及锚点后消息。消息 JSON 保存正文、工具调用和协议原始回传块。读取历史消息时忽略旧 `images` 字段，数据库中的原始记录会保留。模型请求跳过没有正文、工具调用和当前模型可用回放块的历史 assistant 消息。

运行租约有效期 2 分钟，主循环和手动压缩共用租约生命周期，每 30 秒续期。领取、续期、追加消息、更新摘要及修改模式或模型先用 `BEGIN IMMEDIATE` 取得 SQLite 写锁，再读取租约并取当前 UTC 时间。到期时间仍以 RFC3339Nano 存储，在 Go 中解析后按纳秒比较。当前时间早于到期时间时，只有持有人可以续期、追加消息或更新摘要，包括取消后保存的工具结果。到期后可重新领取租约或修改模式、模型。正常结束或取消时先停止并等待续期，再释放租约。续期失败会取消当前操作，进程崩溃后租约自动到期。

运行和手动压缩取得租约后，从 `summary_through` 之后的会话尾部查找尚未闭合的 assistant 工具批次。在保存新用户消息或压缩前，按原调用顺序为缺失 ID 写入 `role=tool`、`error=orphan_tool_call`、`status=outcome_unknown`。恢复中断后只补写仍缺失的 ID。`outcome_unknown` 表示外部副作用未知，明确因前序保存失败而跳过的调用标为 `not_executed`。数据库保留实际追加顺序。常规模型请求和 Responses 原生压缩在[请求视图](../../internal/contextpack/repair.go)中按原调用顺序配对结果、丢弃孤儿结果并补齐历史缺口。

## 迁移与备份

打开数据库时按文件名顺序执行未登记的内嵌 SQL，每个文件独立事务，版本记录和脚本一同提交或回滚。结构变更按序追加迁移。033 删除废弃的偏好表和检索索引，保留会话、摘要、消息和已有迁移记录。见[迁移 033](../../migrations/core/033_drop_memory.sql)。

事务外检查用于跳过已完成迁移。待执行迁移在事务中先尝试唯一版本登记，以取得 SQLite 写锁并复查：若另一进程已经提交该版本，则跳过脚本；否则执行脚本后一起提交。失败回滚会同时撤销本次版本登记。锁等待沿用 5000 毫秒 busy_timeout，超时仍会返回错误；此流程不依赖打开数据库后才取得的会话租约。

`ymz`、`ymz run`、`ymz sessions`、`ymz db check` 都可能应用迁移；db check 随后执行 quick_check，并非只读打开。config validate 不打开数据库。

数据库迁移独立于可选能力的开关。

备份或恢复前退出所有使用该配置目录的进程，再复制整个目录，包括存在的 core.db-wal / core.db-shm、配置、规则和技能。没有内置备份 / 恢复命令；恢复时使用与备份结构相容的程序版本。
