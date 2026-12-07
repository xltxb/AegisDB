-- 0072: 「在线用户」跨副本可见。与 migrations/0072_presence_replica.sql 同一份结构,说明见那边。
CREATE TABLE IF NOT EXISTS "tbl_presence_replica" (
  "replica" citext NOT NULL CHECK (char_length("replica") <= 32),
  "payload" citext CHECK (octet_length("payload") <= 16777215),
  "updated_at" timestamptz(3),
  PRIMARY KEY ("replica")
);
