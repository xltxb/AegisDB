package bootstrap

import (
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"aegisdb/pkg/crypto"
)

// C2: a login for an unknown (or non-active) account must still pay the bcrypt
// cost, so response time doesn't reveal whether an active account exists. Before
// the fix the unknown-user path returned without any bcrypt work and was orders
// of magnitude faster than a wrong-password attempt on a real account.
func TestLogin_ConstantTimeForUnknownUser(t *testing.T) {
	app := newTestApp(t)
	// 整包为了提速用最低 bcrypt 强度(见 main_test.go);这个用例比的正是 bcrypt 开销,
	// 所以把真实账号的哈希换成生产强度,和未知账号那一路的假哈希(包初始化时按默认强度生成)对齐。
	crypto.HashCost = bcrypt.DefaultCost
	t.Cleanup(func() { crypto.HashCost = bcrypt.MinCost })
	u, err := app.repo.GetUserByEmail("linwei@aegisdb.io")
	if err != nil {
		t.Fatal(err)
	}
	h, _ := crypto.HashPassword("aegisdb123")
	if err := app.repo.UpdateUserPassword(u.ID, h); err != nil {
		t.Fatal(err)
	}

	// min-of-N reduces scheduling noise; bcrypt cost dominates and is stable.
	measure := func(email, pw string) time.Duration {
		best := time.Hour
		for i := 0; i < 5; i++ {
			start := time.Now()
			_, _, _, _ = app.svc.Login(email, pw, "", "127.0.0.1")
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}

	unknown := measure("nobody@aegisdb.io", "whatever")
	wrongPw := measure("linwei@aegisdb.io", "definitely-wrong-password")

	if unknown < wrongPw/2 {
		t.Errorf("unknown-user login (%v) is far faster than wrong-password (%v): timing oracle for account enumeration", unknown, wrongPw)
	}
}
