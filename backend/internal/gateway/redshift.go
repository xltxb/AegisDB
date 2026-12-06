package gateway

// Amazon Redshift(#239,ADR 0033)。
//
// Redshift 说 PostgreSQL 协议,leader 节点是 PostgreSQL 8.0 的分支。PG 系的大部分路径照用,
// 下面这些和 PostgreSQL 不一样:
//
//   - 只读:没有 default_transaction_read_only,只读守卫设不上会话级只读。一条"读"语句能经函数
//     带出副作用的,只有库外函数(Lambda UDF 调 AWS Lambda,Lambda 里什么都能做,包括连回库里写)。
//     SQL UDF 只是一个表达式,Python UDF 跑在没有网络的沙箱里,存储过程只能 CALL。所以只读执行与
//     业务查询在下发前查一遍:当前库里有没有语言不在 redshiftSafeLanguages 里的函数。有就不执行。
//   - 字面量:普通字符串里的反斜杠是转义符('C:\' 没有结束),不认 E''。
//   - 跨库:RA3 上 db.schema.table 能读同集群的别的库;外部 schema 能指向别的库。
//   - 系统视图:STL / STV / SVL / SVV / SVCS / SYS 开头的视图里有别人的查询文本、账号信息。
//   - 目录:没有 unnest、WITH ORDINALITY、pg_get_functiondef、relpersistence;pg_proc 没有 prokind
//     (存储过程在 pg_proc_info 里);SHOW TABLE 直接给出带 DISTKEY / SORTKEY 的建表语句。

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

func isRedshift(engine string) bool { return engines.Is(engine, engines.Redshift) }

// crossDBPG:PG 协议、却能在一条连接里碰到同集群别的库的引擎(CockroachDB、Redshift)。
func crossDBPG(engine string) bool {
	return engines.Is(engine, engines.CockroachDB) || isRedshift(engine)
}

// backslashLiterals:普通字符串里反斜杠是转义符的 PG 系引擎。
func backslashLiterals(engine string) bool { return isRedshift(engine) }

// redshiftSafeLanguages 是调用起来不会有库外副作用的函数语言。
//
//   - sql:SQL UDF 是单个表达式;它若调了库外函数,那个库外函数自己会被列出来。
//   - plpythonu:Python UDF 跑在没有网络、不能连库的沙箱里。
//   - plpgsql:Redshift 只让存储过程用它,存储过程不能在查询里调用(只能 CALL,判定按写)。
//   - internal / c:内置函数。
//
// 其余(Lambda UDF 的 exfunc,以及以后新加的语言)一律当成有副作用:不认识的,不放行。
var redshiftSafeLanguages = []string{"sql", "plpythonu", "plpgsql", "internal", "c"}

func redshiftUnsafeFuncsQuery() string {
	return `SELECT n.nspname, p.proname
		FROM pg_proc p
		JOIN pg_namespace n ON n.oid = p.pronamespace
		JOIN pg_language l ON l.oid = p.prolang
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema')
		  AND l.lanname NOT IN ('` + strings.Join(redshiftSafeLanguages, "', '") + `')
		ORDER BY 1, 2`
}

// redshiftFuncRef:当前库里有可能带库外副作用的函数时的拒绝原因;查不成时也拒绝(说不准就不执行)。
// ctx 结束时返回 ctx 的错误,调用方照常报取消 / 超时。
func redshiftFuncRef(ctx context.Context, q queryRunner) (*model.RuleRef, error) {
	rows, err := q.QueryContext(ctx, redshiftUnsafeFuncsQuery())
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	defer rows.Close()
	if rows.Next() {
		var schema, name string
		if err := rows.Scan(&schema, &name); err != nil {
			return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
		}
		return model.NewRuleRef(model.BizUDF, "name", schema+"."+name), nil
	}
	if err := rows.Err(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	return nil, nil
}

// redshiftSystemPrefixes 是 Redshift 系统视图的名字前缀(不加 schema 就能查到,都在 pg_catalog 里)。
// 用户自己叫 sys_xxx 的表在业务查询里也查不了 —— 宁可多拦。
var redshiftSystemPrefixes = []string{"stl_", "stv_", "svl_", "svv_", "svcs_", "sys_"}

// redshiftQuoteString 写 Redshift 的字符串字面量:反斜杠是转义符,要写成 \\;不认 E'…' 写法。
func redshiftQuoteString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return "'" + strings.ReplaceAll(s, "'", "''") + "'"
}

