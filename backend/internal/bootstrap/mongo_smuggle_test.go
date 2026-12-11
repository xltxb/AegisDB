package bootstrap

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
)

// MongoDB 单条命令:判定与执行用同一份文本(#426)。正则里的 // 不能让判定只看到半条命令 ——
// 夹带的 $where 与不夹带时一样被拦成工单。
func TestMongo_RegexCommentSmugglingIsJudged(t *testing.T) {
	v := os.Getenv("AEGISDB_TEST_MONGO")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_MONGO")
	}
	app := newTestApp(t)
	token := app.login("linwei@aegisdb.io", "aegisdb123")
	p := splitEnv(v, 4)
	r := app.do(http.MethodPost, "/api/v1/connections", token, map[string]any{"engine": "MongoDB", "host": p[0], "username": p[1],
		"password": p[2], "database": p[3], "options": map[string]string{"authSource": p[3]}, "name": "mongo-smuggle", "env": "dev", "policy": "audit-only"})
	if r.Code != 0 {
		t.Fatalf("建连接: %s", r.Msg)
	}
	var c struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(r.Data, &c)
	intercepted := func(cmd string) bool {
		rr := app.do(http.MethodPost, "/api/v1/terminal/exec", token, map[string]any{"connectionId": c.ID, "sql": cmd})
		var o struct {
			Intercepted bool `json:"intercepted"`
		}
		_ = json.Unmarshal(rr.Data, &o)
		return o.Intercepted
	}
	if !intercepted(`db.zz_smuggle.find({$where: "true"})`) {
		t.Fatal("前提:直接写 $where 应被拦成工单")
	}
	if !intercepted("db.zz_smuggle.find({a: /\\//, $where: \"true\"}) /*\n/}) //*/") {
		t.Error("正则里夹带的 $where 也应被拦成工单")
	}
}
