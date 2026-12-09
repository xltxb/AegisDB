package bootstrap

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

// 发布执行阶段里 UPDATE / DELETE 先做回滚快照(#375);做不了时按分层的「回滚脚本可缺」停下或照常执行。
func TestRollback_ReleaseExecuteStage(t *testing.T) {
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"rollback.savePath": t.TempDir()}).Code, 0, "快照目录")
	db := newTargetDB(t)
	dev := app.pgConnAt(admin, "dev", "rb-rel-dev", db)
	stg := app.pgConnAt(admin, "staging", "rb-rel-stg", db)
	for _, q := range []string{
		"CREATE TABLE t_rb (id int PRIMARY KEY, v text)", "INSERT INTO t_rb VALUES (1, 'a'), (2, 'b'), (3, 'c')",
		"CREATE TABLE t_rb_nopk (a int)", "INSERT INTO t_rb_nopk VALUES (1)",
	} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	pid := app.createPipeline(admin, "回滚快照", "", []map[string]any{{"name": "执行变更", "type": "execute"}})
	release := func(sql string) releaseView {
		r := app.submitRelease(admin, map[string]any{"title": "回滚快照", "pipelineId": pid, "connectionId": stg, "sql": sql, "reason": "#375"})
		eq(t, r.Code, 0, "提交发布: "+r.Msg)
		var rel releaseView
		_ = json.Unmarshal(r.Data, &rel)
		return app.confirmExecutionAndWait(admin, rel.ID)
	}

	// 预发分层默认拦下:第 1 条做了快照并生效,第 2 条(无主键)没有执行,阶段失败并写明原因
	done := release("UPDATE t_rb SET v = 'y' WHERE id = 3;\nUPDATE t_rb_nopk SET a = 5 WHERE a = 1;")
	ex := stageByType(done, "execute")
	if ex.Status != "failed" || !strings.Contains(ex.Log, "已生成回滚快照") || !strings.Contains(ex.Log, "做不了回滚快照") || !strings.Contains(ex.Log, "没有主键") {
		t.Fatalf("应在第 2 条停下: %s\n%s", ex.Status, ex.Log)
	}
	var snaps []model.RollbackSnapshot
	app.repo.DB().Where("source_kind = ? AND source_id = ?", model.RollbackFromRelease, done.ID).Find(&snaps)
	if len(snaps) != 1 || snaps[0].StmtPos != 1 || snaps[0].Status != model.RollbackAvailable || snaps[0].StageID == 0 {
		t.Fatalf("快照记录不对: %+v", snaps)
	}
	if r := app.execSQL(admin, dev, "SELECT a FROM t_rb_nopk"); strings.Contains(string(r.Data), "5") {
		t.Errorf("被拦下的语句不应执行: %s", r.Data)
	}

	// 打开预发分层的「回滚脚本可缺」:照常执行,日志写明没有回滚脚本
	app.setTierSwitch(admin, "staging", "rollbackOptional", true)
	done = release("UPDATE t_rb_nopk SET a = 6 WHERE a = 1")
	ex = stageByType(done, "execute")
	if ex.Status != "success" || !strings.Contains(ex.Log, "没有回滚脚本") {
		t.Fatalf("分层允许时应照常执行: %s\n%s", ex.Status, ex.Log)
	}
}
