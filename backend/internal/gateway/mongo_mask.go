package gateway

// MongoDB 结果的打码补充(#257,ADR 0042)。按列名的那一步(sensitiveMaskTargets)只认得顶层字段;文档型结果
// 还有两条路能把敏感字段带出来,这里都按"宁可多打"处理:
//
//   - 命令里按字段路径引用了敏感字段("$phone"、"$addr.phone",聚合与投影表达式里的写法),或者引用了整份文档
//     ("$$ROOT" / "$$CURRENT"):结果的哪一列装着它说不准,整张结果打码。
//   - 某一列的值是文档或数组,里面有叫这个名字的键(或者 k / v 形式里叫这个名字的值):这一列打码。

import (
	"encoding/json"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// mongoMaskPlan 给出 MongoDB 结果里要额外打码的列与样式。不是 MongoDB 命令或没有生效的规则时为空。
func mongoMaskPlan(cmd string, cols []string, data [][]string, rules []SensitiveRule) map[int]string {
	if len(cols) == 0 || len(rules) == 0 {
		return nil
	}
	c, err := mongoParse(cmd)
	if err != nil {
		return nil
	}
	ix := newSensitiveIndex(rules)
	active := ix.active(mongoReferencedNames(cmd))
	if active.empty() {
		return nil
	}
	sensitive := func(name string) bool { return active.whole[strings.ToLower(strings.TrimSpace(name))] }
	out := map[int]string{}
	mark := func(i int, name string) { out[i] = stricterStyle(out[i], ix.styleFor(name)) }

	// distinct("addr.phone") 这类列名:任何一段是敏感字段
	for i, col := range cols {
		for _, seg := range strings.Split(col, ".") {
			if sensitive(seg) {
				mark(i, seg)
			}
		}
	}

	// 字段路径的引用
	whole, refs := false, []string{}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case string:
			switch {
			case strings.HasPrefix(x, "$$"):
				v := strings.ToUpper(strings.SplitN(x[2:], ".", 2)[0])
				if v == "ROOT" || v == "CURRENT" {
					whole = true
				}
			case strings.HasPrefix(x, "$") && len(x) > 1:
				for _, seg := range strings.Split(x[1:], ".") {
					if sensitive(seg) {
						refs = append(refs, seg)
					}
				}
			}
		case bson.D:
			for _, e := range x {
				// 按名字取字段、把文档拆成键值:取的是哪个字段看不出来,当成引用了整份文档(#355)
				switch e.Key {
				case "$getField", "$setField", "$unsetField", "$objectToArray":
					whole = true
				}
				walk(e.Value)
			}
		case bson.A:
			for _, e := range x {
				walk(e)
			}
		}
	}
	for _, call := range c.Calls {
		for _, a := range call.Args {
			walk(a)
		}
	}
	if whole {
		for name := range active.whole {
			refs = append(refs, name)
		}
	}
	if len(refs) > 0 {
		style := ""
		for _, r := range refs {
			style = stricterStyle(style, ix.styleFor(r))
		}
		for i := range cols {
			out[i] = stricterStyle(out[i], style)
		}
		return out
	}

	// 嵌套的文档 / 数组里的键
	for i := range cols {
		for _, row := range data {
			if i >= len(row) {
				continue
			}
			cell := strings.TrimSpace(row[i])
			if cell == "" || (cell[0] != '{' && cell[0] != '[') {
				continue
			}
			var v any
			if json.Unmarshal([]byte(cell), &v) != nil {
				continue
			}
			if name := mongoNestedSensitive(v, sensitive); name != "" {
				mark(i, name)
				break
			}
		}
	}
	return out
}

// mongoNestedSensitive:JSON 值里第一个叫敏感字段名的键(或字符串值,k / v 形式);没有返回 ""。
func mongoNestedSensitive(v any, sensitive func(string) bool) string {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			if sensitive(k) {
				return k
			}
			if n := mongoNestedSensitive(e, sensitive); n != "" {
				return n
			}
		}
	case []any:
		for _, e := range x {
			if n := mongoNestedSensitive(e, sensitive); n != "" {
				return n
			}
		}
	case string:
		if sensitive(x) {
			return x
		}
	}
	return ""
}
