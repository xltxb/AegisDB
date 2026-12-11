-- 0085: 临时角色的到期提醒。与 migrations/0085_temp_role_reminded.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_temp_role_grant" ADD COLUMN IF NOT EXISTS "reminded_at" timestamptz(3);
