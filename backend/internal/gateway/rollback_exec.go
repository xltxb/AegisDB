package gateway

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	mysqldrv "github.com/go-sql-driver/mysql"
	goora "github.com/sijms/go-ora/v2"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
	"aegisdb/internal/rollback"
	"aegisdb/pkg/sqlutil"
)

// 事务内备份执行器(数据变更回滚脚本,#369)。
//
// 一条单表 UPDATE / DELETE 在一个事务里跑:
//
//  1. 可重复读隔离级别下 BEGIN(MySQL 的锁读带间隙锁、PG 的快照固定,锁读与执行之间插不进新行)
//  2. 读主键;SELECT … FOR UPDATE 锁读前像,超过上限就放弃
//  3. 执行原语句,核对影响行数;DELETE 再确认前像里的主键都已不在,UPDATE 按主键读回后像
//  4. persist 把快照落盘(调用方负责),成功了才 COMMIT;任何一步失败 ROLLBACK
//
// 做不了备份(引擎、写法、没有主键、超上限、认不出的列值)时返回 *NoSnapshotError,此时原语句**没有执行**,
// 调用方按环境策略决定拦下还是照常执行。原语句执行或提交失败时返回别的错误,改动没有生效。

// NoSnapshotError:这条语句做不了回滚快照,原语句没有执行。Err 是给人看的原因(走文案表)。
type NoSnapshotError struct {
	Reason string
	Err    error
}

func (e *NoSnapshotError) Error() string { return e.Reason }
func (e *NoSnapshotError) Unwrap() error { return e.Err }

func noSnapshot(err error) error { return &NoSnapshotError{Reason: err.Error(), Err: err} }

// RollbackEngineSupported:第一版支持的引擎 —— 有行级事务与 FOR UPDATE 的 MySQL 系、PG 系。
// StarRocks / Doris(没有行级事务)、CockroachDB(只有可串行化 / 读已提交)、Redshift(没有 FOR UPDATE)、
// DWS(待核)不在内。
func RollbackEngineSupported(engine string) bool {
	switch engines.Resolve(engine).ID {
	case engines.MySQL, engines.MariaDB, engines.TiDB, engines.OceanBase, engines.PolarDB, engines.Aurora,
		engines.Postgres, engines.PolarDBPG, engines.Oracle, engines.MSSQL:
		return true
	}
	return false
}

func rollbackDialect(engine string) sqlutil.DMLDialect {
	if IsOracleEngine(engine) {
		return sqlutil.DMLOracle
	}
	if isMSSQL(engine) {
		return sqlutil.DMLMSSQL
	}
	if engineFamily(engine) == familyMySQL {
		return sqlutil.DMLMySQL
	}
	return sqlutil.DMLPostgres
}

// RollbackPlan:这条语句能不能做快照;能做时返回解析结果。不碰数据库。
func RollbackPlan(engine, stmt string) (*sqlutil.DML, error) {
	if !RollbackEngineSupported(engine) {
		return nil, noSnapshot(apimsg.Errorf("%s 暂不支持回滚快照", engine))
	}
	d, err := sqlutil.ParseDML(stmt, rollbackDialect(engine))
	if err != nil {
		var u *sqlutil.ErrDMLUnsupported
		if errors.As(err, &u) {
			return nil, noSnapshot(apimsg.Errorf("认不出的写法:%s", dmlReason(u)))
		}
		return nil, noSnapshot(apimsg.Errorf("认不出的写法:%s", err.Error()))
	}
	if d.Volatile != "" {
		return nil, noSnapshot(apimsg.Errorf("条件里有易变函数 %s,锁读与执行可能取到不同的行", d.Volatile))
	}
	if d.Verb == "INSERT" && engineFamily(engine) == familyMySQL && d.InsertKind == "select" {
		return nil, noSnapshot(apimsg.Errorf("MySQL 系的 INSERT … SELECT 认不出插入了哪几行"))
	}
	if d.Verb == "INSERT" && IsOracleEngine(engine) && d.InsertKind == "select" {
		return nil, noSnapshot(apimsg.Errorf("Oracle 的 INSERT … SELECT 认不出插入了哪几行"))
	}
	if d.Verb == "UPDATE" && d.Limit != "" {
		return nil, noSnapshot(apimsg.Errorf("带 LIMIT 的 UPDATE:同序的行不唯一时,锁读与执行可能选中不同的行"))
	}
	return d, nil
}

// RollbackPersist 在提交前被调用,把快照落盘;返回错误时事务回滚、原语句不生效。
type RollbackPersist func(*rollback.Snapshot) error

