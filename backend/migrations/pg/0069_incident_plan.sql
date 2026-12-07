-- 0069: AI 诊断闭环二期。与 migrations/0069_incident_plan.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_incident"
  ADD COLUMN IF NOT EXISTS "risk_level" citext NOT NULL DEFAULT '' CHECK (char_length("risk_level") <= 8),
  ADD COLUMN IF NOT EXISTS "plan" citext CHECK (octet_length("plan") <= 16777215),
  ADD COLUMN IF NOT EXISTS "recheck_at" timestamptz(3),
  ADD COLUMN IF NOT EXISTS "release_id" bigint NOT NULL DEFAULT 0;
CREATE INDEX IF NOT EXISTS "tbl_incident__idx_incident_recheck" ON "tbl_incident" ("status", "recheck_at");
