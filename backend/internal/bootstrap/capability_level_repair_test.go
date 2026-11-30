package bootstrap

import (
	"testing"

	"aegisdb/internal/model"
)

// #190: a level that isn't allow/approve/deny, stored before the API validated
// it, is rewritten to deny at startup. Deny is what the judgement chain already
// does with it; storing it makes the permissions page show the truth, and lets
// the page save the role again (it re-sends the whole matrix, and the API now
// rejects the bad cell).
func TestRepairCapabilityLevels_UnknownBecomesDeny(t *testing.T) {
	app := newTestApp(t)
	db := app.repo.DB()
	ro := roleIDByCode(t, app, "ro")

	set := func(cap, tier, level string) {
		t.Helper()
		if err := db.Save(&model.RoleCapability{RoleID: ro, Capability: cap, TierCode: tier, Level: level}).Error; err != nil {
			t.Fatal(err)
		}
	}
	get := func(cap, tier string) string {
		t.Helper()
		var row model.RoleCapability
		if err := db.Where("role_id = ? AND capability = ? AND tier_code = ?", ro, cap, tier).First(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row.Level
	}
	set("write", "prod", "block")
	set("ddl", "prod", "Deny")
	set("select", "prod", model.LevelApprove)

	if err := repairCapabilityLevels(db); err != nil {
		t.Fatal(err)
	}
	eq2(t, get("write", "prod"), model.LevelDeny, "block → deny")
	eq2(t, get("ddl", "prod"), model.LevelDeny, "Deny → deny")
	eq2(t, get("select", "prod"), model.LevelApprove, "合法级别不动")
}
