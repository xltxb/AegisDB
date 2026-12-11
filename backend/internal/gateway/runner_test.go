package gateway

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aegisdb/internal/engines"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

// fakeRunner 是一个没有 database/sql 的引擎:命令按前缀决定行为。
//
//	rows N      返回 N 行(列 k, v)
//	affect N    影响 N 行
//	block       一直等到 ctx 结束
//	fail        报错
type fakeRunner struct {
	readOnly bool
	pingErr  error

	mu      sync.Mutex
	ran     []string
	opts    []RunOptions
	closed  atomic.Int32
	blocked chan struct{}
	sawDone atomic.Bool
}

func (f *fakeRunner) Caps() RunnerCaps           { return RunnerCaps{ReadOnly: f.readOnly} }
func (f *fakeRunner) Ping(context.Context) error { return f.pingErr }
func (f *fakeRunner) Close() error               { f.closed.Add(1); return nil }

func (f *fakeRunner) Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error) {
	f.mu.Lock()
	f.ran, f.opts = append(f.ran, cmd), append(f.opts, opts)
	f.mu.Unlock()
	var n int
	switch {
	case strings.HasPrefix(cmd, "rows "):
		fmt.Sscan(strings.TrimPrefix(cmd, "rows "), &n)
		return RunResult{Columns: []string{"k", "v"}, Rows: func(yield func([]string, error) bool) {
			for i := 0; i < n; i++ {
				if !yield([]string{fmt.Sprint(i), "x"}, nil) {
					return
				}
			}
		}}, nil
	case strings.HasPrefix(cmd, "affect "):
		fmt.Sscan(strings.TrimPrefix(cmd, "affect "), &n)
		return RunResult{Affected: int64(n)}, nil
	case strings.HasPrefix(cmd, "partial "): // 批量里 N 条生效、1 条失败(ES _bulk 的样子)
		fmt.Sscan(strings.TrimPrefix(cmd, "partial "), &n)
		return RunResult{Affected: int64(n), Failed: 1, Notice: "1 条失败,第一条:document_missing"}, nil
	case cmd == "notice":
		return RunResult{Affected: 1, Notice: "已在后台执行:任务 n1:42"}, nil
	case cmd == "block":
		if f.blocked != nil {
			close(f.blocked)
		}
		<-ctx.Done()
		f.sawDone.Store(true)
		return RunResult{}, ctx.Err()
	case cmd == "fail":
		return RunResult{}, errors.New("syntax error near fail")
	}
	return RunResult{AffectedUnknown: true}, nil
}

func (f *fakeRunner) lastOpts() RunOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opts[len(f.opts)-1]
}

// withFakeRunner 把 Snowflake 当成一个经 Runner 执行、矩阵只声明执行 / 取消 / 审核的引擎(假 Runner 挂上去,
// 盖过它真的驱动与声明),返回一个配好凭据的连接。
func withFakeRunner(t *testing.T, f *fakeRunner) (*model.Connection, *atomic.Int32) {
	t.Helper()
	engines.MarkDrivableForTest(t, engines.Snowflake)
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec, engines.FeatCancel, engines.FeatReview)
	made := &atomic.Int32{}
	RegisterRunnerForTest(t, engines.Snowflake, func(*model.Connection) (Runner, error) {
		made.Add(1)
		return f, nil
	})
	pw, _ := crypto.EncryptSecret("pw")
	return &model.Connection{ID: 1, Name: "sf", Engine: "Snowflake", Username: "GW", Password: pw,
		EngineOptions: model.ConnOptions{"account": "acme"}}, made
}

