package osc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"aegisdb/internal/apimsg"
)

// applier replays binlog row changes onto the shadow table.
//
// 这里的写法是整件事的正确性所在(ADR 0011):binlog 给的永远是"这一行现在的样子",重放就让
// 影子表里按定位键找到的那一行变成这个样子 —— 有就改、没有就插;DELETE 就按键删。拷贝即便随后
// 碰到这一行,也会因为影子表里已有这个键而跳过(见 copier),或者因为删除已提交而读不到。
//
// 工单 08 之前这里用 REPLACE INTO。变更只是加普通索引时它等价,但变更新增了唯一约束时,REPLACE
// 会把**另一行**因为撞了新唯一键而删掉 —— 静默丢数据。现在只把"撞了自己的定位键"当作"这一行
// 已经在了",撞了别的唯一键就让迁移失败(ErrUniqueConflict):原生 ALTER 遇到这样的数据同样会失败。
type applier struct {
	cm     *colMap
	ghost  string
	insert string // INSERT INTO ghost (...) VALUES (...)
	update string // UPDATE ghost SET ... WHERE <定位键>
	delete string // DELETE FROM ghost WHERE <定位键>

	// 批量写法(见 applyBatch)要用的语句片段;batchable=false 时只能逐行。
	batchable bool
	insHead   string // INSERT INTO ghost (...) VALUES
	insRow    string // (?, CONVERT(? USING cs), ...)
	delHead   string // DELETE FROM ghost WHERE
	delKey    string // 单列键:CONVERT(? USING cs) ...;多列键:(k1 = ? AND k2 = ?)
}

func newApplier(cm *colMap, ghost string) *applier {
	a := &applier{cm: cm, ghost: ghost}
	cols := make([]string, len(cm.dstIdx))
	vals := make([]string, len(cm.dstIdx))
	sets := make([]string, len(cm.dstIdx))
	for i, d := range cm.dstIdx {
		cols[i] = quoteIdent(cm.dst.Columns[d].Name)
		vals[i] = valueExpr(cm.src.Columns[cm.srcIdx[i]]) // 值按原表列的字符集贴标签,写入时由 MySQL 转换
		sets[i] = cols[i] + " = " + vals[i]
	}
	conds := make([]string, len(cm.dkey))
	for i, d := range cm.dkey {
		conds[i] = quoteIdent(cm.dst.Columns[d].Name) + " = " + ghostKeyExpr(cm.src.Columns[cm.src.keyIdx[i]], cm.dst.Columns[d])
	}
	where := strings.Join(conds, " AND ")
	a.insert = fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s)", quoteIdent(ghost), strings.Join(cols, ", "), strings.Join(vals, ", "))
	a.update = fmt.Sprintf("UPDATE %s SET %s WHERE %s", quoteIdent(ghost), strings.Join(sets, ", "), where)
	a.delete = fmt.Sprintf("DELETE FROM %s WHERE %s", quoteIdent(ghost), where)

	a.batchable = canBatch(cm)
	a.insHead = fmt.Sprintf("INSERT INTO %s (%s) VALUES ", quoteIdent(ghost), strings.Join(cols, ", "))
	a.insRow = "(" + strings.Join(vals, ", ") + ")"
	if len(cm.dkey) == 1 {
		d := cm.dkey[0]
		a.delHead = fmt.Sprintf("DELETE FROM %s WHERE %s IN ", quoteIdent(ghost), quoteIdent(cm.dst.Columns[d].Name))
		a.delKey = ghostKeyExpr(cm.src.Columns[cm.src.keyIdx[0]], cm.dst.Columns[d])
	} else {
		a.delHead = fmt.Sprintf("DELETE FROM %s WHERE ", quoteIdent(ghost))
		a.delKey = "(" + where + ")"
	}
	return a
}

