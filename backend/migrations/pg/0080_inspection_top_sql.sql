-- 巡检报告存下结构化的 Top SQL(JSON,已抹字面量),供周报汇总库侧慢语句。与 MySQL 的 MEDIUMTEXT 对齐。
ALTER TABLE "tbl_inspection_report" ADD COLUMN IF NOT EXISTS "top_sql" citext CHECK (octet_length("top_sql") <= 16777215);