func TestRunner_ExecutesThroughTheExecutor(t *testing.T) {
	f := &fakeRunner{}
	conn, _ := withFakeRunner(t, f)
	if !RealExecSupported(conn) || UnsupportedEngineErr(conn.Engine) != nil {
		t.Fatal("a runner engine with credentials is real-executable")
	}
	x := NewExecutor()

	res := x.Run(context.Background(), conn, "rows 3", time.Second)
	if res.Err != nil || res.Simulated || len(res.Columns) != 2 || len(res.Data) != 3 || res.Output != "+ 3 rows" {
		t.Fatalf("result set: %+v", res)
	}
	res = x.Run(context.Background(), conn, fmt.Sprintf("rows %d", maxResultRows+5), time.Second)
	if !res.Truncated || len(res.Data) != maxResultRows {
		t.Fatalf("truncation: %d rows, truncated=%v", len(res.Data), res.Truncated)
	}
	res = x.Run(context.Background(), conn, "affect 7", time.Second)
	if res.Err != nil || res.Rows != 7 || res.OutputRef == nil || res.OutputRef.Code != model.OutExecAffected {
		t.Fatalf("affected: %+v", res)
	}
	res = x.Run(context.Background(), conn, "other", time.Second)
	if res.Err != nil || !res.RowsUnknown {
		t.Fatalf("unknown affected: %+v", res)
	}
	res = x.Run(context.Background(), conn, "fail", time.Second)
	if res.Err == nil || res.OutputRef == nil || res.OutputRef.Code != model.OutExecFailed {
		t.Fatalf("driver error: %+v", res)
	}
	if o := f.lastOpts(); o.ReadOnly || o.MaxRows != maxResultRows {
		t.Errorf("options: %+v", o)
	}
}

func TestRunner_CancelAndTimeoutReachTheRunner(t *testing.T) {
	f := &fakeRunner{blocked: make(chan struct{})}
	conn, _ := withFakeRunner(t, f)
	x := NewExecutor()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan ExecResult)
	go func() { done <- x.Run(ctx, conn, "block", time.Minute) }()
	<-f.blocked
	cancel()
	res := <-done
	if !errors.Is(res.Err, context.Canceled) || res.OutputRef == nil || res.OutputRef.Code != model.OutExecCancelled {
		t.Fatalf("cancel: %+v", res)
	}
	if !f.sawDone.Load() {
		t.Fatal("the runner never saw the cancellation")
	}

	f.blocked = nil
	res = x.Run(context.Background(), conn, "block", 50*time.Millisecond)
	if !errors.Is(res.Err, context.DeadlineExceeded) || res.OutputRef == nil || res.OutputRef.Code != model.OutExecTimeout {
		t.Fatalf("timeout: %+v", res)
	}
}

// 只读执行:Runner 没有数据库层面的只读手段就拒绝,不静默放开;有就把要求传下去。
func TestRunner_ReadOnlyGuard(t *testing.T) {
	f := &fakeRunner{}
	conn, _ := withFakeRunner(t, f)
	// 矩阵声明了"只读用户可用",Runner 自己也得有只读手段(矩阵说不支持的情形见 features_test.go)
	engines.SetFeaturesForTest(t, engines.Snowflake, engines.FeatExec, engines.FeatCancel, engines.FeatReadOnly)
	ro := WithReadOnlyGuard(context.Background())
	if _, err := RealRun(ro, conn, "rows 1", time.Second); err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("no read-only means: %v", err)
	}
	if _, err := RealRunAsyncGuarded(conn, "rows 1", time.Second, nil, true); err == nil {
		t.Fatal("async read-only without the means must be refused")
	}
	if len(f.ran) != 0 {
		t.Fatalf("refused commands reached the runner: %v", f.ran)
	}

	f.readOnly = true
	if _, err := RealRun(ro, conn, "rows 1", time.Second); err != nil {
		t.Fatal(err)
	}
	if !f.lastOpts().ReadOnly {
		t.Fatal("ReadOnly not passed to a runner that can honour it")
	}
}

func TestRunner_ExecSessionIsDedicated(t *testing.T) {
	shared := &fakeRunner{}
	conn, made := withFakeRunner(t, shared)
	if _, err := RealRun(context.Background(), conn, "rows 1", time.Second); err != nil {
		t.Fatal(err)
	}
	if made.Load() != 1 {
		t.Fatalf("shared runner made %d times", made.Load())
	}
	// 第二次执行用缓存的那个
	if _, err := RealRun(context.Background(), conn, "rows 1", time.Second); err != nil || made.Load() != 1 {
		t.Fatalf("not cached: made=%d err=%v", made.Load(), err)
	}
	s, err := OpenExecSession(conn)
	if err != nil {
		t.Fatal(err)
	}
	if made.Load() != 2 {
		t.Fatal("the session should have its own runner")
	}
	if _, err := RealRun(WithExecSession(context.Background(), s), conn, "affect 1", time.Second); err != nil {
		t.Fatal(err)
	}
	before := shared.closed.Load()
	if err := s.Close(); err != nil || shared.closed.Load() != before+1 {
		t.Fatal("closing the session closes its runner")
	}
	// 拨号要素变了:不能再用缓存里那个
	conn2 := *conn
	conn2.EngineOptions = model.ConnOptions{"account": "other"}
	if _, err := RealRun(context.Background(), &conn2, "rows 1", time.Second); err != nil || made.Load() != 3 {
		t.Fatalf("changed account reused the cached runner: made=%d", made.Load())
	}
}

