-- 会话、表情包、表达、黑话、画像补毫秒时间列。
--
-- 参考实现（MaiBot 1.4.8）的时间口径：message_repository.py:41-51 显式定义
-- timestamp / received_at / statistics_time 三种，统计一律走 statistics_time，
-- **从不混用**；ChatSession.last_active_timestamp 是 datetime（含微秒）。
--
-- 我们此前的状态：messages.created_at_ms（0005）与 reasoning_records.created_at_ms
-- （0006）有毫秒，其余表只有秒。哪些表真的需要毫秒，按「排序 / 展示」判断：
--
-- 列名统一用 created_at_ms / *_at_ms，与既有约定一致：
--   messages.created_at_ms（0005）、reasoning_records.created_at_ms（0006）。
-- 本节的初衷就是「时间精度不统一」，再加一种拼法（例如 created_ms）
-- 只会让下一个读代码的人多猜一次。
--
--   sessions.last_active_ms         WebUI 会话列表按最近活跃倒序（sessions.go:List）。
--                                   同一秒内创建的多个会话顺序不稳定 —— 这是用户可见的。
--   emojis.last_used_ms / created_at_ms
--                                   使用频率加权抽样与「更新于 X」展示；
--                                   同批收藏的表情包在同一秒内，按秒排不出先后。
--   expressions.created_at_ms      管理页按时间倒序展示，
--                                   秒级时只能靠 id 兜底（0002 注释已承认这点）。
--   jargons.updated_ms             列表按 updated_at DESC 排（memory.go:ListJargons）。
--   person_profiles.updated_ms     画像列表按 updated_at DESC 排（memory.go:ListProfiles）。
--
-- 为什么不用「ORDER BY 秒列, id」凑合：id 只在同表内单调，跨表混排
-- （例如把画像更新与消息放同一条时间线）就完全对不上。补毫秒列是唯一解。
--
-- 旧秒列全部保留：它们仍被现存的按范围过滤查询使用，且删列在 SQLite 里
-- 需要重建表，代价远大于收益。读取侧统一「毫秒列优先，为 0 时退回秒×1000」。
--
-- 注意：memory_summaries / emojis.created_at 之类的列不在这里全改 ——
-- 只改真正参与排序与展示的列，避免无意义地铺开（AGENTS 第 50 条的同类思路：
-- 加了没人读的列比不加更糟）。

-- ============ sessions ============
ALTER TABLE sessions ADD COLUMN last_active_ms INTEGER NOT NULL DEFAULT 0;
UPDATE sessions SET last_active_ms = last_active_at * 1000 WHERE last_active_ms = 0;
CREATE INDEX IF NOT EXISTS idx_sessions_last_active_ms ON sessions(last_active_ms);

-- ============ emojis ============
ALTER TABLE emojis ADD COLUMN last_used_ms  INTEGER NOT NULL DEFAULT 0;
ALTER TABLE emojis ADD COLUMN created_at_ms INTEGER NOT NULL DEFAULT 0;
UPDATE emojis SET last_used_ms  = last_used_at * 1000 WHERE last_used_ms  = 0;
UPDATE emojis SET created_at_ms = created_at  * 1000 WHERE created_at_ms = 0;

-- ============ expressions ============
ALTER TABLE expressions ADD COLUMN created_at_ms INTEGER NOT NULL DEFAULT 0;
UPDATE expressions SET created_at_ms = created_at * 1000 WHERE created_at_ms = 0;
CREATE INDEX IF NOT EXISTS idx_expressions_created_at_ms ON expressions(created_at_ms);

-- ============ jargons ============
ALTER TABLE jargons ADD COLUMN updated_ms INTEGER NOT NULL DEFAULT 0;
UPDATE jargons SET updated_ms = updated_at * 1000 WHERE updated_ms = 0;
CREATE INDEX IF NOT EXISTS idx_jargons_updated_ms ON jargons(updated_ms);

-- ============ person_profiles ============
ALTER TABLE person_profiles ADD COLUMN updated_ms INTEGER NOT NULL DEFAULT 0;
UPDATE person_profiles SET updated_ms = updated_at * 1000 WHERE updated_ms = 0;
CREATE INDEX IF NOT EXISTS idx_person_profiles_updated_ms ON person_profiles(updated_ms);