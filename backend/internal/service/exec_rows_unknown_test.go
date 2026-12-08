package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/engines"
	"aegisdb/internal/gateway"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

// unknownRowsRunner 像 Cassandra 的驱动:写语句不报影响行数,查询返回一行。
type unknownRowsRunner struct{}

func (unknownRowsRunner) Caps() gateway.RunnerCaps   { return gateway.RunnerCaps{ReadOnly: true} }
func (unknownRowsRunner) Ping(context.Context) error { return nil }
func (unknownRowsRunner) Close() error               { return nil }
func (unknownRowsRunner) Run(_ context.Context, cmd string, _ gateway.RunOptions) (gateway.RunResult, error) {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(cmd)), "SELECT") {
		return gateway.RunResult{Columns: []string{"a"}, Rows: func(yield func([]string, error) bool) { yield([]string{"1"}, nil) }}, nil
	}
	return gateway.RunResult{AffectedUnknown: true}, nil
}

// 数据库没有报影响行数的写语句,批量汇总要说"未知",不能算成 0 行、更不能报"影响 0 行"的警告(#317)。
func TestExecBatch_RowsUnknownIsNotZero(t *testing.T) {
	engines.MarkDrivableForTest(t, engines.Cassandra)
	gateway.RegisterRunnerForTest(t, engines.Cassandra, func(*model.Connection) (gateway.Runner, error) { return unknownRowsRunner{}, nil })
	pw, _ := crypto.EncryptSecret("pw")
	conn := &model.Connection{ID: 7, Name: "cql", Engine: "Cassandra", Host: "127.0.0.1", Port: 9042, Username: "u", Password: pw, Database: "ks"}

	res := batchSvc().execCommand(context.Background(), conn,
		"INSERT INTO t (k, a) VALUES (1, 1);\nUPDATE t SET a = 2 WHERE k = 1;\nSELECT a FROM t WHERE k = 1;", 10*time.Second)
	if res.Err != nil {
		t.Fatalf("整批应当成功: %v · %s", res.Err, res.Output)
	}
	if res.OutputRef == nil || res.OutputRef.Code != model.OutBatchDoneUnknown {
		t.Fatalf("应换成行数未知的说法: %+v · %s", res.OutputRef, res.Output)
	}
	if a := res.OutputRef.Args; a["n"] != "3" || a["rows"] != "0" || a["u"] != "2" {
		t.Errorf("参数不对: %+v", a)
	}
	if strings.Contains(res.Output, "影响 0 行") {
		t.Errorf("行数未知不能报成影响 0 行: %q", res.Output)
	}
}
