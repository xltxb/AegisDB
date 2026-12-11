package bootstrap

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

// fakeRedisRunner 顶替真的 Redis 驱动:读命令返回一行,其余报影响 1 行。
type fakeRedisRunner struct{}

func (fakeRedisRunner) Caps() gateway.RunnerCaps   { return gateway.RunnerCaps{ReadOnly: true} }
func (fakeRedisRunner) Ping(context.Context) error { return nil }
func (fakeRedisRunner) Close() error               { return nil }
func (fakeRedisRunner) Run(_ context.Context, cmd string, _ gateway.RunOptions) (gateway.RunResult, error) {
	up := strings.ToUpper(strings.TrimSpace(cmd))
	if strings.HasPrefix(up, "GET ") || strings.HasPrefix(up, "EVAL_RO ") {
		return gateway.RunResult{Columns: []string{"value"}, Rows: func(yield func([]string, error) bool) { yield([]string{"on"}, nil) }}, nil
	}
	return gateway.RunResult{Affected: 1}, nil
}

// 非 SQL 引擎的执行后校验(#325):方言的读命令照常校验;写命令、多条命令、引擎专属的高危读(只读脚本)
// 不许当校验。
func TestRelease_NonSQLVerifyAcceptsDialectReads(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Redis)
	gateway.RegisterRunnerForTest(t, engines.Redis, func(*model.Connection) (gateway.Runner, error) { return fakeRedisRunner{}, nil })
	app := newTestApp(t)
	token := app.login("linwei@aegisdb.io", "aegisdb123")
	redis := app.addConn(token, "cache-dev", "Redis", "dev", "redis.example.com", "0", "", "pw")

	for _, c := range []struct {
		verify, want, logHas string
	}{
		{`GET cfg:feature`, "success", ""},
		{`SET cfg:feature off`, "failed", "只读"},
		{`GET cfg:a\nGET cfg:b`, "failed", "一条命令"},
		{`EVAL_RO \"return 1\" 0`, "failed", "副作用"},
	} {
		pid := app.createPipeline(token, "校验 "+c.verify, "", []map[string]any{
			{"name": "执行变更", "type": "execute"},
			{"name": "执行后校验", "type": "verify", "config": `{"sql":"` + c.verify + `","expect":"nonempty"}`},
		})
		r := app.submitRelease(token, map[string]any{
			"title": "开关", "pipelineId": pid, "connectionId": redis, "sql": "SET cfg:feature on", "reason": "回归测试",
		})
		eq(t, r.Code, 0, "submit: "+r.Msg)
		var rel releaseView
		_ = json.Unmarshal(r.Data, &rel)
		done := app.confirmExecutionAndWait(token, rel.ID)
		vf := stageByType(done, "verify")
		if done.Status != c.want || vf == nil {
			t.Errorf("校验 %q:发布 %s(%s),应为 %s", c.verify, done.Status, done.Error, c.want)
			continue
		}
		if c.logHas != "" && !strings.Contains(vf.Log, c.logHas) {
			t.Errorf("校验 %q 的日志应说明原因(%s): %q", c.verify, c.logHas, vf.Log)
		}
	}
}

// 非 SQL 引擎的备份点(#327):不在引擎白名单里的命令,在执行任何一条之前整段拒绝,日志写明原因。
func TestRelease_NonSQLBackupRefusesNonCopyCommands(t *testing.T) {
	app := newTestApp(t)
	token := app.login("linwei@aegisdb.io", "aegisdb123")
	mongo := app.addConn(token, "docs-dev", "MongoDB", "dev", "mongo.example.com", "app", "u", "pw")
	pid := app.createPipeline(token, "文档备份", "", []map[string]any{
		{"name": "备份点", "type": "backup", "config": `{"sql":"db.orders.aggregate([{$out: \"orders_bak\"}])\ndb.orders.drop()"}`},
		{"name": "执行变更", "type": "execute"},
	})
	r := app.submitRelease(token, map[string]any{
		"title": "清理", "pipelineId": pid, "connectionId": mongo,
		"sql": `db.orders.updateMany({status: "x"}, {$set: {status: "y"}})`, "reason": "回归测试",
	})
	eq(t, r.Code, 0, "submit: "+r.Msg)
	var rel releaseView
	_ = json.Unmarshal(r.Data, &rel)
	done := app.waitRelease(token, rel.ID, "failed", "success")
	bk := stageByType(done, "backup")
	if done.Status != "failed" || bk == nil || bk.Status != "failed" {
		t.Fatalf("备份点应失败: %s %+v", done.Status, bk)
	}
	if !strings.Contains(bk.Log, "只允许复制数据") || !strings.Contains(bk.Log, "aggregate") {
		t.Errorf("要写明原因: %q", bk.Log)
	}
	if ex := stageByType(done, "execute"); ex != nil && ex.Status == "success" {
		t.Errorf("备份点失败后不该执行: %s", ex.Status)
	}
}

