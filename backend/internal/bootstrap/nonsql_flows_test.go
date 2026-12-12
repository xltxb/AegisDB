package bootstrap

// 六个非 SQL 引擎在审批、脚本、后台执行三条流程上的服务层用例(PRD 非 SQL 引擎接入审批与发布,工单 03)。
//
// 连真实实例:变量与集成测试环境(test/integration/env.sh)一致,没设就跳过。每个引擎在 dev 连接上:
//   1. 后台任务:两条读命令按方言拆开逐条执行(#313),任务完成;
//   2. 脚本:一份带高危命令的多行脚本整份送审,批准后执行(执行前校验文件哈希),逐条都跑了;
//   3. 终端:一条高危命令被拦成工单,批准后执行成功。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

type nonSQLFlow struct {
	name     string
	env      string
	body     func(v string) map[string]any // 建连接的请求体(不含 name / env / policy)
	setup    []string                      // 准备对象(dev 上直接执行;失败忽略,对象可能已存在)
	async    string                        // 两条读命令
	asyncMin int                           // 至少读到的行数
	script   string                        // 带高危命令的多行脚本
	ext      string                        // 脚本扩展名
	approve  string                        // 一条会被拦成工单的高危命令
	check    string                        // 脚本执行后核对它的写命令生效了:读这条命令
	want     string                        // 读到的结果里要有这个
	// 发布流水线(工单 07):备份点命令(空 = 流水线不带备份点)、发布内容(写)、执行后校验(读,要有结果)
	relBackup, relBody, relVerify string
}

// splitEnv: host:port/a/b/c → ["host:port", "a", "b", "c"]
func splitEnv(v string, n int) []string {
	p := strings.SplitN(v, "/", n)
	for len(p) < n {
		p = append(p, "")
	}
	return p
}

