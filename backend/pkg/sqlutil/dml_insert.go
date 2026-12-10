package sqlutil

import "strings"

// parseInsert 认单表 INSERT(#393):
//
//	MySQL:INSERT [LOW_PRIORITY | HIGH_PRIORITY | DELAYED] [INTO] t [(列)] {VALUES | VALUE} (…), (…) | SELECT … | SET 列 = …
//	PG:   INSERT INTO t [AS 别名] [(列)] [OVERRIDING {SYSTEM | USER} VALUE] {VALUES (…), … | SELECT … | DEFAULT VALUES}
//
// IGNORE、ON DUPLICATE KEY / ON CONFLICT、RETURNING、WITH、PARTITION、VALUES ROW(…)、TABLE t 一律认不出 ——
// 认不出只是没有回滚脚本,认错了会删掉不该删的行。
func parseInsert(sql string, toks []dmlTok, d DMLDialect) (*DML, error) {
	out := &DML{Verb: "INSERT", StmtEnd: toks[len(toks)-1].end}
	i := 1
	for i < len(toks) {
		switch {
		case d == DMLMySQL && (toks[i].is("LOW_PRIORITY") || toks[i].is("HIGH_PRIORITY") || toks[i].is("DELAYED")):
			i++
			continue
		case toks[i].is("IGNORE"):
			return nil, unsupported("带 IGNORE 的写法")
		case d == DMLMSSQL && toks[i].is("TOP"):
			return nil, unsupported("带 %s 的写法", "TOP")
		}
		break
	}
	if i < len(toks) && toks[i].is("INTO") {
		i++
	} else if d != DMLMySQL && d != DMLMSSQL {
		return nil, unsupported("认不出的 INSERT")
	}
	// 表
	start := i
	var parts []string
	for {
		if i >= len(toks) || (toks[i].kind != 'w' && toks[i].kind != 'q') {
			return nil, unsupported("认不出表名")
		}
		if toks[i].kind == 'w' && dmlReserved[strings.ToUpper(toks[i].text)] {
			return nil, unsupported("认不出表名")
		}
		parts = append(parts, toks[i].text)
		i++
		if i < len(toks) && toks[i].kind == 'p' && toks[i].text == "." {
			i++
			continue
		}
		break
	}
	if len(parts) > 2 {
		return nil, unsupported("表名层级太多:%s", strings.Join(parts, "."))
	}
	if d == DMLOracle {
		oracleUpper(toks[start:i], parts)
		if err := oracleChecks(toks, i); err != nil {
			return nil, err
		}
	}
	if d == DMLMSSQL {
		if err := mssqlChecks(toks, i, "INSERT"); err != nil {
			return nil, err
		}
	}
	out.Table = parts[len(parts)-1]
	if len(parts) == 2 {
		out.Schema = parts[0]
	}
	out.TableSQL = sql[toks[start].pos:toks[i-1].end]
	if d == DMLPostgres && i+1 < len(toks) && toks[i].is("AS") {
		out.Alias = toks[i+1].text
		i += 2
	} else if d == DMLOracle && i < len(toks) && toks[i].kind == 'w' && !toks[i].is("VALUES") && !toks[i].is("SELECT") && !toks[i].is("WITH") {
		out.Alias = toks[i].text // Oracle 的表别名不写 AS
		i++
	}
	if i < len(toks) && toks[i].is("PARTITION") {
		return nil, unsupported("表后面带 %s", "PARTITION")
	}
	// 顶层出现这些就不认:ON CONFLICT / ON DUPLICATE KEY、RETURNING
	depth := 0
	for j := i; j < len(toks); j++ {
		t := toks[j]
		if t.kind == 'p' && (t.text == "(" || t.text == "[") {
			depth++
		} else if t.kind == 'p' && (t.text == ")" || t.text == "]") {
			depth--
		}
		if depth != 0 {
			continue
		}
		if t.is("RETURNING") {
			return nil, unsupported("带 RETURNING 的写法")
		}
		if t.is("ON") && j+1 < len(toks) && (toks[j+1].is("CONFLICT") || toks[j+1].is("DUPLICATE")) {
			return nil, unsupported("带 %s 的写法", "ON "+strings.ToUpper(toks[j+1].text))
		}
	}
	// 列清单
	if i < len(toks) && toks[i].kind == 'p' && toks[i].text == "(" && !(i+1 < len(toks) && (toks[i+1].is("SELECT") || toks[i+1].is("WITH") || toks[i+1].is("VALUES"))) {
		i++
		for {
			if i >= len(toks) || (toks[i].kind != 'w' && toks[i].kind != 'q') {
				return nil, unsupported("认不出 INSERT 的列清单")
			}
			out.InsertCols = append(out.InsertCols, toks[i].text)
			i++
			if i < len(toks) && toks[i].kind == 'p' && toks[i].text == "," {
				i++
				continue
			}
			if i < len(toks) && toks[i].kind == 'p' && toks[i].text == ")" {
				i++
				break
			}
			return nil, unsupported("认不出 INSERT 的列清单")
		}
	}
	if d == DMLPostgres && i+2 < len(toks) && toks[i].is("OVERRIDING") {
		i += 3 // OVERRIDING SYSTEM | USER VALUE
	}
	if i >= len(toks) {
		return nil, unsupported("认不出的 INSERT")
	}
	out.InsertBodyPos = toks[i].pos
	if d == DMLMSSQL {
		// VALUES / SELECT 之后也不许再出现新语句的开头(SELECT 本身、子查询里的除外)
		depth := 0
		for j := i + 1; j < len(toks); j++ {
			t := toks[j]
			if t.kind == 'p' && t.text == "(" {
				depth++
			} else if t.kind == 'p' && t.text == ")" {
				depth--
			} else if depth == 0 && t.kind == 'w' {
				u := strings.ToUpper(t.text)
				if u != "SELECT" && mssqlStmtWords[u] || u == "SET" {
					return nil, unsupported("一次只能是一条语句")
				}
			}
		}
	}
	switch t := toks[i]; {
	case d != DMLMySQL && t.is("DEFAULT") && i+1 < len(toks) && toks[i+1].is("VALUES") && i+2 == len(toks):
		out.InsertKind = "default"
	case t.is("VALUES") || (d == DMLMySQL && t.is("VALUE")):
		out.InsertKind = "values"
		rows, err := insertTuples(sql, toks, i+1)
		if err != nil {
			return nil, err
		}
		out.InsertRows = rows
	case t.is("SELECT") || (t.kind == 'p' && t.text == "("):
		out.InsertKind = "select"
	case d == DMLMySQL && t.is("SET"):
		out.InsertKind = "set"
		if len(out.InsertCols) > 0 {
			return nil, unsupported("认不出的 INSERT")
		}
		cols, row, err := insertSet(sql, toks, i+1)
		if err != nil {
			return nil, err
		}
		out.InsertCols, out.InsertRows = cols, [][]string{row}
	case t.is("WITH"):
		return nil, unsupported("带 WITH 的语句")
	default:
		return nil, unsupported("认不出的 INSERT")
	}
	return out, nil
}

