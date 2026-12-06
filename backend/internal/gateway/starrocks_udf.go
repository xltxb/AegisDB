package gateway

// StarRocks 的只读靠什么(#233,ADR 0030)。
//
// StarRocks 没有事务:SET SESSION transaction_read_only = 1 设得上、却照样能写,ROLLBACK 也撤不回
// (实测 3.3)。它没有存储过程;能在一条"读"语句里夹带写的,只剩用户自定义函数(Java UDF 能做任何事,
// 包括连回库里写)—— 而 UDF 默认是开着的(enable_udf=true,改要重启 FE)。
//
// 所以对 StarRocks,只读执行与业务查询在下发前查一遍:实例上有没有自定义函数。
//
//   - 一个都没有:语句里的函数全是内置的,内置函数不写数据,判定说是读就是读。
//   - 有:不执行,说出是哪一个。只查语句里出现的函数名不够 —— 视图里也能调 UDF。
//
// information_schema.routines 不列 UDF,只能 SHOW GLOBAL FUNCTIONS 加逐库 SHOW FUNCTIONS。
// 网关账号看不到的库,里面的函数它也调不了,不必管。

import (
	"context"
	"database/sql"
	"strings"

	"aegisdb/internal/model"
)

type queryRunner interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

// starRocksUDFs 列出实例上的自定义函数(全局的写函数名,库里的写 库.函数名)。
func starRocksUDFs(ctx context.Context, q queryRunner) ([]string, error) {
	out, err := firstColumn(ctx, q, "SHOW GLOBAL FUNCTIONS", "")
	if err != nil {
		return nil, err
	}
	dbs, err := firstColumn(ctx, q, "SHOW DATABASES", "")
	if err != nil {
		return nil, err
	}
	for _, db := range dbs {
		switch strings.ToLower(db) {
		case "information_schema", "_statistics_", "sys":
			continue
		}
		fs, err := firstColumn(ctx, q, "SHOW FUNCTIONS FROM `"+strings.ReplaceAll(db, "`", "``")+"`", db+".")
		if err != nil {
			return nil, err
		}
		out = append(out, fs...)
	}
	return out, nil
}

func firstColumn(ctx context.Context, q queryRunner, query, prefix string) ([]string, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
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
		out = append(out, prefix+vals[0].String)
	}
	return out, rows.Err()
}

// starRocksUDFRef:实例上有自定义函数时的拒绝原因;查不成时也拒绝(说不准就不执行)。
// ctx 结束时返回 ctx 的错误,调用方照常报取消 / 超时。
func starRocksUDFRef(ctx context.Context, q queryRunner) (*model.RuleRef, error) {
	names, err := starRocksUDFs(ctx, q)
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
