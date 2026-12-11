-- 0083: 角色的「可申请」与最长天数。与 migrations/0083_role_requestable.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_role" ADD COLUMN IF NOT EXISTS "requestable" boolean NOT NULL DEFAULT false;
ALTER TABLE "tbl_role" ADD COLUMN IF NOT EXISTS "temp_max_days" integer NOT NULL DEFAULT 0;
