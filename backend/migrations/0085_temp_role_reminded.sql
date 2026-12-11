-- 0085: 临时角色的到期提醒(#475)。reminded_at 记已经提醒过(到期前一天,一条只提醒一次;续期时清空)。
ALTER TABLE tbl_temp_role_grant ADD COLUMN reminded_at DATETIME(3) NULL;
