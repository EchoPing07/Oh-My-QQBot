-- 日程表：让机器人能「在特定时间点做某件事」。
--
-- 对应参考实现 `src/services/schedules/`（store.py + repository.py + service.py，
-- 三个文件合计约 3 万字符）以及工具 `builtin_tool/schedule.py`。
-- 参考的存储是 **JSON 文件**（`data/schedules/*.json`），并用 journal 保证
-- 批量删除的原子性；我们用 SQLite 单表，`DELETE ... WHERE` 天然原子，
-- 不需要 journal（同 `binding_store.py` 的判断，见 docs/align 1.5 节）。
--
-- # 为什么要这张表
--
-- 参考的 1.4.4 changelog 把它列为主要功能：「麦麦现在可以设定一个日程
-- 并在指定时间唤醒」。没有它时，模型无法表达「明天早上提醒我」
-- 这类意图 —— 它只能 wait，而 wait 的上限是一轮思考的生命周期。
--
-- # 字段与参考的映射
--
--   text          事项内容（1~200 字，参考 schedule.py:31 的 maxLength: 200）
--   due_ms        触发时刻（毫秒）。参考用 due_at（Unix 秒）+ delay_seconds
--                 二选一，我们在工具层把两者归一成 due_ms 再落库。
--   kind          bot = 唤醒机器人执行任务；user = 给主人显示桌面提醒
--                 （对齐 schedule.py:42-44 的 enum）
--   status        pending / done / cancelled / failed
--   session_id    在哪个会话里创建的 —— 到期后回到同一个会话执行
--   session_name  会话显示名（入站事件里可能拿不到，允许空）
--   trigger_people 发起人（JSON 数组）。参考 1.4.7：「日程支持记录发起人的
--                 名称和平台用户 ID，群聊到期提醒可使用记录的 ID @ 发起人」
--   revision      版本号。参考用它对「条件待办」做乐观并发控制
--                 （schedule.py:46-49 的 trigger 要求带 revision）。
--                 我们简化：每次更新 +1，条件待办完成时校验。
--   fired_ms      实际触发时刻（毫秒），用于排查「为什么晚了几分钟」
CREATE TABLE IF NOT EXISTS schedules (
    id              INTEGER PRIMARY KEY AUTOINCREMENT,
    session_id      TEXT    NOT NULL DEFAULT '',
    session_name    TEXT    NOT NULL DEFAULT '',
    text            TEXT    NOT NULL,
    -- 触发时刻（毫秒）。0 表示「无定时」（纯待办，由模型手动完成）。
    due_ms          INTEGER NOT NULL DEFAULT 0,
    kind            TEXT    NOT NULL DEFAULT 'bot',
    status          TEXT    NOT NULL DEFAULT 'pending',
    -- trigger_people 是 JSON：[{"user_id":"...","name":"..."}]
    trigger_people  TEXT    NOT NULL DEFAULT '[]',
    revision        INTEGER NOT NULL DEFAULT 1,
    created_at      INTEGER NOT NULL,
    created_ms      INTEGER NOT NULL DEFAULT 0,
    updated_at      INTEGER NOT NULL,
    updated_ms      INTEGER NOT NULL DEFAULT 0,
    fired_ms        INTEGER NOT NULL DEFAULT 0
);

-- 到期扫描的主查询：按 status + due_ms 找「该触发了」的。
--
-- 这个索引不是可选的：扫描协程每 30 秒跑一次，
-- 表里可能攒了几百条已完成的历史记录，全表扫会让它慢慢变慢。
CREATE INDEX IF NOT EXISTS idx_schedules_due
    ON schedules(status, due_ms);

-- 会话维度的查询（工具 list 只列当前会话的）。
CREATE INDEX IF NOT EXISTS idx_schedules_session
    ON schedules(session_id, status, due_ms);