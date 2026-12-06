package gateway

// SQL Server 的拆分与判定用例(#241):读、写、DDL、授权、无 WHERE、写文件、有副作用的函数、会话设置,
// 以及 T-SQL 自己的词法(GO、[名字]、嵌套注释、不带分号的语句)。

import (
	"reflect"
	"strings"
	"testing"

	"aegisdb/internal/model"
)

const msEngine = "SQL Server"

func TestMSSQL_Batches(t *testing.T) {
	cases := []struct {
		sql  string
		want []string
	}{
		{"SELECT 1\nGO\nSELECT 2", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 1\n  go 3  -- 三遍\nSELECT 2\nGO", []string{"SELECT 1", "SELECT 2"}},
		{"SELECT 'a\nGO\nb'", []string{"SELECT 'a\nGO\nb'"}},
		{"/*\nGO\n*/ SELECT 1", []string{"/*\nGO\n*/ SELECT 1"}},
		{"SELECT 1 GO", []string{"SELECT 1 GO"}},
		{"SELECT [a\nGO\n] FROM t", []string{"SELECT [a\nGO\n] FROM t"}},
		{"GO\n-- 只有注释\nGO", nil},
		{"SELECT 1;\nGOTO x", []string{"SELECT 1;\nGOTO x"}},
	}
	for _, c := range cases {
		if got := mssqlBatches(c.sql); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q: %q,应为 %q", c.sql, got, c.want)
		}
	}
}

func TestMSSQL_Statements(t *testing.T) {
	cases := []struct {
		sql  string
		want []string
	}{
		{"SET NOCOUNT ON DELETE FROM t", []string{"SET NOCOUNT ON", "DELETE FROM t"}},
		{"SELECT 1 SELECT 2;SELECT 3", []string{"SELECT 1", "SELECT 2", "SELECT 3"}},
		{"SELECT [x;] FROM t", []string{`SELECT "x;" FROM t`}},
		{"SELECT [a] FROM [dbo].[t]", []string{"SELECT a FROM dbo.t"}},
		{"SELECT [delete] FROM t", []string{`SELECT "delete" FROM t`}},
		{"SELECT 1 /* /* */ ; DELETE FROM t */", []string{"SELECT 1"}},
		{"SELECT 1 /* /* */ */ DELETE FROM t", []string{"SELECT 1", "DELETE FROM t"}},
		{"SELECT `; DELETE FROM t --`", []string{"SELECT", "DELETE FROM t"}},
		{"UPDATE t SET a = 1 WHERE id = 1", []string{"UPDATE t SET a = 1 WHERE id = 1"}},
		{"UPDATE t SET a = 1 SET b = 2", []string{"UPDATE t SET a = 1", "SET b = 2"}},
		{"MERGE t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET t.a = s.a WHEN NOT MATCHED THEN INSERT (a) VALUES (s.a) WHEN NOT MATCHED BY SOURCE THEN DELETE;",
			[]string{"MERGE t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET t.a = s.a WHEN NOT MATCHED THEN INSERT (a) VALUES (s.a) WHEN NOT MATCHED BY SOURCE THEN DELETE"}},
		{"SELECT CASE WHEN a = 1 THEN 'x' ELSE 'y' END FROM t", []string{"SELECT CASE WHEN a = 1 THEN 'x' ELSE 'y' END FROM t"}},
		{"IF @x = 1 BEGIN DELETE FROM t WHERE id = 1 END ELSE PRINT 'n'",
			[]string{"IF @x = 1", "BEGIN", "DELETE FROM t WHERE id = 1", "END", "ELSE", "PRINT 'n'"}},
		{"WITH c AS (SELECT 1 AS a) SELECT * FROM c", []string{"WITH c AS (SELECT 1 AS a) SELECT * FROM c"}},
		{"SELECT * FROM t WITH (NOLOCK) ORDER BY a OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY", []string{"SELECT * FROM t WITH (NOLOCK) ORDER BY a OFFSET 0 ROWS FETCH NEXT 5 ROWS ONLY"}},
		{"SELECT a FROM t UNION ALL SELECT b FROM u", []string{"SELECT a FROM t UNION ALL SELECT b FROM u"}},
		{"GRANT SELECT, INSERT ON t TO u DELETE FROM t", []string{"GRANT SELECT, INSERT ON t TO u", "DELETE FROM t"}},
		{"ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (a) REFERENCES p (id) ON DELETE CASCADE ON UPDATE SET NULL",
			[]string{"ALTER TABLE t ADD CONSTRAINT fk FOREIGN KEY (a) REFERENCES p (id) ON DELETE CASCADE ON UPDATE SET NULL"}},
		{"BULK INSERT t FROM 'C:\\x.csv'", []string{"BULK INSERT t FROM 'C:/x.csv'"}},
		{"DROP TABLE IF EXISTS t", []string{"DROP TABLE IF EXISTS t"}},
		{"CREATE PROCEDURE p AS BEGIN UPDATE t SET a = 1; SELECT 1; END", []string{"CREATE PROCEDURE p AS BEGIN UPDATE t SET a = 1; SELECT 1; END"}},
		{";WITH c AS (SELECT 1 a) SELECT a FROM c", []string{"WITH c AS (SELECT 1 a) SELECT a FROM c"}},
		// 读语句里不拆的写动词另判一次
		{"DECLARE c CURSOR FOR SELECT a FROM t FOR UPDATE OF a", []string{"DECLARE c CURSOR FOR SELECT a FROM t FOR UPDATE OF a", "UPDATE OF a"}},
		{"SELECT $5, [a$b]", []string{"SELECT _5, \"a$b\""}},
	}
	for _, c := range cases {
		if got := mssqlJudgeUnits(c.sql); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%q:\n  %q\n应为\n  %q", c.sql, got, c.want)
		}
	}
}

