package gateway

import (
	"encoding/json"
	"iter"
	"sort"
	"strconv"
)

// DocumentsResult 把文档型结果(MongoDB、Elasticsearch、DynamoDB、CosmosDB)展成行列(ADR 0027):
// 每个文档的顶层字段一列,列顺序按首次出现;嵌套的对象 / 数组整体编码成 JSON;某文档没有的字段留空。
//
// 不做"整份文档一列 JSON":敏感字段打码按列名,一列 JSON 会让顶层的 phone、id_card 整体绕过打码。
//
// order 是已知的列序(查询的投影:SELECT name, id_card / projection 里的字段),这些列排在最前;
// 其余字段按首次出现接在后面。打码把结果列按位置对到投影里的表达式上,列序和投影不一致时,
// 非敏感列会被连带打码(敏感列不会漏,只是多打) —— 有投影的 Runner 应该把它传进来。
func DocumentsResult(docs []map[string]any, order ...string) RunResult {
	var cols []string
	at := map[string]int{}
	for _, k := range order {
		if _, seen := at[k]; !seen {
			at[k] = len(cols)
			cols = append(cols, k)
		}
	}
	for _, d := range docs {
		for _, k := range orderedKeys(d) {
			if _, seen := at[k]; !seen {
				at[k] = len(cols)
				cols = append(cols, k)
			}
		}
	}
	rows := func(yield func([]string, error) bool) {
		for _, d := range docs {
			row := make([]string, len(cols))
			for k, v := range d {
				row[at[k]] = docCell(v)
			}
			if !yield(row, nil) {
				return
			}
		}
	}
	return RunResult{Columns: cols, Rows: iter.Seq2[[]string, error](rows)}
}

// orderedKeys:Go 的 map 没有顺序,文档字段的原始顺序已经丢了;按字典序给出,至少每次一样。
// 需要保住原序的 Runner(BSON 的 D、JSON 的流式解码)可以先把字段按原序排成列再调用。
func orderedKeys(d map[string]any) []string {
	keys := make([]string, 0, len(d))
	for k := range d {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func docCell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return cellString(x)
		}
		return string(b)
	}
	if b, err := json.Marshal(v); err == nil && len(b) > 0 && b[0] != '"' && b[0] != '{' && b[0] != '[' {
		return string(b) // 数字:1 而不是 1e+00
	}
	return cellString(v)
}