// canBatch:批量重放把一批变更收成"每个定位键的最终样子",再按键删、整行插回。只有下面两条都
// 成立时,它和逐行重放写出来的影子表才一模一样:
//
//   - 定位键里没有字符串列。收拢要在 Go 里判断"两个键是不是同一行",字符串键的相等由排序规则
//     决定('a' 与 'A'、'a' 与 'a '),按字节判断会把同一行当成两行,或者反过来。
//   - 影子表上没有"不从原表抄、值又不是常量"的列(新加的自增列、表达式 / CURRENT_TIMESTAMP 默认值、
//     ON UPDATE)。原地 UPDATE 保留它们在拷贝时得到的值,删了再插会重新生成一个。
func canBatch(cm *colMap) bool {
	for _, j := range cm.src.keyIdx {
		if isText(cm.src.Columns[j].DataType) {
			return false
		}
	}
	for _, d := range cm.dkey {
		if isText(cm.dst.Columns[d].DataType) {
			return false
		}
	}
	fed := make(map[int]bool, len(cm.dstIdx))
	for _, d := range cm.dstIdx {
		fed[d] = true
	}
	for d, c := range cm.dst.Columns {
		if !fed[d] && !c.Generated && (c.AutoInc || c.VolatileDefault) {
			return false
		}
	}
	return true
}

// errBatchFallback:批量写法撞了重复键。可能是数据真的冲突,也可能是只有逐行才处理得对的
// 情形(例如变更改了键列的精度,两个原表键落到影子表同一个键上)。调用方回滚整批,改用逐行
// 重放同一批 —— 最终仍冲突的,报什么错和以前一样。
var errBatchFallback = errors.New("批量重放撞了重复键,改为逐行重放")

// 一条语句的上限:占位符不能超过 65535 个,整条语句(含参数)不能超过 max_allowed_packet
// (默认 64MB,最小可以是 1MB)。按 1MB 切块,宽表、大字段也不会碰到。
const (
	batchMaxArgs  = 60_000
	batchMaxBytes = 1 << 20
)

// applyBatch 重放一批行变更,写出的影子表与逐个 apply 相同,但每批只需两三次往返,而不是每行三四次。
//
//  1. 按定位键收拢成每一行的最终样子:后来的变更覆盖前面的;DELETE、以及改键 UPDATE 的旧键,
//     最终样子是"不存在"。
//  2. 按键批量 DELETE 这一批碰过的全部键。
//  3. 把最终还存在的行用多行 INSERT 写回。撞了任何唯一键都返回 errBatchFallback —— 不用
//     REPLACE / ON DUPLICATE KEY UPDATE,它们撞了别的唯一键会去删 / 改别的行。
//
// 和逐行写法有一处不同:唯一键冲突按这一批的**最终样子**判定。一批之内某个中间时刻撞了、随后又
// 不撞了的(A 先改成 u=5,B 稍后才从 5 改走),逐行写法会让迁移失败,批量写法不会。原表上没有
// 这个约束,中间状态本来就合法;原生 ALTER 也只看得到最终数据 —— 最终仍然冲突的,照样回退逐行、
// 报 ErrUniqueConflict。
//
// 必须在事务里调用:删与插要一起生效,回退逐行时也要整批回滚。
func (a *applier) applyBatch(ctx context.Context, ex execer, rcs []RowChange) error {
	type state struct {
		row []any // nil = 最终不存在
	}
	var order []string
	final := map[string]*state{}
	keys := map[string][]any{}
	set := func(row []any, present bool) {
		k, args := a.keyID(row)
		st, ok := final[k]
		if !ok {
			st = &state{}
			final[k] = st
			keys[k] = args
			order = append(order, k)
		}
		if present {
			st.row = row
		} else {
			st.row = nil
		}
	}
	n := len(a.cm.src.Columns)
	for _, rc := range rcs {
		for _, img := range [][]any{rc.Before, rc.After} {
			if img != nil && len(img) != n {
				return apimsg.Errorf("行镜像有 %d 列,表有 %d 列:表结构在迁移期间被改动", len(img), n)
			}
		}
		switch rc.Kind {
		case RowInsert:
			set(rc.After, true)
		case RowDelete:
			set(rc.Before, false)
		case RowUpdate:
			if !a.sameKey(rc.Before, rc.After) {
				set(rc.Before, false)
			}
			set(rc.After, true)
		default:
			return apimsg.Errorf("未知的行变更类型 %d", rc.Kind)
		}
	}

	// 删:碰过的键全删,影子表里有没有都一样
	var q strings.Builder
	var args []any
	size, cnt := 0, 0
	flushDel := func() error {
		if cnt == 0 {
			return nil
		}
		if len(a.cm.dkey) == 1 {
			q.WriteString(")")
		}
		_, err := ex.ExecContext(ctx, q.String(), args...)
		q.Reset()
		args, size, cnt = args[:0], 0, 0
		return err
	}
	for _, k := range order {
		ka := keys[k]
		if cnt > 0 && (len(args)+len(ka) > batchMaxArgs || size+argBytes(ka) > batchMaxBytes) {
			if err := flushDel(); err != nil {
				return err
			}
		}
		switch {
		case cnt == 0 && len(a.cm.dkey) == 1:
			q.WriteString(a.delHead + "(")
		case cnt == 0:
			q.WriteString(a.delHead)
		case len(a.cm.dkey) == 1:
			q.WriteString(", ")
		default:
			q.WriteString(" OR ")
		}
		q.WriteString(a.delKey)
		args = append(args, ka...)
		size += argBytes(ka) + len(a.delKey)
		cnt++
	}
	if err := flushDel(); err != nil {
		return err
	}

	// 插:最终还存在的行
	flushIns := func() error {
		if cnt == 0 {
			return nil
		}
		_, err := ex.ExecContext(ctx, q.String(), args...)
		q.Reset()
		args, size, cnt = args[:0], 0, 0
		if err != nil {
			if _, dup := dupKey(err); dup {
				return errBatchFallback
			}
		}
		return err
	}
	for _, k := range order {
		row := final[k].row
		if row == nil {
			continue
		}
		vals := a.values(row)
		if cnt > 0 && (len(args)+len(vals) > batchMaxArgs || size+argBytes(vals) > batchMaxBytes) {
			if err := flushIns(); err != nil {
				return err
			}
		}
		if cnt == 0 {
			q.WriteString(a.insHead)
		} else {
			q.WriteString(", ")
		}
		q.WriteString(a.insRow)
		args = append(args, vals...)
		size += argBytes(vals) + len(a.insRow)
		cnt++
	}
	return flushIns()
}