func TestRunner_CheckAndAsync(t *testing.T) {
	f := &fakeRunner{}
	conn, _ := withFakeRunner(t, f)
	if r := Check(conn); r.Kind != CheckOK {
		t.Fatalf("check: %+v", r)
	}
	f.pingErr = fmt.Errorf("bad token: %w", ErrRunnerAuth)
	if r := Check(conn); r.Kind != CheckAuthFailed {
		t.Fatalf("auth: %+v", r)
	}
	f.pingErr = errors.New("dial tcp: i/o timeout")
	if r := Check(conn); r.Kind != CheckUnreachable {
		t.Fatalf("unreachable: %+v", r)
	}
	n, err := RealRunAsyncGuarded(conn, "rows 4", time.Second, nil, false)
	if err != nil || n != 4 {
		t.Fatalf("async rows: %d %v", n, err)
	}
	n, err = RealRunAsyncGuarded(conn, "affect 9", time.Second, nil, false)
	if err != nil || n != 9 {
		t.Fatalf("async affected: %d %v", n, err)
	}

	// 没有凭据:不是真连,也不去拨
	bare := *conn
	bare.Username = ""
	if RealExecSupported(&bare) {
		t.Fatal("no credentials, no real execution")
	}
	if r := Check(&bare); r.Kind != CheckNoCredentials {
		t.Fatalf("no credentials: %+v", r)
	}
}

// 只有 database/sql 才有的功能(导出等):明确说不支持,不说成"没配凭据"。
func TestRunner_OtherFeaturesSayUnsupported(t *testing.T) {
	conn, _ := withFakeRunner(t, &fakeRunner{})
	err := RealQueryEach(context.Background(), conn, "rows 1", time.Second, func([]string) error { return nil }, func([]string) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "暂不支持") {
		t.Fatalf("export: %v", err)
	}
}

func TestDocumentsResult_FlattensTopLevelFields(t *testing.T) {
	r := DocumentsResult([]map[string]any{
		{"name": "a", "phone": "13800000000", "n": float64(3), "tags": []any{"x", "y"}},
		{"name": "b", "addr": map[string]any{"city": "sh"}, "ok": true, "gone": nil},
	})
	if got := strings.Join(r.Columns, ","); got != "n,name,phone,tags,addr,gone,ok" {
		t.Fatalf("columns: %s", got)
	}
	var rows [][]string
	for row, err := range r.Rows {
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, row)
	}
	want := [][]string{
		{"3", "a", "13800000000", `["x","y"]`, "", "", ""},
		{"", "b", "", "", `{"city":"sh"}`, "", "true"},
	}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("rows:\n got  %q\n want %q", rows, want)
	}
	// 给了投影的列序:按它排,其余接在后面
	r = DocumentsResult([]map[string]any{{"id_card": "1", "name": "a", "z": 1}}, "name", "id_card")
	if got := strings.Join(r.Columns, ","); got != "name,id_card,z" {
		t.Fatalf("ordered columns: %s", got)
	}
}

