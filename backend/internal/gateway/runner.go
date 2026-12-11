package gateway

// Runner:没有 database/sql 驱动的引擎接入执行层的接口(ADR 0027)。
//
// database/sql 那条路(realdb.go)保持原样;两条路在入口分岔 —— RealRun、RealRunAsyncGuarded、
// Check、OpenExecSession、RealExecSupported 先问 usesRunner —— 结果的收尾(行数上限、终端分页、
// 敏感字段打码、超时只返回已读到的行)共用 collectRows。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"sort"
	"strconv"
	"sync"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
	"aegisdb/pkg/crypto"
)

// Runner 执行一个引擎的命令。实现必须可以被并发调用。
type Runner interface {
	// Run 执行一条已经判定过的命令。ctx 结束(取消、超时)时必须尽快返回,并尽其所能让服务端
	// 停下 —— 取消就是 ctx,没有单独的 Cancel。
	Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error)
	// Ping 确认对端此刻可达、凭据有效。
	Ping(ctx context.Context) error
	// Close 释放连接。重复调用无害。
	Close() error
	// Caps 是这个 Runner 的能力。
	Caps() RunnerCaps
}

// RunOptions 是一次 Run 的要求。
type RunOptions struct {
	// ReadOnly:必须在数据库层面只读执行(只读事务、只读端点……)。只有 Caps().ReadOnly 的
	// Runner 会收到它;做不到的 Runner,网关在下发前就拒绝了。
	ReadOnly bool
	// MaxRows:网关最多读这么多行。Runner 可以据此少取(下推 LIMIT),也可以忽略。
	MaxRows int
}

// RunnerCaps 是 Runner 声明的能力。
type RunnerCaps struct {
	// ReadOnly:能在数据库层面保证 opts.ReadOnly 的执行不写。
	ReadOnly bool
}

// RunResult 是一次 Run 的结果:有列就是结果集(逐行由 Rows 给出),没有列就是影响行数。
type RunResult struct {
	Columns []string
	// Rows 逐行给出结果集;出错时给 (nil, err) 并停止。网关读够了会提前停。
	Rows iter.Seq2[[]string, error]
	// Affected 是影响行数;AffectedUnknown 表示引擎没有报(不要显示成 0)。
	Affected        int64
	AffectedUnknown bool
	// Notice 是要用户留意的一句话(引擎的警告等)。
	Notice string
	// Failed:批量操作里失败的条数(ES 的 _bulk 有 error 的条目、_update_by_query 的 failures)。
	// 不为 0 时这条命令只是部分生效:后台任务按失败处理(#432)。
	Failed int64
}

// resultMasker:Runner 可选实现的、引擎自己的打码补充(按列名的那一步之后再做,只会多打)。结果的形状
// 不是"一列一个字段"的引擎用它:Redis 的 HGETALL 把字段名放在行里(redis_mask.go)。
type resultMasker interface {
	MaskResult(query string, cols []string, data [][]string, rules []SensitiveRule) []string
}

type resultMaskerKey struct{}

// RunnerFactory 为一个连接造一个 Runner。连接上的口令与 secret 是加密的,用 ConnCredentials 取明文。
type RunnerFactory func(conn *model.Connection) (Runner, error)

var runnerReg = struct {
	sync.RWMutex
	m map[string]RunnerFactory
}{m: map[string]RunnerFactory{}}

// RegisterRunner 为引擎目录里 id 这一项注册 Runner(各引擎的驱动包在 init 里调)。重复注册是编程错误。
func RegisterRunner(engineID string, f RunnerFactory) {
	runnerReg.Lock()
	defer runnerReg.Unlock()
	if _, dup := runnerReg.m[engineID]; dup {
		panic("gateway: runner registered twice for " + engineID)
	}
	runnerReg.m[engineID] = f
}

// RegisterRunnerForTest 在测试期间为 id 挂一个 Runner,测试结束时撤下并关掉缓存的实例。
func RegisterRunnerForTest(t interface{ Cleanup(func()) }, engineID string, f RunnerFactory) {
	runnerReg.Lock()
	prev, had := runnerReg.m[engineID]
	runnerReg.m[engineID] = f
	runnerReg.Unlock()
	t.Cleanup(func() {
		runnerReg.Lock()
		if had {
			runnerReg.m[engineID] = prev
		} else {
			delete(runnerReg.m, engineID)
		}
		runnerReg.Unlock()
		closeCachedRunners(engineID)
	})
}

