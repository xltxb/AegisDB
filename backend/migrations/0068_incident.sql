-- 0068: AI 诊断闭环一期(.scratch/ai-incident):诊断单,以及审计行的处置链路 trace_id。
--
-- tbl_incident:一张诊断单一行。快照、问题、AI 结论、时间轴是 JSON,"那一刻"的证据,只增不改。
-- tbl_audit_log.trace_id:同一张诊断单的各步审计行共用一个 trace,进哈希载荷(第七代)。
-- 存量行为空串,不回填(与 0039–0063 同一条:不在哈希链审计表上补写证据)。
CREATE TABLE IF NOT EXISTS tbl_incident (
  id              BIGINT       NOT NULL AUTO_INCREMENT,
  trace_id        VARCHAR(32)  NOT NULL,
  connection_id   BIGINT       NOT NULL,
  instance_name   VARCHAR(64)  NOT NULL,
  engine          VARCHAR(64)  NOT NULL DEFAULT '',
  env             VARCHAR(32)  NOT NULL DEFAULT '',
  status          VARCHAR(16)  NOT NULL,
  `trigger`       VARCHAR(16)  NOT NULL DEFAULT 'manual',
  question        TEXT         NULL,
  level           VARCHAR(16)  NOT NULL DEFAULT '',
  score           INT          NULL,
  symptoms        VARCHAR(255) NOT NULL DEFAULT '',
  root_cause      VARCHAR(32)  NOT NULL DEFAULT '',
  confidence      INT          NULL,
  snapshot        MEDIUMTEXT   NULL,
  findings        MEDIUMTEXT   NULL,
  ai_result       MEDIUMTEXT   NULL,
  timeline        TEXT         NULL,
  error           TEXT         NULL,
  runs            INT          NOT NULL DEFAULT 0,
  created_by      BIGINT       NOT NULL,
  created_by_name VARCHAR(64)  NOT NULL DEFAULT '',
  closed_by_name  VARCHAR(64)  NOT NULL DEFAULT '',
  close_kind      VARCHAR(16)  NOT NULL DEFAULT '',
  close_note      TEXT         NULL,
  closed_at       DATETIME(3)  NULL,
  created_at      DATETIME(3)  NULL,
  updated_at      DATETIME(3)  NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_incident_trace (trace_id),
  KEY idx_incident_conn (connection_id, created_at),
  KEY idx_incident_status (status, created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

ALTER TABLE tbl_audit_log ADD COLUMN trace_id VARCHAR(32) NOT NULL DEFAULT '';
CREATE INDEX idx_audit_trace ON tbl_audit_log (trace_id);
