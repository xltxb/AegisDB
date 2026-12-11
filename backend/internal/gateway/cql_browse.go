package gateway

// Cassandra 的库表浏览、元数据与打码补充(#275,ADR 0046):keyspace → 表与物化视图(不含 system 开头的系统
// keyspace;连接上填了 keyspace 就只看它)。列按分区键、聚簇键(各按位置)、其余(按名字)排;分区键与聚簇键算主键。
// 表的定义是服务器的 DESCRIBE 给的建表语句。

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

func cassandraRunnerFor(conn *model.Connection) (*cassandraRunner, error) {
	r, err := sharedRunner(conn)
	if err != nil {
		return nil, err
	}
	cr, ok := r.(*cassandraRunner)
	if !ok {
		return nil, errors.New("cassandra: unexpected runner")
	}
	return cr, nil
}

// keyspaces:连接上填了就只有它;没填时是全部非系统 keyspace。
func (r *cassandraRunner) keyspaces(ctx context.Context) ([]string, error) {
	if r.keyspace != "" {
		return []string{strings.ToLower(r.keyspace)}, nil
	}
	s, err := r.session()
	if err != nil {
		return nil, err
	}
	iter := s.Query(`SELECT keyspace_name FROM system_schema.keyspaces`).WithContext(ctx).Consistency(gocql.LocalOne).Iter()
	var out []string
	var n string
	for iter.Scan(&n) {
		if !strings.HasPrefix(n, "system") {
			out = append(out, n)
		}
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

type cqlTable struct{ name, kind string }

func (r *cassandraRunner) tables(ctx context.Context, ks string) ([]cqlTable, error) {
	s, err := r.session()
	if err != nil {
		return nil, err
	}
	var out []cqlTable
	for _, src := range []struct{ q, kind, col string }{
		{`SELECT table_name FROM system_schema.tables WHERE keyspace_name = ?`, "table", "table_name"},
		{`SELECT view_name FROM system_schema.views WHERE keyspace_name = ?`, "view", "view_name"},
	} {
		iter := s.Query(src.q, ks).WithContext(ctx).Consistency(gocql.LocalOne).Iter()
		var n string
		for iter.Scan(&n) {
			out = append(out, cqlTable{n, src.kind})
		}
		if err := iter.Close(); err != nil {
			return nil, err
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

type cqlColumn struct {
	name, typ, kind string
	pos             int
}

// columns:分区键、聚簇键(各按位置)在前,其余按名字。
func (r *cassandraRunner) columns(ctx context.Context, ks, table string) ([]cqlColumn, error) {
	s, err := r.session()
	if err != nil {
		return nil, err
	}
	iter := s.Query(`SELECT column_name, type, kind, position FROM system_schema.columns WHERE keyspace_name = ? AND table_name = ?`,
		ks, table).WithContext(ctx).Consistency(gocql.LocalOne).Iter()
	var out []cqlColumn
	var c cqlColumn
	for iter.Scan(&c.name, &c.typ, &c.kind, &c.pos) {
		out = append(out, c)
	}
	if err := iter.Close(); err != nil {
		return nil, err
	}
	rank := map[string]int{"partition_key": 0, "clustering": 1, "static": 2, "regular": 3}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if rank[a.kind] != rank[b.kind] {
			return rank[a.kind] < rank[b.kind]
		}
		if a.kind == "partition_key" || a.kind == "clustering" {
			return a.pos < b.pos
		}
		return a.name < b.name
	})
	return out, nil
}

func cassandraSchema(conn *model.Connection) ([]SchemaGroup, error) {
	r, err := cassandraRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	kss, err := r.keyspaces(ctx)
	if err != nil {
		return nil, err
	}
	out := []SchemaGroup{}
	n := 0
	for _, ks := range kss {
		ts, err := r.tables(ctx, ks)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(ts))
		for _, t := range ts {
			names = append(names, t.name)
		}
		out = append(out, SchemaGroup{Database: ks, Tables: names})
		if n += len(names) + 1; n >= maxSchemaRows {
			break
		}
	}
	return out, nil
}

// cqlQualified:浏览接口传来的名字([keyspace.]表),不带 keyspace 时用连接的。
func (r *cassandraRunner) cqlQualified(name string) (string, string, error) {
	ks, t := "", name
	if i := strings.IndexByte(name, '.'); i >= 0 {
		ks, t = name[:i], name[i+1:]
	}
	if ks == "" {
		ks = strings.ToLower(r.keyspace)
	}
	if ks == "" || !cqlNameRe.MatchString(ks) || !cqlNameRe.MatchString(t) {
		return "", "", ErrBadTableName
	}
	return ks, t, nil
}

// cqlSystemKeyspaces:系统 keyspace,备份点不在这里读写(#430)。
var cqlSystemKeyspaces = map[string]bool{"system": true, "system_auth": true, "system_schema": true, "system_distributed": true,
	"system_traces": true, "system_views": true, "system_virtual_schema": true}

// backupQualified:备份点用的限定名。只能在连接的 keyspace 里(连接没填默认 keyspace 时,至少不能是系统 keyspace),
// 与 MongoDB 不许换库一致(#430)。
func (r *cassandraRunner) backupQualified(name string) (string, string, error) {
	ks, t, err := r.cqlQualified(name)
	if err != nil {
		return "", "", err
	}
	if cqlSystemKeyspaces[ks] {
		return "", "", apimsg.Errorf("备份不能读写系统 keyspace %s", ks)
	}
	if own := strings.ToLower(r.keyspace); own != "" && ks != own {
		return "", "", apimsg.Errorf("备份只能在连接的 keyspace %s 里,不能换到 %s", own, ks)
	}
	return ks, t, nil
}

func cassandraColumns(conn *model.Connection, name string) ([]string, error) {
	r, err := cassandraRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ks, t, err := r.cqlQualified(name)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cs, err := r.columns(ctx, ks, t)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.name)
	}
	return out, nil
}

