package gateway

import (
	"context"
	"database/sql"
	"encoding/hex"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
	"aegisdb/internal/rollback"
)

// 按快照执行回滚(回滚单,#381)。整份快照在一个事务里:逐行插回 / 改回,冲突行跳过;任何错误整体回滚。

// RollbackRunResult 是一次回滚的结果。
type RollbackRunResult struct {
	Total   int      // 要回滚的行(UPDATE 里值没变的行不算)
	Done    int      // 回滚了的行
	Skipped []string // 跳过的行(主键),回滚前它已被人改过或插回
	Ms      int
}

// RollbackStatementsFor 生成一份快照在这台实例上实际要执行的回滚语句(已实时查过生成列),供执行前复判。
func RollbackStatementsFor(ctx context.Context, conn *model.Connection, snap *rollback.Snapshot) ([]RollbackStep, error) {
	db, release, err := rollbackDB(ctx, conn)
	if err != nil {
		return nil, err
	}
	defer release()
	opt, err := rollbackOptions(ctx, db, snap)
	if err != nil {
		return nil, err
	}
	return RollbackSteps(snap, opt)
}

func rollbackDB(ctx context.Context, conn *model.Connection) (*sql.DB, func(), error) {
	if !RollbackEngineSupported(conn.Engine) {
		return nil, nil, apimsg.Errorf("%s 暂不支持回滚快照", conn.Engine)
	}
	if db := sessionDB(ctx, conn); db != nil {
		return db, func() {}, nil
	}
	return openConn(conn)
}

type rbQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// rollbackOptions 实时查表上的生成列(不写、不改回)与 PG 的 GENERATED ALWAYS 标识列(插回要 OVERRIDING SYSTEM VALUE)。
func rollbackOptions(ctx context.Context, q rbQuerier, snap *rollback.Snapshot) (RollbackStepOptions, error) {
	opt := RollbackStepOptions{Skip: map[string]bool{}}
	mysql := engineFamily(snap.Engine) == familyMySQL
	var rows *sql.Rows
	var err error
	if isMSSQL(snap.Engine) {
		// 计算列、rowversion 不写不改;有标识列时插回要 SET IDENTITY_INSERT ON(#399)
		d := rbDialect{mssql: true}
		rows, err = q.QueryContext(ctx, `SELECT c.name, CASE WHEN c.is_computed = 1 OR t.name IN ('timestamp', 'rowversion') THEN 'g' ELSE 'i' END
FROM sys.columns c JOIN sys.types t ON t.user_type_id = c.user_type_id
WHERE c.object_id = OBJECT_ID(@p1) AND (c.is_computed = 1 OR t.name IN ('timestamp', 'rowversion') OR c.is_identity = 1)`,
			d.q(snap.Schema)+"."+d.q(snap.Table))
	} else if IsOracleEngine(snap.Engine) {
		// 虚拟列不写不改;GENERATED ALWAYS 的标识列插不回原值(#397)
		rows, err = q.QueryContext(ctx, `SELECT column_name, 'g' FROM all_tab_cols
WHERE owner = :1 AND table_name = :2 AND virtual_column = 'YES' AND hidden_column = 'NO'
UNION ALL SELECT column_name, 'i' FROM all_tab_identity_cols
WHERE owner = :3 AND table_name = :4 AND generation_type = 'ALWAYS'`, snap.Schema, snap.Table, snap.Schema, snap.Table)
	} else if mysql {
		rows, err = q.QueryContext(ctx, `SELECT COLUMN_NAME, 'g' FROM information_schema.COLUMNS
WHERE TABLE_SCHEMA = COALESCE(NULLIF(?, ''), DATABASE()) AND TABLE_NAME = ? AND UPPER(EXTRA) LIKE '%GENERATED%'`, snap.Schema, snap.Table)
	} else {
		d := rbDialect{}
		rel := d.q(snap.Table)
		if snap.Schema != "" {
			rel = d.q(snap.Schema) + "." + rel
		}
		rows, err = q.QueryContext(ctx, `SELECT attname, CASE WHEN attgenerated <> '' THEN 'g' ELSE 'i' END FROM pg_attribute
WHERE attrelid = $1::regclass AND attnum > 0 AND NOT attisdropped AND (attgenerated <> '' OR attidentity = 'a')`, rel)
	}
	if err != nil {
		return opt, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, kind string
		if err := rows.Scan(&name, &kind); err != nil {
			return opt, err
		}
		if kind == "g" {
			opt.Skip[strings.ToLower(name)] = true
		} else {
			opt.Overriding = true
		}
	}
	return opt, rows.Err()
}

// RunRollback 在一个事务里按快照回滚。
func RunRollback(ctx context.Context, conn *model.Connection, snap *rollback.Snapshot, timeout time.Duration) (RollbackRunResult, error) {
	res, err := RunRollbackMany(ctx, conn, []*rollback.Snapshot{snap}, timeout)
	if len(res) == 1 {
		return res[0], err
	}
	return RollbackRunResult{}, err
}

