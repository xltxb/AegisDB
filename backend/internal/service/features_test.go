package service

import (
	"testing"

	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

// 功能矩阵(ADR 0028)里不是接口入口的三处:发布前预检、OSC 路由、执行窗口的放行判定。
// 接口入口的用例在 bootstrap/engine_features_test.go。

func TestPrecheck_EngineWithoutPrecheckIsNotChecked(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Snowflake)
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec)
	conn := &model.Connection{Engine: "Snowflake", Username: "GW"}
	res := (&Services{}).precheckRelease(conn, []string{"ALTER TABLE t ADD c INT"})
	if len(res.Issues) != 1 || res.Issues[0].Kind != PrecheckSkipped || res.Issues[0].Ref.Code != model.PreEngineUnsupported {
		t.Fatalf("%+v", res.Issues)
	}
	if res.Issues[0].Message != "Snowflake 不支持发布前的语法与对象检查,均未检查" || res.Errors != 0 {
		t.Errorf("不拦发布,只说没检查: %+v", res)
	}
}

func TestOSCEngine_FollowsTheMatrix(t *testing.T) {
	for label, want := range map[string]bool{
		"MySQL 8.0": true, "PolarDB": true, "Aurora MySQL": true,
		"TiDB": false, "MariaDB": false, "PostgreSQL": false, "Oracle": false, "": false, "Snowflake": false,
	} {
		if oscEngine(label) != want {
			t.Errorf("oscEngine(%q) = %v", label, !want)
		}
	}
	engines.SetFeaturesForTest(t, engines.MySQL, engines.FeatExec)
	if oscEngine("MySQL") {
		t.Error("the matrix took OSC away from MySQL")
	}
}

func TestExecWindow_EngineWithoutWindowsNeverStays(t *testing.T) {
	conn := &model.Connection{Engine: "MySQL"}
	stmts := []string{"UPDATE t SET a = 1"}
	if !staysInDatabase(conn, "app", stmts) {
		t.Fatal("baseline: stays in app")
	}
	engines.SetFeaturesForTest(t, engines.MySQL, engines.FeatExec)
	if staysInDatabase(conn, "app", stmts) {
		t.Error("an engine without execution windows must not be let through by one")
	}
}
