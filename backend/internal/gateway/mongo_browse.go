package gateway

// MongoDB 的库表浏览与元数据(#257,ADR 0042):库 → 集合;"列"是抽样文档里出现过的顶层字段。
//
// 集合没有固定的结构,字段与类型只能抽样:取 mongoSampleDocs 份文档($sample),字段按首次出现排
// (_id 在最前),类型是抽样里见到的 BSON 类型(见到多种时用 | 连起来),不是每份都有的字段算可空。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

const mongoSampleDocs = 100

// mongoSystemDBs 是不入库表树与元数据的库。
var mongoSystemDBs = map[string]bool{"admin": true, "local": true, "config": true}

func mongoRunnerFor(conn *model.Connection) (*mongoRunner, error) {
	r, err := sharedRunner(conn)
	if err != nil {
		return nil, err
	}
	mr, ok := r.(*mongoRunner)
	if !ok {
		return nil, errors.New("mongodb: unexpected runner")
	}
	return mr, nil
}

// mongoDatabases:连接上填了库就只有它;没填时列出用户能看到的库(系统库除外)。
func (r *mongoRunner) databases(ctx context.Context) ([]string, error) {
	if r.db != "" {
		return []string{r.db}, nil
	}
	names, err := r.client.ListDatabaseNames(ctx, bson.D{}, options.ListDatabases().SetAuthorizedDatabases(true))
	if err != nil {
		return nil, err
	}
	out := []string{}
	for _, n := range names {
		if !mongoSystemDBs[n] {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

type mongoCollInfo struct {
	Name string `bson:"name"`
	Type string `bson:"type"`
}

func (r *mongoRunner) collections(ctx context.Context, db string) ([]mongoCollInfo, error) {
	cur, err := r.client.Database(db).ListCollections(ctx, bson.D{},
		options.ListCollections().SetNameOnly(true).SetAuthorizedCollections(true))
	if err != nil {
		return nil, err
	}
	var all []mongoCollInfo
	if err := cur.All(ctx, &all); err != nil {
		return nil, err
	}
	out := all[:0]
	for _, c := range all {
		if !strings.HasPrefix(c.Name, "system.") {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func mongoSchema(conn *model.Connection) ([]SchemaGroup, error) {
	r, err := mongoRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	dbs, err := r.databases(ctx)
	if err != nil {
		return nil, err
	}
	out := []SchemaGroup{}
	n := 0
	for _, d := range dbs {
		cs, err := r.collections(ctx, d)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(cs))
		for _, c := range cs {
			names = append(names, c.Name)
		}
		out = append(out, SchemaGroup{Database: d, Tables: names})
		if n += len(names) + 1; n >= maxSchemaRows {
			break
		}
	}
	return out, nil
}

type mongoField struct {
	name  string
	types []string
	seen  int
}

// sampleFields 抽样一个集合,给出字段(首次出现的顺序,_id 在最前)、各自的类型与出现次数。
func (r *mongoRunner) sampleFields(ctx context.Context, db, coll string) ([]*mongoField, int, error) {
	cur, err := r.client.Database(db).Collection(coll).Aggregate(ctx,
		bson.A{bson.D{{Key: "$sample", Value: bson.D{{Key: "size", Value: mongoSampleDocs}}}}})
	if err != nil {
		return nil, 0, err
	}
	defer cur.Close(context.Background())
	at := map[string]*mongoField{}
	var fields []*mongoField
	docs := 0
	for cur.Next(ctx) {
		docs++
		els, err := cur.Current.Elements()
		if err != nil {
			return nil, 0, err
		}
		for _, e := range els {
			k := e.Key()
			f := at[k]
			if f == nil {
				f = &mongoField{name: k}
				at[k] = f
				fields = append(fields, f)
			}
			f.seen++
			t := mongoTypeName(e.Value().Type)
			found := false
			for _, x := range f.types {
				found = found || x == t
			}
			if !found {
				f.types = append(f.types, t)
			}
		}
	}
	if err := cur.Err(); err != nil {
		return nil, 0, err
	}
	sort.SliceStable(fields, func(i, j int) bool { return fields[i].name == "_id" && fields[j].name != "_id" })
	return fields, docs, nil
}

func mongoTypeName(t bson.Type) string {
	switch t {
	case bson.TypeDouble:
		return "double"
	case bson.TypeString:
		return "string"
	case bson.TypeEmbeddedDocument:
		return "object"
	case bson.TypeArray:
		return "array"
	case bson.TypeBinary:
		return "binData"
	case bson.TypeObjectID:
		return "objectId"
	case bson.TypeBoolean:
		return "bool"
	case bson.TypeDateTime:
		return "date"
	case bson.TypeNull:
		return "null"
	case bson.TypeRegex:
		return "regex"
	case bson.TypeInt32:
		return "int"
	case bson.TypeTimestamp:
		return "timestamp"
	case bson.TypeInt64:
		return "long"
	case bson.TypeDecimal128:
		return "decimal"
	}
	return t.String()
}

// mongoCollRef:限定名是库;不带时用连接的库(没填是 test,与执行一致)。
func (r *mongoRunner) collRef(qual, coll string) string {
	switch {
	case qual != "":
		return qual
	case r.db != "":
		return r.db
	}
	return "test"
}

func mongoColumns(conn *model.Connection, qual, coll string) ([]string, error) {
	r, err := mongoRunnerFor(conn)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	fields, _, err := r.sampleFields(ctx, r.collRef(qual, coll), coll)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		out = append(out, f.name)
	}
	return out, nil
}

func realMetadataMongo(conn *model.Connection) ([]MetaTableRow, []MetaColumnRow, error) {
	r, err := mongoRunnerFor(conn)
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), metadataTimeout)
	defer cancel()
	dbs, err := r.databases(ctx)
	if err != nil {
		return nil, nil, err
	}
	tables, cols := []MetaTableRow{}, []MetaColumnRow{}
	for _, d := range dbs {
		cs, err := r.collections(ctx, d)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range cs {
			kind := "table"
			if c.Type == "view" {
				kind = "view"
			}
			tables = append(tables, MetaTableRow{Database: d, Table: c.Name, Kind: kind})
			fields, docs, err := r.sampleFields(ctx, d, c.Name)
			if err != nil {
				return nil, nil, err
			}
			for i, f := range fields {
				cols = append(cols, MetaColumnRow{Database: d, Table: c.Name, Ordinal: i + 1, Name: f.name,
					DataType: strings.Join(f.types, "|"), Nullable: f.seen < docs, IsPK: f.name == "_id"})
			}
			if len(cols) >= maxMetaRows {
				return tables, cols, ErrMetaTruncated
			}
		}
	}
	return tables, cols, nil
}

// mongoObjectSource:集合 / 视图的定义 —— listCollections 里的那份信息(选项、校验规则、视图的管道)
// 加上索引,写成 JSON。
func mongoObjectSource(conn *model.Connection, scope, typ, name string) (string, error) {
	if typ != "table" && typ != "view" {
		return "", apimsg.Errorf("引擎 %q 暂不支持对象浏览", conn.Engine)
	}
	r, err := mongoRunnerFor(conn)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	db := r.client.Database(r.collRef(scope, name))
	cur, err := db.ListCollections(ctx, bson.D{{Key: "name", Value: name}})
	if err != nil {
		return "", err
	}
	var infos []bson.D
	if err := cur.All(ctx, &infos); err != nil {
		return "", err
	}
	if len(infos) == 0 {
		return "", apimsg.Errorf("没有找到集合 %s", name)
	}
	info := mongoWithout(infos[0], "idIndex")
	if typ == "table" {
		ic, err := db.Collection(name).Indexes().List(ctx)
		if err == nil {
			var idx bson.A
			for ic.Next(ctx) {
				var d bson.D
				if bson.Unmarshal(ic.Current, &d) == nil {
					idx = append(idx, d)
				}
			}
			_ = ic.Close(ctx)
			info = append(info, bson.E{Key: "indexes", Value: idx})
		}
	}
	b, err := bson.MarshalExtJSON(info, false, false)
	if err != nil {
		return "", err
	}
	var pretty bytes.Buffer
	if json.Indent(&pretty, b, "", "  ") == nil {
		return pretty.String(), nil
	}
	return string(b), nil
}
