-- 0076: 分层开关「回滚脚本可缺」。与 migrations/0076_env_tier_rollback_optional.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_env_tier" ADD COLUMN IF NOT EXISTS "rollback_optional" boolean NOT NULL DEFAULT false;
