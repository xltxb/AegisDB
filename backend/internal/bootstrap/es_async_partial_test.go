package bootstrap

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// 后台任务:ES _bulk 有条目失败时,任务记失败,日志里写明失败(#432)。原来只看影响行数,记成功。
func TestES_AsyncBulkPartialFailureIsFailed(t *testing.T) {
	v := os.Getenv("AEGISDB_TEST_ES")
	if v == "" {
		t.Skip("未设置 AEGISDB_TEST_ES")
	}
	app := newTestApp(t)
	token := app.login("linwei@aegisdb.io", "aegisdb123")
	p := splitEnv(v, 3)
	r := app.do(http.MethodPost, "/api/v1/connections", token, map[string]any{"engine": "Elasticsearch", "host": p[0], "username": p[1],
		"password": p[2], "name": "es-bulk", "env": "dev", "policy": "audit-only"})
	if r.Code != 0 {
		t.Fatalf("建连接: %s", r.Msg)
	}
	var c struct {
		ID int64 `json:"id"`
	}
	_ = json.Unmarshal(r.Data, &c)
	_ = app.execSQL(token, c.ID, "DELETE /aegis_bulk_t")
	_ = app.execSQL(token, c.ID, "PUT /aegis_bulk_t")
	t.Cleanup(func() { _ = app.execSQL(token, c.ID, "DELETE /aegis_bulk_t") })

	body := "POST /aegis_bulk_t/_bulk\n" +
		`{"index":{"_id":"1"}}` + "\n" + `{"k":1}` + "\n" +
		`{"update":{"_id":"nope"}}` + "\n" + `{"doc":{"k":2}}` + "\n"
	r = app.do(http.MethodPost, "/api/v1/terminal/exec-async", token, map[string]any{"connectionId": c.ID, "sql": body, "reason": "批量部分失败"})
	if r.Code != 0 {
		t.Fatalf("提交后台任务: %s", r.Msg)
	}
	var sub struct {
		JobID int64 `json:"jobId"`
	}
	_ = json.Unmarshal(r.Data, &sub)
	var job struct {
		Status string `json:"status"`
		Log    string `json:"log"`
	}
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		_ = json.Unmarshal(app.do(http.MethodGet, fmt.Sprintf("/api/v1/async-jobs/%d", sub.JobID), token, nil).Data, &job)
		if job.Status == "done" || job.Status == "failed" {
			break
		}
	}
	if job.Status != "failed" || !strings.Contains(job.Log, "部分失败") {
		t.Errorf("部分失败应记失败并写明: %s log=%q", job.Status, job.Log)
	}
}