func runnerFactoryFor(conn *model.Connection) (RunnerFactory, bool) {
	id := engines.Resolve(conn.Engine).ID
	if id == "" {
		return nil, false
	}
	runnerReg.RLock()
	defer runnerReg.RUnlock()
	f, ok := runnerReg.m[id]
	return f, ok
}

// usesRunner 报告这个连接的引擎是否经 Runner 执行(而不是 database/sql)。
func usesRunner(conn *model.Connection) bool {
	_, ok := runnerFactoryFor(conn)
	return ok
}

// ConnCredentials 解密连接的口令与引擎 secret(给 RunnerFactory 用)。
func ConnCredentials(conn *model.Connection) (password, secret string, err error) {
	if password, err = crypto.DecryptSecret(conn.Password); err != nil {
		return "", "", err
	}
	if secret, err = crypto.DecryptSecret(conn.EngineSecret); err != nil {
		return "", "", err
	}
	return password, secret, nil
}

// errRunnerOnlyExec:Runner 引擎走到了只有 database/sql 才有的功能(导出、库表树……)。
// 工单 04 的功能矩阵会在界面上把它们藏起来;这里是兜底,说清楚,不说成"没配凭据"。
func errRunnerOnlyExec(conn *model.Connection) error {
	return apimsg.Errorf("%s 暂不支持这项功能(目前只支持执行命令)", conn.Engine)
}

// ---------------------------------------------------------------- 缓存

// runnerCache 按 (引擎, 拨号要素) 缓存 Runner,与 dbPoolCache 同一个思路:拨号要素一变,key 就变。
var runnerCache = struct {
	sync.Mutex
	m map[string]cachedRunner
}{m: map[string]cachedRunner{}}

type cachedRunner struct {
	engineID string
	r        Runner
}

// runnerKey 是连接的拨号要素的指纹:引擎、地址、账号、口令(密文)、库、参数、secret(密文)。
func runnerKey(conn *model.Connection) string {
	h := sha256.New()
	put := func(s string) { h.Write([]byte(s)); h.Write([]byte{0}) }
	put(engines.Resolve(conn.Engine).ID)
	put(conn.Host)
	put(strconv.Itoa(conn.Port))
	put(conn.Username)
	put(conn.Password)
	put(conn.Database)
	keys := make([]string, 0, len(conn.EngineOptions))
	for k := range conn.EngineOptions {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		put(k + "=" + conn.EngineOptions[k])
	}
	put(conn.EngineSecret)
	return hex.EncodeToString(h.Sum(nil))
}

func sharedRunner(conn *model.Connection) (Runner, error) {
	f, ok := runnerFactoryFor(conn)
	if !ok {
		return nil, errRunnerOnlyExec(conn)
	}
	key := runnerKey(conn)
	runnerCache.Lock()
	if c, found := runnerCache.m[key]; found {
		runnerCache.Unlock()
		return c.r, nil
	}
	runnerCache.Unlock()
	r, err := f(conn)
	if err != nil {
		return nil, err
	}
	runnerCache.Lock()
	defer runnerCache.Unlock()
	if c, found := runnerCache.m[key]; found { // 并发时别人先建好了
		_ = r.Close()
		return c.r, nil
	}
	runnerCache.m[key] = cachedRunner{engineID: engines.Resolve(conn.Engine).ID, r: r}
	return r, nil
}

func closeCachedRunners(engineID string) {
	runnerCache.Lock()
	defer runnerCache.Unlock()
	for k, c := range runnerCache.m {
		if c.engineID == engineID {
			_ = c.r.Close()
			delete(runnerCache.m, k)
		}
	}
}

// ---------------------------------------------------------------- 执行

// errReadOnlyUnavailable:只读执行,而 Runner 没有数据库层面的只读手段 —— 拒绝,不静默放开。
func errReadOnlyUnavailable(conn *model.Connection) error {
	return apimsg.Errorf("%s 没有数据库层面的只读手段,只读执行已拒绝", conn.Engine)
}

