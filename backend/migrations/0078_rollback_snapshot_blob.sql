-- 0078: 回滚快照的加密内容存进存储库(#436)。原来存在网关本机磁盘:多副本时换一台读不到、改了存放目录旧快照
-- 读不出。按块存(每块至多 4 MB,避开 max_allowed_packet),与 tbl_rollback_snapshot 的那一行在同一个事务里写入。
CREATE TABLE IF NOT EXISTS tbl_rollback_snapshot_blob (
  file_id  VARCHAR(64)  NOT NULL,
  seq      INT          NOT NULL,
  chunk    LONGBLOB     NOT NULL,
  PRIMARY KEY (file_id, seq)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
