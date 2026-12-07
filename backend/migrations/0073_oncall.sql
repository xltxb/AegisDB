-- 0073: 值班排班(#289 第一批)。一份排班表管若干环境分层(空 = 全部),主值班与二线各一组人按天 / 按周轮换;
-- 临时换班覆盖某个时段;配了 PagerDuty 排班 ID 时以 PagerDuty 为准(拉不到就退回内置轮值)。
CREATE TABLE IF NOT EXISTS tbl_oncall_schedule (
  id                BIGINT        NOT NULL AUTO_INCREMENT,
  name              VARCHAR(64)   NOT NULL,
  tier_codes        VARCHAR(255)  NOT NULL DEFAULT '',
  rotation          VARCHAR(16)   NOT NULL DEFAULT 'weekly',
  handoff_time      VARCHAR(5)    NOT NULL DEFAULT '09:00',
  start_date        VARCHAR(10)   NOT NULL,
  primary_members   VARCHAR(1024) NOT NULL DEFAULT '',
  secondary_members VARCHAR(1024) NOT NULL DEFAULT '',
  pd_primary_id     VARCHAR(64)   NOT NULL DEFAULT '',
  pd_secondary_id   VARCHAR(64)   NOT NULL DEFAULT '',
  enabled           TINYINT(1)    NOT NULL DEFAULT 1,
  created_at        DATETIME(3)   NULL,
  updated_at        DATETIME(3)   NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_oncall_schedule_name (name)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;

CREATE TABLE IF NOT EXISTS tbl_oncall_override (
  id          BIGINT       NOT NULL AUTO_INCREMENT,
  schedule_id BIGINT       NOT NULL,
  layer       VARCHAR(16)  NOT NULL,
  user_id     BIGINT       NOT NULL,
  starts_at   DATETIME(3)  NOT NULL,
  ends_at     DATETIME(3)  NOT NULL,
  note        VARCHAR(200) NOT NULL DEFAULT '',
  created_by  VARCHAR(64)  NOT NULL DEFAULT '',
  created_at  DATETIME(3)  NULL,
  PRIMARY KEY (id),
  KEY idx_oncall_override_sched (schedule_id, ends_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
