-- 0077: 回滚单。与 migrations/0077_approval_rollback.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_approval" ADD COLUMN IF NOT EXISTS "rollback_snapshot_id" bigint NOT NULL DEFAULT 0;
