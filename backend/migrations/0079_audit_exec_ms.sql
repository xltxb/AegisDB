-- 0079: 审计记录执行耗时(#454,慢查询周报用)。毫秒;-1 表示不适用(没有执行)或未知(这一列加上之前的旧行)。
ALTER TABLE tbl_audit_log ADD COLUMN exec_ms BIGINT NOT NULL DEFAULT -1;
