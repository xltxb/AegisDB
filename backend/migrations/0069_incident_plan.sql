-- 0069: AI 诊断闭环二期(.scratch/ai-incident/PRD-phase2.md):风险级别 L1–L4、处置方案、自动复检时刻、转入的发布单。
-- 只增不删;存量单子这些列为空(= 一期的单子,没有处置方案)。
ALTER TABLE tbl_incident
  ADD COLUMN risk_level VARCHAR(8)  NOT NULL DEFAULT '',
  ADD COLUMN plan       MEDIUMTEXT  NULL,
  ADD COLUMN recheck_at DATETIME(3) NULL,
  ADD COLUMN release_id BIGINT      NOT NULL DEFAULT 0;
CREATE INDEX idx_incident_recheck ON tbl_incident (status, recheck_at);
