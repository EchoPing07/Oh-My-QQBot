-- 用量记录补「成败 / 缓存命中 token / 错误原因 / 毫秒时间」四列。
--
-- 参考实现（MaiBot 1.4.8）：
--   * llm_usage 逐条落库，含 cache token 三列与 cost（database_model.py:110-143），
--     cache_price_in 可为 0 表示「缓存命中免费」（model_configs.py:285-293）；
--   * model_task_usage 把「请求数」与「失败数」记在同一张表里
--     （model_task_usage_service.py:46,56），所以成功率是算得出来的。
--
-- 我们的旧版 llm_usage 只有 token/cost/耗时：
--   1. 没有 success —— 失败调用干脆不入库（app/usage.go 里 err != nil 直接 return），
--      于是「模型成功率」这个指标永远无从计算。失败调用必须留痕，
--      否则「模型总是 400」这类故障只能靠翻终端日志发现。
--   2. 没有 prompt_cache_hit_tokens —— 缓存命中量只存在于内存里的 llm.Usage，
--      落库即丢，无法核对「到底省了多少」。
--   3. 没有 error —— 失败原因丢了，明细表里只剩一行 0 token 的空记录，
--      看了也不知道为什么失败。
--   4. created_at 只有秒级 —— 用量是按时间范围过滤的统计口径，
--      同一秒内的多条记录在「今天最后一秒」这个边界上会漏/多算。
--      新增 created_at_ms，统计过滤改用毫秒列，created_at 保留兼容旧查询。
--
-- 编号说明：0009 已被 Go 迁移 0009_fts_normalize 占用（db.go:goMigrations），
-- 所以这里从 0010 继续。

-- success：1 = 调用成功，0 = 失败（含重试用尽、超时、上游 4xx/5xx）。
-- 默认 1 是为了让历史行（当时只记成功调用）语义正确。
ALTER TABLE llm_usage ADD COLUMN success INTEGER NOT NULL DEFAULT 1;

-- prompt_cache_hit_tokens：命中上游 prompt 缓存的输入 token 数。
ALTER TABLE llm_usage ADD COLUMN prompt_cache_hit_tokens INTEGER NOT NULL DEFAULT 0;

-- error：失败原因原文（成功时为空串）。
ALTER TABLE llm_usage ADD COLUMN error TEXT NOT NULL DEFAULT '';

-- created_at_ms：毫秒时间戳，统计的时间范围过滤与排序都用它。
ALTER TABLE llm_usage ADD COLUMN created_at_ms INTEGER NOT NULL DEFAULT 0;

-- 历史数据：秒 ×1000。仍无亚秒精度，但与 created_at 口径一致，
-- 不会出现「新记录排在旧记录前面」。
UPDATE llm_usage SET created_at_ms = created_at * 1000 WHERE created_at_ms = 0;

-- Summary / ByTask 都按时间范围过滤，这条索引是它们的必需品。
CREATE INDEX IF NOT EXISTS idx_llm_usage_created_ms ON llm_usage(created_at_ms);

-- 失败明细要能按时间+成败筛，给「最近失败」这类查询留的索引。
CREATE INDEX IF NOT EXISTS idx_llm_usage_success ON llm_usage(success, created_at_ms);