package bootstrap

import (
	"database/sql"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"aegisdb/internal/testpg"
	"aegisdb/pkg/crypto"
)

// 夹具账号(建在模板库里,每个用例复制一份)与测试里新建的账号都用最低 bcrypt 强度:几乎每个用例都要登录,
// 默认强度下光是密码比对就让整包超过 go test 默认的 10 分钟(#272)。生产强度不变;
// 依赖 bcrypt 开销的用例(TestLogin_ConstantTimeForUnknownUser)自己临时调回默认强度。
func TestMain(m *testing.M) {
	crypto.HashCost = bcrypt.MinCost
	testpg.Main(m)
}

// pgExecDB runs setup statements directly on a target database (by name),
// bypassing the gateway.
func pgExecDB(t testing.TB, database string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("pgx", testpg.Server(t).DSN(database))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

// newTargetDB creates a fresh, empty database on the throwaway PostgreSQL
// instance (dropped when the test ends), optionally seeded with stmts, and
// returns its name.
func newTargetDB(t testing.TB, stmts ...string) string {
	t.Helper()
	name, _ := testpg.NewDB(t)
	if len(stmts) > 0 {
		pgExecDB(t, name, stmts...)
	}
	return name
}

// targetConnBody is the POST /api/v1/connections body for a PostgreSQL target
// living in the database `database` of the throwaway instance.
func targetConnBody(t testing.TB, name, env, database string) map[string]any {
	t.Helper()
	c := testpg.Server(t)
	return map[string]any{
		"name": name, "engine": "postgresql", "host": c.Host, "port": c.Port,
		"username": c.User, "password": c.Password, "database": database,
		"env": env, "policy": "audit-only", "defaultRole": "dba_l2",
	}
}

// newPGConn creates a fresh target database (seeded with stmts) and registers
// it through POST /api/v1/connections; it returns the connection id and the
// database name.
func (a *testApp) newPGConn(token, name, env string, stmts ...string) (int64, string) {
	a.t.Helper()
	db := newTargetDB(a.t, stmts...)
	return a.pgConnAt(token, env, name, db), db
}
