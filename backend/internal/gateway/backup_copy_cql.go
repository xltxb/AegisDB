package gateway

// 发布备份点:Cassandra 的网关复制(#335)。
//
// CQL 没有 INSERT … SELECT,服务器上复制不了一张表。备份点里写
//
//	INSERT INTO 备份表 SELECT * FROM 源表 [WHERE …]
//
// 这一句不发给服务器,由网关来做:按条件读出源表的行(读到上限加一行就停,超过上限整段失败,这时还没建表),
// 按源表的列与主键建备份表,再一行行写进去;写的途中失败就删掉备份表,不留半份备份。
//
// 备份表只带列、类型、static 与主键;聚簇顺序、表选项、二级索引不复制(数据一样,只影响扫描顺序与性能)。

import (
	"context"
	"reflect"
	"regexp"
	"strings"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// cqlCopyRe:INSERT INTO [ks.]备份表 SELECT * FROM [ks.]源表 [WHERE …]
var cqlCopyRe = regexp.MustCompile(`(?is)^\s*insert\s+into\s+([a-z_][a-z0-9_]*(?:\.[a-z_][a-z0-9_]*)?)\s+select\s+\*\s+from\s+([a-z_][a-z0-9_]*(?:\.[a-z_][a-z0-9_]*)?)(?:\s+(where\s+.+?))?\s*;?\s*$`)

type cqlCopyPlan struct {
	dst, src string // 原样的名字([ks.]表,小写)
	where    string // "WHERE …" 或 ""
}

// cqlCopyParse 解析备份句,并确认条件部分只是一条读(没有藏别的语句)。
func cqlCopyParse(cmd string) (*cqlCopyPlan, error) {
	m := cqlCopyRe.FindStringSubmatch(cmd)
	if m == nil {
		return nil, apimsg.Errorf("Cassandra 的备份只收 INSERT INTO 备份表 SELECT * FROM 源表 [WHERE …](由网关读出再写入)")
	}
	p := &cqlCopyPlan{dst: strings.ToLower(m[1]), src: strings.ToLower(m[2]), where: strings.TrimSpace(m[3])}
	ksOf := func(n string) string {
		if i := strings.IndexByte(n, '.'); i >= 0 {
			return n[:i]
		}
		return ""
	}
	if ksOf(p.dst) != ksOf(p.src) {
		return nil, apimsg.Errorf("备份表要与源表在同一个 keyspace")
	}
	if p.dst == p.src {
		return nil, apimsg.Errorf("备份不能写回源表 %s", p.src)
	}
	sel := p.selectText()
	if units, _ := SplitExec("Cassandra", sel); len(units) != 1 || StatementCapability("Cassandra", sel) != "select" {
		return nil, apimsg.Errorf("备份的条件只能是一条读的 WHERE")
	}
	return p, nil
}

func (p *cqlCopyPlan) selectText() string {
	s := "SELECT * FROM " + p.src
	if p.where != "" {
		s += " " + p.where
	}
	return s
}

// cassandraBackupCopy 按计划复制,返回复制的行数。maxRows 是行数上限。
func cassandraBackupCopy(ctx context.Context, conn *model.Connection, cmd string, maxRows int) (int64, error) {
	p, err := cqlCopyParse(cmd)
	if err != nil {
		return 0, err
	}
	r, err := cassandraRunnerFor(conn)
	if err != nil {
		return 0, err
	}
	ks, src, err := r.backupQualified(p.src)
	if err != nil {
		return 0, err
	}
	_, dst, err := r.backupQualified(p.dst)
	if err != nil {
		return 0, err
	}
	cols, err := r.columns(ctx, ks, src)
	if err != nil {
		return 0, err
	}
	if len(cols) == 0 {
		return 0, apimsg.Errorf("没有找到表 %s.%s", ks, src)
	}
	s, err := r.session()
	if err != nil {
		return 0, err
	}

	// 1. 读:先全部读出来,超过上限就不建表
	q := "SELECT * FROM " + cqlQuoteIdent(ks) + "." + cqlQuoteIdent(src)
	if p.where != "" {
		q += " " + p.where
	}
	iter := s.Query(q).WithContext(ctx).PageSize(1000).Iter()
	rcols := iter.Columns()
	dests := make([]any, len(rcols))
	for i, c := range rcols {
		v, err := cqlZero(c.TypeInfo)
		if err != nil {
			_ = iter.Close()
			return 0, err
		}
		base := reflect.TypeOf(v)
		if base.Kind() != reflect.Pointer {
			base = reflect.PointerTo(base)
		}
		dests[i] = reflect.New(base).Interface() // **T:null 时留 nil
	}
	var rows [][]any
	for iter.Scan(dests...) {
		if len(rows) >= maxRows {
			_ = iter.Close()
			return 0, apimsg.Errorf("要备份的行超过上限 %d 行,未建备份表;请缩小条件,或在备份点上调高 maxRows", maxRows)
		}
		row := make([]any, len(dests))
		for i, d := range dests {
			pv := reflect.ValueOf(d).Elem() // *T
			if pv.IsNil() {
				row[i] = pv.Interface() // 类型化的 nil:写成 null
				continue
			}
			cp := reflect.New(pv.Type().Elem())
			cp.Elem().Set(pv.Elem())
			row[i] = cp.Interface()
		}
		rows = append(rows, row)
	}
	if err := iter.Close(); err != nil {
		return 0, cqlErr(ctx, err)
	}

	// 2. 建备份表:列、类型、static、主键
	var defs, pks, cks []string
	for _, c := range cols {
		d := cqlQuoteIdent(c.name) + " " + c.typ
		if c.kind == "static" {
			d += " STATIC"
		}
		defs = append(defs, d)
		switch c.kind {
		case "partition_key":
			pks = append(pks, cqlQuoteIdent(c.name))
		case "clustering":
			cks = append(cks, cqlQuoteIdent(c.name))
		}
	}
	key := "(" + strings.Join(pks, ", ") + ")"
	if len(cks) > 0 {
		key += ", " + strings.Join(cks, ", ")
	}
	ddl := "CREATE TABLE " + cqlQuoteIdent(ks) + "." + cqlQuoteIdent(dst) + " (" + strings.Join(defs, ", ") + ", PRIMARY KEY (" + key + "))"
	if err := s.Query(ddl).WithContext(ctx).Exec(); err != nil {
		return 0, cqlErr(ctx, err)
	}

	// 3. 写:途中失败就删掉备份表
	names := make([]string, len(rcols))
	marks := make([]string, len(rcols))
	for i, c := range rcols {
		names[i] = cqlQuoteIdent(c.Name)
		marks[i] = "?"
	}
	ins := "INSERT INTO " + cqlQuoteIdent(ks) + "." + cqlQuoteIdent(dst) + " (" + strings.Join(names, ", ") + `) VALUES (` + strings.Join(marks, ", ") + `)`
	for _, row := range rows {
		if err := s.Query(ins, row...).WithContext(ctx).Consistency(gocql.LocalQuorum).Exec(); err != nil {
			_ = s.Query("DROP TABLE IF EXISTS " + cqlQuoteIdent(ks) + "." + cqlQuoteIdent(dst)).WithContext(context.Background()).Exec()
			return 0, apimsg.Errorf("写备份表失败,已删掉不完整的备份表 %s:%w", dst, cqlErr(ctx, err))
		}
	}
	return int64(len(rows)), nil
}

// cqlQuoteIdent:按 CQL 规则给标识符加双引号(里面的 " 加倍)。
func cqlQuoteIdent(name string) string {
	return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
}
