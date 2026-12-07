package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
	"aegisdb/pkg/resp"
)

func TestRequireFeature(t *testing.T) {
	mysql := &model.Connection{Engine: "MySQL 8.0"}
	for _, f := range engines.AllFeatures {
		if err := RequireFeature(mysql, f); err != nil {
			t.Errorf("mysql %s: %v", f, err)
		}
	}
	// DynamoDB 接入之后(#269)按它声明的功能:不能导出
	if err := RequireFeature(&model.Connection{Engine: "DynamoDB"}, engines.FeatExport); err == nil {
		t.Error("dynamodb declares no export")
	}
	if err := RequireFeature(&model.Connection{Engine: "PostgreSQL"}, engines.FeatOSC); err == nil {
		t.Error("postgres has no online schema change")
	}
	// 矩阵只管网关能驱动的引擎:没填引擎的老连接、驱动不了的引擎照原来的路走
	for _, c := range []*model.Connection{nil, {Engine: ""}, {Engine: "ClickHouse"}, {Engine: "Cassandra 4"}} {
		if err := RequireFeature(c, engines.FeatExport); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}

	engines.MarkDrivableForTest(t, engines.Snowflake)
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec)
	err := RequireFeature(&model.Connection{Engine: "Snowflake"}, engines.FeatExport)
	var fe *FeatureError
	if !errors.As(err, &fe) || fe.Feature != engines.FeatExport || fe.RespCode() != resp.CodeEngineUnsupported {
		t.Fatalf("unsupported: %v", err)
	}
	if err.Error() != "Snowflake 不支持数据导出" || apimsg.RefOf(err) == nil {
		t.Errorf("message %q ref %v", err.Error(), apimsg.RefOf(err))
	}
	// 每项功能都有自己的一句话,不落到兜底那句
	for _, f := range engines.AllFeatures {
		if msg := FeatureErr("X", f).Error(); msg == "X 暂不支持这项功能(目前只支持执行命令)" || apimsg.RefOf(FeatureErr("X", f)) == nil {
			t.Errorf("%s: %q", f, msg)
		}
	}
}

// 执行路径上的三道闸:执行本身、EXPLAIN、只读执行。被拒的命令不到 Runner。
func TestRunFeatures_RefuseBeforeTheRunner(t *testing.T) {
	f := &fakeRunner{readOnly: true}
	conn, _ := withFakeRunner(t, f)
	ctx := context.Background()

	// Runner 引擎的起点:能执行,不保证 EXPLAIN 只取计划,不给只读用户
	if _, err := RealRun(ctx, conn, "rows 1", time.Second); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		run  func() error
		feat engines.Feature
	}{
		{"explain", func() error { _, err := RealRun(ctx, conn, "EXPLAIN ANALYZE SELECT 1", time.Second); return err }, engines.FeatExplain},
		{"explain async", func() error {
			_, err := RealRunAsyncGuarded(conn, "explain select 1", time.Second, nil, false)
			return err
		}, engines.FeatExplain},
		// Runner 自己有只读手段也不行:矩阵没声明
		{"read-only", func() error { _, err := RealRun(WithReadOnlyGuard(ctx), conn, "rows 1", time.Second); return err }, engines.FeatReadOnly},
		{"read-only async", func() error { _, err := RealRunAsyncGuarded(conn, "rows 1", time.Second, nil, true); return err }, engines.FeatReadOnly},
	} {
		before := len(f.ran)
		var fe *FeatureError
		if err := c.run(); !errors.As(err, &fe) || fe.Feature != c.feat {
			t.Errorf("%s: %v", c.name, err)
		}
		if len(f.ran) != before {
			t.Errorf("%s: the refused command reached the runner", c.name)
		}
	}

	// 矩阵连执行都不声明:执行器、RealRun、后台任务都拒
	engines.SetFeaturesForTest(t, engines.Snowflake)
	before := len(f.ran)
	res := NewExecutor().Run(ctx, conn, "rows 1", time.Second)
	if !IsFeatureErr(res.Err) || res.OutputRef == nil || res.OutputRef.Code != model.OutExecFailed {
		t.Errorf("executor: %+v", res)
	}
	if _, err := RealRun(ctx, conn, "rows 1", time.Second); !IsFeatureErr(err) {
		t.Errorf("RealRun: %v", err)
	}
	if _, err := RealRunAsyncGuarded(conn, "rows 1", time.Second, nil, false); !IsFeatureErr(err) {
		t.Errorf("async: %v", err)
	}
	if len(f.ran) != before {
		t.Error("refused commands reached the runner")
	}
}
