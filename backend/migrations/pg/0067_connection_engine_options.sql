-- 0067: 连接的引擎专属参数与长凭据(#220)。与 migrations/0067_connection_engine_options.sql 同一份结构,说明见那边。
ALTER TABLE "tbl_connection"
  ADD COLUMN IF NOT EXISTS "engine_options" citext CHECK (octet_length("engine_options") <= 65535),
  ADD COLUMN IF NOT EXISTS "engine_secret" citext CHECK (octet_length("engine_secret") <= 65535);
