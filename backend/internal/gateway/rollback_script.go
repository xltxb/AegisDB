package gateway

import (
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/rollback"
)

// 回滚语句(#379):按一份快照生成把数据改回去的语句,带冲突检查。
//
//   - 原语句是 DELETE:按前像逐行 INSERT 回去。执行前先按主键查这一行在不在 —— 在,说明有人插回来过,跳过。
//   - 原语句是 UPDATE:逐行把**值变了的列**改回前像(不只看 SET 写的列:MySQL 的 ON UPDATE CURRENT_TIMESTAMP、
//     触发器改的列也要回去),条件是主键相等、且这些列仍等于后像。改了 0 行,说明这一行之后又被人改过,跳过。
//
// 语句一律带参数执行,值按快照里的原类型交给驱动;预览另外拼成可读的文本,按脱敏规则打码。

// RollbackStep 是一行数据的回滚。
type RollbackStep struct {
	Row       int    // 快照里第几行(从 0 起)
	Kind      string // insert / update
	Check     string // insert 之前查这一行在不在(COUNT);update 没有
	CheckArgs []any
	SQL       string
	Args      []any
	Preview   string // 给人看的语句(值内联、按规则打码)
}

// RollbackStepOptions 是生成时的选项。
type RollbackStepOptions struct {
	Skip map[string]bool // 跳过的列(生成列,由执行方实时查出),列名小写:INSERT 不写,UPDATE 不改回
	// Overriding:PG 的表上有 GENERATED ALWAYS 标识列时,INSERT 要带 OVERRIDING SYSTEM VALUE 才能写回原值
	Overriding bool
	Rules      []SensitiveRule // 预览打码用;nil = 不打码
}

type rbDialect struct{ mysql, oracle, mssql bool }