// RunWithRollbackSnapshot 在事务里执行一条 UPDATE / DELETE 并做快照。见文件头。
func RunWithRollbackSnapshot(ctx context.Context, conn *model.Connection, stmt string, maxRows int, timeout time.Duration, persist RollbackPersist) (ExecResult, *rollback.Snapshot, error) {
	plan, err := RollbackPlan(conn.Engine, stmt)
	if err != nil {
		return ExecResult{}, nil, err
	}
	db := sessionDB(ctx, conn)
	// 专用会话(审批单、发布执行)上同样可能有用户自己的事务(工单里写了 BEGIN):与终端一样先查(#413)
	checkTxn := db != nil
	term := false
	if db == nil && HasTermSession(ctx) {
		// 终端标签页:在这个标签独占的连接上做,并且避开用户自己开的事务(#391)
		l, err := acquireTermDB(ctx, conn)
		if err != nil {
			return ExecResult{}, nil, noSnapshot(apimsg.Errorf("拿不到这个终端标签的连接:%w", err))
		}
		if l != nil {
			defer l.Release()
			if l.userTxn() {
				return ExecResult{}, nil, noSnapshot(apimsg.Errorf("这个终端标签里有你自己开的事务(或关了自动提交),回滚快照要另开事务,会把它提交掉"))
			}
			db, term, checkTxn = l.sess.db, true, true
		}
	}
	if db == nil {
		d, release, err := openConn(conn)
		if err != nil {
			return ExecResult{}, nil, err
		}
		defer release()
		db = d
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	start := time.Now()
	c, err := db.Conn(ctx)
	if err != nil {
		return ExecResult{}, nil, err
	}
	defer c.Close()
	if checkTxn {
		if in, err := connInTransaction(ctx, c, conn.Engine); err != nil || in {
			if term {
				return ExecResult{}, nil, noSnapshot(apimsg.Errorf("这个终端标签的会话正处在事务里(或判断不了),回滚快照要另开事务,会把它提交掉"))
			}
			return ExecResult{}, nil, noSnapshot(apimsg.Errorf("执行会话正处在语句自己开的事务里(或判断不了),回滚快照要另开事务,会把它提交掉"))
		}
	}
	// SQL Server:BeginTx 设的隔离级别会留在会话上,用完恢复成原来的(#413)
	if isMSSQL(conn.Engine) {
		defer mssqlIsolationRestorer(ctx, c)()
	}
	// 选了 schema(Oracle):这条连接上先切过去,用完切回(与 RealRun 同一个做法)
	if schema := oracleTargetSchema(conn); schema != "" {
		defer oracleSchemaRestorer(ctx, c)()
		if _, err := c.ExecContext(ctx, `ALTER SESSION SET CURRENT_SCHEMA = "`+schema+`"`); err != nil {
			return ExecResult{}, nil, apimsg.Errorf("切换 schema 到 %s 失败: %w", schema, err)
		}
	}
	// 可重复读:MySQL 的锁读带间隙锁、PG 的快照固定。Oracle 没有可重复读(go-ora 也只认默认级别):读已提交下
	// 锁读与执行之间可能插进新行,靠执行后的核对(影响行数、前像主键)发现,对不上整体回滚(#397)。
	txOpt := &sql.TxOptions{Isolation: sql.LevelRepeatableRead}
	if IsOracleEngine(conn.Engine) {
		txOpt = nil
	}
	tx, err := c.BeginTx(ctx, txOpt)
	if err != nil {
		return ExecResult{}, nil, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	r := rbRun{ctx: ctx, tx: tx, engine: conn.Engine, plan: plan}
	snap, affected, err := r.run(stmt, maxRows)
	if err != nil {
		// 超时或被取消时,驱动报的常常不是 context 的错误(Oracle 报 ORA-01013 "User requested cancel"):
		// 与 realRun 一样包一层,让上层认得出是超时 / 取消(#424)
		var ns *NoSnapshotError
		if ctx.Err() != nil && !errors.Is(err, ctx.Err()) && !errors.As(err, &ns) {
			err = fmt.Errorf("%w (%v)", ctx.Err(), err)
		}
		return ExecResult{}, nil, err
	}
	dropUnchangedRows(snap)
	// MySQL 系:记下会话时区,回滚时切到同一个时区(#417)
	if engineFamily(conn.Engine) == familyMySQL && (len(snap.Pre) > 0 || len(snap.Post) > 0) {
		if err := tx.QueryRowContext(ctx, "SELECT @@session.time_zone").Scan(&snap.TimeZone); err != nil {
			return ExecResult{}, nil, err
		}
	}
	// 没有改到任何行(条件没匹配上、没插入、UPDATE 的值都没变):照常提交,不留一份空快照,也不算"做不了快照"
	if len(snap.Pre) == 0 && len(snap.Post) == 0 {
		snap = nil
	} else if err := persist(snap); err != nil {
		// 落盘失败(含总容量已满):事务回滚、语句没有生效,按"做不了快照"交给调用方的策略
		return ExecResult{}, nil, noSnapshot(apimsg.Errorf("回滚快照存不下:%w", err))
	}
	if err := tx.Commit(); err != nil {
		// 提交时出错(如提交那一刻连接断开):改动可能已经生效,不能说"未生效";快照留给调用方保留(#440)
		return ExecResult{}, snap, apimsg.Errorf("提交时出错,改动是否生效不确定(回滚快照已保留,待确认):%w", err)
	}
	committed = true
	ms := int(time.Since(start).Milliseconds())
	return ExecResult{Rows: int(affected), Ms: ms, Output: fmt.Sprintf("执行成功 · %d 行受影响", affected),
		OutputRef: model.NewRuleRef(model.OutExecAffected, "n", strconv.FormatInt(affected, 10))}, snap, nil
}

// rbMaxSnapshotBytes 是一份快照里列值的字节上限(前像与后像合计):快照在内存里要经过 JSON、压缩、加密
// 好几份拷贝,大字段的表一条语句就能撑爆网关。超过按"做不了快照"处理。
var rbMaxSnapshotBytes = 64 << 20

// oracleRowIDs:锁读出的那批行的 ROWID(按主键读)。
func (r *rbRun) oracleRowIDs(pk []string, pkIdx []int, rows [][]rollback.Value) ([]string, error) {
	var out []string
	for s := 0; s < len(rows); s += rbBatch {
		e := min(s+rbBatch, len(rows))
		w, args, err := r.pkWhere(pk, pkIdx, rows[s:e])
		if err != nil {
			return nil, err
		}
		rs, err := r.tx.QueryContext(r.ctx, "SELECT ROWIDTOCHAR(ROWID) FROM "+r.target()+" WHERE "+w, args...)
		if err != nil {
			return nil, err
		}
		for rs.Next() {
			var id string
			if err := rs.Scan(&id); err != nil {
				rs.Close()
				return nil, err
			}
			out = append(out, id)
		}
		rs.Close()
		if err := rs.Err(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// rbRowKey:一行在 idx 那几列上的值拼成的键,用来比较主键集合。
func rbRowKey(row []rollback.Value, idx []int) string {
	var b strings.Builder
	for _, ix := range idx {
		v := row[ix]
		b.WriteString(v.K + "\x00" + v.S + "\x00" + string(v.B) + "\x00" + v.T + "\x01")
	}
	return b.String()
}

// dropUnchangedRows 去掉 UPDATE 里值没变的行:回滚它们什么也不做,留着只占容量。
func dropUnchangedRows(snap *rollback.Snapshot) {
	if snap == nil || snap.Verb != "UPDATE" || len(snap.Pre) != len(snap.Post) {
		return
	}
	pre, post := snap.Pre[:0:0], snap.Post[:0:0]
	for i := range snap.Pre {
		if !reflect.DeepEqual(snap.Pre[i], snap.Post[i]) {
			pre = append(pre, snap.Pre[i])
			post = append(post, snap.Post[i])
		}
	}
	snap.Pre, snap.Post = pre, post
}

type rbRun struct {
	bytes  int // 已读入的列值字节数,对照 rbMaxSnapshotBytes
	ctx    context.Context
	tx     *sql.Tx
	engine string
	plan   *sqlutil.DML
}

func (r *rbRun) q(name string) string {
	if engineFamily(r.engine) == familyMySQL {
		return "`" + strings.ReplaceAll(name, "`", "``") + "`"
	}
	if isMSSQL(r.engine) {
		return "[" + strings.ReplaceAll(name, "]", "]]") + "]"
	}
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}

func (r *rbRun) run(stmt string, maxRows int) (*rollback.Snapshot, int64, error) {
	p := r.plan
	// 解析按 standard_conforming_strings=on 读字符串;字符串里有反斜杠时先在这个会话上核对,不是 on 就不做
	// (否则锁读语句里可能被拼进第二条语句,#407)
	if p.PGBackslash {
		var scs string
		if err := r.tx.QueryRowContext(r.ctx, "SHOW standard_conforming_strings").Scan(&scs); err != nil || scs != "on" {
			return nil, 0, noSnapshot(apimsg.Errorf("字符串里有反斜杠,它是不是转义取决于服务器的 standard_conforming_strings"))
		}
	}
	pk, err := r.primaryKey()
	if err != nil {
		return nil, 0, err
	}
	if len(pk) == 0 {
		return nil, 0, noSnapshot(apimsg.Errorf("表 %s 没有主键", p.Table))
	}
	if p.Verb == "INSERT" {
		return r.runInsert(stmt, pk, maxRows)
	}
	for _, c := range p.SetCols {
		for _, k := range pk {
			if strings.EqualFold(c, k) {
				return nil, 0, noSnapshot(apimsg.Errorf("UPDATE 改了主键列 %s", c))
			}
		}
	}
	// 前像
	from := p.TableSQL
	if p.Only {
		from = "ONLY " + from
	}
	if isMSSQL(r.engine) {
		// SQL Server:UPDLOCK 锁住读到的行,HOLDLOCK 锁住条件命中的范围(可串行化的范围锁),锁读与执行之间插不进新行(#399)
		from += " WITH (UPDLOCK, HOLDLOCK)"
	} else if p.Alias != "" && IsOracleEngine(r.engine) {
		from += " " + r.q(p.Alias) // Oracle 的表别名不写 AS
	} else if p.Alias != "" {
		from += " AS " + r.q(p.Alias)
	}
	sel := "SELECT * FROM " + from
	if p.Where != "" {
		sel += " WHERE " + p.Where
	}
	if p.OrderBy != "" {
		sel += " ORDER BY " + p.OrderBy
	}
	if p.Limit != "" {
		sel += " LIMIT " + p.Limit
	}
	if !isMSSQL(r.engine) {
		sel += " FOR UPDATE"
	}
	cols, types, pre, err := r.read(sel, nil, maxRows)
	if err != nil {
		return nil, 0, err
	}
	pkIdx, err := rbIndexOf(cols, pk)
	if err != nil {
		return nil, 0, err
	}
	db, schema, err := r.resolveSchema()
	if err != nil {
		return nil, 0, err
	}
	snap := &rollback.Snapshot{
		Version: rollback.FormatVersion, Engine: r.engine, Database: db, Schema: schema, Table: p.Table, Verb: p.Verb,
		Columns: cols, Types: types, PK: pk, SetCols: p.SetCols, Pre: pre, TakenAt: time.Now(),
	}
	// 执行。PG 的 UPDATE 接上 RETURNING 主键:实际改到的是哪几行由服务器说,核对时与锁读出的一行一行对(#411)
	var affected int64
	var returned [][]rollback.Value
	keysChecked := false // 取回了实际改到的行的主键,核对时与锁读出的一行一行对
	mssqlOutput := false
	if p.Verb == "UPDATE" && isMSSQL(r.engine) && p.UpdateOutputPos > 0 && p.UpdateOutputPos <= p.StmtEnd && p.StmtEnd <= len(stmt) {
		// 表上有启用的触发器时 SQL Server 不许不带 INTO 的 OUTPUT:仍按行数核对
		var trig int
		if err := r.tx.QueryRowContext(r.ctx, "SELECT COUNT(*) FROM sys.triggers WHERE parent_id = OBJECT_ID(@p1) AND is_disabled = 0",
			r.q(schema)+"."+r.q(p.Table)).Scan(&trig); err != nil {
			return nil, 0, err
		}
		mssqlOutput = trig == 0
	}
	switch {
	case p.Verb == "UPDATE" && engineFamily(r.engine) == familyPostgres && p.StmtEnd > 0 && p.StmtEnd <= len(stmt):
		qcols := make([]string, len(pk))
		for i, k := range pk {
			qcols[i] = r.q(k)
		}
		_, _, rows, err := r.read(stmt[:p.StmtEnd]+" RETURNING "+strings.Join(qcols, ", "), nil, 0)
		if err != nil {
			return nil, 0, err
		}
		returned, affected, keysChecked = rows, int64(len(rows)), true
	case p.Verb == "UPDATE" && IsOracleEngine(r.engine) && p.StmtEnd > 0 && p.StmtEnd <= len(stmt):
		// Oracle:PL/SQL 块包住原语句,RETURNING ROWID BULK COLLECT 取回实际改到的行,逐个核对是否都在锁读出的
		// 那批行里(#452)。原语句的 ROWID 在 UPDATE 前后不变(改主键已拒;分区键被改、行迁移了会对不上,按失败处理)。
		rowids, err := r.oracleRowIDs(pk, pkIdx, pre)
		if err != nil {
			return nil, 0, err
		}
		block := "DECLARE TYPE rt IS TABLE OF VARCHAR2(64); r rt; bad PLS_INTEGER := 0; BEGIN " + stmt[:p.StmtEnd] +
			" RETURNING ROWIDTOCHAR(ROWID) BULK COLLECT INTO r; FOR i IN 1 .. r.COUNT LOOP" +
			" IF DBMS_LOB.INSTR(:1, '|' || r(i) || '|') = 0 THEN bad := bad + 1; END IF; END LOOP; :2 := r.COUNT; :3 := bad; END;"
		var n, bad int64
		if _, err := r.tx.ExecContext(r.ctx, block, goora.Clob{String: "|" + strings.Join(rowids, "|") + "|", Valid: true},
			goora.Out{Dest: &n}, goora.Out{Dest: &bad}); err != nil {
			return nil, 0, err
		}
		if bad > 0 {
			return nil, 0, apimsg.Errorf("实际改到的行不在锁读出的行里;已回滚,语句未生效")
		}
		affected = n
	case mssqlOutput:
		// SQL Server:SET 之后、WHERE 之前插 OUTPUT inserted.<主键>(#452)
		outs := make([]string, len(pk))
		for i, k := range pk {
			outs[i] = "inserted." + r.q(k)
		}
		q := stmt[:p.UpdateOutputPos] + " OUTPUT " + strings.Join(outs, ", ") + " " + stmt[p.UpdateOutputPos:p.StmtEnd]
		_, _, rows, err := r.read(q, nil, 0)
		if err != nil {
			return nil, 0, err
		}
		returned, affected, keysChecked = rows, int64(len(rows)), true
	default:
		res, err := r.tx.ExecContext(r.ctx, stmt)
		if err != nil {
			return nil, 0, err
		}
		affected, _ = res.RowsAffected()
	}
	switch p.Verb {
	case "DELETE":
		if affected != int64(len(pre)) {
			return nil, 0, apimsg.Errorf("删除了 %d 行,锁读出 %d 行,对不上;已回滚,语句未生效", affected, len(pre))
		}
		left, err := r.countByPK(pk, pkIdx, pre)
		if err != nil {
			return nil, 0, err
		}
		if left != 0 {
			return nil, 0, apimsg.Errorf("锁读出的行有 %d 行没有被删除,与实际删除的行对不上;已回滚,语句未生效", left)
		}
	case "UPDATE":
		post, err := r.readByPK(cols, pk, pkIdx, pre)
		if err != nil {
			return nil, 0, err
		}
		if len(post) != len(pre) {
			return nil, 0, apimsg.Errorf("改动后按主键读回 %d 行,锁读出 %d 行,对不上;已回滚,语句未生效", len(post), len(pre))
		}
		changed := 0
		for i := range pre {
			if !rowEqual(pre[i], post[i]) {
				changed++
			}
		}
		// MySQL 系报"值变了的行"(连接没开 CLIENT_FOUND_ROWS),必须正好等于快照里值变了的行:改到了锁读之外的行、
		// 或锁读出的行没变,都对不上(#411)。PG / Oracle / SQL Server 报"匹配到的行",等于锁读行数。
		want := int64(len(pre))
		if engineFamily(r.engine) == familyMySQL {
			want = int64(changed)
		}
		if affected != want {
			return nil, 0, apimsg.Errorf("改动了 %d 行,锁读出 %d 行(其中值变了的 %d 行),对不上;已回滚,语句未生效", affected, len(pre), changed)
		}
		// PG:RETURNING 回来的主键集合必须正好是锁读出的那些
		if keysChecked {
			seen := map[string]bool{}
			for _, row := range pre {
				seen[rbRowKey(row, pkIdx)] = true
			}
			idx := make([]int, len(pk))
			for i := range idx {
				idx[i] = i
			}
			for _, row := range returned {
				if !seen[rbRowKey(row, idx)] {
					return nil, 0, apimsg.Errorf("实际改到的行不在锁读出的行里;已回滚,语句未生效")
				}
				delete(seen, rbRowKey(row, idx))
			}
			if len(seen) != 0 {
				return nil, 0, apimsg.Errorf("实际改到的行不在锁读出的行里;已回滚,语句未生效")
			}
		}
		snap.Post = post
	}
	return snap, affected, nil
}

// resolveSchema 解析表实际所在的库 / schema:回滚时不依赖会话的默认库与 search_path。
func (r *rbRun) resolveSchema() (database, schema string, err error) {
	if isMSSQL(r.engine) {
		schema = r.plan.Schema
		err = r.tx.QueryRowContext(r.ctx, "SELECT DB_NAME(), COALESCE(CAST(@p1 AS sysname), SCHEMA_NAME())", sqlNullIfEmpty(schema)).Scan(&database, &schema)
		return database, schema, err
	}
	if IsOracleEngine(r.engine) {
		schema = r.plan.Schema
		if schema == "" {
			err = r.tx.QueryRowContext(r.ctx, "SELECT SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM dual").Scan(&schema)
		}
		return "", schema, err
	}
	if engineFamily(r.engine) == familyMySQL {
		schema = r.plan.Schema
		if schema == "" {
			var db sql.NullString
			if err := r.tx.QueryRowContext(r.ctx, "SELECT DATABASE()").Scan(&db); err != nil {
				return "", "", err
			}
			if !db.Valid || db.String == "" {
				return "", "", noSnapshot(apimsg.Errorf("会话没有选中库,认不出表 %s 在哪个库里", r.plan.Table))
			}
			schema = db.String
		}
		return schema, schema, nil
	}
	err = r.tx.QueryRowContext(r.ctx, `SELECT current_database(), n.nspname FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.oid = $1::regclass`, r.plan.TableSQL).Scan(&database, &schema)
	return database, schema, err
}

// primaryKey 实时读主键列(按主键里的顺序)。
func (r *rbRun) primaryKey() ([]string, error) {
	p := r.plan
	var rows *sql.Rows
	var err error
	if isMSSQL(r.engine) {
		_, owner, err := r.resolveSchema()
		if err != nil {
			return nil, err
		}
		obj := r.q(owner) + "." + r.q(p.Table)
		// text / ntext / image / xml / CLR 类型不能用 = 比较,回滚语句的条件写不出来(#399)
		var bad int
		if err := r.tx.QueryRowContext(r.ctx, `SELECT COUNT(*) FROM sys.columns c JOIN sys.types t ON t.user_type_id = c.user_type_id
WHERE c.object_id = OBJECT_ID(@p1) AND (t.name IN ('text', 'ntext', 'image', 'xml', 'sql_variant', 'geography', 'geometry', 'hierarchyid') OR t.is_assembly_type = 1)`, obj).Scan(&bad); err != nil {
			return nil, err
		}
		if bad > 0 {
			return nil, noSnapshot(apimsg.Errorf("表 %s 有 text / ntext / image / xml 等不能比较的列,回滚语句写不出比较条件", p.Table))
		}
		rows, err = r.tx.QueryContext(r.ctx, `SELECT c.name FROM sys.indexes i
JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
WHERE i.is_primary_key = 1 AND i.object_id = OBJECT_ID(@p1) ORDER BY ic.key_ordinal`, obj)
	} else if IsOracleEngine(r.engine) {
		_, owner, err := r.resolveSchema()
		if err != nil {
			return nil, err
		}
		// LOB / LONG 列不能用 = 比较,回滚语句的条件写不出来(#397)
		var lobs int
		if err := r.tx.QueryRowContext(r.ctx, `SELECT COUNT(*) FROM all_tab_cols WHERE owner = :1 AND table_name = :2
AND data_type IN ('CLOB', 'NCLOB', 'BLOB', 'BFILE', 'LONG', 'LONG RAW', 'XMLTYPE')`, owner, p.Table).Scan(&lobs); err != nil {
			return nil, err
		}
		if lobs > 0 {
			return nil, noSnapshot(apimsg.Errorf("表 %s 有 LOB / LONG 列,回滚语句写不出比较条件", p.Table))
		}
		rows, err = r.tx.QueryContext(r.ctx, `SELECT cc.column_name FROM all_constraints c
JOIN all_cons_columns cc ON cc.owner = c.owner AND cc.constraint_name = c.constraint_name
WHERE c.constraint_type = 'P' AND c.owner = :1 AND c.table_name = :2 ORDER BY cc.position`, owner, p.Table)
	} else if engineFamily(r.engine) == familyMySQL {
		q := `SELECT COLUMN_NAME FROM information_schema.KEY_COLUMN_USAGE
WHERE CONSTRAINT_NAME = 'PRIMARY' AND TABLE_SCHEMA = COALESCE(NULLIF(?, ''), DATABASE()) AND TABLE_NAME = ?
ORDER BY ORDINAL_POSITION`
		rows, err = r.tx.QueryContext(r.ctx, q, p.Schema, p.Table)
	} else {
		q := `SELECT a.attname FROM pg_index i
JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY(i.indkey)
WHERE i.indrelid = $1::regclass AND i.indisprimary
ORDER BY array_position(i.indkey::int2[], a.attnum)`
		rows, err = r.tx.QueryContext(r.ctx, q, p.TableSQL)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// read 读一个结果集,值装进 rollback.Value;超过 maxRows 行时放弃(maxRows <= 0 不限)。
func (r *rbRun) read(query string, args []any, maxRows int) ([]string, []string, [][]rollback.Value, error) {
	rows, err := r.tx.QueryContext(r.ctx, query, args...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, nil, err
	}
	cts, _ := rows.ColumnTypes()
	types := make([]string, len(cols))
	for i, ct := range cts {
		types[i] = ct.DatabaseTypeName()
	}
	var out [][]rollback.Value
	for rows.Next() {
		if maxRows > 0 && len(out) >= maxRows {
			return nil, nil, nil, noSnapshot(apimsg.Errorf("受影响的行超过上限 %d 行", maxRows))
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, nil, nil, err
		}
		row := make([]rollback.Value, len(cols))
		for i, v := range vals {
			rv, err := rollbackValueOfFor(r.engine, v, types[i])
			if err != nil {
				return nil, nil, nil, noSnapshot(apimsg.Errorf("列 %s:%s", cols[i], err.Error()))
			}
			row[i] = rv
			r.bytes += len(rv.S) + len(rv.B) + len(rv.T) + 8
		}
		if r.bytes > rbMaxSnapshotBytes {
			return nil, nil, nil, noSnapshot(apimsg.Errorf("受影响的行数据量超过上限 %d MB", rbMaxSnapshotBytes>>20))
		}
		out = append(out, row)
	}
	return cols, types, out, rows.Err()
}

// mysqlBinaryTypes:MySQL 里值按原始字节保存的列类型;其余列驱动交回的 []byte 是文本。
var mysqlBinaryTypes = map[string]bool{
	"BINARY": true, "VARBINARY": true, "BLOB": true, "TINYBLOB": true, "MEDIUMBLOB": true, "LONGBLOB": true,
	"BIT": true, "GEOMETRY": true, "POINT": true, "LINESTRING": true, "POLYGON": true,
}

// rollbackValueOf 把扫描出的值装进 rollback.Value。MySQL 的文本协议把字符串、数字、JSON 等都交回 []byte,
// 按列类型区分:二进制类型保留字节,其余按文本存(数字存成十进制文本,由数据库按列类型转换回去)。
//
// 同一张表,不带参数的查询走文本协议(数字交回 []byte),带参数的走二进制协议(数字交回 int64 / float64)。
// 两种读法的值要能比较,所以 MySQL 的数字一律存成文本。浮点的文本形式两边可能不同(1e20 与 1e+20),
// 那只会让"值变了没有"判成变了 —— 核对行数时对不上就放弃,方向是保守的。
func rollbackValueOf(v any, dbType string, mysql bool) (rollback.Value, error) {
	if mysql {
		switch x := v.(type) {
		case []byte:
			if !mysqlBinaryTypes[strings.ToUpper(dbType)] {
				return rollback.Value{K: "s", S: string(x)}, nil
			}
		case int64:
			return rollback.Value{K: "s", S: strconv.FormatInt(x, 10)}, nil
		case uint64:
			return rollback.Value{K: "s", S: strconv.FormatUint(x, 10)}, nil
		case float64:
			return rollback.Value{K: "s", S: strconv.FormatFloat(x, 'g', -1, 64)}, nil
		case float32:
			return rollback.Value{K: "s", S: strconv.FormatFloat(float64(x), 'g', -1, 32)}, nil
		}
	}
	return rollback.Of(v)
}

func rbIndexOf(cols, names []string) ([]int, error) {
	out := make([]int, len(names))
	for i, n := range names {
		out[i] = -1
		for j, c := range cols {
			if c == n {
				out[i] = j
				break
			}
		}
		if out[i] < 0 {
			return nil, noSnapshot(apimsg.Errorf("结果里没有主键列 %s", n))
		}
	}
	return out, nil
}

func rowEqual(a, b []rollback.Value) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !a[i].Equal(b[i]) {
			return false
		}
	}
	return true
}

const rbBatch = 500

// pkWhere 拼"主键 IN (…)"的条件与参数,一批最多 rbBatch 行。
func (r *rbRun) pkWhere(pk []string, pkIdx []int, rows [][]rollback.Value) (string, []any, error) {
	mysql := engineFamily(r.engine) == familyMySQL
	oracle := IsOracleEngine(r.engine)
	mssql := isMSSQL(r.engine)
	n := 0
	ph := func() string {
		n++
		if mysql {
			return "?"
		}
		if oracle {
			return fmt.Sprintf(":%d", n)
		}
		if mssql {
			return fmt.Sprintf("@p%d", n)
		}
		return fmt.Sprintf("$%d", n)
	}
	cols := make([]string, len(pk))
	for i, c := range pk {
		cols[i] = r.q(c)
	}
	var tuples []string
	var args []any
	for _, row := range rows {
		parts := make([]string, len(pkIdx))
		for i, ix := range pkIdx {
			v, err := row[ix].Go()
			if err != nil {
				return "", nil, err
			}
			parts[i] = ph()
			args = append(args, v)
		}
		tuples = append(tuples, "("+strings.Join(parts, ", ")+")")
	}
	return "(" + strings.Join(cols, ", ") + ") IN (" + strings.Join(tuples, ", ") + ")", args, nil
}

func (r *rbRun) target() string {
	if r.plan.Only {
		return "ONLY " + r.plan.TableSQL
	}
	return r.plan.TableSQL
}

func (r *rbRun) countByPK(pk []string, pkIdx []int, rows [][]rollback.Value) (int, error) {
	total := 0
	for s := 0; s < len(rows); s += rbBatch {
		e := min(s+rbBatch, len(rows))
		w, args, err := r.pkWhere(pk, pkIdx, rows[s:e])
		if err != nil {
			return 0, err
		}
		var n int
		if err := r.tx.QueryRowContext(r.ctx, "SELECT COUNT(*) FROM "+r.target()+" WHERE "+w, args...).Scan(&n); err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// readByPK 按主键读回改动后的行,顺序与 rows 一致。
func (r *rbRun) readByPK(cols, pk []string, pkIdx []int, rows [][]rollback.Value) ([][]rollback.Value, error) {
	key := func(row []rollback.Value) string {
		var b strings.Builder
		for _, ix := range pkIdx {
			v := row[ix]
			b.WriteString(v.K + "\x00" + v.S + "\x00" + string(v.B) + "\x00" + v.T + "\x01")
		}
		return b.String()
	}
	got := map[string][]rollback.Value{}
	for s := 0; s < len(rows); s += rbBatch {
		e := min(s+rbBatch, len(rows))
		w, args, err := r.pkWhere(pk, pkIdx, rows[s:e])
		if err != nil {
			return nil, err
		}
		qc := make([]string, len(cols))
		for i, c := range cols {
			qc[i] = r.q(c)
		}
		rc, _, post, err := r.read("SELECT "+strings.Join(qc, ", ")+" FROM "+r.target()+" WHERE "+w, args, 0)
		if err != nil {
			return nil, err
		}
		if len(rc) != len(cols) {
			return nil, apimsg.Errorf("读回的列与锁读时不一致")
		}
		for _, row := range post {
			got[key(row)] = row
		}
	}
	out := make([][]rollback.Value, 0, len(rows))
	for _, row := range rows {
		if p, ok := got[key(row)]; ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// connInTransaction:这条连接此刻是否在事务里(数据库侧的检查,#391)。
//   - MySQL / MariaDB 等:关了自动提交算在;再发 SET TRANSACTION ISOLATION LEVEL REPEATABLE READ —— 事务进行中
//     (含 BEGIN 之后还没发语句)服务器报 1568。不在事务里时它只作用于下一个事务,而下一个事务就是我们的,本来就要
//     可重复读。(information_schema.innodb_trx 是 0.1 秒刷新一次的缓存,刚写完查不到,不能用。)
//   - TiDB:查本会话的事务(information_schema.tidb_trx)。
//   - PG:事务开始时间与这条语句的开始时间不同,说明在显式事务里。
func connInTransaction(ctx context.Context, c *sql.Conn, engine string) (bool, error) {
	if isMSSQL(engine) {
		// 开着的事务,或 SET IMPLICIT_TRANSACTIONS ON(@@OPTIONS 的第 2 位)
		var n, opts int
		err := c.QueryRowContext(ctx, "SELECT @@TRANCOUNT, @@OPTIONS & 2").Scan(&n, &opts)
		return n > 0 || opts != 0, err
	}
	if IsOracleEngine(engine) {
		var id sql.NullString
		err := c.QueryRowContext(ctx, "SELECT DBMS_TRANSACTION.LOCAL_TRANSACTION_ID FROM dual").Scan(&id)
		return id.Valid && id.String != "", err
	}
	if engineFamily(engine) != familyMySQL {
		// 事务块里事务开始时间早于这条语句的开始时间;不在事务块里时,这条语句自己就是事务,两者相等。
		// 不读 pg_stat_activity:关掉 track_activities 时那里看不出(#413)
		var in bool
		err := c.QueryRowContext(ctx, `SELECT transaction_timestamp() <> statement_timestamp()`).Scan(&in)
		return in, err
	}
	var auto int
	if err := c.QueryRowContext(ctx, "SELECT @@autocommit").Scan(&auto); err != nil {
		return false, err
	}
	if auto == 0 {
		return true, nil
	}
	if engines.Resolve(engine).ID == engines.TiDB {
		var n int
		err := c.QueryRowContext(ctx, "SELECT COUNT(*) FROM information_schema.tidb_trx WHERE session_id = CONNECTION_ID()").Scan(&n)
		return n > 0, err
	}
	_, err := c.ExecContext(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ")
	var me *mysqldrv.MySQLError
	if errors.As(err, &me) && me.Number == 1568 {
		return true, nil
	}
	return false, err
}

// mssqlIsolationRestorer 记下会话当前的隔离级别,返回把它恢复回去的函数。读不出就按默认的读已提交恢复。
func mssqlIsolationRestorer(ctx context.Context, c *sql.Conn) func() {
	var lvl int
	if err := c.QueryRowContext(ctx, "SELECT transaction_isolation_level FROM sys.dm_exec_sessions WHERE session_id = @@SPID").Scan(&lvl); err != nil {
		lvl = 2
	}
	name := map[int]string{1: "READ UNCOMMITTED", 2: "READ COMMITTED", 3: "REPEATABLE READ", 4: "SERIALIZABLE", 5: "SNAPSHOT"}[lvl]
	if name == "" {
		name = "READ COMMITTED"
	}
	return func() { _, _ = c.ExecContext(context.WithoutCancel(ctx), "SET TRANSACTION ISOLATION LEVEL "+name) }
}

// runInsert:INSERT 的快照(#393)。PG:原语句后面接 RETURNING <主键>,拿到插入了哪几行;再按主键读回插入时的整行
// 作为后像。回滚 = 按主键删除、且各列仍等于插入时的值。超上限时整个事务回滚,按做不了快照处理。
func (r *rbRun) runInsert(stmt string, pk []string, maxRows int) (*rollback.Snapshot, int64, error) {
	p := r.plan
	db, schema, err := r.resolveSchema()
	if err != nil {
		return nil, 0, err
	}
	if engineFamily(r.engine) == familyMySQL {
		return r.runInsertMySQL(stmt, pk, maxRows, db, schema)
	}
	if IsOracleEngine(r.engine) {
		return r.runInsertOracle(stmt, pk, maxRows, schema)
	}
	if isMSSQL(r.engine) {
		return r.runInsertMSSQL(stmt, pk, maxRows, db, schema)
	}
	qpk := make([]string, len(pk))
	for i, c := range pk {
		qpk[i] = r.q(c)
	}
	text := stmt
	if p.StmtEnd > 0 && p.StmtEnd <= len(stmt) {
		text = stmt[:p.StmtEnd]
	}
	_, _, keys, err := r.read(text+"\nRETURNING "+strings.Join(qpk, ", "), nil, maxRows)
	if err != nil {
		return nil, 0, err
	}
	snap := &rollback.Snapshot{
		Version: rollback.FormatVersion, Engine: r.engine, Database: db, Schema: schema, Table: p.Table, Verb: "INSERT",
		PK: pk, TakenAt: time.Now(),
	}
	if len(keys) == 0 {
		return snap, 0, nil // 没插入任何行:照常提交,不留快照(见 RunWithRollbackSnapshot)
	}
	keyIdx := make([]int, len(pk))
	for i := range keyIdx {
		keyIdx[i] = i
	}
	cols, types, post, err := r.readRowsByKeys(pk, keyIdx, keys)
	if err != nil {
		return nil, 0, err
	}
	if len(post) != len(keys) {
		return nil, 0, apimsg.Errorf("插入了 %d 行,按主键读回 %d 行,对不上;已回滚,语句未生效", len(keys), len(post))
	}
	snap.Columns, snap.Types, snap.Post = cols, types, post
	return snap, int64(len(keys)), nil
}

// readRowsByKeys 按主键读整行(SELECT *),顺序与 keys 一致。keys 的每一行在 keyIdx 处是主键值。
func (r *rbRun) readRowsByKeys(pk []string, keyIdx []int, keys [][]rollback.Value) ([]string, []string, [][]rollback.Value, error) {
	keyOf := func(row []rollback.Value, idx []int) string {
		var b strings.Builder
		for _, ix := range idx {
			v := row[ix]
			b.WriteString(v.K + "\x00" + v.S + "\x00" + string(v.B) + "\x00" + v.T + "\x01")
		}
		return b.String()
	}
	var cols, types []string
	got := map[string][]rollback.Value{}
	for s := 0; s < len(keys); s += rbBatch {
		e := min(s+rbBatch, len(keys))
		w, args, err := r.pkWhere(pk, keyIdx, keys[s:e])
		if err != nil {
			return nil, nil, nil, err
		}
		c, ty, rows, err := r.read("SELECT * FROM "+r.target()+" WHERE "+w, args, 0)
		if err != nil {
			return nil, nil, nil, err
		}
		cols, types = c, ty
		idx, err := rbIndexOf(cols, pk)
		if err != nil {
			return nil, nil, nil, err
		}
		for _, row := range rows {
			got[keyOf(row, idx)] = row
		}
	}
	out := make([][]rollback.Value, 0, len(keys))
	for _, k := range keys {
		if row, ok := got[keyOf(k, keyIdx)]; ok {
			out = append(out, row)
		}
	}
	return cols, types, out, nil
}

// runInsertMySQL:MySQL 系的 INSERT 快照(#395)。没有 RETURNING,执行前先认出插入行的主键从哪来,认不出就不执行:
//   - 主键列都在 VALUES / SET 里且是字面量:直接取;
//   - 主键是单个自增列、没给值(或 NULL / DEFAULT):单行取 LAST_INSERT_ID();多行只在 innodb_autoinc_lock_mode
//     为 0 或 1 时(一条语句分到连续的自增值)按步长算。TiDB 的自增按批分配,多行不做。
//
// 算出主键后按主键读回整行,行数与影响行数核对。
func (r *rbRun) runInsertMySQL(stmt string, pk []string, maxRows int, db, schema string) (*rollback.Snapshot, int64, error) {
	p := r.plan
	cols, autoCol, err := r.mysqlColumns(schema)
	if err != nil {
		return nil, 0, err
	}
	insCols := p.InsertCols
	if len(insCols) == 0 {
		insCols = cols
	}
	if maxRows > 0 && len(p.InsertRows) > maxRows {
		return nil, 0, noSnapshot(apimsg.Errorf("受影响的行超过上限 %d 行", maxRows))
	}
	if err := r.insertTriggers(`SELECT COUNT(*) FROM information_schema.TRIGGERS
WHERE EVENT_OBJECT_SCHEMA = ? AND EVENT_OBJECT_TABLE = ? AND EVENT_MANIPULATION = 'INSERT'`, schema); err != nil {
		return nil, 0, err
	}
	// 主键列在每一行里是第几格;都是字面量就直接取
	pos := make([]int, len(pk))
	for i, k := range pk {
		pos[i] = -1
		for j, c := range insCols {
			if strings.EqualFold(c, k) {
				pos[i] = j
			}
		}
	}
	var keys [][]rollback.Value
	explicit := true
	for _, row := range p.InsertRows {
		if len(row) != len(insCols) {
			return nil, 0, noSnapshot(apimsg.Errorf("VALUES 的列数与列清单对不上"))
		}
		key := make([]rollback.Value, len(pk))
		for i, ix := range pos {
			lit, ok := "", false
			if ix >= 0 {
				lit, ok = mysqlLiteral(row[ix])
				// 自增列只认不带引号的正整数:0、00、'0'、0.0、-0 这些写法生不生成自增值取决于 sql_mode
				// (NO_AUTO_VALUE_ON_ZERO)与隐式转换,认不出
				if ok && strings.EqualFold(pk[i], autoCol) && !posIntLitRe.MatchString(strings.TrimSpace(row[ix])) {
					return nil, 0, noSnapshot(apimsg.Errorf("自增列写的不是正整数,是否生成自增值取决于 sql_mode,认不出插入行的主键"))
				}
			}
			if !ok {
				explicit = false
				break
			}
			key[i] = rollback.Value{K: "s", S: lit}
		}
		if !explicit {
			break
		}
		keys = append(keys, key)
	}
	auto := false
	if !explicit {
		// 只剩一种认得出的:主键就是那个自增列,每一行都没给值
		if len(pk) != 1 || !strings.EqualFold(pk[0], autoCol) {
			return nil, 0, noSnapshot(apimsg.Errorf("认不出插入行的主键:主键不全是写明的字面量,也不是没给值的自增列"))
		}
		for _, row := range p.InsertRows {
			if pos[0] >= 0 && !mysqlNoValue(row[pos[0]]) {
				return nil, 0, noSnapshot(apimsg.Errorf("认不出插入行的主键:有的行写了自增列的值,有的没写"))
			}
		}
		if len(p.InsertRows) > 1 {
			if engines.Resolve(r.engine).ID == engines.TiDB {
				return nil, 0, noSnapshot(apimsg.Errorf("TiDB 的自增值按批分配,多行插入认不出各行的主键"))
			}
			var mode int
			if err := r.tx.QueryRowContext(r.ctx, "SELECT @@innodb_autoinc_lock_mode").Scan(&mode); err != nil || mode > 1 {
				return nil, 0, noSnapshot(apimsg.Errorf("服务器的 innodb_autoinc_lock_mode 不保证一条语句分到连续的自增值,多行插入认不出各行的主键"))
			}
		}
		auto = true
	}
	if err := r.keysAbsent(pk, keys); err != nil {
		return nil, 0, err
	}
	res, err := r.tx.ExecContext(r.ctx, stmt)
	if err != nil {
		return nil, 0, err
	}
	affected, _ := res.RowsAffected()
	if affected != int64(len(p.InsertRows)) {
		return nil, 0, apimsg.Errorf("插入了 %d 行,语句里写了 %d 行,对不上;已回滚,语句未生效", affected, len(p.InsertRows))
	}
	if auto {
		first, err := res.LastInsertId()
		if err != nil {
			return nil, 0, err
		}
		// 这条语句没有生成自增值(实际写了主键):认定错了,不能拿别的值去删
		if first <= 0 {
			return nil, 0, apimsg.Errorf("这条语句没有生成自增值,认不出插入行的主键;已回滚,语句未生效")
		}
		step := int64(1)
		if len(p.InsertRows) > 1 {
			if err := r.tx.QueryRowContext(r.ctx, "SELECT @@auto_increment_increment").Scan(&step); err != nil {
				return nil, 0, err
			}
		}
		for i := range p.InsertRows {
			keys = append(keys, []rollback.Value{{K: "s", S: strconv.FormatInt(first+int64(i)*step, 10)}})
		}
	}
	snap := &rollback.Snapshot{
		Version: rollback.FormatVersion, Engine: r.engine, Database: db, Schema: schema, Table: p.Table, Verb: "INSERT",
		PK: pk, TakenAt: time.Now(),
	}
	if len(keys) == 0 {
		return snap, 0, nil
	}
	keyIdx := make([]int, len(pk))
	for i := range keyIdx {
		keyIdx[i] = i
	}
	rc, types, post, err := r.readRowsByKeys(pk, keyIdx, keys)
	if err != nil {
		return nil, 0, err
	}
	if len(post) != len(keys) {
		return nil, 0, apimsg.Errorf("插入了 %d 行,按主键读回 %d 行,对不上;已回滚,语句未生效", len(keys), len(post))
	}
	snap.Columns, snap.Types, snap.Post = rc, types, post
	return snap, affected, nil
}

// mysqlColumns:表的列(按定义顺序)与自增列(没有时为 "")。
func (r *rbRun) mysqlColumns(schema string) ([]string, string, error) {
	rows, err := r.tx.QueryContext(r.ctx, `SELECT COLUMN_NAME, EXTRA FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION`, schema, r.plan.Table)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	var cols []string
	auto := ""
	for rows.Next() {
		var name, extra string
		if err := rows.Scan(&name, &extra); err != nil {
			return nil, "", err
		}
		cols = append(cols, name)
		if strings.Contains(strings.ToLower(extra), "auto_increment") {
			auto = name
		}
	}
	return cols, auto, rows.Err()
}

var mysqlNumLitRe = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// mysqlLiteral:一格是不是字面量(数字,或单 / 双引号字符串),是的话返回它的值的文本。NULL、DEFAULT、表达式都不是。
// 字符串里不会有反斜杠(解析时已拒绝),引号按加倍转义还原。
func mysqlLiteral(cell string) (string, bool) {
	c := strings.TrimSpace(cell)
	if mysqlNumLitRe.MatchString(c) {
		return c, true
	}
	if len(c) >= 2 && (c[0] == '\'' || c[0] == '"') && c[len(c)-1] == c[0] {
		q := string(c[0])
		inner := c[1 : len(c)-1]
		if strings.Contains(strings.ReplaceAll(inner, q+q, ""), q) {
			return "", false
		}
		return strings.ReplaceAll(inner, q+q, q), true
	}
	return "", false
}

var posIntLitRe = regexp.MustCompile(`^[1-9][0-9]*$`)

// insertTriggers:表上有 INSERT 触发器时不做快照 —— 触发器可能改写主键,按写明的值去删会删到别的行。
func (r *rbRun) insertTriggers(query, schema string) error {
	var n int
	if err := r.tx.QueryRowContext(r.ctx, query, schema, r.plan.Table).Scan(&n); err != nil {
		return noSnapshot(apimsg.Errorf("查不出表上的触发器:%s", err.Error()))
	}
	if n > 0 {
		return noSnapshot(apimsg.Errorf("表上有 INSERT 触发器,可能改写主键,认不出插入行"))
	}
	return nil
}

// keysAbsent:主键取自语句里的字面量时,执行前这些主键必须都还不存在。存在就说明认定的不是这条语句会插入的行,
// 按它去删会删掉别人的数据。
func (r *rbRun) keysAbsent(pk []string, keys [][]rollback.Value) error {
	if len(keys) == 0 {
		return nil
	}
	idx := make([]int, len(pk))
	for i := range idx {
		idx[i] = i
	}
	_, _, got, err := r.readRowsByKeys(pk, idx, keys)
	if err != nil {
		return err
	}
	if len(got) > 0 {
		return noSnapshot(apimsg.Errorf("要插入的主键已经有 %d 行存在,认不出插入行", len(got)))
	}
	return nil
}

// mysqlNoValue:自增列的这一格等于没给值(NULL、DEFAULT)。0 不算:取决于 sql_mode。
func mysqlNoValue(cell string) bool {
	switch strings.ToUpper(strings.TrimSpace(cell)) {
	case "NULL", "DEFAULT":
		return true
	}
	return false
}

// runInsertOracle:Oracle 的 INSERT 快照(#397)。主键列都是写明的字面量就直接取;否则只做单行、单列主键:
// 原语句后面接 RETURNING <主键> INTO :1 取回。多行而主键不是字面量的、INSERT … SELECT 不做。
func (r *rbRun) runInsertOracle(stmt string, pk []string, maxRows int, schema string) (*rollback.Snapshot, int64, error) {
	p := r.plan
	insCols := p.InsertCols
	if len(insCols) == 0 {
		rows, err := r.tx.QueryContext(r.ctx, `SELECT column_name FROM all_tab_cols WHERE owner = :1 AND table_name = :2
AND hidden_column = 'NO' AND virtual_column = 'NO' ORDER BY column_id`, schema, p.Table)
		if err != nil {
			return nil, 0, err
		}
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				rows.Close()
				return nil, 0, err
			}
			insCols = append(insCols, c)
		}
		rows.Close()
	}
	if maxRows > 0 && len(p.InsertRows) > maxRows {
		return nil, 0, noSnapshot(apimsg.Errorf("受影响的行超过上限 %d 行", maxRows))
	}
	pos := make([]int, len(pk))
	for i, k := range pk {
		pos[i] = -1
		for j, c := range insCols {
			if strings.EqualFold(c, k) {
				pos[i] = j
			}
		}
	}
	var keys [][]rollback.Value
	explicit := true
	for _, row := range p.InsertRows {
		if len(row) != len(insCols) {
			return nil, 0, noSnapshot(apimsg.Errorf("VALUES 的列数与列清单对不上"))
		}
		key := make([]rollback.Value, len(pk))
		for i, ix := range pos {
			lit, ok := "", false
			if ix >= 0 {
				lit, ok = oracleLiteral(row[ix])
			}
			if !ok {
				explicit = false
				break
			}
			key[i] = rollback.Value{K: "s", S: lit}
		}
		if !explicit {
			break
		}
		keys = append(keys, key)
	}
	var affected int64
	if explicit {
		// 主键取自字面量:触发器可能改写它,执行前也确认这些主键还不存在
		if err := r.insertTriggers(`SELECT COUNT(*) FROM all_triggers WHERE table_owner = :1 AND table_name = :2
AND status = 'ENABLED' AND triggering_event LIKE '%INSERT%'`, schema); err != nil {
			return nil, 0, err
		}
		if err := r.keysAbsent(pk, keys); err != nil {
			return nil, 0, err
		}
		res, err := r.tx.ExecContext(r.ctx, stmt)
		if err != nil {
			return nil, 0, err
		}
		affected, _ = res.RowsAffected()
	} else {
		if len(p.InsertRows) != 1 || len(pk) != 1 {
			return nil, 0, noSnapshot(apimsg.Errorf("认不出插入行的主键:主键不全是写明的字面量,多行或复合主键时取不回"))
		}
		text := stmt
		if p.StmtEnd > 0 && p.StmtEnd <= len(stmt) {
			text = stmt[:p.StmtEnd]
		}
		var id string
		// go-ora 的输出参数要给缓冲区大小(主键按字符串取回,数字也够用)
		res, err := r.tx.ExecContext(r.ctx, text+" RETURNING "+r.q(pk[0])+" INTO :1", goora.Out{Dest: &id, Size: 4000})
		if err != nil {
			return nil, 0, err
		}
		affected, _ = res.RowsAffected()
		keys = [][]rollback.Value{{{K: "s", S: id}}}
	}
	if affected != int64(len(keys)) {
		return nil, 0, apimsg.Errorf("插入了 %d 行,语句里写了 %d 行,对不上;已回滚,语句未生效", affected, len(keys))
	}
	snap := &rollback.Snapshot{
		Version: rollback.FormatVersion, Engine: r.engine, Schema: schema, Table: p.Table, Verb: "INSERT",
		PK: pk, TakenAt: time.Now(),
	}
	keyIdx := make([]int, len(pk))
	for i := range keyIdx {
		keyIdx[i] = i
	}
	rc, types, post, err := r.readRowsByKeys(pk, keyIdx, keys)
	if err != nil {
		return nil, 0, err
	}
	if len(post) != len(keys) {
		return nil, 0, apimsg.Errorf("插入了 %d 行,按主键读回 %d 行,对不上;已回滚,语句未生效", len(keys), len(post))
	}
	snap.Columns, snap.Types, snap.Post = rc, types, post
	return snap, affected, nil
}

var oracleNumLitRe = regexp.MustCompile(`^-?[0-9]+(\.[0-9]+)?$`)

// oracleLiteral:一格是不是字面量(数字,或单引号字符串),是的话返回值的文本。q'…' 与表达式不算。
func oracleLiteral(cell string) (string, bool) {
	c := strings.TrimSpace(cell)
	if oracleNumLitRe.MatchString(c) {
		return c, true
	}
	if len(c) >= 2 && c[0] == '\'' && c[len(c)-1] == '\'' {
		inner := c[1 : len(c)-1]
		if strings.Contains(strings.ReplaceAll(inner, "''", ""), "'") {
			return "", false
		}
		return strings.ReplaceAll(inner, "''", "'"), true
	}
	return "", false
}

// sqlNullIfEmpty:空串按 NULL 绑定。
func sqlNullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// rollbackValueOfFor:按引擎把扫描出的值装进 rollback.Value。SQL Server 的 decimal / money 等由驱动交回 []byte 文本,
// uniqueidentifier 交回 16 字节(前三段是小端) —— 存成 GUID 文本,绑定回去时由服务器按列类型转换。
func rollbackValueOfFor(engine string, v any, dbType string) (rollback.Value, error) {
	if isMSSQL(engine) {
		if t := strings.ToUpper(dbType); v == nil && (t == "BINARY" || t == "VARBINARY") {
			return rollback.Value{K: "nb"}, nil
		}
		if b, ok := v.([]byte); ok {
			switch t := strings.ToUpper(dbType); {
			case t == "UNIQUEIDENTIFIER" && len(b) == 16:
				return rollback.Value{K: "s", S: fmt.Sprintf("%X-%X-%X-%X-%X",
					[]byte{b[3], b[2], b[1], b[0]}, []byte{b[5], b[4]}, []byte{b[7], b[6]}, b[8:10], b[10:])}, nil
			case t != "BINARY" && t != "VARBINARY" && t != "IMAGE" && t != "TIMESTAMP" && t != "ROWVERSION":
				return rollback.Value{K: "s", S: string(b)}, nil
			}
		}
		return rollback.Of(v)
	}
	return rollbackValueOf(v, dbType, engineFamily(engine) == familyMySQL)
}

// runInsertMSSQL:SQL Server 的 INSERT 快照(#399)。在 VALUES / SELECT 前面插 OUTPUT inserted.<主键>,取回插入了
// 哪几行(VALUES 与 SELECT 都行),再按主键读回整行。表上有启用的触发器时 SQL Server 不许不带 INTO 的 OUTPUT,不做。
func (r *rbRun) runInsertMSSQL(stmt string, pk []string, maxRows int, db, schema string) (*rollback.Snapshot, int64, error) {
	p := r.plan
	obj := r.q(schema) + "." + r.q(p.Table)
	var trig int
	if err := r.tx.QueryRowContext(r.ctx, "SELECT COUNT(*) FROM sys.triggers WHERE parent_id = OBJECT_ID(@p1) AND is_disabled = 0", obj).Scan(&trig); err != nil {
		return nil, 0, err
	}
	if trig > 0 {
		return nil, 0, noSnapshot(apimsg.Errorf("表上有启用的触发器,SQL Server 不许 OUTPUT 取回插入的行"))
	}
	if p.InsertBodyPos <= 0 || p.StmtEnd <= p.InsertBodyPos || p.StmtEnd > len(stmt) {
		return nil, 0, noSnapshot(apimsg.Errorf("认不出的 INSERT"))
	}
	outs := make([]string, len(pk))
	for i, c := range pk {
		outs[i] = "inserted." + r.q(c)
	}
	text := stmt[:p.InsertBodyPos] + "OUTPUT " + strings.Join(outs, ", ") + " " + stmt[p.InsertBodyPos:p.StmtEnd]
	_, _, keys, err := r.read(text, nil, maxRows)
	if err != nil {
		return nil, 0, err
	}
	snap := &rollback.Snapshot{
		Version: rollback.FormatVersion, Engine: r.engine, Database: db, Schema: schema, Table: p.Table, Verb: "INSERT",
		PK: pk, TakenAt: time.Now(),
	}
	if len(keys) == 0 {
		return snap, 0, nil
	}
	keyIdx := make([]int, len(pk))
	for i := range keyIdx {
		keyIdx[i] = i
	}
	rc, types, post, err := r.readRowsByKeys(pk, keyIdx, keys)
	if err != nil {
		return nil, 0, err
	}
	if len(post) != len(keys) {
		return nil, 0, apimsg.Errorf("插入了 %d 行,按主键读回 %d 行,对不上;已回滚,语句未生效", len(keys), len(post))
	}
	snap.Columns, snap.Types, snap.Post = rc, types, post
	return snap, int64(len(keys)), nil
}
