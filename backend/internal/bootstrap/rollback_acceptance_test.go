package bootstrap

import (
	"encoding/json"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
)

// 数据变更回滚脚本的端到端验收(.scratch/rollback 工单 09),在真实 MySQL 上(AEGISDB_TEST_MYSQL;PG 一路见
// rollback_approval / release / ticket 三个用例):
//
//  1. 审批单执行 UPDATE 做了快照;回滚前别人改过的行跳过;其余行回到执行前。
//  2. 生产分层上做不了快照的(多表写法、超上限)被拦下,单子退回已批准。
//  3. 发布执行阶段的 DELETE 做了快照,回滚后数据回来。
//  4. 快照过期清理后不能再发起回滚。
func TestRollback_AcceptanceMySQL(t *testing.T) {
	v := os.Getenv("AEGISDB_TEST_MYSQL")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_MYSQL,跳过")
	}
	p := strings.SplitN(v, "/", 3)
	hp := strings.SplitN(p[0], ":", 2)
	port, _ := strconv.Atoi(hp[1])
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	approver := app.login("zhangwei@aegisdb.io", "aegisdb123")
	db := "rb_acc_" + strconv.FormatInt(time.Now().UnixNano()%1_000_000, 10)
	conn := func(env, database string) int64 {
		r := app.do(http.MethodPost, "/api/v1/connections", admin, map[string]any{
			"name": "rb-acc-" + env + "-" + database, "engine": "MySQL", "host": hp[0], "port": port,
			"username": p[1], "password": p[2], "database": database, "env": env, "policy": "audit-only", "defaultRole": "dba_l2",
		})
		var c struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(r.Data, &c)
		if r.Code != 0 || c.ID == 0 {
			t.Fatalf("建连接: %s", r.Msg)
		}
		return c.ID
	}
	boot := conn("dev", "mysql")
	if r := app.execSQL(admin, boot, "CREATE DATABASE "+db); r.Code != 0 {
		t.Fatalf("建库: %s", r.Msg)
	}
	dev, prod := conn("dev", db), conn("prod", db)
	for _, q := range []string{
		"CREATE TABLE t_acc (id INT PRIMARY KEY, v VARCHAR(16), amt DECIMAL(10,2))",
		"INSERT INTO t_acc VALUES (1, 'a', 1.10), (2, 'b', 2.20), (3, 'c', 3.30)",
		"CREATE TABLE t_acc_nopk (a INT)", "INSERT INTO t_acc_nopk VALUES (1)",
	} {
		if r := app.execSQL(admin, dev, q); r.Code != 0 {
			t.Fatalf("%s: %s", q, r.Msg)
		}
	}
	rows := func() string { // 只取数据:整段回执里带着耗时,两次查询不会一样
		var v struct {
			Data [][]string `json:"data"`
		}
		_ = json.Unmarshal(app.execSQL(admin, dev, "SELECT id, v, amt FROM t_acc ORDER BY id").Data, &v)
		b, _ := json.Marshal(v.Data)
		return string(b)
	}
	snapsOf := func(kind string, id int64) []model.RollbackSnapshot {
		var s []model.RollbackSnapshot
		app.repo.DB().Where("source_kind = ? AND source_id = ?", kind, id).Find(&s)
		return s
	}
	rollback := func(snapID int64) (int, string) {
		r := app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+itoa(snapID)+"/rollback", admin, map[string]any{"reason": "验收"})
		var c struct {
			ApprovalNo string `json:"approvalNo"`
		}
		_ = json.Unmarshal(r.Data, &c)
		if r.Code != 0 {
			t.Fatalf("发起回滚: %s", r.Msg)
		}
		ap := app.approvalByNo(admin, c.ApprovalNo)
		eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "批准回滚单")
		r = app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", admin, nil)
		var out struct {
			Output string `json:"output"`
			Rows   int    `json:"rows"`
		}
		_ = json.Unmarshal(r.Data, &out)
		if r.Code != 0 {
			t.Fatalf("执行回滚: %s", r.Msg)
		}
		return out.Rows, out.Output
	}

	// 1. 审批单执行 UPDATE → 别人又改了第 3 行 → 回滚:1、2 行回到执行前,第 3 行保留别人的修改
	done := app.runOwnTicket(admin, prod, "UPDATE t_acc SET v = 'x', amt = amt + 1 WHERE id <= 3")
	if done.ExecStatus == "failed" {
		t.Fatalf("执行失败: %+v", done)
	}
	src := app.approvalByNo(admin, done.ApNo)
	s := snapsOf(model.RollbackFromApproval, src.ID)
	if len(s) != 1 || s[0].SchemaName != db || s[0].RowCount != 3 {
		t.Fatalf("审批单快照: %+v", s)
	}
	if r := app.execSQL(admin, dev, "UPDATE t_acc SET v = 'other' WHERE id = 3"); r.Code != 0 {
		t.Fatal(r.Msg)
	}
	n, out := rollback(s[0].ID)
	if n != 2 || !strings.Contains(out, "id=3") {
		t.Fatalf("回滚结果: %d %s", n, out)
	}
	got := rows()
	for _, want := range []string{`"a"`, `"1.10"`, `"b"`, `"2.20"`, `"other"`, `"4.30"`} {
		if !strings.Contains(got, want) {
			t.Errorf("回滚后应有 %s: %s", want, got)
		}
	}

	// 2. 生产分层做不了快照的被拦下,单子退回已批准
	for sql, why := range map[string]string{
		"UPDATE t_acc a JOIN t_acc_nopk b ON a.id = b.a SET a.v = 'j'": "认不出的写法",
		"DELETE FROM t_acc WHERE id >= 1":                              "超过上限",
	} {
		if why == "超过上限" {
			eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"rollback.maxRows": 1}).Code, 0, "调低上限")
		}
		ap := app.interceptedTicket(admin, prod, sql)
		eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "批准")
		r := app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", admin, nil)
		if r.Code == 0 || !strings.Contains(r.Msg, why) {
			t.Errorf("%s:应被拦下(%s),实际 code=%d %s", sql, why, r.Code, r.Msg)
		}
		if after := app.ticketByNo(admin, ap.ApNo); after.ExecutedAt != nil {
			t.Errorf("%s:拦下后应退回已批准", sql)
		}
	}
	eq(t, app.do(http.MethodPut, "/api/v1/settings", admin, map[string]any{"rollback.maxRows": 10000}).Code, 0, "恢复上限")
	if !strings.Contains(rows(), `"other"`) {
		t.Error("被拦下的语句不应执行")
	}

	// 3. 发布执行阶段的 DELETE → 回滚后数据回来
	before := rows()
	pid := app.createPipeline(admin, "回滚验收", "", []map[string]any{{"name": "执行变更", "type": "execute"}})
	r := app.submitRelease(admin, map[string]any{"title": "回滚验收", "pipelineId": pid, "connectionId": dev, "sql": "DELETE FROM t_acc WHERE id = 1", "reason": "验收"})
	eq(t, r.Code, 0, "提交发布: "+r.Msg)
	var rel releaseView
	_ = json.Unmarshal(r.Data, &rel)
	fin := app.confirmExecutionAndWait(admin, rel.ID)
	if ex := stageByType(fin, "execute"); ex.Status != "success" || !strings.Contains(ex.Log, "已生成回滚快照") {
		t.Fatalf("发布执行: %s\n%s", ex.Status, ex.Log)
	}
	s = snapsOf(model.RollbackFromRelease, fin.ID)
	if len(s) != 1 {
		t.Fatalf("发布单快照: %+v", s)
	}
	if n, _ := rollback(s[0].ID); n != 1 || rows() != before {
		t.Errorf("发布单回滚后应与执行前一致:\n%s\n%s", rows(), before)
	}

	// 4. 快照过期清理后不能再发起回滚
	done = app.runOwnTicket(admin, prod, "UPDATE t_acc SET v = 'y' WHERE id = 2")
	src = app.approvalByNo(admin, done.ApNo)
	s = snapsOf(model.RollbackFromApproval, src.ID)
	app.repo.DB().Model(&model.RollbackSnapshot{}).Where("id = ?", s[0].ID).Update("expires_at", time.Now().Add(-time.Hour))
	app.svc.SweepRollbackRetention()
	r = app.do(http.MethodPost, "/api/v1/rollback-snapshots/"+itoa(s[0].ID)+"/rollback", admin, map[string]any{"reason": "过期了"})
	if r.Code == 0 || !strings.Contains(r.Msg, "保留期") {
		t.Errorf("过期的快照不能发起回滚: code=%d %s", r.Code, r.Msg)
	}
}
