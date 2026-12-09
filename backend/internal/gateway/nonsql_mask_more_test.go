package gateway

import (
	"strings"
	"testing"
)

// 结果脱敏覆盖更多写法(#355):MongoDB 按名字取字段、Redis 丢了字段名的回复、Cosmos 单引号属性名与 JOIN。
func TestNonSQLMask_MoreShapes(t *testing.T) {
	const phone = "13800138000"
	clean := func(data [][]string) bool {
		for _, row := range data {
			if strings.Contains(strings.Join(row, "|"), phone) {
				return false
			}
		}
		return true
	}

	mrules := []SensitiveRule{{Table: "users", Column: "phone", Style: MaskFull}}
	for _, cmd := range []string{
		`db.users.aggregate([{$project: {x: {$getField: "phone"}}}])`,
		`db.users.aggregate([{$project: {x: {$getField: {$concat: ["ph", "one"]}}}}])`,
		`db.users.find({}, {x: {$getField: "phone"}})`,
		`db.users.aggregate([{$project: {kv: {$objectToArray: "$$ROOT"}}}])`,
	} {
		data := [][]string{{phone, "1"}}
		plan := mongoMaskPlan(cmd, []string{"x", "_id"}, data, mrules)
		if _, ok := plan[0]; !ok {
			t.Errorf("%s:x 列应打码,计划 %v", cmd, plan)
		}
	}

	rrules := []SensitiveRule{{Table: "user", Column: "phone", Style: MaskFull}}
	for cmd, cols := range map[string][]string{
		`HVALS user:1`:                            {"#", "value"},
		`HRANDFIELD user:1 -2 WITHVALUES`:         {"#", "1", "2"},
		`SORT_RO ids BY nosort GET user:*->phone`: {"#", "value"},
		`DUMP user:1`:                             {"value"},
	} {
		data := [][]string{make([]string, len(cols))}
		for i := range cols {
			data[0][i] = phone
		}
		data[0][0] = "1"
		if len(cols) == 1 {
			data[0][0] = phone
		}
		redisMask(cmd, cols, data, rrules)
		if !clean(data) {
			t.Errorf("%s 没有打码: %q", cmd, data)
		}
	}

	crules := []SensitiveRule{{Table: "users", Column: "phone", Style: MaskFull}}
	for _, q := range []string{
		`SELECT c['phone'] AS p FROM users c`,
		`SELECT VALUE {'p': c['phone'], 'q': c.id} FROM users c`,
		`SELECT p FROM users c JOIN p IN c.phone`,
	} {
		data := [][]string{{phone}}
		(&cosmosRunner{}).MaskResult(q, []string{"p"}, data, crules)
		if !clean(data) {
			t.Errorf("%s 没有打码: %q", q, data)
		}
	}
}
