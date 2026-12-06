package gateway

// 只读执行守卫(2026-10-29):一条"读"语句经自定义函数改了数据。
//
// 判定层按语句文本判读写:`SELECT f() FROM dual` 是读。可 f 里可能有 INSERT —— MySQL / PostgreSQL
// 在普通事务里照写不误,Oracle 的自治事务函数连只读事务都管不住(实测见 bizquery_hidden.go)。
// 于是只读用户在终端里、任何人在导出里,都能借一个函数把写操作夹带进来。
//
// 守卫在下发前把会话设成数据库层面的只读,执行完恢复原样:
//
//   - MySQL 系:SET SESSION transaction_read_only = 1(老版本叫 tx_read_only)。自动提交的单条语句
//     也受它约束,函数里的写报 1792。TiDB 没有存储函数,跳过。
//   - PostgreSQL 系:SET SESSION default_transaction_read_only = on。Redshift 没有这个设置,
//     改查库里有没有库外函数(redshift.go)。
//   - SQL Server:没有会话级只读;查当前库里有没有能带出副作用的函数(mssql.go)。
//   - ClickHouse:每条语句带 readonly = 1,服务器拒绝写、改设置与表函数;另查实例上有没有可执行的
//     自定义函数与字典(clickhouse.go)。
//   - Snowflake:没有会话级只读;查账号下有没有外部函数、带外部访问集成的函数(snowflake.go)。
//   - Trino:语句在只读事务(START TRANSACTION READ ONLY)里执行,服务器拒绝任何 connector 上的写与
//     DDL;透传到数据源执行的表函数(system.query 这类)由数据源执行,直接拒绝(trino.go)。
//   - Spanner:语句在只读事务里执行,服务器拒绝 DML 与推进序列;库外的模型调用(ML.PREDICT)直接拒绝
//     (spanner.go)。
//   - Hive:没有只读事务;语句里调用的函数必须都是内置的,且不是 reflect / java_method / in_file
//     这类有副作用的;TRANSFORM … USING 脚本拒绝(hive.go)。
//   - Oracle:普通函数在查询里本来就做不了 DML(ORA-14551);剩下的自治事务函数与 UTL_HTTP 这类
//     库外副作用,下发前查一遍依赖(oracleHiddenEffect)。
//
// 只读用户开不了显式事务(BEGIN / START 不在 select 能力里),所以"先开事务、再让守卫落空"走不通。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"log/slog"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

type readOnlyGuardKey struct{}

// WithReadOnlyGuard 标记 ctx 下的执行要在数据库层面只读(见文件头)。
func WithReadOnlyGuard(ctx context.Context) context.Context {
	return context.WithValue(ctx, readOnlyGuardKey{}, true)
}

func readOnlyGuarded(ctx context.Context) bool {
	v, _ := ctx.Value(readOnlyGuardKey{}).(bool)
	return v
}

// ReadOnlyStatements 报告一段命令拆开后是否每一条都只是读(select 能力:查询、元数据、计划、
// 会话设置、SQL*Plus 客户端命令)。有一条要写 / DDL / 授权,或调用了有副作用的内置函数,就不是。
func ReadOnlyStatements(engine, sqlText string) bool {
	stmts := SplitForJudge(engine, sqlText)
	if len(stmts) == 0 {
		return false
	}
	d := DialectFor(engine)
	for _, st := range stmts {
		if _, _, ok := SQLPlusSet(engine, st); ok {
			continue
		}
		if _, ok := OracleClientCommand(engine, st); ok {
			continue
		}
		// SET STATEMENT … FOR <语句>:读不读看 <语句>。这里说"是读"才会加上守卫,所以外层不能让它落空。
		if inners := setStatementInners(st); len(inners) > 0 {
			for _, inner := range inners {
				if !ReadOnlyStatements(engine, inner) {
					return false
				}
			}
			continue
		}
		if SessionScoped(st) || PlanOnly(st) || (engineFamily(engine) != familyMongo && MetadataRead(st)) {
			continue
		}
		if _, c := statementCapability(d, judgedText(engine, d, st)); c != "select" || EffectfulCallFor(engine, st) != "" {
			return false
		}
	}
	return true
}

// ErrReadOnlyRefused 是守卫在下发前拒绝(Oracle 查依赖发现会改数据)。
type ErrReadOnlyRefused struct{ Ref *model.RuleRef }

func (e *ErrReadOnlyRefused) Error() string { return e.msg().S }

