-- 0084: 临时角色的申请与审批。与 migrations/0084_temp_role_request.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_temp_role_grant" ADD COLUMN IF NOT EXISTS "days" integer NOT NULL DEFAULT 0;
ALTER TABLE "tbl_temp_role_grant" ADD COLUMN IF NOT EXISTS "renew_of" bigint NOT NULL DEFAULT 0;
ALTER TABLE "tbl_approval" ADD COLUMN IF NOT EXISTS "temp_role_grant_id" bigint NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS "tbl_approval__idx_approval_temp_role" ON "tbl_approval" ("temp_role_grant_id");