// keyID 是定位键取值在 Go 里的身份(只在 batchable 时用:键里没有字符串列),连同 DELETE 的参数。
func (a *applier) keyID(row []any) (string, []any) {
	args := a.keyArgs(row)
	var b strings.Builder
	for _, v := range args {
		if bs, ok := v.([]byte); ok {
			v = string(bs)
		}
		s := fmt.Sprintf("%T:%v", v, v)
		fmt.Fprintf(&b, "%d:%s|", len(s), s)
	}
	return b.String(), args
}

// argBytes 粗估参数在协议包里占的字节数。
func argBytes(args []any) int {
	n := 0
	for _, v := range args {
		switch x := v.(type) {
		case []byte:
			n += len(x) + 9
		case string:
			n += len(x) + 9
		default:
			n += 9
		}
	}
	return n
}

// apply writes one row change. ex 可以是事务,也可以是 cut-over 那条持着表锁的连接 ——
// 后者不能开事务(START TRANSACTION 会隐式释放 LOCK TABLES)。
func (a *applier) apply(ctx context.Context, ex execer, rc RowChange) error {
	n := len(a.cm.src.Columns)
	for _, img := range [][]any{rc.Before, rc.After} {
		if img != nil && len(img) != n {
			// 列数对不上说明表结构已经不是迁移开始时的样子,按下标写就是写错列。
			return apimsg.Errorf("行镜像有 %d 列,表有 %d 列:表结构在迁移期间被改动", len(img), n)
		}
	}
	switch rc.Kind {
	case RowInsert:
		return a.put(ctx, ex, rc.After)
	case RowDelete:
		return a.del(ctx, ex, rc.Before)
	case RowUpdate:
		if !a.sameKey(rc.Before, rc.After) {
			// 键变了:旧键那一行要先删,否则会留在影子表里,变成原表里已经不存在的数据
			if err := a.del(ctx, ex, rc.Before); err != nil {
				return err
			}
			return a.put(ctx, ex, rc.After)
		}
		res, err := ex.ExecContext(ctx, a.update, append(a.values(rc.After), a.keyArgs(rc.After)...)...)
		if err != nil {
			return a.conflict(err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return nil
		}
		// 没改到:要么这一行还没被拷贝过来,要么值本来就一样 —— 插一次,撞了自己的键就是后者
		return a.put(ctx, ex, rc.After)
	}
	return apimsg.Errorf("未知的行变更类型 %d", rc.Kind)
}

// put 让影子表里按定位键的那一行变成 row:先插,撞了自己的定位键就改。
func (a *applier) put(ctx context.Context, ex execer, row []any) error {
	_, err := ex.ExecContext(ctx, a.insert, a.values(row)...)
	if err == nil {
		return nil
	}
	if idx, dup := dupKey(err); !dup || !a.cm.isOwn(idx) {
		return a.conflict(err)
	}
	if _, err := ex.ExecContext(ctx, a.update, append(a.values(row), a.keyArgs(row)...)...); err != nil {
		return a.conflict(err)
	}
	return nil
}

// conflict 把"撞了别的唯一键"翻成 ErrUniqueConflict,其它错误原样返回。
func (a *applier) conflict(err error) error {
	if idx, dup := dupKey(err); dup {
		return uniqueConflict(idx, err)
	}
	return err
}

func (a *applier) del(ctx context.Context, ex execer, row []any) error {
	_, err := ex.ExecContext(ctx, a.delete, a.keyArgs(row)...)
	return err
}

func (a *applier) values(row []any) []any {
	args := make([]any, len(a.cm.srcIdx))
	for i, s := range a.cm.srcIdx {
		args[i] = normalize(a.cm.src.Columns[s], row[s])
	}
	return args
}

func (a *applier) keyArgs(row []any) []any {
	m := a.cm.src
	args := make([]any, len(m.keyIdx))
	for i, j := range m.keyIdx {
		args[i] = normalize(m.Columns[j], row[j])
	}
	return args
}

func (a *applier) sameKey(before, after []any) bool {
	m := a.cm.src
	for _, j := range m.keyIdx {
		x, y := normalize(m.Columns[j], before[j]), normalize(m.Columns[j], after[j])
		if bx, ok := x.([]byte); ok {
			if by, ok := y.([]byte); !ok || !bytes.Equal(bx, by) {
				return false
			}
			continue
		}
		if !reflect.DeepEqual(x, y) {
			return false
		}
	}
	return true
}

// ghostKeyExpr is the placeholder for matching a source key value against the
// shadow table's column d. 值是原表列 s 的原始字节 / 数值;比较按影子表列自己的类型与排序
// 规则(才走得上索引)。字符集变了的(CONVERT TO CHARACTER SET)先按原字符集贴标签再转过去。
func ghostKeyExpr(s, d column) string {
	switch {
	case isText(d.DataType):
		src := "?"
		if isText(s.DataType) {
			src = "CONVERT(? USING " + s.Charset + ")"
		}
		if isText(s.DataType) && strings.EqualFold(s.Charset, d.Charset) {
			return src + " COLLATE " + d.Collation
		}
		return fmt.Sprintf("CONVERT(%s USING %s) COLLATE %s", src, d.Charset, d.Collation)
	}
	return keyExpr(d)
}

// normalize turns a decoded binlog value into a driver argument.
//
//   - 无符号整数:binlog 里只有位模式,解码库按有符号返回,4000000000 会变成
//     -294967296。按列宽补回去。MEDIUMINT 是 24 位,解码成 int32 时已做了符号扩展。
//   - 字符串:统一成 []byte,保证是列字符集的原始字节,由 CONVERT(? USING cs) 贴标签。
//   - BINARY(n):binlog 去掉了末尾的 0x00,按 n 补回去。
func normalize(c column, v any) any {
	if v == nil {
		return nil
	}
	if c.Unsigned && isInteger(c.DataType) {
		var x int64
		switch n := v.(type) {
		case int8:
			x = int64(n)
		case int16:
			x = int64(n)
		case int32:
			x = int64(n)
		case int64:
			x = n
		case int:
			x = int64(n)
		default:
			return v
		}
		if x >= 0 {
			return uint64(x)
		}
		bits := map[string]uint{"tinyint": 8, "smallint": 16, "mediumint": 24, "int": 32, "integer": 32}[c.DataType]
		if bits == 0 { // bigint
			return uint64(x)
		}
		return uint64(x + 1<<bits)
	}
	if s, ok := v.(string); ok {
		v = []byte(s)
	}
	if b, ok := v.([]byte); ok && c.DataType == "binary" && len(b) < c.OctetLen {
		// binlog 去掉了 BINARY(n) 末尾的 0x00,表里存的却是补满 n 字节的值:不补回去,
		// WHERE k = ? 就对不上(#200)。
		p := make([]byte, c.OctetLen)
		copy(p, b)
		return p
	}
	return v
}