func nonSQLFlows() []nonSQLFlow {
	ddbTable := fmt.Sprintf("aegis_flow_%d", time.Now().UnixNano()%1_000_000)
	// 脚本写入的标记每次运行都不同:上一轮留下的数据不会让"写命令生效了"的核对误过
	mk := fmt.Sprintf("mk%d", time.Now().UnixNano()%1_000_000_000)
	// Cassandra 发布写入的分区键也每次不同:校验只按分区键读(按普通列过滤要 ALLOW FILTERING,算全表扫描,
	// 执行后校验按发起人与分层判定时要审批,#444)
	relKey := 1000 + time.Now().UnixNano()%1_000_000_000
	return []nonSQLFlow{
		{
			name: "MongoDB", env: "AEGISDB_TEST_MONGO",
			body: func(v string) map[string]any {
				p := splitEnv(v, 4)
				return map[string]any{"engine": "MongoDB", "host": p[0], "username": p[1], "password": p[2], "database": p[3],
					"options": map[string]string{"authSource": p[3]}}
			},
			setup:     []string{`db.aegis_flow.insertOne({k: 1})`},
			async:     "db.aegis_flow.find({k: 1})\ndb.aegis_flow.find({k: 1})",
			asyncMin:  2,
			script:    "db.aegis_flow.insertOne({k: 2, m: \"" + mk + "\"})\ndb.aegis_flow.find({$where: \"true\"})\n",
			ext:       ".js",
			approve:   `db.aegis_flow.find({$where: "true"})`,
			check:     `db.aegis_flow.find({m: "` + mk + `"}, {m: 1, _id: 0})`,
			want:      mk,
			relBackup: `db.aegis_flow.aggregate([{$match: {k: 1}}, {$out: "aegis_flow_bak_` + mk + `"}])`,
			relBody:   `db.aegis_flow.insertOne({k: 3, r: "` + mk + `"})`,
			relVerify: `db.aegis_flow.find({r: "` + mk + `"})`,
		},
		{
			name: "Redis", env: "AEGISDB_TEST_REDIS",
			body: func(v string) map[string]any {
				p := splitEnv(v, 4)
				return map[string]any{"engine": "Redis", "host": p[0], "username": p[1], "password": p[2], "database": p[3]}
			},
			setup:     []string{`SET aegis:flow 1`},
			async:     "GET aegis:flow\nGET aegis:flow",
			asyncMin:  2,
			script:    "SET aegis:flow " + mk + "\nKEYS aegis:flow*\n",
			ext:       ".redis",
			approve:   `KEYS aegis:flow*`,
			check:     `GET aegis:flow`,
			want:      mk,
			relBackup: `COPY aegis:flow aegis:flow:bak:` + mk,
			relBody:   `SET aegis:rel:` + mk + ` 1`,
			relVerify: `GET aegis:rel:` + mk,
		},
		{
			name: "Elasticsearch", env: "AEGISDB_TEST_ES",
			body: func(v string) map[string]any {
				p := splitEnv(v, 3)
				return map[string]any{"engine": "Elasticsearch", "host": p[0], "username": p[1], "password": p[2]}
			},
			setup:     []string{`PUT /aegis_flow`, `POST /aegis_flow/_doc?refresh=true {"k": 1}`},
			async:     "GET /aegis_flow/_search\nGET /aegis_flow/_search",
			asyncMin:  2,
			script:    "POST /aegis_flow/_doc?refresh=true {\"k\": 2, \"m\": \"" + mk + "\"}\nGET /aegis_flow/_search {\"script_fields\": {\"a\": {\"script\": \"1\"}}}\n",
			ext:       ".http",
			approve:   `GET /aegis_flow/_search {"script_fields": {"a": {"script": "1"}}}`,
			check:     `GET /aegis_flow/_search {"query": {"match": {"m": "` + mk + `"}}}`,
			want:      mk,
			relBackup: `POST /_reindex {"source": {"index": "aegis_flow"}, "dest": {"index": "aegis_flow_bak_` + mk + `"}}`,
			relBody:   `POST /aegis_flow/_doc?refresh=true {"k": 3, "r": "` + mk + `"}`,
			relVerify: `GET /aegis_flow/_search {"query": {"match": {"r": "` + mk + `"}}}`,
		},
		{
			name: "DynamoDB", env: "AEGISDB_TEST_DYNAMODB",
			body: func(v string) map[string]any {
				return map[string]any{"engine": "DynamoDB", "secret": "fake-secret",
					"options": map[string]string{"region": "us-east-1", "endpoint": v, "accessKeyId": "fakeid"}}
			},
			setup: []string{`CreateTable {"TableName": "` + ddbTable + `", "AttributeDefinitions": [{"AttributeName": "pk", "AttributeType": "S"}],
				"KeySchema": [{"AttributeName": "pk", "KeyType": "HASH"}], "BillingMode": "PAY_PER_REQUEST"}`,
				`INSERT INTO "` + ddbTable + `" VALUE {'pk': 'a'}`},
			async:     `SELECT * FROM "` + ddbTable + `" WHERE pk = 'a'` + "\n" + `SELECT * FROM "` + ddbTable + `" WHERE pk = 'a'`,
			asyncMin:  2,
			script:    `INSERT INTO "` + ddbTable + `" VALUE {'pk': 'b', 'm': '` + mk + `'}` + "\n" + `SELECT * FROM "` + ddbTable + `"` + "\n", // 全表扫描:严格模式要审批
			ext:       ".json",
			approve:   `SELECT * FROM "` + ddbTable + `"`,
			check:     `SELECT * FROM "` + ddbTable + `" WHERE pk = 'b'`,
			want:      mk,
			relBackup: "",
			relBody:   `INSERT INTO "` + ddbTable + `" VALUE {'pk': 'r` + mk + `'}`,
			relVerify: `SELECT * FROM "` + ddbTable + `" WHERE pk = 'r` + mk + `'`,
		},
		{
			name: "Cassandra", env: "AEGISDB_TEST_CASSANDRA",
			body: func(v string) map[string]any {
				p := splitEnv(v, 4)
				return map[string]any{"engine": "Cassandra", "host": p[0], "username": p[1], "password": p[2], "database": p[3]}
			},
			setup:     []string{`CREATE TABLE IF NOT EXISTS aegis_flow_m (k int PRIMARY KEY, v int, m text)`, `INSERT INTO aegis_flow_m (k, v) VALUES (1, 1)`},
			async:     "SELECT * FROM aegis_flow_m WHERE k = 1;\nSELECT * FROM aegis_flow_m WHERE k = 1;",
			asyncMin:  2,
			script:    "INSERT INTO aegis_flow_m (k, v, m) VALUES (2, 2, '" + mk + "');\nSELECT * FROM aegis_flow_m;\n", // 全表扫描:严格模式要审批
			ext:       ".cql",
			approve:   `SELECT * FROM aegis_flow_m`,
			check:     `SELECT m FROM aegis_flow_m WHERE k = 2`,
			want:      mk,
			relBackup: `INSERT INTO aegis_flow_m_bak_` + mk + ` SELECT * FROM aegis_flow_m WHERE k = 1`,
			relBody:   fmt.Sprintf(`INSERT INTO aegis_flow_m (k, v, m) VALUES (%d, 3, '%s')`, relKey, mk),
			relVerify: fmt.Sprintf(`SELECT * FROM aegis_flow_m WHERE k = %d`, relKey),
		},
		{
			name: "Azure Cosmos DB", env: "AEGISDB_TEST_COSMOS",
			body: func(v string) map[string]any {
				p := splitEnv(v, 2)
				return map[string]any{"engine": "Azure Cosmos DB", "host": p[0], "database": p[1],
					"secret":  "C2y6yDjf5/R+ob0N8A7Cgv30VRDJIWEHLM+4QDU5DE2nQ9nDuVTqobD4b8mGGyPMbIZnqyMsEcaGQy67XIw/Jw==",
					"options": map[string]string{"tls": "false"}}
			},
			setup: []string{`CreateContainer {"container": "aegis_flow", "partitionKey": "/k"}`,
				`UpsertItem {"container": "aegis_flow", "partitionKey": "a", "item": {"id": "1", "k": "a"}}`},
			async:     "SELECT * FROM aegis_flow f WHERE f.k = 'a'\nSELECT * FROM aegis_flow f WHERE f.k = 'a'",
			asyncMin:  2,
			script:    "UpsertItem {\"container\": \"aegis_flow\", \"partitionKey\": \"a\", \"item\": {\"id\": \"2\", \"k\": \"a\", \"m\": \"" + mk + "\"}}\nSELECT * FROM aegis_flow\n", // 跨分区:严格模式要审批
			ext:       ".json",
			approve:   `SELECT * FROM aegis_flow`,
			check:     `SELECT f.m FROM aegis_flow f WHERE f.k = 'a' AND f.id = '2'`,
			want:      mk,
			relBackup: `INSERT INTO aegis_flow_bak_` + mk + ` SELECT * FROM aegis_flow f WHERE f.k = 'a'`,
			relBody:   `UpsertItem {"container": "aegis_flow", "partitionKey": "a", "item": {"id": "r` + mk + `", "k": "a"}}`,
			// 带上分区键:校验语句按发起人的权限与分层规则判定(#445),严格模式下跨分区查询不能直接执行
			relVerify: `SELECT * FROM aegis_flow f WHERE f.k = 'a' AND f.id = 'r` + mk + `'`,
		},
	}
}

