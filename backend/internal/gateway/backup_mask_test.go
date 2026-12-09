package gateway

import (
	"slices"
	"testing"
)

// 发布备份点的副本跟随源上的脱敏规则(#363)。
func TestBackupMaskFollow(t *testing.T) {
	rules := []SensitiveRule{
		{Table: "orders", Column: "phone", Style: MaskFull},
		{Table: "users", Column: "id_card"},
		{Table: "*", Column: "password"},
		{Table: "user", Column: "mobile"},
	}
	for _, c := range []struct {
		engine, stmt, target string
		cols                 []string
		ok                   bool
	}{
		{"MySQL", "CREATE TABLE orders_bak AS SELECT * FROM orders WHERE id < 10", "orders_bak", []string{"phone"}, true},
		{"MySQL", "/* 备份 */ CREATE TABLE IF NOT EXISTS `shop`.`Orders_Bak` LIKE shop.orders", "orders_bak", []string{"phone"}, true},
		{"PostgreSQL", `INSERT INTO public."ob" SELECT o.* FROM orders o JOIN users u ON u.id = o.uid`, "ob", []string{"phone", "id_card"}, true},
		{"SQL Server", "SELECT * INTO dbo.orders_20261209 FROM dbo.orders", "orders_20261209", []string{"phone"}, true},
		{"Hive", "INSERT OVERWRITE TABLE ob SELECT * FROM orders", "ob", []string{"phone"}, true},
		{"MySQL", "CREATE TABLE t_bak AS SELECT * FROM t", "t_bak", nil, true},
		{"MySQL", "UPDATE orders SET phone = NULL", "", nil, false},
		{"MySQL", "SELECT * FROM orders INTO OUTFILE '/tmp/x'", "", nil, false},
		{"MongoDB", `db.orders.aggregate([{$match: {a: 1}}, {$out: "orders_bak"}])`, "orders_bak", []string{"phone"}, true},
		{"Redis", "COPY user:1 bak1", "bak1", []string{"mobile"}, true},
		{"Elasticsearch", `POST /_reindex {"source": {"index": "orders"}, "dest": {"index": "orders-bak"}}`, "orders-bak", []string{"phone"}, true},
		{"Cassandra", "INSERT INTO ob SELECT * FROM orders", "ob", []string{"phone"}, true},
		{"Azure Cosmos DB", "INSERT INTO ob SELECT * FROM orders", "ob", []string{"phone"}, true},
		{"DynamoDB", `CreateBackup {"TableName": "orders", "BackupName": "b1"}`, "", nil, true},
	} {
		target, follow, ok := BackupMaskFollow(c.engine, c.stmt, rules)
		var cols []string
		for _, f := range follow {
			if f.Table != target {
				t.Errorf("%s:规则表名应换成目标 %s,实际 %s", c.stmt, target, f.Table)
			}
			cols = append(cols, f.Column)
		}
		if ok != c.ok || target != c.target || !slices.Equal(cols, c.cols) {
			t.Errorf("%s %s:应为 %q %v %v,实际 %q %v %v", c.engine, c.stmt, c.target, c.cols, c.ok, target, cols, ok)
		}
	}
	// 跟随的规则保留源的打码方式
	if _, f, _ := BackupMaskFollow("MySQL", "CREATE TABLE ob AS SELECT * FROM orders", rules); len(f) != 1 || f[0].Style != MaskFull {
		t.Errorf("应保留打码方式: %+v", f)
	}
	if got := BackupMaskSources("UPDATE orders SET phone = NULL", rules); !slices.Equal(got, []string{"orders"}) {
		t.Errorf("认不出目标时的提示表: %v", got)
	}
}
