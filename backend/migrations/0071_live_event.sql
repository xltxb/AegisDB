-- 0071: 跨副本实时推送(#276)。MySQL 存储库没有 LISTEN/NOTIFY,各副本把推送事件写进这张表、每秒轮询一次;
-- 只留几分钟,定期清理。PostgreSQL 存储库走 pg_notify,不用这张表(建它只为两种方言结构一致)。
CREATE TABLE IF NOT EXISTS tbl_live_event (
  id         BIGINT      NOT NULL AUTO_INCREMENT,
  origin     VARCHAR(32) NOT NULL,
  kind       VARCHAR(16) NOT NULL,
  ref_id     BIGINT      NOT NULL DEFAULT 0,
  status     VARCHAR(16) NOT NULL DEFAULT '',
  created_at DATETIME(3) NULL,
  PRIMARY KEY (id),
  KEY idx_live_event_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
