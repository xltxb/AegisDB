-- 0067: 连接的引擎专属参数与长凭据(#220,ADR 0026)。
--
-- engine_options:JSON 对象,非机密参数(Snowflake 的 account / warehouse / role、BigQuery 的 project、
-- DynamoDB 的 region / endpoint / accessKeyId、Databricks 的 httpPath)。键由引擎目录定义。
-- engine_secret:引擎专属的长凭据(服务账号 JSON、Secret Access Key、token),AES-256-GCM 加密,
-- 与 password 同一把钥匙;永不回传。
--
-- 两列可空,存量连接都是 NULL(= 没有参数、没有 secret),行为不变。只增不删。
ALTER TABLE tbl_connection
  ADD COLUMN engine_options TEXT NULL,
  ADD COLUMN engine_secret  TEXT NULL;
