package bootstrap

// 没有 database/sql 驱动的引擎经 Runner 接入执行层(#224,ADR 0027)。
//
// 一个假的非 SQL Runner 挂在 Snowflake 上(它还没有真驱动),走完整的 HTTP 路径:判定 → 执行 →
// 打码 → 审计;只读用户在没有只读手段的 Runner 上被拒。取消与超时在 gateway 的 runner_test.go。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
)

const runnerPlainIDCard = "110101199003071234"

type docRunner struct {
	readOnly bool
	mu       sync.Mutex
	ran      []string
	ro       []bool
}

func (d *docRunner) Caps() gateway.RunnerCaps   { return gateway.RunnerCaps{ReadOnly: d.readOnly} }
func (d *docRunner) Ping(context.Context) error { return nil }
func (d *docRunner) Close() error               { return nil }
func (d *docRunner) Run(_ context.Context, cmd string, o gateway.RunOptions) (gateway.RunResult, error) {
	d.mu.Lock()
	d.ran, d.ro = append(d.ran, cmd), append(d.ro, o.ReadOnly)
	d.mu.Unlock()
	switch {
	case strings.HasPrefix(cmd, "SELECT"):
		return gateway.DocumentsResult([]map[string]any{
			{"name": "zhang", "id_card": runnerPlainIDCard},
			{"name": "li", "id_card": runnerPlainIDCard},
		}, "name", "id_card"), nil // 列序按投影(见 DocumentsResult)
	case strings.HasPrefix(cmd, "UPDATE"):
		return gateway.RunResult{Affected: 2}, nil
	}
	return gateway.RunResult{}, errors.New("unsupported command")
}

func (d *docRunner) commands() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.ran...)
}

type termOut struct {
	Output  string     `json:"output"`
	Failed  bool       `json:"failed"`
	Columns []string   `json:"columns"`
	Data    [][]string `json:"data"`
}

func TestRunnerEngine_ExecuteMaskAuditAndReadOnly(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Snowflake)
	// 矩阵声明只读用户可用:这里测的是 Runner 自己的只读手段(矩阵说不支持的情形见 engine_features_test.go)
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec, engines.FeatCancel, engines.FeatReview, engines.FeatReadOnly)
	fake := &docRunner{}
	gateway.RegisterRunnerForTest(t, engines.Snowflake, func(c *model.Connection) (gateway.Runner, error) {
		if _, _, err := gateway.ConnCredentials(c); err != nil {
			return nil, err
		}
		return fake, nil
	})
	app := newTestApp(t)
	admin := app.login("linwei@aegisdb.io", "aegisdb123")
	app.setTierSwitch(admin, "dev", "maskSensitive", true)
	app.setTierSwitch(admin, "prod", "maskSensitive", true)
	app.addSensitiveColumn(admin, "t_person", "id_card", "partial")

	mk := func(name, env string) int64 {
		r := app.do(http.MethodPost, "/api/v1/connections", admin, map[string]any{
			"name": name, "engine": "Snowflake", "env": env, "username": "GW", "password": "pw",
			"options": map[string]string{"account": "acme-" + env}, "tags": "analytics",
		})
		if r.Code != 0 {
			t.Fatalf("新建 %s: %s", name, r.Msg)
		}
		var c model.Connection
		_ = json.Unmarshal(r.Data, &c)
		return c.ID
	}
	dev, prod := mk("sf-dev", "dev"), mk("sf-prod", "prod")

	// 连通性检查走 Runner 的 Ping
	if r := app.do(http.MethodPost, "/api/v1/connections/"+itoa(dev)+"/test", admin, nil); r.Code != 0 {
		t.Fatalf("连通性检查: %s", r.Msg)
	}

	exec := func(token string, conn int64, q string) termOut {
		t.Helper()
		r := app.execSQL(token, conn, q)
		if r.Code != 0 {
			t.Fatalf("执行 %q: code=%d msg=%s", q, r.Code, r.Msg)
		}
		var o termOut
		_ = json.Unmarshal(r.Data, &o)
		return o
	}

	// 读:结果集按行列回来,敏感字段在离开网关前已打码
	o := exec(admin, dev, "SELECT name, id_card FROM t_person")
	if o.Failed || len(o.Data) != 2 || strings.Join(o.Columns, ",") != "name,id_card" {
		t.Fatalf("结果集: %+v", o)
	}
	raw, _ := json.Marshal(o)
	if strings.Contains(string(raw), runnerPlainIDCard) {
		t.Fatal("明文身份证号出了网关")
	}
	if o.Data[0][0] != "zhang" || !strings.HasPrefix(o.Data[0][1], "110") || !strings.Contains(o.Data[0][1], "*") {
		t.Errorf("只打码敏感列: %v", o.Data[0])
	}
	row := app.latestAuditWhere(t, "读", "instance = ? AND command LIKE ?", "sf-dev", "SELECT name, id_card%")
	eq(t, row.Result, "executed", "读的审计")

	// 写:影响行数
	o = exec(admin, dev, "UPDATE t_person SET name = 'x' WHERE id = 1")
	if o.Failed || !strings.Contains(o.Output, "2") {
		t.Fatalf("写: %+v", o)
	}
	app.latestAuditWhere(t, "写", "instance = ? AND command LIKE ? AND result = ?", "sf-dev", "UPDATE t_person%", "executed")

	// 驱动报错:如实失败,也进审计
	o = exec(admin, dev, "VACUUM")
	if !o.Failed || !strings.Contains(o.Output, "unsupported command") {
		t.Fatalf("驱动报错: %+v", o)
	}
	app.latestAuditWhere(t, "失败", "instance = ? AND command = ?", "sf-dev", "VACUUM")

	// 只读用户:Runner 没有数据库层面的只读手段 —— 拒绝,不下发
	ro := app.login("zhaolei@aegisdb.io", "aegisdb123") // 研发只读
	before := len(fake.commands())
	o = exec(ro, prod, "SELECT name FROM t_person")
	if !o.Failed || !strings.Contains(o.Output, "只读") {
		t.Fatalf("没有只读手段时只读用户应被拒: %+v", o)
	}
	if len(fake.commands()) != before {
		t.Fatal("被拒的命令到了 Runner")
	}
	// 有只读手段:照常执行,并把只读要求传下去
	fake.readOnly = true
	o = exec(ro, prod, "SELECT name FROM t_person")
	if o.Failed || len(o.Data) != 2 {
		t.Fatalf("有只读手段时只读用户应照常查询: %+v", o)
	}
	fake.mu.Lock()
	lastRO := fake.ro[len(fake.ro)-1]
	fake.mu.Unlock()
	if !lastRO {
		t.Fatal("只读要求没有传给 Runner")
	}
}