// insertTuples 读 VALUES 后面的 (…), (…):每格是顶层逗号分开的原文。之后不能再有别的。
func insertTuples(sql string, toks []dmlTok, i int) ([][]string, error) {
	var rows [][]string
	for {
		if i < len(toks) && toks[i].is("ROW") {
			return nil, unsupported("认不出的 INSERT")
		}
		if i >= len(toks) || toks[i].kind != 'p' || toks[i].text != "(" {
			return nil, unsupported("认不出 VALUES")
		}
		i++
		var row []string
		depth, cellStart := 0, i
		for ; i < len(toks); i++ {
			t := toks[i]
			if t.kind == 'p' && (t.text == "(" || t.text == "[") {
				depth++
				continue
			}
			if t.kind == 'p' && (t.text == ")" || t.text == "]") && depth > 0 {
				depth--
				continue
			}
			if depth == 0 && t.kind == 'p' && (t.text == "," || t.text == ")") {
				if cellStart == i {
					return nil, unsupported("认不出 VALUES")
				}
				row = append(row, sql[toks[cellStart].pos:toks[i-1].end])
				cellStart = i + 1
				if t.text == ")" {
					break
				}
			}
		}
		if i >= len(toks) {
			return nil, unsupported("认不出 VALUES")
		}
		rows = append(rows, row)
		i++
		if i < len(toks) && toks[i].kind == 'p' && toks[i].text == "," {
			i++
			continue
		}
		if i < len(toks) {
			return nil, unsupported("认不出 VALUES 之后的内容")
		}
		return rows, nil
	}
}

// insertSet 读 MySQL 的 INSERT … SET 列 = 值, …(一行)。
func insertSet(sql string, toks []dmlTok, i int) ([]string, []string, error) {
	var cols, row []string
	for i < len(toks) {
		if toks[i].kind != 'w' && toks[i].kind != 'q' || i+1 >= len(toks) || toks[i+1].kind != 'p' || toks[i+1].text != "=" {
			return nil, nil, unsupported("认不出 SET 的列")
		}
		cols = append(cols, toks[i].text)
		i += 2
		depth, start := 0, i
		for ; i < len(toks); i++ {
			t := toks[i]
			if t.kind == 'p' && t.text == "(" {
				depth++
			} else if t.kind == 'p' && t.text == ")" {
				depth--
			} else if depth == 0 && t.kind == 'p' && t.text == "," {
				break
			}
		}
		if start == i {
			return nil, nil, unsupported("认不出 SET 的列")
		}
		row = append(row, sql[toks[start].pos:toks[i-1].end])
		i++
	}
	if len(cols) == 0 {
		return nil, nil, unsupported("认不出 SET 的列")
	}
	return cols, row, nil
}
