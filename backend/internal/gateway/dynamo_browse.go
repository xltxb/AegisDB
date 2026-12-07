package gateway

// DynamoDB 的库表浏览、元数据与打码补充(#269,ADR 0045)。
//
// 库表树:region → 表。"列"是表的主键属性(分区键、排序键),加上抽样的条目里出现过的属性(Scan 取 20 条,
// 按读取量计费,量很小)。表的定义是 DescribeTable 的回复,写成 JSON。

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

const ddbSampleItems = 20

// ddbTableNameRe:DynamoDB 的表名(3–255 个字母、数字、_ - .)。
var ddbTableNameRe = regexp.MustCompile(`^[A-Za-z0-9_.\-]{3,255}$`)

func dynamoRunnerFor(conn *model.Connection) (*dynamoRunner, error) {
	r, err := sharedRunner(conn)
	if err != nil {
		return nil, err
	}
	dr, ok := r.(*dynamoRunner)
	if !ok {
		return nil, errors.New("dynamodb: unexpected runner")
	}
	return dr, nil
}

// tables:全部表(ListTables 翻页)。
func (r *dynamoRunner) tables(ctx context.Context) ([]string, error) {
	var out []string
	body := map[string]any{"Limit": 100}
	for {
		o, err := r.call(ctx, "ListTables", body)
		if err != nil {
			return nil, err
		}
		arr, _ := esGet(o, "TableNames").([]any)
		for _, t := range arr {
			out = append(out, esCell(t))
		}
		last, ok := o.get("LastEvaluatedTableName")
		if !ok || last == nil || len(out) >= maxSchemaRows {
			break
		}
		body["ExclusiveStartTableName"] = last
	}
	sort.Strings(out)
	return out, nil
}

func dynamoSchema(conn *model.Connection) ([]SchemaGroup, error) {
	r, err := dynamoRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	ts, err := r.tables(ctx)
	if err != nil {
		return nil, err
	}
	return []SchemaGroup{{Database: r.region, Tables: ts}}, nil
}

type ddbAttr struct {
	name, typ string
	key       bool
	seen      int
}

// attrs:主键属性(类型取自 AttributeDefinitions)在前,然后是抽样条目里出现过的属性(按名字)。
func (r *dynamoRunner) attrs(ctx context.Context, table string) ([]*ddbAttr, int, error) {
	o, err := r.call(ctx, "DescribeTable", map[string]any{"TableName": table})
	if err != nil {
		return nil, 0, err
	}
	t, _ := esGet(o, "Table").(esObj)
	types := map[string]string{}
	defs, _ := esGet(t, "AttributeDefinitions").([]any)
	for _, d := range defs {
		do, _ := d.(esObj)
		types[esCell(esGet(do, "AttributeName"))] = esCell(esGet(do, "AttributeType"))
	}
	keys, err := r.keySchema(ctx, table, "")
	if err != nil {
		return nil, 0, err
	}
	at := map[string]*ddbAttr{}
	var out []*ddbAttr
	for _, k := range keys {
		a := &ddbAttr{name: k, typ: types[k], key: true}
		at[k] = a
		out = append(out, a)
	}
	so, err := r.call(ctx, "Scan", map[string]any{"TableName": table, "Limit": ddbSampleItems})
	if err != nil {
		return out, 0, nil // 抽样失败(没有 Scan 权限)时只给主键
	}
	items, _ := esGet(so, "Items").([]any)
	var extra []*ddbAttr
	for _, it := range items {
		io, _ := it.(esObj)
		for _, kv := range io {
			a := at[kv.K]
			if a == nil {
				a = &ddbAttr{name: kv.K}
				at[kv.K] = a
				extra = append(extra, a)
			}
			a.seen++
			if vo, ok := kv.V.(esObj); ok && len(vo) == 1 && a.typ == "" {
				a.typ = vo[0].K
			} else if ok && len(vo) == 1 && !strings.Contains("|"+a.typ+"|", "|"+vo[0].K+"|") && !a.key {
				a.typ += "|" + vo[0].K
			}
		}
	}
	sort.Slice(extra, func(i, j int) bool { return extra[i].name < extra[j].name })
	return append(out, extra...), len(items), nil
}

func dynamoColumns(conn *model.Connection, name string) ([]string, error) {
	if !ddbTableNameRe.MatchString(name) {
		return nil, ErrBadTableName
	}
	r, err := dynamoRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	as, _, err := r.attrs(ctx, name)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(as))
	for _, a := range as {
		out = append(out, a.name)
	}
	return out, nil
}

func realMetadataDynamo(conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	r, err := dynamoRunnerFor(conn)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()
	ts, err := r.tables(ctx)
	if err != nil {
		return nil, nil, err
	}
	tables, cols := []MetaTableRow{}, []MetaColumnRow{}
	for _, t := range ts {
		tables = append(tables, MetaTableRow{Database: r.region, Table: t, Kind: "table"})
		as, n, err := r.attrs(ctx, t)
		if err != nil {
			return nil, nil, err
		}
		for i, a := range as {
			cols = append(cols, MetaColumnRow{Database: r.region, Table: t, Ordinal: i + 1, Name: a.name, DataType: a.typ,
				Nullable: !a.key && a.seen < n, IsPK: a.key})
		}
		if len(cols) >= maxMetaRows {
			return tables, cols, ErrMetaTruncated
		}
	}
	return tables, cols, nil
}

// dynamoObjectSource:表的定义 —— DescribeTable 的回复,写成 JSON。
func dynamoObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" {
		return "", apimsg.Errorf("引擎 %q 暂不支持对象浏览", conn.Engine)
	}
	if !ddbTableNameRe.MatchString(name) {
		return "", apimsg.Errorf("非法的对象名")
	}
	r, err := dynamoRunnerFor(conn)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	o, err := r.call(ctx, "DescribeTable", map[string]any{"TableName": name})
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(esGet(o, "Table"), "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// MaskResult 实现 resultMasker(只会多打):列名是敏感字段时整列打码;map / list 属性里含敏感字段名的单元格打码;
// field / value 形状按行打码。按表限定的规则对的是命令涉及的表。
func (r *dynamoRunner) MaskResult(query string, cols []string, data [][]string, rules []SensitiveRule) []string {
	c, err := dynamoParse(query)
	if err != nil || len(cols) == 0 || len(rules) == 0 {
		return nil
	}
	tables := map[string]bool{}
	for _, t := range dynamoTables(c) {
		tables[strings.ToLower(t)] = true
	}
	ix := newSensitiveIndex(rules)
	active := ix.active(tables)
	if active.empty() {
		return nil
	}
	sensitive := func(s string) bool { return active.whole[strings.ToLower(strings.TrimSpace(s))] }
	touched, whole := map[int]bool{}, map[int]bool{}
	for i, col := range cols {
		if sensitive(col) {
			for _, row := range data {
				if i < len(row) {
					row[i] = MaskValue(row[i], ix.styleFor(col))
				}
			}
			touched[i], whole[i] = true, true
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
	for _, row := range data {
		rowField := field >= 0 && value >= 0 && field < len(row) && value < len(row) && sensitive(row[field])
		if rowField && !whole[value] {
			row[value] = MaskValue(row[value], ix.styleFor(row[field]))
			touched[value] = true
		}
		for i := range row {
			if whole[i] || (rowField && i == value) {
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
				row[i] = MaskValue(row[i], ix.styleFor(name))
				touched[i] = true
			}
		}
	}
	return redisMaskedNames(cols, touched)
}
