-- 0072: 「在线用户」跨副本可见(#278)。每个副本每 10 秒把自己内存里的在线快照(JSON)写成一行;
-- 查询时合并各副本 45 秒内刷新过的行。副本下线后它的行不再计入,10 分钟后删掉。
CREATE TABLE IF NOT EXISTS tbl_presence_replica (
  replica    VARCHAR(32) NOT NULL,
  payload    MEDIUMTEXT  NULL,
  updated_at DATETIME(3) NULL,
  PRIMARY KEY (replica)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