// MsgRef 让界面翻译这句拒绝理由(apimsg)。
func (e *ErrReadOnlyRefused) MsgRef() *model.RuleRef { return e.msg().Ref }

func (e *ErrReadOnlyRefused) msg() apimsg.M {
	return apimsg.Sprintf("只读执行不能运行这条语句:%s", hiddenEffect(e.Ref))
}

// hiddenEffectText:依赖检查结论的说法(不带"数据查询"字样 —— 终端与导出也用它)。
func hiddenEffectText(r *model.RuleRef) string { return hiddenEffect(r).S }

func hiddenEffect(r *model.RuleRef) apimsg.M {
	switch r.Code {
	case model.BizAutonomous:
		return apimsg.Sprintf("用到的 %s 带自治事务(PRAGMA AUTONOMOUS_TRANSACTION),在查询里调用也会真的改数据", r.Args["name"])
	case model.BizFunc:
		return apimsg.Sprintf("经 %s 调用了有库外副作用的包", r.Args["name"])
	case model.BizHiddenCheckFailed:
		return apimsg.Sprintf("无法确认语句用到的函数是否会改数据(%s)", r.Args["err"])
	case model.BizUDF:
		return apimsg.Sprintf("实例上有自定义函数 %s,数据库的只读兜底管不到它,网关无法保证它不改数据", r.Args["name"])
	}
	return apimsg.M{S: model.RenderBizReason(r)}
}

type pinner interface {
	Conn(ctx context.Context) (*sql.Conn, error)
}