func realMetadataCassandra(conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	r, err := cassandraRunnerFor(conn)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()
	kss, err := r.keyspaces(ctx)
	if err != nil {
		return nil, nil, err
	}
	tables, cols := []MetaTableRow{}, []MetaColumnRow{}
	for _, ks := range kss {
		ts, err := r.tables(ctx, ks)
		if err != nil {
			return nil, nil, err
		}
		for _, t := range ts {
			tables = append(tables, MetaTableRow{Database: ks, Table: t.name, Kind: t.kind})
			cs, err := r.columns(ctx, ks, t.name)
			if err != nil {
				return nil, nil, err
			}
			for i, c := range cs {
				pk := c.kind == "partition_key" || c.kind == "clustering"
				cols = append(cols, MetaColumnRow{Database: ks, Table: t.name, Ordinal: i + 1, Name: c.name, DataType: c.typ,
					Nullable: !pk, IsPK: pk})
			}
			if len(cols) >= maxMetaRows {
				return tables, cols, ErrMetaTruncated
			}
		}
	}
	return tables, cols, nil
}

// cassandraObjectSource:表 / 物化视图的建表语句(服务器的 DESCRIBE,Cassandra 4.0 起有)。
func cassandraObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" && typ != "view" {
		return "", apimsg.Errorf("引擎 %q 暂不支持对象浏览", conn.Engine)
	}
	r, err := cassandraRunnerFor(conn)
	if err != nil {
		return "", err
	}
	q := name
	if scope != "" {
		q = scope + "." + name
	}
	ks, t, err := r.cqlQualified(q)
	if err != nil {
		return "", apimsg.Errorf("非法的对象名")
	}
	s, err := r.session()
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	what := "TABLE"
	if typ == "view" {
		what = "MATERIALIZED VIEW"
	}
	iter := s.Query(`DESCRIBE ` + what + ` "` + ks + `"."` + t + `"`).WithContext(ctx).Iter()
	m := map[string]any{}
	var stmts []string
	for iter.MapScan(m) {
		if v, ok := m["create_statement"].(string); ok {
			stmts = append(stmts, v)
		}
		m = map[string]any{}
	}
	if err := iter.Close(); err != nil {
		return "", err
	}
	if len(stmts) == 0 {
		return "", apimsg.Errorf("没有找到表 %s.%s", ks, t)
	}
	return strings.Join(stmts, "\n\n"), nil
}

// MaskResult 实现 resultMasker(只会多打):列名是敏感字段时整列打码;集合、映射、UDT 里含敏感字段名的单元格打码。
// 按表限定的规则对的是语句里的表(带不带 keyspace 都算)。
func (r *cassandraRunner) MaskResult(query string, cols []string, data [][]string, rules []SensitiveRule) []string {
	st, err := cqlParse(query)
	if err != nil || len(cols) == 0 || len(rules) == 0 {
		return nil
	}
	tables := map[string]bool{}
	for _, s := range append([]*cqlStmt{st}, st.Inner...) {
		if s.Table != "" {
			tables[strings.ToLower(s.Table)] = true
			if s.Keyspace != "" {
				tables[strings.ToLower(s.Keyspace+"."+s.Table)] = true
			}
		}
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
	for _, row := range data {
		for i := range row {
			if whole[i] {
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