func TestNonSQLEngines_ApprovalScriptAsyncFlows(t *testing.T) {
	ran := 0
	for _, f := range nonSQLFlows() {
		v := os.Getenv(f.env)
		if v == "" {
			continue
		}
		ran++
		t.Run(f.name, func(t *testing.T) {
			app := newTestApp(t)
			token := app.login("linwei@aegisdb.io", "aegisdb123")
			eq(t, app.do(http.MethodPut, "/api/v1/settings", token, map[string]any{"script.savePath": t.TempDir()}).Code, 0, "脚本保存路径")
			body := f.body(v)
			body["name"], body["env"], body["policy"] = "flow-"+f.name, "dev", "audit-only"
			r := app.do(http.MethodPost, "/api/v1/connections", token, body)
			if r.Code != 0 {
				t.Fatalf("建连接: %s", r.Msg)
			}
			var c struct {
				ID int64 `json:"id"`
			}
			_ = json.Unmarshal(r.Data, &c)
			for _, q := range f.setup {
				_ = app.execSQL(token, c.ID, q)
			}

			// 1. 后台任务:两条读命令
			r = app.do(http.MethodPost, "/api/v1/terminal/exec-async", token, map[string]any{"connectionId": c.ID, "sql": f.async, "reason": "非 SQL 流程"})
			eq(t, r.Code, 0, "提交后台任务: "+r.Msg)
			var sub struct {
				JobID int64 `json:"jobId"`
			}
			_ = json.Unmarshal(r.Data, &sub)
			var job struct {
				Status string `json:"status"`
				Rows   int    `json:"rows"`
				Log    string `json:"log"`
			}
			for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
				_ = json.Unmarshal(app.do(http.MethodGet, fmt.Sprintf("/api/v1/async-jobs/%d", sub.JobID), token, nil).Data, &job)
				if job.Status == "done" || job.Status == "failed" {
					break
				}
			}
			if job.Status != "done" || job.Rows < f.asyncMin {
				t.Errorf("后台任务: %s rows=%d log=%q", job.Status, job.Rows, job.Log)
			}

			// 2. 脚本:整份送审,批准后执行
			r = app.do(http.MethodPost, "/api/v1/scripts/execute", token, map[string]any{
				"content": f.script, "filename": "flow" + f.ext, "connectionId": c.ID,
			})
			var out struct {
				Exec struct {
					ApprovalNo string `json:"approvalNo"`
				} `json:"exec"`
			}
			_ = json.Unmarshal(r.Data, &out)
			if out.Exec.ApprovalNo == "" {
				t.Fatalf("带高危命令的脚本应整份送审: code=%d msg=%s data=%s", r.Code, r.Msg, r.Data)
			}
			ap := app.approvalByNo(token, out.Exec.ApprovalNo)
			approver := app.login("zhangwei@aegisdb.io", "aegisdb123")
			eq(t, app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/approve", approver, nil).Code, 0, "批准脚本")
			if r := app.do(http.MethodPost, "/api/v1/approvals/"+itoa(ap.ID)+"/execute", token, nil); r.Code != 0 {
				t.Fatalf("执行脚本: code=%d msg=%s", r.Code, r.Msg)
			}
			if done := app.ticketByNo(token, ap.ApNo); done.ExecStatus == "failed" || done.ExecutedAt == nil {
				t.Errorf("脚本工单: %+v", done)
			}
			if r := app.execSQL(token, c.ID, f.check); r.Code != 0 || !strings.Contains(string(r.Data), f.want) {
				t.Errorf("脚本里的写命令应已生效(%s 的结果里要有 %s): code=%d %s", f.check, f.want, r.Code, r.Data)
			}

			// 3. 终端:高危命令拦成工单,批准后执行
			if done := app.runOwnTicket(token, c.ID, f.approve); done.ExecStatus == "failed" || done.ExecutedAt == nil {
				t.Errorf("命令工单: %+v", done)
			}
		})
	}
	if ran == 0 {
		t.Skip("没有设置任何非 SQL 引擎的 AEGISDB_TEST_* 变量(见 test/integration/env.sh)")
	}
}

