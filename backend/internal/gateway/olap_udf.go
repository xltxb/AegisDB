package gateway

// StarRocks / Doris 的只读靠什么(#233、#235,ADR 0030、0031)。
//
// 这两个引擎在 FE 端口上说 MySQL 协议,但都没有只读事务:SET SESSION transaction_read_only = 1
// 设得上、却照样能写,START TRANSACTION READ ONLY 是语法错误(实测 StarRocks 3.3、Doris 4.1)。
// 它们没有存储过程;能在一条"读"语句里夹带写的,只剩用户自定义函数(Java UDF 能做任何事,包括连回
// 库里写)—— 而 UDF 默认是开着的。
//
// 所以对它们,只读执行与业务查询在下发前查一遍:实例上有没有自定义函数。
//
//   - 一个都没有:语句里的函数全是内置的,内置函数不写数据,判定说是读就是读。
//   - 有:不执行,说出是哪一个。只查语句里出现的函数名不够 —— 视图里也能调 UDF。
//
// information_schema.routines 不列 UDF,只能 SHOW GLOBAL FUNCTIONS 加逐库 SHOW FUNCTIONS。
// Doris 的别名函数(CREATE ALIAS FUNCTION)只是内置函数的表达式,不算:别名里要是包了 UDF,
// 那个 UDF 自己会被列出来。网关账号看不到的库,里面的函数它也调不了,不必管。

import (
	"context"
	"database/sql"
	"strings"

	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

// noTxnOLAP:没有只读事务、靠"实例上没有自定义函数"保证只读的引擎。
func noTxnOLAP(engine string) bool {
	return engines.Is(engine, engines.StarRocks) || engines.Is(engine, engines.Doris)
}

// defaultCatalog 是引擎自带的内部 catalog 名(三段式名字 catalog.库.表 的第一段)。
func defaultCatalog(engine string) (string, bool) {
	switch {
	case engines.Is(engine, engines.StarRocks):
		return "default_catalog", true
	case engines.Is(engine, engines.Doris):
		return "internal", true
	}
	return "", false
}

type queryRunner interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

// olapUDFs 列出实例上的自定义函数(全局的写函数名,库里的写 库.函数名)。
func olapUDFs(ctx context.Context, q queryRunner, engine string) ([]string, error) {
	// Doris 要 FULL 才看得到函数类型(区分别名);StarRocks 没有别名函数。
	full := ""
	if engines.Is(engine, engines.Doris) {
		full = "FULL "
	}
	out, err := functionNames(ctx, q, "SHOW GLOBAL "+full+"FUNCTIONS", "")
	if err != nil {
		return nil, err
	}
	dbs, err := functionNames(ctx, q, "SHOW DATABASES", "")
	if err != nil {
		return nil, err
	}
	for _, db := range dbs {
		switch strings.ToLower(db) {
		case "information_schema", "_statistics_", "sys", "__internal_schema", "mysql":
			continue
		}
		fs, err := functionNames(ctx, q, "SHOW "+full+"FUNCTIONS FROM `"+strings.ReplaceAll(db, "`", "``")+"`", db+".")
		if err != nil {
			return nil, err
		}
		out = append(out, fs...)
	}
	return out, nil
}

// functionNames 读第一列(FULL 的结果里第一列是签名 f(int),取括号前的名字),跳过别名函数。
func functionNames(ctx context.Context, q queryRunner, query, prefix string) ([]string, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	typeCol := -1
	for i, c := range cols {
		if strings.EqualFold(c, "Function Type") {
			typeCol = i
		}
	}
	var out []string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		if typeCol >= 0 && strings.HasPrefix(strings.ToUpper(vals[typeCol].String), "ALIAS") {
			continue
		}
		name, _, _ := strings.Cut(vals[0].String, "(")
		out = append(out, prefix+strings.TrimSpace(name))
	}
	return out, rows.Err()
}

// olapUDFRef:实例上有自定义函数时的拒绝原因;查不成时也拒绝(说不准就不执行)。
// ctx 结束时返回 ctx 的错误,调用方照常报取消 / 超时。
func olapUDFRef(ctx context.Context, q queryRunner, engine string) (*model.RuleRef, error) {
	names, err := olapUDFs(ctx, q, engine)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	if len(names) == 0 {
		return nil, nil
	}
	return model.NewRuleRef(model.BizUDF, "name", names[0]), nil
}
