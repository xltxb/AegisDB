-- 0079: 审计记录执行耗时。与 migrations/0079_audit_exec_ms.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_audit_log" ADD COLUMN IF NOT EXISTS "exec_ms" bigint NOT NULL DEFAULT -1;
