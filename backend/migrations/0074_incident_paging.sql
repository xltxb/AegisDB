-- 0074: 告警外发通知与升级(#289 第二批)。诊断单记下当前通知到第几级、何时、谁认领了;每一次发出(私信 / 群)记一行,
-- 私信卡片上「认领」按钮的令牌只存摘要。
ALTER TABLE tbl_incident
  ADD COLUMN page_level    INT          NOT NULL DEFAULT 0,
  ADD COLUMN paged_at      DATETIME(3)  NULL,
  ADD COLUMN acked_by      BIGINT       NOT NULL DEFAULT 0,
  ADD COLUMN acked_by_name VARCHAR(64)  NOT NULL DEFAULT '',
  ADD COLUMN acked_at      DATETIME(3)  NULL,
  ADD KEY idx_incident_paging (paged_at, acked_at);

CREATE TABLE IF NOT EXISTS tbl_incident_page (
  id          BIGINT       NOT NULL AUTO_INCREMENT,
  incident_id BIGINT       NOT NULL,
  level       INT          NOT NULL DEFAULT 0,
  reason      VARCHAR(32)  NOT NULL DEFAULT '',
  user_id     BIGINT       NOT NULL DEFAULT 0,
  user_name   VARCHAR(64)  NOT NULL DEFAULT '',
  channel     VARCHAR(16)  NOT NULL,
  token_hash  VARCHAR(64)  NOT NULL DEFAULT '',
  chat_id     VARCHAR(128) NOT NULL DEFAULT '',
  message_id  VARCHAR(128) NOT NULL DEFAULT '',
  ok          TINYINT(1)   NOT NULL DEFAULT 0,
  error       VARCHAR(300) NOT NULL DEFAULT '',
  created_at  DATETIME(3)  NULL,
  PRIMARY KEY (id),
  KEY idx_incident_page_incident (incident_id),
  KEY idx_incident_page_token (token_hash)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
