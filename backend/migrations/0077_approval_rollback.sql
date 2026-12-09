-- 0077: 回滚单(#381)。一张审批单可以指回一份回滚快照:批准后由发起人执行,按快照把数据改回去。
ALTER TABLE tbl_approval ADD COLUMN rollback_snapshot_id BIGINT NOT NULL DEFAULT 0;