// 非 SQL 引擎的后台任务按判定用的拆分逐条执行,遇错即停并说明是第几条;经 Runner 接入的 SQL 引擎仍整段发出(#313)。
func TestRunner_AsyncSplitsNonSQLCommands(t *testing.T) {
	f := &fakeRunner{}
	engines.MarkDrivableForTest(t, engines.Redis)
	RegisterRunnerForTest(t, engines.Redis, func(*model.Connection) (Runner, error) { return f, nil })
	pw, _ := crypto.EncryptSecret("pw")
	conn := &model.Connection{ID: 2, Name: "r", Engine: "Redis", Host: "127.0.0.1", Port: 6379, Password: pw}

	n, err := RealRunAsyncGuarded(conn, "rows 2\naffect 3\nrows 4", time.Second, nil, false)
	if err != nil || n != 9 {
		t.Fatalf("三条命令合计: %d %v", n, err)
	}
	if want := []string{"rows 2", "affect 3", "rows 4"}; !slices.Equal(f.ran, want) {
		t.Fatalf("逐条发出: %q,应为 %q", f.ran, want)
	}

	f.ran = nil
	_, err = RealRunAsyncGuarded(conn, "affect 1\nfail\naffect 2", time.Second, nil, false)
	if err == nil || !strings.Contains(err.Error(), "第 2 / 3 条命令失败") || !strings.Contains(err.Error(), "syntax error near fail") {
		t.Fatalf("出错的那条: %v", err)
	}
	if want := []string{"affect 1", "fail"}; !slices.Equal(f.ran, want) {
		t.Fatalf("遇错即停: %q", f.ran)
	}

	// 经 Runner 接入的 SQL 引擎:整段一次
	g := &fakeRunner{}
	sf, _ := withFakeRunner(t, g)
	if _, err := RealRunAsyncGuarded(sf, "rows 1;\nrows 2", time.Second, nil, false); err != nil {
		t.Fatal(err)
	}
	if len(g.ran) != 1 {
		t.Fatalf("SQL 引擎的后台任务应整段发出: %q", g.ran)
	}
}

// 后台任务报出数据库没有报影响行数的命令条数,不计入行数(#317)。
func TestRunner_AsyncCountsUnknownRows(t *testing.T) {
	f := &fakeRunner{}
	engines.MarkDrivableForTest(t, engines.Redis)
	RegisterRunnerForTest(t, engines.Redis, func(*model.Connection) (Runner, error) { return f, nil })
	pw, _ := crypto.EncryptSecret("pw")
	conn := &model.Connection{ID: 3, Name: "r", Engine: "Redis", Host: "127.0.0.1", Port: 6379, Password: pw}
	r, err := RealRunAsyncRows(conn, "rows 2\nunknown\naffect 3", time.Second, nil, false)
	if err != nil || r.N != 5 || r.Unknown != 1 {
		t.Fatalf("行数与未知条数: %+v %v", r, err)
	}
}

// 后台任务:引擎的提示进任务日志;批量操作有条目失败时这一条按失败处理,生效的行照算(#432)。
func TestRunner_AsyncNoticesAndPartialFailure(t *testing.T) {
	f := &fakeRunner{}
	engines.MarkDrivableForTest(t, engines.Redis)
	RegisterRunnerForTest(t, engines.Redis, func(*model.Connection) (Runner, error) { return f, nil })
	pw, _ := crypto.EncryptSecret("pw")
	conn := &model.Connection{ID: 3, Name: "r", Engine: "Redis", Host: "127.0.0.1", Port: 6379, Password: pw}

	var notes []string
	r, err := RealRunAsyncRows(conn, "notice\naffect 2", time.Second, func(s string) { notes = append(notes, s) }, false)
	if err != nil || r.N != 3 {
		t.Fatalf("%+v %v", r, err)
	}
	if len(notes) != 1 || !strings.Contains(notes[0], "任务 n1:42") {
		t.Errorf("引擎的提示应进日志: %q", notes)
	}

	notes = nil
	r, err = RealRunAsyncRows(conn, "affect 1\npartial 2\naffect 5", time.Second, func(s string) { notes = append(notes, s) }, false)
	if err == nil || !strings.Contains(err.Error(), "第 2 / 3 条命令失败") || !strings.Contains(err.Error(), "部分失败") {
		t.Fatalf("部分失败应按失败处理: %v", err)
	}
	if r.N != 3 {
		t.Errorf("生效的行应算上(1 + 2),实际 %d", r.N)
	}
	if f.ran[len(f.ran)-1] != "partial 2" {
		t.Errorf("遇错即停: %q", f.ran)
	}
}