func TestMSSQL_Judgement(t *testing.T) {
	prod := NewRiskEngine(&fakeStore{caps: map[string]string{
		"select|prod": model.LevelAllow, "write|prod": model.LevelDeny,
		"ddl|prod": model.LevelDeny, "grant|prod": model.LevelDeny,
	}, strict: true})
	dev := NewRiskEngine(&fakeStore{strict: true})

	cases := []struct {
		sql, cap  string
		prod, dev string
	}{
		// 读
		{"SELECT TOP 10 * FROM dbo.orders", "select", "allow", "allow"},
		{"SELECT * FROM [dbo].[orders] WITH (NOLOCK)", "select", "allow", "allow"},
		{"SELECT name FROM sys.tables", "select", "allow", "allow"},
		{"WITH c AS (SELECT 1 AS a) SELECT * FROM c", "select", "allow", "allow"},
		{"EXEC sp_help 'dbo.orders'", "select", "allow", "allow"},
		{"EXEC sys.sp_helptext 'dbo.v'", "select", "allow", "allow"},
		{"DECLARE @n INT; SELECT @n = COUNT(*) FROM t; PRINT @n", "select", "allow", "allow"},
		{"IF EXISTS (SELECT 1 FROM t) SELECT 1 ELSE SELECT 2", "select", "allow", "allow"},
		{"USE sales", "select", "allow", "allow"},
		{"SELECT 1\nGO\nSELECT 2", "select", "allow", "allow"},
		// 有副作用的函数:读语句里调用,按写
		{"SELECT * FROM OPENQUERY(lnk, 'SELECT 1')", "select", "deny", "approve"},
		{"SELECT * FROM OPENROWSET(BULK 'C:\\boot.ini', SINGLE_CLOB) AS x", "write", "deny", "approve"}, // BULK 另判一次
		{"SELECT NEXT VALUE FOR dbo.seq", "select", "deny", "allow"},
		// 写
		{"INSERT INTO t (a) VALUES (1)", "write", "deny", "allow"},
		{"UPDATE t SET a = 1 WHERE id = 1", "write", "deny", "allow"},
		{"UPDATE TOP (10) t SET a = 1", "write", "deny", "approve"},
		{"DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"DELETE t", "write", "deny", "approve"},
		{"MERGE t USING s ON t.id = s.id WHEN MATCHED THEN UPDATE SET t.a = s.a;", "write", "deny", "allow"},
		{"EXEC dbo.p_touch", "write", "deny", "allow"},
		{"EXEC dbo.sp_help", "write", "deny", "allow"},
		{"BEGIN TRAN", "write", "deny", "allow"},
		{"KILL 53", "write", "deny", "allow"},
		{"EXEC('DELETE FROM t')", "write", "deny", "allow"},
		// 拆开之后才看得见的写
		{"SET NOCOUNT ON DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"SELECT [x;] DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"SELECT 1 /* /* */ */ DELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"SELECT 1\nGO\nDELETE FROM t WHERE id = 1", "write", "deny", "allow"},
		{"SELECT 1 AS [a] UPDATE t SET a = 1 WHERE id = 1", "write", "deny", "allow"},
		// 结构
		{"CREATE TABLE t (id INT PRIMARY KEY)", "ddl", "deny", "allow"},
		{"SELECT * INTO t_bak FROM t", "ddl", "deny", "allow"},
		{"DROP TABLE IF EXISTS t", "ddl", "deny", "allow"},
		{"TRUNCATE TABLE t", "ddl", "deny", "allow"},
		{"CREATE PROCEDURE p AS BEGIN DELETE FROM t; END", "ddl", "deny", "allow"},
		{"ALTER TABLE t DISABLE TRIGGER ALL", "ddl", "deny", "allow"},
		{"RESTORE DATABASE d FROM DISK = 'C:\\d.bak'", "ddl", "deny", "allow"},
		// 授权
		{"GRANT SELECT ON t TO u", "grant", "deny", "allow"},
		{"DENY DELETE ON t TO u", "grant", "deny", "allow"},
		{"REVOKE SELECT ON t FROM u", "grant", "deny", "allow"},
		{"ALTER ROLE db_owner ADD MEMBER u", "grant", "deny", "allow"},
		{"ALTER SERVER ROLE sysadmin ADD MEMBER l", "grant", "deny", "allow"},
		{"EXEC sp_addrolemember 'db_owner', 'u'", "grant", "deny", "allow"},
		{"EXECUTE AS LOGIN = 'sa'", "grant", "deny", "allow"},
		// 写出文件:哪个环境都不放
		{"BACKUP DATABASE d TO DISK = 'C:\\x.bak'", "write", "deny", "deny"},
		{"backup certificate c to file = 'c:\\c.cer'", "write", "deny", "deny"},
		// 高危:越出数据库,开发环境也要审批
		{"EXEC xp_cmdshell 'dir'", "write", "deny", "approve"},
		{"EXEC master..xp_cmdshell 'dir'", "write", "deny", "approve"},
		{"EXEC [master].[dbo].[xp_cmdshell] 'dir'", "write", "deny", "approve"},
		{"EXEC sp_executesql N'EXEC xp_cmdshell ''dir'''", "write", "deny", "approve"},
		{"BULK INSERT t FROM 'C:\\x.csv'", "write", "deny", "approve"},
		{"EXEC sp_configure 'xp_cmdshell', 1", "write", "deny", "approve"},
		{"RECONFIGURE", "write", "deny", "approve"},
		// 会话设置
		{"SET NOCOUNT ON", "write", "allow", "allow"},
		{"SET TRANSACTION ISOLATION LEVEL READ UNCOMMITTED", "write", "allow", "allow"},
		{"SET @x = 1", "write", "allow", "allow"},
	}
	for _, c := range cases {
		if got := StatementCapability(msEngine, c.sql); got != c.cap {
			t.Errorf("%s: 能力 %s,应为 %s", c.sql, got, c.cap)
		}
		if v := prod.EvaluateFor([]int64{1}, msEngine, "PROD", c.sql); v.Action != c.prod {
			t.Errorf("生产 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.prod)
		}
		if v := dev.EvaluateFor([]int64{1}, msEngine, "DEV", c.sql); v.Action != c.dev {
			t.Errorf("开发 %s: %s(%s),应为 %s", c.sql, v.Action, v.Rule, c.dev)
		}
	}
}

// 只读语句的认定(只读用户、导出)与判定同一套拆法。
func TestMSSQL_ReadOnlyStatements(t *testing.T) {
	for sql, want := range map[string]bool{
		"SELECT * FROM t":                         true,
		"SET NOCOUNT ON; SELECT * FROM t":         true,
		"DECLARE @n INT SELECT @n = 1 PRINT @n":   true,
		"SET NOCOUNT ON DELETE FROM t":            false,
		"SELECT [a;b] FROM t":                     true,
		"SELECT * INTO x FROM t":                  false,
		"SELECT * FROM OPENQUERY(l, 'select 1')":  false,
		"BEGIN TRAN SELECT 1":                     false,
		"SELECT 1 /* /* */ */ UPDATE t SET a = 1": false,
		"EXEC sp_who2":                            true,
		"EXEC dbo.sp_who2":                        false,
	} {
		if got := ReadOnlyStatements(msEngine, sql); got != want {
			t.Errorf("%s: %v,应为 %v", sql, got, want)
		}
	}
	if !strings.Contains(model.RenderRule(model.NewRuleRef(model.RuleTSQLHighRisk, "op", "XP_CMDSHELL")), "XP_CMDSHELL") {
		t.Error("高危规则的说法")
	}
}
