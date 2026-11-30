package bootstrap

import (
	"log/slog"

	"gorm.io/gorm"

	"aegisdb/internal/model"
)

// repairCapabilityLevels rewrites capability-matrix cells whose level is not
// allow / approve / deny to deny (#190).
//
// Before the API validated the level, any string was stored as-is, and the
// judgement chain read it as allow. It now refuses such a cell, so deny is
// already what it means; writing it down makes the permissions page show that,
// and lets the page save the role again — it re-sends the whole matrix, and the
// API rejects the bad cell.
//
// Runs on every start (both schema paths go through seedPipelineReference). The
// API no longer accepts bad levels, so after the first run it finds nothing; when
// it does change something it logs which role and cell.
func repairCapabilityLevels(db *gorm.DB) error {
	// Filtered in Go, not with `level NOT IN (...)`: under a case-insensitive
	// collation (MySQL utf8mb4_unicode_ci, and the test store) "Deny" equals
	// "deny" in SQL, but model.LevelRank — what the judgement chain uses — does
	// not accept it. The matrix is roles × capabilities × tiers: small.
	var rows []model.RoleCapability
	if err := db.Find(&rows).Error; err != nil {
		return err
	}
	for _, c := range rows {
		if model.ValidLevel(c.Level) {
			continue
		}
		if err := db.Model(&model.RoleCapability{}).
			Where("role_id = ? AND capability = ? AND tier_code = ?", c.RoleID, c.Capability, c.TierCode).
			Update("level", model.LevelDeny).Error; err != nil {
			return err
		}
		slog.Warn("capability matrix: unknown level rewritten to deny",
			"roleId", c.RoleID, "capability", c.Capability, "tier", c.TierCode, "was", c.Level)
	}
	return nil
}