func (d rbDialect) q(name string) string {
	if d.mysql {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	if d.mssql {
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

// RollbackSteps 按快照生成回滚语句。
func RollbackSteps(snap *rollback.Snapshot, opt RollbackStepOptions) ([]RollbackStep, error) {
	d := rbDialect{mysql: engineFamily(snap.Engine) == familyMySQL, oracle: IsOracleEngine(snap.Engine), mssql: isMSSQL(snap.Engine)}
	table := d.q(snap.Table)
	if snap.Schema != "" {
		table = d.q(snap.Schema) + "." + table
	}
	pkIdx, err := rbIndexOf(snap.Columns, snap.PK)
	if err != nil {
		return nil, err
	}
	isPK := map[int]bool{}
	for _, i := range pkIdx {
		isPK[i] = true
	}
	masked := rbMaskedCols(snap, opt.Rules)
	var out []RollbackStep
	switch snap.Verb {
	case "DELETE":
		if d.oracle && opt.Overriding {
			return nil, apimsg.Errorf("表上有 GENERATED ALWAYS 的标识列,Oracle 插不回原来的值,这份快照不能回滚")
		}
		var cols []int
		for i, c := range snap.Columns {
			if !opt.Skip[strings.ToLower(c)] {
				cols = append(cols, i)
			}
		}
		for r, row := range snap.Pre {
			st := RollbackStep{Row: r, Kind: "insert"}
			var b rbBuilder
			b.d = d
			b.w("SELECT COUNT(*) FROM " + table + " WHERE ")
			if err := b.pkCond(snap, pkIdx, row, masked); err != nil {
				return nil, err
			}
			st.Check, st.CheckArgs = b.sql.String(), b.args
			var ins rbBuilder
			ins.d = d
			names := make([]string, len(cols))
			for i, c := range cols {
				names[i] = d.q(snap.Columns[c])
			}
			over := ""
			if opt.Overriding && !d.mysql && !d.oracle && !d.mssql { // 只有 PG 有 OVERRIDING SYSTEM VALUE
				over = " OVERRIDING SYSTEM VALUE"
			}
			ins.w("INSERT INTO " + table + " (" + strings.Join(names, ", ") + ")" + over + " VALUES (")
			for i, c := range cols {
				if i > 0 {
					ins.w(", ")
				}
				if err := ins.val(row[c], masked[c]); err != nil {
					return nil, err
				}
			}
			ins.w(")")
			st.SQL, st.Args, st.Preview = ins.sql.String(), ins.args, ins.preview.String()
			out = append(out, st)
		}
	case "UPDATE":
		if len(snap.Post) != len(snap.Pre) {
			return nil, apimsg.Errorf("快照的前像与后像行数不一致")
		}
		for r, pre := range snap.Pre {
			post := snap.Post[r]
			var changed []int
			for i := range snap.Columns {
				if !isPK[i] && !opt.Skip[strings.ToLower(snap.Columns[i])] && !pre[i].Equal(post[i]) {
					changed = append(changed, i)
				}
			}
			if len(changed) == 0 {
				continue // 这一行的值没变,不用回滚
			}
			var b rbBuilder
			b.d = d
			b.w("UPDATE " + table + " SET ")
			for k, c := range changed {
				if k > 0 {
					b.w(", ")
				}
				b.w(d.q(snap.Columns[c]) + " = ")
				if err := b.val(pre[c], masked[c]); err != nil {
					return nil, err
				}
			}
			b.w(" WHERE ")
			if err := b.pkCond(snap, pkIdx, pre, masked); err != nil {
				return nil, err
			}
			for _, c := range changed {
				b.w(" AND ")
				if err := b.nsEq(d.q(snap.Columns[c]), rbColType(snap, c), post[c], masked[c]); err != nil {
					return nil, err
				}
			}
			out = append(out, RollbackStep{Row: r, Kind: "update", SQL: b.sql.String(), Args: b.args, Preview: b.preview.String()})
		}
	case "INSERT":
		// 插入的行按主键删掉,条件带上插入时的各列(生成列除外):插入之后被改过的行改不到 0 行,跳过(#393)
		for r, post := range snap.Post {
			var b rbBuilder
			b.d = d
			b.w("DELETE FROM " + table + " WHERE ")
			if err := b.pkCond(snap, pkIdx, post, masked); err != nil {
				return nil, err
			}
			for i, c := range snap.Columns {
				if isPK[i] || opt.Skip[strings.ToLower(c)] {
					continue
				}
				b.w(" AND ")
				if err := b.nsEq(d.q(c), rbColType(snap, i), post[i], masked[i]); err != nil {
					return nil, err
				}
			}
			out = append(out, RollbackStep{Row: r, Kind: "delete", SQL: b.sql.String(), Args: b.args, Preview: b.preview.String()})
		}
	default:
		return nil, apimsg.Errorf("快照的语句类型 %s 不认识", snap.Verb)
	}
	return out, nil
}

// rbMaskedCols:预览里要打码的列 → 打码方式。规则的表名是 * 或快照的表名。
func rbMaskedCols(snap *rollback.Snapshot, rules []SensitiveRule) map[int]string {
	out := map[int]string{}
	for i, c := range snap.Columns {
		for _, r := range rules {
			// 规则的表名可能带 schema(public.users):按去掉限定符的表名比,与结果集打码一致
			t := bareName(strings.TrimSpace(r.Table))
			if (t == "*" || strings.EqualFold(t, snap.Table)) && strings.EqualFold(strings.TrimSpace(r.Column), c) {
				style := r.Style
				if style == "" {
					style = MaskPartial
				}
				if prev, ok := out[i]; ok {
					style = stricterStyle(prev, style)
				}
				out[i] = style
			}
		}
	}
	return out
}

type rbBuilder struct {
	d       rbDialect
	sql     strings.Builder
	preview strings.Builder
	args    []any
}

func (b *rbBuilder) w(s string) {
	b.sql.WriteString(s)
	b.preview.WriteString(s)
}

func (b *rbBuilder) val(v rollback.Value, mask string) error {
	g, err := v.Go()
	if err != nil {
		return err
	}
	b.args = append(b.args, g)
	switch {
	case b.d.mysql:
		b.sql.WriteString("?")
	case b.d.oracle:
		fmt.Fprintf(&b.sql, ":%d", len(b.args))
	case b.d.mssql:
		fmt.Fprintf(&b.sql, "@p%d", len(b.args))
	default:
		fmt.Fprintf(&b.sql, "$%d", len(b.args))
	}
	b.preview.WriteString(b.d.literal(v, mask))
	return nil
}

// nsEq 写一个把两个 NULL 当相等的比较:MySQL <=>,PG IS NOT DISTINCT FROM,Oracle (列 = 值 OR 列 IS NULL AND 值 IS NULL)(#397)。
// rbColType:第 i 列的类型名(大写);旧快照没有时为 ""。
func rbColType(snap *rollback.Snapshot, i int) string {
	if i < len(snap.Types) {
		return strings.ToUpper(snap.Types[i])
	}
	return ""
}

// rbStringTypes:按排序规则比较的字符串类型。MySQL、SQL Server 的默认排序规则不区分大小写(MySQL 还不区分
// 重音),别人后来只改了大小写的值用 = 比会当成"没改过",回滚时被覆盖。这些列另外按精确值比(#417)。
var rbStringTypes = map[string]bool{
	"CHAR": true, "VARCHAR": true, "TEXT": true, "TINYTEXT": true, "MEDIUMTEXT": true, "LONGTEXT": true,
	"ENUM": true, "SET": true, "NCHAR": true, "NVARCHAR": true,
}

func (b *rbBuilder) nsEq(col, typ string, v rollback.Value, mask string) error {
	exact := rbStringTypes[typ] && v.K != "n" && v.K != "nb"
	switch {
	case b.d.mysql:
		b.w(col + " <=> ")
		if err := b.val(v, mask); err != nil {
			return err
		}
		if exact {
			// 两边都转成 utf8mb4 再按字节比:与列的字符集、排序规则无关
			b.w(" AND CAST(CONVERT(" + col + " USING utf8mb4) AS BINARY) = CAST(CONVERT(")
			if err := b.val(v, mask); err != nil {
				return err
			}
			b.w(" USING utf8mb4) AS BINARY)")
		}
		return nil
	case b.d.oracle || b.d.mssql:
		// 不用 DECODE:它按第一个比较值(这里是字符串参数)的类型比,NUMBER 列会被转成文本去比(-0.5 变成 '-.5')。
		// 列 = :x 时 Oracle 把参数转成列的类型;两个 NULL 由后半句兜住。
		b.w("(" + col + " = ")
		if err := b.val(v, mask); err != nil {
			return err
		}
		if exact && b.d.mssql {
			// 两边都转成 NVARCHAR 再按字节比(UTF-16):与列的排序规则、代码页无关
			b.w(" AND CAST(CAST(" + col + " AS NVARCHAR(MAX)) AS VARBINARY(MAX)) = CAST(CAST(")
			if err := b.val(v, mask); err != nil {
				return err
			}
			b.w(" AS NVARCHAR(MAX)) AS VARBINARY(MAX))")
		}
		b.w(" OR " + col + " IS NULL AND ")
		if err := b.val(v, mask); err != nil {
			return err
		}
		b.w(" IS NULL)")
		return nil
	}
	b.w(col + " IS NOT DISTINCT FROM ")
	return b.val(v, mask)
}

func (b *rbBuilder) pkCond(snap *rollback.Snapshot, pkIdx []int, row []rollback.Value, masked map[int]string) error {
	for k, i := range pkIdx {
		if k > 0 {
			b.w(" AND ")
		}
		b.w(b.d.q(snap.Columns[i]) + " = ")
		if err := b.val(row[i], masked[i]); err != nil {
			return err
		}
	}
	return nil
}

// literal 把值写成可读的 SQL 字面量(只用于预览)。mask 非空时打码:字符串化后按规则打码再加引号。
func (d rbDialect) literal(v rollback.Value, mask string) string {
	if v.IsNull() {
		return "NULL"
	}
	text := ""
	quoted := true
	switch v.K {
	case "s", "d":
		text = v.S
	case "i", "u", "f":
		text, quoted = v.S, false
	case "x":
		text, quoted = "FALSE", false
		if v.X {
			text = "TRUE"
		}
	case "t":
		if t, err := time.Parse(time.RFC3339Nano, v.T); err == nil {
			text = t.Format("2006-01-02 15:04:05.999999999")
		} else {
			text = v.T
		}
	case "b":
		if mask == "" {
			if d.oracle {
				return "HEXTORAW('" + strings.ToUpper(hex.EncodeToString(v.B)) + "')"
			}
			if d.mssql {
				return "0x" + strings.ToUpper(hex.EncodeToString(v.B))
			}
			if d.mysql {
				return "X'" + hex.EncodeToString(v.B) + "'"
			}
			return `'\x` + hex.EncodeToString(v.B) + "'::bytea"
		}
		text = hex.EncodeToString(v.B)
	}
	if mask != "" {
		text, quoted = MaskValue(text, mask), true
	}
	if !quoted {
		return text
	}
	s := strings.ReplaceAll(text, "'", "''")
	if d.mysql {
		s = strings.ReplaceAll(s, `\`, `\\`)
	}
	return "'" + s + "'"
}