// 发布流水线(工单 07):六个引擎各走 规范审查 → 备份点 → 执行 → 执行后校验 → 成功。规范审查因引擎不支持 SQL
// 审查而跳过(#323);备份点按引擎的白名单复制到新目标(#327 起);执行后校验按判定能力认读(#325)。DynamoDB Local
// 不支持按需备份(CreateBackup),它的流水线不带备份点。
func TestNonSQLEngines_ReleasePipeline(t *testing.T) {
	ran := 0
	for _, f := range nonSQLFlows() {
		v := os.Getenv(f.env)
		if v == "" {
			continue
		}
		ran++
		t.Run(f.name, func(t *testing.T) {
			app := newTestApp(t)
			token := app.login("linwei@aegisdb.io", "aegisdb123")
			body := f.body(v)
			body["name"], body["env"], body["policy"] = "rel-"+f.name, "dev", "audit-only"
			r := app.do(http.MethodPost, "/api/v1/connections", token, body)
			if r.Code != 0 {
				t.Fatalf("建连接: %s", r.Msg)
			}
			var c struct {
				ID int64 `json:"id"`
			}
			_ = json.Unmarshal(r.Data, &c)
			for _, q := range f.setup {
				_ = app.execSQL(token, c.ID, q)
			}
			cfg := func(m map[string]any) string { b, _ := json.Marshal(m); return string(b) }
			stages := []map[string]any{{"name": "规范审查", "type": "review", "config": `{"failOn":"error"}`}}
			if f.relBackup != "" {
				stages = append(stages, map[string]any{"name": "备份点", "type": "backup", "config": cfg(map[string]any{"sql": f.relBackup})})
			}
			stages = append(stages,
				map[string]any{"name": "执行变更", "type": "execute"},
				map[string]any{"name": "执行后校验", "type": "verify", "config": cfg(map[string]any{"sql": f.relVerify, "expect": "nonempty"})},
			)
			pid := app.createPipeline(token, "流水线 "+f.name, "", stages)
			r = app.submitRelease(token, map[string]any{
				"title": "非 SQL 发布", "pipelineId": pid, "connectionId": c.ID, "sql": f.relBody, "reason": "工单 07",
			})
			if r.Code != 0 {
				t.Fatalf("收单: %s", r.Msg)
			}
			var rel releaseView
			_ = json.Unmarshal(r.Data, &rel)
			done := app.confirmExecutionAndWait(token, rel.ID)
			if done.Status != "success" {
				for _, st := range done.Stages {
					t.Logf("阶段 %s %s: %s", st.Type, st.Status, st.Log)
				}
				t.Fatalf("发布应成功: %s(%s)", done.Status, done.Error)
			}
			if st := stageByType(done, "review"); st == nil || st.Status != "skipped" {
				t.Errorf("规范审查应跳过: %+v", st)
			}
			if f.relBackup != "" {
				if st := stageByType(done, "backup"); st == nil || st.Status != "success" {
					t.Errorf("备份点应成功: %+v", st)
				}
			}
		})
	}
	if ran == 0 {
		t.Skip("没有设置任何非 SQL 引擎的 AEGISDB_TEST_* 变量(见 test/integration/env.sh)")
	}
}