// RunRollbackMany 在**一个事务**里按给定顺序回滚多份快照(整单回滚,#389:调用方按执行的倒序传入)。
// 后一份看得到前一份在同一事务里的改动,所以先 UPDATE 再 DELETE 同一批行,倒序回滚后正好回到执行前。
// 任一份出错整体撤销;结果与快照一一对应。
// rules 是脱敏规则(分层打开了脱敏时由调用方给):结果里列出的跳过行主键、失败报错按它打码(#409)。
func RunRollbackMany(ctx context.Context, conn *model.Connection, snaps []*rollback.Snapshot, timeout time.Duration, rules ...SensitiveRule) ([]RollbackRunResult, error) {
	out := make([]RollbackRunResult, len(snaps))
	db, release, err := rollbackDB(ctx, conn)
	if err != nil {
		return out, err
	}
	defer release()
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	start := time.Now()
	c, err := db.Conn(ctx)
	if err != nil {
		return out, err
	}
	defer c.Close()
	tx, err := c.BeginTx(ctx, nil)
	if err != nil {
		return out, err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	for i, snap := range snaps {
		if err := runRollbackTx(ctx, tx, snap, &out[i], rules); err != nil {
			return out, err
		}
	}
	if err := tx.Commit(); err != nil {
		return out, apimsg.Errorf("提交失败,回滚没有生效:%w", err)
	}
	committed = true
	ms := int(time.Since(start).Milliseconds())
	for i := range out {
		out[i].Ms = ms
	}
	return out, nil
}

func runRollbackTx(ctx context.Context, tx *sql.Tx, snap *rollback.Snapshot, out *RollbackRunResult, rules []SensitiveRule) error {
	// MySQL 系:TIMESTAMP 按会话时区读写,切到做快照时的时区,用完切回(#417)
	if snap.TimeZone != "" && engineFamily(snap.Engine) == familyMySQL {
		var cur string
		if err := tx.QueryRowContext(ctx, "SELECT @@session.time_zone").Scan(&cur); err != nil {
			return err
		}
		if cur != snap.TimeZone {
			if _, err := tx.ExecContext(ctx, "SET time_zone = ?", snap.TimeZone); err != nil {
				return err
			}
			defer func() { _, _ = tx.ExecContext(context.WithoutCancel(ctx), "SET time_zone = ?", cur) }()
		}
	}
	opt, err := rollbackOptions(ctx, tx, snap)
	if err != nil {
		return err
	}
	steps, err := RollbackSteps(snap, opt)
	if err != nil {
		return err
	}
	pkIdx, err := rbIndexOf(snap.Columns, snap.PK)
	if err != nil {
		return err
	}
	masked := rbMaskedCols(snap, rules)
	keyText := func(row int) string { return rbKeyText(snap, pkIdx, row, masked) }
	out.Total = len(steps)
	// SQL Server:表上有标识列时,插回原值要 SET IDENTITY_INSERT ON,用完关掉(同一会话里一次只能开一张表)
	if isMSSQL(snap.Engine) && opt.Overriding && snap.Verb == "DELETE" && len(steps) > 0 {
		d := rbDialect{mssql: true}
		obj := d.q(snap.Schema) + "." + d.q(snap.Table)
		if _, err := tx.ExecContext(ctx, "SET IDENTITY_INSERT "+obj+" ON"); err != nil {
			return err
		}
		defer func() { _, _ = tx.ExecContext(ctx, "SET IDENTITY_INSERT "+obj+" OFF") }()
	}
	for _, st := range steps {
		if st.Check != "" {
			var n int
			if err := tx.QueryRowContext(ctx, st.Check, st.CheckArgs...).Scan(&n); err != nil {
				return err
			}
			if n > 0 {
				out.Skipped = append(out.Skipped, keyText(st.Row))
				continue
			}
		}
		res, err := tx.ExecContext(ctx, st.SQL, st.Args...)
		if err != nil {
			// 表上有生效的脱敏规则时,数据库报错里引号括起的片段(唯一键冲突会带出键值)一并抹掉
			if len(masked) > 0 {
				err = &maskedError{msg: errQuotedRe.ReplaceAllString(err.Error(), "'***'"), err: err}
			}
			return apimsg.Errorf("回滚第 %d 行(%s)失败,整份回滚已撤销:%w", st.Row+1, keyText(st.Row), err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			out.Skipped = append(out.Skipped, keyText(st.Row))
			continue
		}
		out.Done++
	}
	return nil
}

// rbKeyText:一行的主键,写成 列=值。
func rbKeyText(snap *rollback.Snapshot, pkIdx []int, row int, masked map[int]string) string {
	parts := make([]string, len(pkIdx))
	for i, ix := range pkIdx {
		rows := snap.Pre
		if snap.Verb == "INSERT" {
			rows = snap.Post
		}
		v := rows[row][ix]
		s := v.S
		switch v.K {
		case "n":
			s = "NULL"
		case "t":
			s = v.T
		case "b":
			s = "0x" + strings.ToUpper(hex.EncodeToString(v.B))
		case "x":
			s = "false"
			if v.X {
				s = "true"
			}
		}
		if style, ok := masked[ix]; ok && v.K != "n" {
			s = MaskValue(s, style)
		}
		parts[i] = snap.PK[i] + "=" + s
	}
	return strings.Join(parts, ",")
}
