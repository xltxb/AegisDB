-- 0083: 角色的「可申请」与最长天数(权限申请自助化,#471)。只有 requestable = 1 的角色能被临时申请,
-- 每次最长 temp_max_days 天(不超过全局上限 tempRole.maxDays)。
ALTER TABLE tbl_role ADD COLUMN requestable TINYINT(1) NOT NULL DEFAULT 0, ADD COLUMN temp_max_days INT NOT NULL DEFAULT 0;
