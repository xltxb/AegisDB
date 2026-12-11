-- 0080: 巡检报告结构化存下 Top SQL。与 migrations/0080_inspection_top_sql.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_inspection_report" ADD COLUMN IF NOT EXISTS "top_sql" text;
