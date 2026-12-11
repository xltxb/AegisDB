-- 0082: 临时角色授权(权限申请自助化,#469)。用户经申请临时加入某个角色,起止时间内作为附加角色生效。
-- 不写 tbl_role_member:永久成员与临时授权分开,到期不用删行,判定时比一次时间即失效。
-- status:active / expired / revoked;expired 由清理任务标记,判定只看 status = active 且 now 在起止之间。
CREATE TABLE IF NOT EXISTS tbl_temp_role_grant (
  id           BIGINT        NOT NULL AUTO_INCREMENT,
  user_id      BIGINT        NOT NULL,
  role_id      BIGINT        NOT NULL,
  starts_at    DATETIME(3)   NOT NULL,
  ends_at      DATETIME(3)   NOT NULL,
  status       VARCHAR(16)   NOT NULL DEFAULT 'active',
  approval_id  BIGINT        NOT NULL DEFAULT 0,
  approver     VARCHAR(128)  NOT NULL DEFAULT '',
  reason       VARCHAR(512)  NOT NULL DEFAULT '',
  revoked_at   DATETIME(3)   NULL,
  revoked_by   VARCHAR(128)  NOT NULL DEFAULT '',
  created_at   DATETIME(3)   NULL,
  updated_at   DATETIME(3)   NULL,
  PRIMARY KEY (id),
  KEY idx_temp_role_user (user_id, status),
  KEY idx_temp_role_ends (status, ends_at),
  KEY idx_temp_role_role (role_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