// runViaRunner 是 RealRun 的 Runner 分支。调用方已在 ctx 上挂好 phaseRec。
func runViaRunner(ctx context.Context, conn *model.Connection, query string, timeout time.Duration) (ExecResult, error) {
	r := sessionRunner(ctx, conn)
	if r == nil {
		shared, err := sharedRunner(conn)
		if err != nil {
			return ExecResult{}, err
		}
		r = shared
	}
	ro := readOnlyGuarded(ctx)
	if ro && !r.Caps().ReadOnly {
		return ExecResult{}, errReadOnlyUnavailable(conn)
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := runOnRunner(ctx, r, query, ro)
	if err != nil && ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
		err = fmt.Errorf("%w (%v)", ctx.Err(), err)
	}
	return res, err
}

func runOnRunner(ctx context.Context, r Runner, query string, ro bool) (ExecResult, error) {
	now := time.Now()
	phaseMark(ctx, func(p *phaseRec) { p.ready = now })
	defer phaseMark(ctx, func(p *phaseRec) {
		p.done = time.Now()
		if p.sent.IsZero() {
			p.sent = p.done
		}
	})
	limit := maxResultRows
	if _, paged := pagingFrom(ctx); paged {
		limit = maxCachedRows
	}
	rr, err := r.Run(ctx, query, RunOptions{ReadOnly: ro, MaxRows: limit})
	sent := time.Now()
	phaseMark(ctx, func(p *phaseRec) { p.sent = sent })
	if err != nil {
		return ExecResult{}, err
	}
	if len(rr.Columns) == 0 {
		if rr.AffectedUnknown {
			return ExecResult{Output: "执行成功", RowsUnknown: true, Notice: rr.Notice}, nil
		}
		return ExecResult{Output: fmt.Sprintf("执行成功 · %d 行受影响", rr.Affected), Rows: int(rr.Affected), Notice: rr.Notice,
			OutputRef: model.NewRuleRef(model.OutExecAffected, "n", strconv.FormatInt(rr.Affected, 10))}, nil
	}
	if m, ok := r.(resultMasker); ok {
		ctx = context.WithValue(ctx, resultMaskerKey{}, m)
	}
	src := &iterRowSource{width: len(rr.Columns)}
	if rr.Rows != nil {
		src.next, src.stop = iter.Pull2(rr.Rows)
		defer src.stop()
	}
	return collectRows(ctx, query, rr.Columns, src, rr.Notice, nil)
}

// iterRowSource 把 RunResult.Rows 接到 collectRows 上。
type iterRowSource struct {
	width int
	next  func() ([]string, error, bool)
	stop  func()
	cur   []string
	err   error
}

func (s *iterRowSource) Next() bool {
	if s.next == nil || s.err != nil {
		return false
	}
	row, err, ok := s.next()
	if !ok {
		return false
	}
	if err != nil {
		s.err = err
		return false
	}
	// 行宽对不上列数:补齐 / 截断,不让下游按下标越界
	s.cur = make([]string, s.width)
	copy(s.cur, row)
	return true
}

func (s *iterRowSource) Scan() ([]string, error) { return s.cur, nil }
func (s *iterRowSource) Err() error              { return s.err }

// sessionRunner 取 ctx 上属于这台实例的专用 Runner(ExecSession);没有返回 nil。
func sessionRunner(ctx context.Context, conn *model.Connection) Runner {
	s, _ := ctx.Value(execSessionKey{}).(*ExecSession)
	if s == nil || s.runner == nil || s.key != "runner\x00"+runnerKey(conn) {
		return nil
	}
	return s.runner
}

