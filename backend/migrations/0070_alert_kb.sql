-- 0070: AI 诊断闭环三期(.scratch/ai-incident/PRD-phase3.md):监控告警,以及诊断单的知识库字段与告警计数。
CREATE TABLE IF NOT EXISTS tbl_alert (
  id             BIGINT       NOT NULL AUTO_INCREMENT,
  source         VARCHAR(16)  NOT NULL,
  fingerprint    VARCHAR(64)  NOT NULL,
  name           VARCHAR(128) NOT NULL,
  severity       VARCHAR(16)  NOT NULL,
  status         VARCHAR(16)  NOT NULL,
  connection_id  BIGINT       NOT NULL DEFAULT 0,
  instance_name  VARCHAR(64)  NOT NULL DEFAULT '',
  instance_hint  VARCHAR(255) NOT NULL DEFAULT '',
  matched_by     VARCHAR(16)  NOT NULL DEFAULT '',
  summary        TEXT         NULL,
  description    TEXT         NULL,
  labels         TEXT         NULL,
  incident_id    BIGINT       NOT NULL DEFAULT 0,
  count          INT          NOT NULL DEFAULT 1,
  starts_at      DATETIME(3)  NULL,
  ends_at        DATETIME(3)  NULL,
  silenced_until DATETIME(3)  NULL,
  api_client_id  BIGINT       NOT NULL DEFAULT 0,
  created_at     DATETIME(3)  NULL,
  updated_at     DATETIME(3)  NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_alert_fp (source, fingerprint),
  KEY idx_alert_status (status, severity),
  KEY idx_alert_conn (connection_id),
  KEY idx_alert_incident (incident_id),
  KEY idx_alert_created (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

ALTER TABLE tbl_incident
  ADD COLUMN kb_archived   TINYINT(1)  NOT NULL DEFAULT 0,
  ADD COLUMN kb_root_cause VARCHAR(32) NOT NULL DEFAULT '',
  ADD COLUMN kb_note       TEXT        NULL,
  ADD COLUMN kb_by         VARCHAR(64) NOT NULL DEFAULT '',
  ADD COLUMN kb_at         DATETIME(3) NULL,
  ADD COLUMN alert_count   INT         NOT NULL DEFAULT 0;
CREATE INDEX idx_incident_kb ON tbl_incident (kb_archived);
