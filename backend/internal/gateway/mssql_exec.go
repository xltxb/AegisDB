package gateway

// SQL Server 的执行(#241,ADR 0034):一个下发单元是 GO 分开的一个批次,里面可以有好几条语句。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// tsqlNoRows:一定不返回结果集的语句。批次里全是它们时走 Exec,拿到影响行数;有一条不是(SELECT、
// EXEC、FETCH、带 OUTPUT 的写……)就走 Query,把第一个结果集给人看。
var tsqlNoRows = map[string]bool{
	"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "CREATE": true, "ALTER": true,
	"DROP": true, "TRUNCATE": true, "GRANT": true, "REVOKE": true, "DENY": true, "SET": true,
	"DECLARE": true, "BEGIN": true, "BEGIN TRAN": true, "END": true, "COMMIT": true, "ROLLBACK": true,
	"SAVE": true, "IF": true, "ELSE": true, "WHILE": true, "PRINT": true, "USE": true, "BREAK": true,
	"CONTINUE": true, "RETURN": true, "GOTO": true, "THROW": true, "RAISERROR": true, "OPEN": true,
	"CLOSE": true, "DEALLOCATE": true, "KILL": true, "CHECKPOINT": true, "RECONFIGURE": true,
	"SELECT INTO": true, "BULK": true, "BACKUP": true, "ENABLE": true, "DISABLE": true,
	"EXECUTE AS": true, "REVERT": true, "ALTER ROLE": true, "ALTER AUTHORIZATION": true, "WAITFOR": true,
}

func tsqlReturnsRows(units []string) bool {
	for _, u := range units {
		_, toks := tsqlNormalize(u)
		for _, t := range toks {
			if t.word == "OUTPUT" { // DML … OUTPUT inserted.*
				return true
			}
		}
		if !tsqlNoRows[tsqlVerb(u)] {
			return true
		}
	}
	return false
}

// mssqlExplainInner:批次是 EXPLAIN [ANALYZE] <语句> 时返回 <语句>(原文)。T-SQL 没有 EXPLAIN,
// 网关在 SET SHOWPLAN_TEXT ON 下发出 <语句>:服务器只编译、给出计划,不执行。
var mssqlExplainRe = regexp.MustCompile(`(?is)^\s*EXPLAIN\b(?:\s+ANALY[SZ]E\b)?`)

func mssqlExplainInner(batch string) (string, bool) {
	units := mssqlJudgeUnits(batch)
	if len(units) == 0 || !strings.EqualFold(firstWord(units[0]), "EXPLAIN") {
		return "", false
	}
	// 去掉开头的注释再认 EXPLAIN:原文交给服务器,规范化的文本只用来判
	text := strings.TrimSpace(batch)
	for {
		sc := &tsqlScanner{s: text}
		sp, ok := sc.next()
		if !ok || sp.kind != '-' {
			break
		}
		text = strings.TrimSpace(text[sc.i:])
	}
	loc := mssqlExplainRe.FindStringIndex(text)
	if loc == nil {
		return "", false
	}
	return strings.TrimSpace(text[loc[1]:]), true
}

// isMSSQLExplain:批次里有 EXPLAIN。
func isMSSQLExplain(batch string) bool {
	for _, u := range mssqlJudgeUnits(batch) {
		if strings.EqualFold(firstWord(u), "EXPLAIN") {
			return true
		}
	}
	return false
}

// mssqlRunBatch 在 runner 上执行一个批次。
func mssqlRunBatch(ctx context.Context, runner sqlRunner, query string) (ExecResult, error) {
	units := mssqlJudgeUnits(query)
	if isMSSQLExplain(query) {
		inner, ok := mssqlExplainInner(query)
		sc, pinned := runner.(*sql.Conn)
		if !ok || len(units) != 1 || !pinned {
			return ExecResult{}, apimsg.Errorf("SQL Server 的 EXPLAIN 要单独成批:EXPLAIN <一条语句>")
		}
		return mssqlExplain(ctx, sc, inner)
	}
	if !tsqlReturnsRows(units) {
		res, err := runner.ExecContext(ctx, query)
		phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
		if err != nil {
			return ExecResult{}, err
		}
		aff, _ := res.RowsAffected()
		return ExecResult{Output: fmt.Sprintf("执行成功 · %d 行受影响", aff), Rows: int(aff),
			OutputRef: model.NewRuleRef(model.OutExecAffected, "n", strconv.FormatInt(aff, 10))}, nil
	}
	rows, err := runner.QueryContext(ctx, query)
	phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
	if err != nil {
		return ExecResult{}, err
	}
	defer rows.Close()
	return firstResultSet(ctx, query, rows, "", nil)
}

// firstResultSet 把批次的第一个结果集交给终端,其余结果集读完丢掉(批次后面的语句报的错照样报)。
func firstResultSet(ctx context.Context, query string, rows *sql.Rows, notice string, noticeRef *model.RuleRef) (ExecResult, error) {
	for {
		cols, err := rows.Columns()
		if err != nil {
			return ExecResult{}, err
		}
		if len(cols) > 0 {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			var types []string
			if cts, cerr := rows.ColumnTypes(); cerr == nil {
				for _, ct := range cts {
					types = append(types, strings.ToUpper(ct.DatabaseTypeName()))
				}
			}
			res, err := collectRows(ctx, query, cols, &sqlRowSource{rows: rows, vals: vals, ptrs: ptrs, types: types}, notice, noticeRef)
			if err != nil {
				return res, err
			}
			for rows.NextResultSet() {
				for rows.Next() {
				}
			}
			if err := rows.Err(); err != nil && ctx.Err() == nil {
				return ExecResult{}, err
			}
			return res, nil
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return ExecResult{}, err
	}
	return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
}

// mssqlExplain:SET SHOWPLAN_TEXT ON 下发出语句,读回计划(每条语句一个结果集,StmtText 一列),
// 再 OFF。关不掉的连接丢掉 —— 带着 SHOWPLAN 回到池里,下一个人的语句就都不执行了。
func mssqlExplain(ctx context.Context, sc *sql.Conn, inner string) (ExecResult, error) {
	if _, err := sc.ExecContext(ctx, "SET SHOWPLAN_TEXT ON"); err != nil {
		return ExecResult{}, err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := sc.ExecContext(rctx, "SET SHOWPLAN_TEXT OFF"); err != nil {
			_ = sc.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	rows, err := sc.QueryContext(ctx, inner)
	phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
	if err != nil {
		return ExecResult{}, err
	}
	defer rows.Close()
	var data [][]string
	for {
		for rows.Next() {
			var s sql.NullString
			if err := rows.Scan(&s); err != nil {
				return ExecResult{}, err
			}
			data = append(data, []string{s.String})
		}
		if !rows.NextResultSet() {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return ExecResult{}, err
	}
	return ExecResult{Output: fmt.Sprintf("+ %d rows", len(data)), Rows: len(data), Columns: []string{"StmtText"}, Data: data}, nil
}
