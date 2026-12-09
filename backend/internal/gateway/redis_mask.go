package gateway

// Redis 结果的打码补充(#259,ADR 0043)。按列名的那一步认不出 Redis 的结果:字段名常在行里(HGETALL、
// HSCAN、CONFIG GET 的 field / value 两列),也常在命令里(HGET 键 phone、键名 user:1:phone)。这里按
// "宁可多打"补上:
//
//   - 命令的参数(或键名按 : 分开的某一段)是敏感字段:除序号、字段名列以外的列整列打码;
//   - field / value 形状的结果:字段名是敏感字段的那几行,value 打码;
//   - 值是 JSON 文档或数组、里面有叫敏感字段名的键:那个单元格打码。
//
// 按表限定的规则,表名对的是键名与它的前缀(user:1 → user、user:1)。

import (
	"encoding/json"
	"strings"
)

// redisReferencedNames:一条命令可能涉及的"表"(小写):每个参数,以及按 : 分开后的各个前缀。
func redisReferencedNames(c *redisCmd) map[string]bool {
	out := map[string]bool{}
	for _, a := range c.Args {
		a = strings.ToLower(a)
		out[a] = true
		parts := strings.Split(a, ":")
		for i := 1; i < len(parts); i++ {
			out[strings.Join(parts[:i], ":")] = true
		}
	}
	return out
}

// MaskResult 实现 resultMasker:就地打码,返回动过的列名。
func (r *redisRunner) MaskResult(query string, cols []string, data [][]string, rules []SensitiveRule) []string {
	return redisMask(query, cols, data, rules)
}

func redisMask(query string, cols []string, data [][]string, rules []SensitiveRule) []string {
	if len(cols) == 0 || len(rules) == 0 {
		return nil
	}
	c, err := redisParse(query)
	if err != nil {
		return nil
	}
	ix := newSensitiveIndex(rules)
	active := ix.active(redisReferencedNames(c))
	if active.empty() {
		return nil
	}
	sensitive := func(s string) bool { return active.whole[strings.ToLower(strings.TrimSpace(s))] }
	touched := map[int]bool{}
	maskCell := func(row []string, i int, style string) {
		if i < len(row) {
			row[i] = MaskValue(row[i], style)
			touched[i] = true
		}
	}
	keep := func(col string) bool { return col == "#" || col == "field" || col == "section" }

	// 命令里点名了敏感字段:整列打码
	style := ""
	for _, a := range c.Args {
		for _, part := range strings.Split(a, "->") { // SORT … GET user:*->phone:-> 后面是哈希字段
			for _, seg := range strings.Split(part, ":") {
				if sensitive(seg) {
					style = stricterStyle(style, ix.styleFor(seg))
				}
			}
		}
	}
	// 回复里没有字段名的读取:哈希的值、随机字段带值、SORT 的 GET、整个值序列化 —— 哪一列装着敏感字段说不准,
	// 规则生效时整列打码(#355)
	if redisLosesFieldNames(c) {
		for name := range active.whole {
			style = stricterStyle(style, ix.styleFor(name))
		}
	}
	if style != "" {
		for i, col := range cols {
			if keep(col) {
				continue
			}
			for _, row := range data {
				maskCell(row, i, style)
			}
		}
	}

	field, value := -1, -1
	for i, col := range cols {
		switch col {
		case "field":
			field = i
		case "value":
			value = i
		}
	}
	if style != "" {
		return redisMaskedNames(cols, touched) // 值所在的列已经整列打过了
	}
	for _, row := range data {
		// field / value:按行
		if field >= 0 && value >= 0 && field < len(row) && sensitive(row[field]) {
			row[value] = MaskValue(row[value], ix.styleFor(row[field]))
			touched[value] = true
		}
		// JSON 文档里的敏感字段:按单元格
		for i := range row {
			cell := strings.TrimSpace(row[i])
			if cell == "" || (cell[0] != '{' && cell[0] != '[') || keep(cols[i]) {
				continue
			}
			var v any
			if json.Unmarshal([]byte(cell), &v) != nil {
				continue
			}
			if name := mongoNestedSensitive(v, sensitive); name != "" {
				maskCell(row, i, ix.styleFor(name))
			}
		}
	}
	return redisMaskedNames(cols, touched)
}

// redisLosesFieldNames:回复里只有值、没有字段名的读取命令。
func redisLosesFieldNames(c *redisCmd) bool {
	switch c.Name {
	case "HVALS", "DUMP":
		return true
	case "HRANDFIELD":
		return c.hasArg("WITHVALUES")
	case "SORT", "SORT_RO":
		return c.hasArg("GET")
	}
	return false
}

func redisMaskedNames(cols []string, touched map[int]bool) []string {
	var names []string
	for i, col := range cols {
		if touched[i] {
			names = append(names, col)
		}
	}
	return names
}
