package bootstrap

import (
	"gorm.io/gorm"

	"aegisdb/internal/model"
)

// tierRollbackOptionalGuard marks that dev / uat have been switched on once (migration 0076).
const tierRollbackOptionalGuard = "envtier.rollbackOptional.backfilled"

// backfillTierRollbackOptional 把 dev / uat 的「回滚脚本可缺」打开一次(#371)。
//
// 迁移 0076 加的列默认关:做不了回滚快照的 UPDATE / DELETE 一律拦下。开发、演练分层上这道闸只是摩擦;
// prod、staging、gli 保持关。只做一次(设置表里记一行),运维之后在分层页上关掉的不会被重启改回去。
func backfillTierRollbackOptional(db *gorm.DB) error {
	var done int64
	if err := db.Model(&model.Setting{}).Where("k = ?", tierRollbackOptionalGuard).Count(&done).Error; err != nil {
		return err
	}
	if done > 0 {
		return nil
	}
	if err := db.Model(&model.EnvTier{}).Where("code IN ?", []string{model.EnvDev, model.EnvUat}).
		Update("rollback_optional", true).Error; err != nil {
		return err
	}
	return db.Create(&model.Setting{K: tierRollbackOptionalGuard, V: "1"}).Error
}