// openRunnerSession 为一次执行开一个专用 Runner(OpenExecSession 的 Runner 分支)。
func openRunnerSession(conn *model.Connection) (*ExecSession, error) {
	f, _ := runnerFactoryFor(conn)
	r, err := f(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	if err := r.Ping(ctx); err != nil {
		_ = r.Close()
		return nil, err
	}
	return &ExecSession{key: "runner\x00" + runnerKey(conn), runner: r}, nil
}

// runAsyncViaRunner 是 RealRunAsyncGuarded 的 Runner 分支:专为这个任务开一个 Runner,跑完关掉。
// 有结果集时读完它,返回读到的行数。
func runAsyncViaRunner(conn *model.Connection, query string, timeout time.Duration, readOnly bool, onNotice func(string)) (AsyncRows, error) {
	f, _ := runnerFactoryFor(conn)
	r, err := f(conn)
	if err != nil {
		return AsyncRows{}, err
	}
	defer r.Close()
	if readOnly && !r.Caps().ReadOnly {
		return AsyncRows{}, errReadOnlyUnavailable(conn)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// 非 SQL 引擎一次只收一条命令:按判定用的同一个拆分拆开,在同一个 Runner 上逐条执行,遇错即停(#313)。
	// 判定是逐条判的,整段一次发出就不是判过的那几条了(Redis 的分词把换行当空白,几行会并成一条)。
	// 经 Runner 接入的 SQL 引擎(BigQuery 的脚本等)仍整段发出:脚本里的变量要在同一次执行里。
	units := []string{query}
	if nonSQL(conn.Engine) {
		if _, execs := SplitExec(conn.Engine, query); len(execs) > 0 {
			units = execs
		}
	}
	var total AsyncRows
	for i, u := range units {
		n, unknown, notice, err := runAsyncUnit(ctx, r, u, readOnly)
		total.N += n // 部分生效的那一条,生效的行也算上
		if notice != "" && onNotice != nil {
			if len(units) > 1 {
				notice = fmt.Sprintf("第 %d 条:%s", i+1, notice)
			}
			onNotice(notice) // 引擎的提示进任务日志(部分失败、服务器端任务号 …,#432)
		}
		if err != nil {
			if len(units) > 1 {
				err = apimsg.Errorf("第 %d / %d 条命令失败:%w", i+1, len(units), err)
			}
			return total, err
		}
		if unknown {
			total.Unknown++
		}
	}
	return total, nil
}

// runAsyncUnit 执行后台任务里的一条命令:有结果集时读完它、返回读到的行数,否则返回影响的行数;
// 数据库没有报影响行数时(CQL、PartiQL、Cosmos 的写 …)unknown 为真,行数记 0(#317)。
//
// 返回引擎的提示(Notice);批量操作有条目失败时(Failed > 0)返回生效的行数与一个错误:只部分生效的命令
// 不能记成成功(#432)。
func runAsyncUnit(ctx context.Context, r Runner, query string, readOnly bool) (int64, bool, string, error) {
	rr, err := r.Run(ctx, query, RunOptions{ReadOnly: readOnly})
	if err == nil && len(rr.Columns) > 0 && rr.Rows != nil {
		var n int64
		for _, rerr := range rr.Rows {
			if rerr != nil {
				err = rerr
				break
			}
			n++
		}
		if err == nil {
			return n, false, rr.Notice, nil
		}
	}
	if err != nil {
		if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
			err = fmt.Errorf("%w (%v)", ctx.Err(), err)
		}
		return 0, false, "", err
	}
	if rr.Failed > 0 {
		return rr.Affected, false, "", apimsg.Errorf("部分失败:%d 条没有生效(%s)", rr.Failed, rr.Notice)
	}
	return rr.Affected, rr.AffectedUnknown, rr.Notice, nil
}

// ErrRunnerAuth 包住认证失败(错误的口令、过期的 token),连通性检查据此归为"认证失败"
// 而不是"连不上":定时巡检会跳过认证失败的实例,免得反复试把账号锁住。
var ErrRunnerAuth = errors.New("authentication failed")

// checkViaRunner 是 Check 的 Runner 分支。
func checkViaRunner(conn *model.Connection) CheckResult {
	r, err := sharedRunner(conn)
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
		defer cancel()
		err = r.Ping(ctx)
	}
	switch {
	case err == nil:
		return CheckResult{Kind: CheckOK, Msg: fmt.Sprintf("%s %s · 连接正常", conn.Engine, conn.Host)}
	case errors.Is(err, ErrRunnerAuth):
		return CheckResult{Kind: CheckAuthFailed, Msg: err.Error()}
	}
	return CheckResult{Kind: CheckUnreachable, Msg: err.Error()}
}
