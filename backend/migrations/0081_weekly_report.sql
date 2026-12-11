-- 0081: 慢查询与风险语句周报(#459)。一周一行:week_start 是这周一的日期(网关时区),content 是整份周报的 JSON
-- (各实例一节加全局概览,语句已抹字面量)。重新生成同一周时覆盖这一行。
CREATE TABLE IF NOT EXISTS tbl_weekly_report (
  id            BIGINT       NOT NULL AUTO_INCREMENT,
  week_start    VARCHAR(10)  NOT NULL,
  generated_at  DATETIME(3)  NOT NULL,
  content       MEDIUMTEXT   NOT NULL,
  created_at    DATETIME(3)  NULL,
  updated_at    DATETIME(3)  NULL,
  PRIMARY KEY (id),
  UNIQUE KEY uk_weekly_report_week (week_start)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
