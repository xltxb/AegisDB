-- 0076: 分层开关「回滚脚本可缺」(#371)。
--
-- 审批单执行与发布执行阶段里的 UPDATE / DELETE 执行前做回滚快照;做不了时(写法认不出、没有主键、超上限 …),
-- 关 = 拦下不执行,开 = 照常执行并写明没有回滚脚本。
--
-- 列默认 FALSE:新建的、自定义的分层都按生产对待。dev / uat 打开由 bootstrap.backfillTierRollbackOptional
-- 在迁移之后做一次,与 0058 同样的做法。
ALTER TABLE tbl_env_tier ADD COLUMN rollback_optional BOOLEAN NOT NULL DEFAULT 0;