// redshiftTableDDL:SHOW TABLE / SHOW VIEW 给出的建表语句(带 DISTSTYLE、SORTKEY、ENCODE)。
// 失败时返回错误,调用方退回到 pg_catalog 的拼装。
func redshiftTableDDL(ctx context.Context, db *sql.DB, schema, name string) (string, error) {
	target := pgQuoteIdent(schema) + "." + pgQuoteIdent(name)
	var lastErr error
	for _, show := range []string{"SHOW TABLE ", "SHOW VIEW "} {
		rows, err := db.QueryContext(ctx, show+target)
		if err != nil {
			lastErr = err
			continue
		}
		var parts []string
		for rows.Next() {
			var s sql.NullString
			if err := rows.Scan(&s); err != nil {
				rows.Close()
				return "", err
			}
			parts = append(parts, s.String)
		}
		err = rows.Err()
		rows.Close()
		if err == nil && len(parts) > 0 {
			return strings.Join(parts, "\n"), nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = apimsg.Errorf("SHOW TABLE 没有结果")
	}
	return "", lastErr
}

// redshiftObjectSource 从 pg_proc 拼出函数 / 存储过程的定义(没有 pg_get_functiondef)。
func redshiftObjectSource(ctx context.Context, db *sql.DB, schema, typ, name string) ([]string, error) {
	rows, err := db.QueryContext(ctx,
		`SELECT oidvectortypes(p.proargtypes), format_type(p.prorettype, NULL), l.lanname, p.prosrc
		 FROM pg_proc p
		 JOIN pg_namespace n ON n.oid = p.pronamespace
		 JOIN pg_language l ON l.oid = p.prolang
		 WHERE n.nspname = $1 AND p.proname = $2 ORDER BY p.oid`, schema, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	kw := "FUNCTION"
	if typ == "procedure" {
		kw = "PROCEDURE"
	}
	var defs []string
	for rows.Next() {
		var args, ret, lang, src sql.NullString
		if err := rows.Scan(&args, &ret, &lang, &src); err != nil {
			return nil, err
		}
		head := fmt.Sprintf("CREATE OR REPLACE %s %s.%s(%s)", kw, pgQuoteIdent(schema), pgQuoteIdent(name), args.String)
		if kw == "FUNCTION" {
			head += "\nRETURNS " + ret.String
		}
		defs = append(defs, fmt.Sprintf("%s\nAS $$%s$$ LANGUAGE %s;", head, src.String, lang.String))
	}
	return defs, rows.Err()
}

// redshiftProcedures:存储过程的名字(pg_proc_info.prokind = 'p')。视图不在时返回空,一律按函数列。
func redshiftProcedures(ctx context.Context, db *sql.DB, schema string) map[string]bool {
	out := map[string]bool{}
	rows, err := db.QueryContext(ctx,
		`SELECT p.proname FROM pg_proc_info p JOIN pg_namespace n ON n.oid = p.pronamespace
		 WHERE n.nspname = $1 AND p.prokind = 'p'`, schema)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if rows.Scan(&n) == nil {
			out[n] = true
		}
	}
	return out
}

func pgQuoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// redshiftObjects:函数与存储过程。pg_proc 没有 prokind,存储过程的标记在 pg_proc_info 里。
func redshiftObjects(ctx context.Context, db *sql.DB, schema string) (*DbObjects, error) {
	procs := redshiftProcedures(ctx, db, schema)
	rows, err := db.QueryContext(ctx,
		`SELECT DISTINCT p.proname FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		 WHERE n.nspname = $1 ORDER BY 1`, schema)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := &DbObjects{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if procs[name] {
			out.Procedures = append(out.Procedures, name)
		} else {
			out.Functions = append(out.Functions, name)
		}
	}
	return out, rows.Err()
}
