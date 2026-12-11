-- 0078: 回滚快照的加密内容存进存储库。与 migrations/0078_rollback_snapshot_blob.sql 同一份结构,说明见那边。
CREATE TABLE IF NOT EXISTS "tbl_rollback_snapshot_blob" (
  "file_id" citext NOT NULL CHECK (char_length("file_id") <= 64),
  "seq" integer NOT NULL,
  "chunk" bytea NOT NULL,
  PRIMARY KEY ("file_id", "seq")
);
