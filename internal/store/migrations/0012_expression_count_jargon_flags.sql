-- 表达的「学过多少次」计数（count）与黑话的判定/作用域列。
--
-- 两个改动同属一个根因：**参考实现有几个字段我们缺，导致对应的机制只能做到一半。**

-- ============ 1. expressions.count ============
--
-- 参考实现 `expression_learner.py:873-877` 的语义是：
-- 同一个 (session_id, situation, style) 被学到一次，`count += 1`；
-- 之后 `weighted_sampling.py:6-35` 把 count 线性映射到采样权重 [1,5]
-- （学得越多越可能被选中，因为那说明这个说法在群里反复出现）。
--
-- 我们原来只有 used_count（被**使用**过多少次）：
--   - `SaveExpression` 的冲突分支是 `DO NOTHING`，学第二次完全没痕迹；
--   - `ListExpressions` 按 `used_count ASC` 排序（少用优先轮转），
--     与参考的「常用优先」方向相反；
--   - 加权抽样没有权重源 —— 用 used_count 当权重会形成
--     「用得越多权重越高 → 更常被用」的正反馈，与参考的
--     「学得多才常用」是不同机制，不能替代。
ALTER TABLE expressions ADD COLUMN count INTEGER NOT NULL DEFAULT 1;

-- 老数据的 count 回填成 1 而不是 0：
-- 已存在的一行意味着「至少被学到过一次」，0 会让它的权重落到映射区间
-- [1,5] 之外。
UPDATE expressions SET count = 1 WHERE count IS NULL OR count < 1;

-- ============ 2. jargons 的判定列与作用域列 ============
--
-- 参考实现 `jargon_context_matcher.py:191-216` 的候选筛选条件是：
--     is_jargon = TRUE AND meaning <> '' [AND 会话 scope 匹配]
-- 其中 `is_jargon` 是 `jargon_miner.py:524-529` 比较阶段算出来的
-- （「模型推断的含义」与「词条字面义」是否相似 —— 不相似才算真黑话）。
--
-- 我们原来只有 content/meaning/context/count/last_inference_count，
-- 没有地方存这个判定，于是：
--   - 「误把普通词当黑话」的记录永久留在库里，每轮都可能被注入；
--   - 注入侧只能靠 learning 包里的近似函数判（jargon_candidate.go），
--     判据与参考不一致。
--
-- is_complete 对应参考 `jargon_miner.py:529`「count >= 100 且已判定」，
-- 表示这个词的含义已稳定、不必再推断。
ALTER TABLE jargons ADD COLUMN is_jargon INTEGER NOT NULL DEFAULT 0;
ALTER TABLE jargons ADD COLUMN is_complete INTEGER NOT NULL DEFAULT 0;

-- session_id 是「这个词从哪个会话学到」的独立列。
--
-- **为什么必须新增而不是继续用 context**：0002 里 `context` 的定义是
-- 「学习它时的上下文片段」，但实现里被当成会话 ID 写入了
-- （learner.learnJargons 的 `Context: sessionID`）。一个字段承担两个语义，
-- 后果是「想查上下文片段时拿到的是群 ID」—— 而含义推断的提示词
-- 恰好需要真的上下文片段。这里把两个语义拆开：
--   context    → 保持原义（上下文片段），由证据组填充；
--   session_id → 会话作用域，空串表示全局。
--
-- 老数据回填：原 context 里存的就是 sessionID，直接搬过去，
-- 并把 context 清空（它从来不是真的上下文片段，留着只会误导推断提示词）。
ALTER TABLE jargons ADD COLUMN session_id TEXT NOT NULL DEFAULT '';
UPDATE jargons SET session_id = context WHERE session_id = '';
UPDATE jargons SET context = '' WHERE context = session_id;

-- 老数据的 is_jargon：已经有非空 meaning 且被推断过（last_inference_count > 0）
-- 的视为真黑话 —— 这是「当时的判定结论」，比一律置 0 更接近事实。
-- 一律置 0 会让升级后**已有的黑话全部不再注入**，那是一次静默的功能消失。
UPDATE jargons SET is_jargon = 1
WHERE is_jargon = 0 AND last_inference_count > 0 AND meaning <> '';

-- 注入侧按 (is_jargon, session_id) 查候选，建组合索引。
CREATE INDEX IF NOT EXISTS idx_jargons_session ON jargons(session_id, is_jargon);