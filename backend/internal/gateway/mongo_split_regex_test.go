package gateway

import (
	"strings"
	"testing"
)

// 拆分认正则字面量(#426):正则里的 // 不是注释。拆分后的那一份要和原文是同一条命令,高危判定看得到 $where / $out,
// 动词认得出 dropDatabase。
func TestMongoSplit_RegexLiteralIsNotComment(t *testing.T) {
	for _, c := range []struct{ cmd, want string }{
		{"db.zz_w.find({a: /\\//, $where: \"sleep(1500) || this.k == 1\"}) /*\n/}) //*/", "$where"},
		{"db.c.aggregate([{$match:{k:/\\//}},{$out:\"victim\"}]) /*\n/}}]) //*/", "$out"},
	} {
		units := SplitForJudge("MongoDB", c.cmd)
		if len(units) != 1 {
			t.Fatalf("%q: 应拆成 1 条,实际 %q", c.cmd, units)
		}
		if !strings.Contains(units[0], c.want) {
			t.Errorf("%q: 拆分后丢了 %s: %q", c.cmd, c.want, units[0])
		}
		_, execs := SplitExec("MongoDB", c.cmd)
		if len(execs) != 1 || execs[0] != units[0] {
			t.Errorf("%q: 下发的与判定的不是同一份: %q / %q", c.cmd, execs, units)
		}
	}
	if h := MongoHighRisk(SplitForJudge("MongoDB", "db.zz_w.find({a: /\\//, $where: \"true\"}) /*\n/}) //*/")[0]); h == "" {
		t.Error("$where 应判为高危")
	}
	u := SplitForJudge("MongoDB", "db.runCommand({dropDatabase: 1, comment: /\\//})")
	if len(u) != 1 || !strings.Contains(u[0], "dropDatabase") || !strings.HasSuffix(u[0], "})") {
		t.Errorf("runCommand 不该被截断: %q", u)
	}
	// 注释照常去掉
	if u := SplitForJudge("MongoDB", "db.c.find({}) // 注释\ndb.d.find({}) /* x */"); len(u) != 2 || strings.Contains(strings.Join(u, ""), "注释") {
		t.Errorf("注释应去掉、两条命令: %q", u)
	}
}
