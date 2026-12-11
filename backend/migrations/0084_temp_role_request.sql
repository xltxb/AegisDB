-- 0084: 临时角色的申请与审批(#473)。申请先作为一行 status = pending 的临时授权写下(days = 申请的天数),
-- 审批单经 temp_role_grant_id 指回它;批准时改成 active 并从批准那一刻起算 days 天。renew_of 留给续期。
ALTER TABLE tbl_temp_role_grant ADD COLUMN days INT NOT NULL DEFAULT 0, ADD COLUMN renew_of BIGINT NOT NULL DEFAULT 0;
ALTER TABLE tbl_approval ADD COLUMN temp_role_grant_id BIGINT NOT NULL DEFAULT 0, ADD KEY idx_approval_temp_role (temp_role_grant_id);
