package gateway

// Elasticsearch 结果的打码补充(#263,ADR 0044),在按列名的那一步之后做,只会多打:
//
//   - 列名(带点号时任何一段,如 addr.phone)是敏感字段:整列打码;
//   - 值是对象或数组(嵌套字段)、里面有敏感字段名的键:那个单元格打码;
//   - field / value 形状的结果:字段名是敏感字段的那几行,value 打码;
//   - 请求体在聚合、脚本字段、运行时字段、fields / docvalue_fields 里引用了敏感字段:结果里的值可能就是它,
//     除 _index / _id / _score / aggregation / doc_count 以外的列整列打码。
//
// 按表限定的规则,表名对的是路径里的索引与 SQL 接口里 FROM 的名字,以及它们解析出来的实际索引与别名。

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var esWordRe = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// MaskResult 实现 resultMasker:就地打码,返回动过的列名。路径里的别名、通配解析成实际的索引名再对规则;
// 解析不了时按所有规则都生效处理(多打)。
func (r *esRunner) MaskResult(query string, cols []string, data [][]string, rules []SensitiveRule) []string {
	c, err := esParse(query)
	if err != nil || len(rules) == 0 {
		return nil
	}
	extra := map[string]bool{}
	targets := []string{}
	for name := range esReferencedNames(c) {
		targets = append(targets, name)
	}
	if len(targets) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		status, body, err := r.do(ctx, http.MethodGet, "/"+url.PathEscape(strings.Join(targets, ","))+"/_alias",
			map[string][]string{"ignore_unavailable": {"true"}, "allow_no_indices": {"true"}}, nil, "")
		var resolved map[string]any
		if err != nil || status >= 400 || json.Unmarshal(body, &resolved) != nil {
			for _, rl := range rules {
				extra[strings.ToLower(strings.TrimSpace(rl.Table))] = true
			}
		} else {
			for idx, v := range resolved {
				extra[strings.ToLower(idx)] = true
				if m, ok := v.(map[string]any); ok { // 索引上的别名也算:规则可能是按别名写的
					if al, ok := m["aliases"].(map[string]any); ok {
						for a := range al {
							extra[strings.ToLower(a)] = true
						}
					}
				}
			}
		}
	}
	return esMask(query, cols, data, rules, extra)
}

// esDerivingKeys:请求体里这些键之下引用的字段,值会出现在结果里、但不叫那个字段名。
var esDerivingKeys = map[string]bool{
	"aggs": true, "aggregations": true, "script_fields": true, "runtime_mappings": true, "fields": true,
	"docvalue_fields": true, "collapse": true, "sort": true,
}

func esMask(query string, cols []string, data [][]string, rules []SensitiveRule, extra map[string]bool) []string {
	if len(cols) == 0 || len(rules) == 0 {
		return nil
	}
	c, err := esParse(query)
	if err != nil {
		return nil
	}
	ix := newSensitiveIndex(rules)
	tables := esReferencedNames(c)
	for t := range extra {
		tables[t] = true
	}
	active := ix.active(tables)
	if active.empty() {
		return nil
	}
	sensitive := func(s string) bool {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.TrimSuffix(s, ".keyword")
		if active.whole[s] {
			return true
		}
		if i := strings.LastIndexByte(s, '.'); i >= 0 {
			return active.whole[s[i+1:]]
		}
		return false
	}
	touched := map[int]bool{}
	meta := func(col string) bool {
		switch col {
		case "_index", "_id", "_score", "aggregation", "doc_count", "search", "field", "count":
			return true
		}
		return false
	}
	whole := map[int]bool{} // 整列打过的列,按行时跳过
	maskCol := func(i int, style string) {
		for _, row := range data {
			if i < len(row) {
				row[i] = MaskValue(row[i], style)
			}
		}
		touched[i], whole[i] = true, true
	}

	// 请求体在聚合 / 脚本 / 运行时字段等处引用了敏感字段
	derived := ""
	for _, d := range c.Docs {
		esWalk(d, func(k string, v any) bool {
			if !esDerivingKeys[k] {
				return true
			}
			esWalk(map[string]any{"_": v}, func(_ string, x any) bool {
				if s, ok := x.(string); ok {
					// 字段名本身,或脚本里写到的字段(doc['phone']、params._source.phone)
					for _, w := range append([]string{s}, esWordRe.FindAllString(s, -1)...) {
						if sensitive(w) {
							derived = stricterStyle(derived, ix.styleFor(strings.TrimSuffix(w, ".keyword")))
						}
					}
				}
				return true
			})
			if m, ok := v.(map[string]any); ok { // script_fields / runtime_mappings 的键是新字段名
				for name := range m {
					if sensitive(name) {
						derived = stricterStyle(derived, ix.styleFor(name))
					}
				}
			}
			if s, ok := v.(string); ok && sensitive(s) {
				derived = stricterStyle(derived, ix.styleFor(s))
			}
			return true
		})
	}
	if derived != "" {
		for i, col := range cols {
			if !meta(col) {
				maskCol(i, derived)
			}
		}
		return redisMaskedNames(cols, touched)
	}

	// 列名(带点号时任一段)是敏感字段
	for i, col := range cols {
		if !meta(col) && sensitive(col) {
			maskCol(i, ix.styleFor(col[strings.LastIndexByte(col, '.')+1:]))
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
	plain := func(s string) bool { return active.whole[strings.ToLower(strings.TrimSpace(s))] }
	for _, row := range data {
		if field >= 0 && value >= 0 && field < len(row) && value < len(row) && sensitive(row[field]) && !whole[value] {
			row[value] = MaskValue(row[value], ix.styleFor(row[field]))
			touched[value] = true
		}
		for i := range row {
			if whole[i] || (i == value && field >= 0 && field < len(row) && sensitive(row[field])) {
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
			if name := mongoNestedSensitive(v, plain); name != "" {
				row[i] = MaskValue(row[i], ix.styleFor(name))
				touched[i] = true
			}
		}
	}
	return redisMaskedNames(cols, touched)
}