// guardReadOnly 在 runner 上为下一条 query 打开只读守卫。返回的 runner 可能换成了一条钉住的连接
// (会话设置要和语句落在同一个物理会话上);restore 在语句执行完之后调用,把会话恢复原样。
func guardReadOnly(ctx context.Context, db pinner, runner sqlRunner, conn *model.Connection, query string) (sqlRunner, func(), error) {
	noop := func() {}
	fam := engineFamily(conn.Engine)
	switch {
	case fam == familyOracle:
		switch ParseVerb(query) {
		case "SELECT", "WITH":
		default:
			return runner, noop, nil // ALTER SESSION、DESC、EXPLAIN PLAN …:不经函数
		}
		ref, err := oracleHiddenEffect(ctx, runner, conn, query)
		if err != nil {
			if ctx.Err() != nil {
				return runner, noop, err
			}
			ref = model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error())
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case isRedshift(conn.Engine):
		// 没有 default_transaction_read_only;只要库里没有库外函数,读就真的只是读(redshift.go)
		ref, err := redshiftFuncRef(ctx, runner)
		if err != nil {
			return runner, noop, err
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case fam == familyMSSQL:
		// 没有会话级只读;库里没有能带出副作用的函数、语句不调别的库的函数,读就真的只是读(mssql.go)
		ref, err := mssqlHiddenEffect(ctx, runner, query)
		if err != nil {
			return runner, noop, err
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case fam == familyClickHouse:
		// 语句本身带 readonly = 1(clickhouse.go 的 chCtx);它管不到的是服务器上的可执行函数与可执行字典
		ref, err := chHiddenEffect(ctx, runner)
		if err != nil {
			return runner, noop, err
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case fam == familySnowflake:
		// 没有会话级只读;账号下没有外部函数、能联网的函数,读就真的只是读(snowflake.go)
		ref, err := sfHiddenEffect(ctx, runner)
		if err != nil {
			return runner, noop, err
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case fam == familyTrino:
		// 只读事务:任何 connector 上的写与 DDL 都由服务器拒绝;透传到数据源的表函数直接拒绝(trino.go)
		return trReadOnlyTx(ctx, db, runner, query)
	case fam == familyBigQuery:
		// 没有只读事务:脚本、库外的模型 / 服务调用直接拒绝;其余执行前 dry-run,服务器认定是 SELECT、
		// 不引用远程函数才执行(bigquery.go、bigquery_driver.go)
		return bqReadOnlyGuard(runner, query)
	case fam == familySpanner:
		// 只读事务:DML、推进序列由服务器拒绝;ML.PREDICT 这类库外调用直接拒绝(spanner.go)
		return spReadOnlyTx(ctx, db, runner, query)
	case fam == familyDatabricks:
		// 没有只读事务:复合语句、动态语句、库外的模型 / 服务调用、自定义函数直接拒绝;其余语句里只调
		// 内置的、没有副作用的函数,读就真的只是读(databricks.go)
		ref, err := dbxHiddenEffect(ctx, runner, query)
		if err != nil {
			return runner, noop, err
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case fam == familyHive:
		// 没有只读事务:语句里只调内置的、没有副作用的函数,读就真的只是读(hive.go)
		ref, err := hiveHiddenEffect(ctx, runner, query)
		if err != nil {
			return runner, noop, err
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case noTxnOLAP(conn.Engine):
		// 没有会话级只读;只要实例上没有自定义函数,读就真的只是读(olap_udf.go)
		ref, err := olapUDFRef(ctx, runner, conn.Engine)
		if err != nil {
			return runner, noop, err
		}
		if ref != nil {
			return runner, noop, &ErrReadOnlyRefused{Ref: ref}
		}
		return runner, noop, nil
	case fam == familyMySQL && noSessionReadOnly(conn.Engine):
		return runner, noop, nil // 没有存储函数,也没有会话级只读
	case fam != familyMySQL && fam != familyPostgres:
		return runner, noop, nil
	}

	sc, pinned := runner.(*sql.Conn)
	release := noop
	if !pinned {
		c, err := db.Conn(ctx)
		if err != nil {
			return runner, noop, err
		}
		sc, release = c, func() { _ = c.Close() }
	}
	vars := []string{"transaction_read_only", "tx_read_only"}
	if fam == familyPostgres {
		vars = []string{"default_transaction_read_only"}
	}
	for _, name := range vars {
		var orig string
		q := "SELECT @@SESSION." + name
		if fam == familyPostgres {
			q = "SHOW " + name
		}
		if err := sc.QueryRowContext(ctx, q).Scan(&orig); err != nil {
			continue
		}
		on, off := "1", orig
		if fam == familyPostgres {
			on = "on"
		}
		if _, err := sc.ExecContext(ctx, "SET SESSION "+name+" = "+on); err != nil {
			// 引擎标签写成 MySQL 的 TiDB 报 1235(READ ONLY 只有空实现),它也没有存储函数 —— 跳过。
			// 别的设置失败同样照常执行、留日志:守卫是加固,不能让导出和只读用户的查询因此全部失败。
			if !tidbNoopReadOnly(err) {
				slog.Warn("只读守卫:设置只读会话失败,照常执行", "instance", conn.Name, "engine", conn.Engine, "err", err)
			}
			release()
			if ctx.Err() != nil {
				return runner, noop, ctx.Err()
			}
			return runner, noop, nil
		}
		return sc, func() {
			rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if _, err := sc.ExecContext(rctx, "SET SESSION "+name+" = "+quoteSetting(fam, off)); err != nil {
				// 恢复不了:这条连接不能带着只读回到池里 / 留在终端标签上,丢掉
				_ = sc.Raw(func(any) error { return driver.ErrBadConn })
			}
			release()
		}, nil
	}
	// 老到没有这两个变量的 MySQL 兼容库(多半也没有存储函数):照常执行,留一条日志
	slog.Warn("只读守卫:目标库不支持会话级只读,照常执行", "instance", conn.Name, "engine", conn.Engine)
	release()
	return runner, noop, nil
}

// noSessionReadOnly:MySQL 协议、却没有会话级只读的引擎。
//   - TiDB:设 transaction_read_only 报 1235(只有空实现)。
//   - StarRocks / Doris:没有只读事务,transaction_read_only 设得上、却照样能写(实测)。守卫要是
//     照常设它,会以为自己守住了。它们的守卫改查自定义函数(olap_udf.go)。
//
// TiDB 没有存储函数,"读"语句夹带不了写,只读由判定保证。
func noSessionReadOnly(engine string) bool {
	return isTiDBEngine(engine) || noTxnOLAP(engine)
}

func quoteSetting(fam, v string) string {
	if fam == familyPostgres {
		return "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	if v == "" {
		return "0"
	}
	return v
}

// readOnlyRejected 认出数据库因只读会话拒绝了写(MySQL 1792、PG 25006)。
func readOnlyRejected(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "1792") || strings.Contains(m, "25006") ||
		strings.Contains(strings.ToLower(m), "read-only transaction") || strings.Contains(m, "READ ONLY transaction")
}

// explainReadOnly 给"被只读会话拒绝"的报错补一句为什么。
func explainReadOnly(err error) error {
	var refused *ErrReadOnlyRefused
	if errors.As(err, &refused) || !readOnlyRejected(err) {
		return err
	}
	return apimsg.Errorf("%w(只读执行:语句经函数等方式改数据,被数据库拒绝)", err)
}
