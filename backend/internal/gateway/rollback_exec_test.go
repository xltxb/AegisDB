package gateway

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"aegisdb/internal/model"
	"aegisdb/internal/rollback"
)

// 事务内备份执行器(#369):在真实 MySQL 系 / PG 上验证锁读、执行、核对、落盘失败不生效。

func rbConns(t *testing.T) map[string]*model.Connection {
	out := map[string]*model.Connection{}
	if os.Getenv("AEGISDB_TEST_MYSQL") != "" {
		c := tcMySQL(t)
		rawExec(t, c, "CREATE DATABASE IF NOT EXISTS rb_it")
		cc := *c
		cc.Database = "rb_it"
		out["MySQL"] = &cc
	}
	if os.Getenv("AEGISDB_TEST_MARIADB") != "" {
		c := testMariaDB(t)
		rawExec(t, c, "CREATE DATABASE IF NOT EXISTS rb_it")
		cc := *c
		cc.Database = "rb_it"
		out["MariaDB"] = &cc
	}
	if v := os.Getenv("AEGISDB_TEST_TIDB"); v != "" {
		parts := strings.SplitN(v, "/", 3)
		hp := strings.SplitN(parts[0], ":", 2)
		port, _ := strconv.Atoi(hp[1])
		c := &model.Connection{Name: "tidb-it", Engine: "TiDB", Host: hp[0], Port: port, Username: parts[1], Password: parts[2], Database: "test"}
		rawExec(t, c, "CREATE DATABASE IF NOT EXISTS rb_it")
		cc := *c
		cc.Database = "rb_it"
		out["TiDB"] = &cc
	}
	if os.Getenv("AEGISDB_TEST_PG") != "" {
		out["PostgreSQL"] = testPostgres(t)
	}
	if len(out) == 0 {
		t.Skip("没有设置 MySQL / PG 的集成环境变量,跳过")
	}
	return out
}

func rbQuery(t *testing.T, conn *model.Connection, q string) [][]string {
	t.Helper()
	drv, dsn, _ := engineDriver(conn)
	db, err := sql.Open(drv, strings.Replace(dsn, "sslmode=require", "sslmode=disable", 1))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(q)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var out [][]string
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		_ = rows.Scan(ptrs...)
		row := make([]string, len(cols))
		for i, v := range vals {
			if v.Valid {
				row[i] = v.String
			} else {
				row[i] = "NULL"
			}
		}
		out = append(out, row)
	}
	return out
}

func rbSetup(t *testing.T, name string, conn *model.Connection) (tbl, nopk string) {
	tbl, nopk = "rb_orders", "rb_nopk"
	blob, ts := "VARBINARY(16)", "DATETIME(3)"
	if name == "PostgreSQL" {
		blob, ts = "BYTEA", "TIMESTAMP(3)"
	}
	rawExec(t, conn,
		"DROP TABLE IF EXISTS "+tbl, "DROP TABLE IF EXISTS "+nopk,
		"CREATE TABLE "+tbl+" (id INT PRIMARY KEY, status VARCHAR(16), amt DECIMAL(10,2), note VARCHAR(32), bin "+blob+", ts "+ts+")",
		"INSERT INTO "+tbl+" VALUES (1, 'new', 10.50, NULL, NULL, '2026-12-09 10:00:00.123'), (2, 'new', 20.00, 'x''y', NULL, NULL), (3, 'paid', 30.00, '中文', NULL, NULL)",
		"CREATE TABLE "+nopk+" (a INT)", "INSERT INTO "+nopk+" VALUES (1)")
	return
}

func TestRunWithRollbackSnapshot(t *testing.T) {
	for name, conn := range rbConns(t) {
		t.Run(name, func(t *testing.T) {
			tbl, nopk := rbSetup(t, name, conn)
			ctx := context.Background()
			var persisted *rollback.Snapshot
			ok := func(s *rollback.Snapshot) error { persisted = s; return nil }

			// UPDATE:前像、后像、只改了 SET 的列
			res, snap, err := RunWithRollbackSnapshot(ctx, conn, "UPDATE "+tbl+" SET status = 'done', amt = amt + 1 WHERE status = 'new'", 100, 30*time.Second, ok)
			if err != nil {
				t.Fatal(err)
			}
			if res.Rows != 2 || snap != persisted || len(snap.Pre) != 2 || len(snap.Post) != 2 || strings.Join(snap.PK, ",") != "id" {
				t.Fatalf("UPDATE 快照不对: rows=%d %+v", res.Rows, snap)
			}
			if got := rbQuery(t, conn, "SELECT count(*) FROM "+tbl+" WHERE status = 'done'"); got[0][0] != "2" {
				t.Fatalf("UPDATE 应已提交: %v", got)
			}
			// 前像里的值能还原成参数(时间、NULL、十进制、带引号与中文的字符串)
			for _, row := range snap.Pre {
				for _, v := range row {
					if _, err := v.Go(); err != nil {
						t.Fatal(err)
					}
				}
			}

			// DELETE
			_, snap, err = RunWithRollbackSnapshot(ctx, conn, "DELETE FROM "+tbl+" WHERE id >= 2", 100, 30*time.Second, ok)
			if err != nil || len(snap.Pre) != 2 || snap.Post != nil {
				t.Fatalf("DELETE: %+v %v", snap, err)
			}
			if got := rbQuery(t, conn, "SELECT count(*) FROM "+tbl); got[0][0] != "1" {
				t.Fatalf("DELETE 应已提交: %v", got)
			}

			// 做不了快照:原语句没有执行
			var ns *NoSnapshotError
			rawExec(t, conn, "INSERT INTO "+tbl+" (id, status) VALUES (4, 'a'), (5, 'a'), (6, 'a')")
			for stmt, why := range map[string]string{
				"DELETE FROM " + tbl + " WHERE status = 'a'": "上限",
				"UPDATE " + nopk + " SET a = 2":              "主键",
				"UPDATE " + tbl + " SET id = 9 WHERE id = 4": "主键列",
				"DELETE FROM " + tbl + " WHERE ts < NOW()":   "易变",
			} {
				_, _, err := RunWithRollbackSnapshot(ctx, conn, stmt, 2, 30*time.Second, ok)
				if !errors.As(err, &ns) || !strings.Contains(ns.Reason, why) {
					t.Errorf("%s: 应做不了快照(%s),实际 %v", stmt, why, err)
				}
			}
			if got := rbQuery(t, conn, "SELECT count(*) FROM "+tbl+" WHERE status = 'a'"); got[0][0] != "3" {
				t.Errorf("做不了快照时原语句不应执行: %v", got)
			}
			if got := rbQuery(t, conn, "SELECT a FROM "+nopk); got[0][0] != "1" {
				t.Errorf("无主键表不应被改: %v", got)
			}

			// 落盘失败:语句不生效,按"做不了快照"交给调用方的策略(#403)
			_, _, err = RunWithRollbackSnapshot(ctx, conn, "DELETE FROM "+tbl+" WHERE id = 4", 100, 30*time.Second,
				func(*rollback.Snapshot) error { return errors.New("磁盘满") })
			if !errors.As(err, &ns) {
				t.Fatalf("落盘失败应算做不了快照: %v", err)
			}
			if got := rbQuery(t, conn, "SELECT count(*) FROM "+tbl+" WHERE id = 4"); got[0][0] != "1" {
				t.Errorf("落盘失败时语句不应生效: %v", got)
			}
		})
	}
}
