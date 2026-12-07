package gateway

// Elasticsearch 的库表浏览与元数据(#263,ADR 0044):集群 → 索引(与数据流);"列"是 mapping 里的字段,
// object 字段按点号展开(addr.city),multi-field(name.keyword)不单列。以点号开头的系统索引不列。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// esIndexNameRe:浏览接口收的索引名(或数据流、别名)。
var esIndexNameRe = regexp.MustCompile(`^[a-z0-9_+\-][^\\/*?"<>| ,#:]{0,254}$`)

func esRunnerFor(conn *model.Connection) (*esRunner, error) {
	r, err := sharedRunner(conn)
	if err != nil {
		return nil, err
	}
	er, ok := r.(*esRunner)
	if !ok {
		return nil, errors.New("elasticsearch: unexpected runner")
	}
	return er, nil
}

// getJSON 发一个 GET,回复按 JSON 解开(有序)。
func (r *esRunner) getJSON(ctx context.Context, path string, q map[string][]string) (any, error) {
	status, body, err := r.do(ctx, http.MethodGet, path, q, nil, "")
	if err != nil {
		return nil, err
	}
	if status >= 400 {
		return nil, errors.New(esErrorText(status, body))
	}
	return esDecodeOrdered(body)
}

// clusterName 是库表树里"库"的名字。
func (r *esRunner) clusterName(ctx context.Context) string {
	v, err := r.getJSON(ctx, "/", nil)
	if o, ok := v.(esObj); err == nil && ok {
		if n, ok := o.get("cluster_name"); ok {
			return esCell(n)
		}
	}
	return "elasticsearch"
}

type esIndexInfo struct {
	name, docs, kind string
}

// indices:打开的索引(不含点号开头的系统索引)与数据流,按名字排。
func (r *esRunner) indices(ctx context.Context) ([]esIndexInfo, error) {
	v, err := r.getJSON(ctx, "/_cat/indices", map[string][]string{"format": {"json"}, "h": {"index,docs.count"}, "s": {"index"}})
	if err != nil {
		return nil, err
	}
	var out []esIndexInfo
	arr, _ := v.([]any)
	for _, e := range arr {
		o, _ := e.(esObj)
		name := esCell(esGet(o, "index"))
		if strings.HasPrefix(name, ".") {
			continue
		}
		out = append(out, esIndexInfo{name: name, docs: esCell(esGet(o, "docs.count")), kind: "table"})
	}
	if ds, err := r.getJSON(ctx, "/_data_stream", nil); err == nil {
		if o, ok := ds.(esObj); ok {
			list, _ := o.get("data_streams")
			arr, _ := list.([]any)
			for _, e := range arr {
				so, _ := e.(esObj)
				name := esCell(esGet(so, "name"))
				if !strings.HasPrefix(name, ".") {
					out = append(out, esIndexInfo{name: name, kind: "view"})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out, nil
}

func esSchema(conn *model.Connection) ([]SchemaGroup, error) {
	r, err := esRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	idx, err := r.indices(ctx)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(idx))
	for _, i := range idx {
		names = append(names, i.name)
		if len(names) >= maxSchemaRows {
			break
		}
	}
	return []SchemaGroup{{Database: r.clusterName(ctx), Tables: names}}, nil
}

type esField struct{ name, typ string }

// fields:一个索引(或数据流、别名;多个后备索引时取并集)的字段。
func (r *esRunner) fields(ctx context.Context, name string) ([]esField, error) {
	v, err := r.getJSON(ctx, "/"+url.PathEscape(name)+"/_mapping", nil)
	if err != nil {
		return nil, err
	}
	o, _ := v.(esObj)
	var out []esField
	seen := map[string]bool{}
	var walk func(prefix string, props esObj)
	walk = func(prefix string, props esObj) {
		for _, kv := range props {
			f, _ := kv.V.(esObj)
			full := prefix + kv.K
			if sub, ok := f.get("properties"); ok {
				if so, ok := sub.(esObj); ok {
					walk(full+".", so)
					continue
				}
			}
			if !seen[full] {
				seen[full] = true
				t := esCell(esGet(f, "type"))
				if t == "null" {
					t = "object"
				}
				out = append(out, esField{full, t})
			}
		}
	}
	for _, kv := range o {
		io, _ := kv.V.(esObj)
		m, _ := io.get("mappings")
		mo, _ := m.(esObj)
		if p, ok := mo.get("properties"); ok {
			if po, ok := p.(esObj); ok {
				walk("", po)
			}
		}
	}
	return out, nil
}

func esColumns(conn *model.Connection, name string) ([]string, error) {
	if !esIndexNameRe.MatchString(name) {
		return nil, ErrBadTableName
	}
	r, err := esRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fs, err := r.fields(ctx, name)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(fs))
	for _, f := range fs {
		out = append(out, f.name)
	}
	return out, nil
}

func realMetadataES(conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	r, err := esRunnerFor(conn)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()
	db := r.clusterName(ctx)
	idx, err := r.indices(ctx)
	if err != nil {
		return nil, nil, err
	}
	tables, cols := []MetaTableRow{}, []MetaColumnRow{}
	for _, i := range idx {
		comment := ""
		if i.docs != "" && i.docs != "null" {
			comment = i.docs + " docs"
		}
		tables = append(tables, MetaTableRow{Database: db, Table: i.name, Kind: i.kind, Comment: comment})
		fs, err := r.fields(ctx, i.name)
		if err != nil {
			return nil, nil, err
		}
		for n, f := range fs {
			cols = append(cols, MetaColumnRow{Database: db, Table: i.name, Ordinal: n + 1, Name: f.name, DataType: f.typ,
				Nullable: true, IsPK: false})
		}
		if len(cols) >= maxMetaRows {
			return tables, cols, ErrMetaTruncated
		}
	}
	return tables, cols, nil
}

// esObjectSource:索引的定义 —— GET /索引 的 mappings、settings、aliases,写成 JSON。
func esObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" && typ != "view" {
		return "", apimsg.Errorf("引擎 %q 暂不支持对象浏览", conn.Engine)
	}
	if !esIndexNameRe.MatchString(name) {
		return "", apimsg.Errorf("非法的对象名")
	}
	r, err := esRunnerFor(conn)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	path := "/" + url.PathEscape(name)
	if typ == "view" {
		path = "/_data_stream/" + url.PathEscape(name)
	}
	v, err := r.getJSON(ctx, path, nil)
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b), nil
}