// 同一段备份里目标重复(#329):Redis 的 COPY 遇到已存在的目标不报错、只是不复制,第二条会悄悄失效 ——
// 在碰实例之前就整段拒绝。
func TestRelease_NonSQLBackupRefusesDuplicateTargets(t *testing.T) {
	app := newTestApp(t)
	token := app.login("linwei@aegisdb.io", "aegisdb123")
	redis := app.addConn(token, "cache-dev", "Redis", "dev", "redis.example.com", "0", "", "pw")
	pid := app.createPipeline(token, "缓存备份", "", []map[string]any{
		{"name": "备份点", "type": "backup", "config": `{"sql":"COPY cfg:a cfg:bak\nCOPY cfg:b cfg:bak"}`},
		{"name": "执行变更", "type": "execute"},
	})
	r := app.submitRelease(token, map[string]any{
		"title": "开关", "pipelineId": pid, "connectionId": redis, "sql": "SET cfg:a on", "reason": "回归测试",
	})
	eq(t, r.Code, 0, "submit: "+r.Msg)
	var rel releaseView
	_ = json.Unmarshal(r.Data, &rel)
	done := app.waitRelease(token, rel.ID, "failed", "success")
	bk := stageByType(done, "backup")
	if done.Status != "failed" || bk == nil || !strings.Contains(bk.Log, "cfg:bak") || !strings.Contains(bk.Log, "不止一次") {
		t.Fatalf("目标重复应整段拒绝并写明: %s %+v", done.Status, bk)
	}
}

// 执行后校验按发起人与分层判定(#444):发起人在这个分层的读要审批时,校验语句不执行,阶段失败并写明原因。
func TestRelease_VerifyRejudgedForCreator(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Redis)
	gateway.RegisterRunnerForTest(t, engines.Redis, func(*model.Connection) (gateway.Runner, error) { return fakeRedisRunner{}, nil })
	app := newTestApp(t)
	token := app.login("linwei@aegisdb.io", "aegisdb123")
	redis := app.addConn(token, "cache-dev2", "Redis", "dev", "redis.example.com", "0", "", "pw")
	eq(t, app.do("PUT", "/api/v1/roles/"+itoa(app.roleIDByCode(token, "admin"))+"/capabilities", token, map[string]any{
		"matrix": map[string]any{"select": map[string]string{"dev": "approve"}},
	}).Code, 0, "把管理员在 dev 的读改成需审批")
	pid := app.createPipeline(token, "校验复判", "", []map[string]any{
		{"name": "执行变更", "type": "execute"},
		{"name": "执行后校验", "type": "verify", "config": `{"sql":"GET cfg:feature","expect":"nonempty"}`},
	})
	r := app.submitRelease(token, map[string]any{
		"title": "开关", "pipelineId": pid, "connectionId": redis, "sql": "SET cfg:feature on", "reason": "回归测试",
	})
	eq(t, r.Code, 0, "submit: "+r.Msg)
	var rel releaseView
	_ = json.Unmarshal(r.Data, &rel)
	done := app.confirmExecutionAndWait(token, rel.ID)
	vf := stageByType(done, "verify")
	if done.Status != "failed" || vf == nil || !strings.Contains(vf.Log, "不能直接执行") {
		t.Fatalf("校验应按发起人复判、不执行: %s %+v", done.Status, vf)
	}
}
