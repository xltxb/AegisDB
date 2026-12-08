package gateway

// 发布备份点:Cosmos DB 的网关复制(#337)。
//
// Cosmos DB 没有服务器端的复制。备份点里写
//
//	INSERT INTO 备份容器 SELECT * FROM 源容器 [别名] [WHERE …]
//
// 这一句不发给服务器,由网关来做:按条件读出源容器的文档(读到上限加一条就停,超过上限整段失败,这时还没建
// 容器),按源容器的分区键路径建备份容器,再逐条写入(去掉 _rid、_etag、_ts 这类系统字段);写的途中失败就删掉
// 备份容器,不留半份备份。备份容器只带分区键,吞吐量、索引策略、TTL 不复制。

import (
	"context"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/data/azcosmos"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// cosmosCopyRe:INSERT INTO 备份容器 SELECT * FROM 源容器 …(源容器之后原样是查询的其余部分:别名、WHERE)
var cosmosCopyRe = regexp.MustCompile(`(?is)^\s*insert\s+into\s+([A-Za-z0-9_\-]+)\s+select\s+\*\s+from\s+([A-Za-z0-9_\-]+)(\s+.*?)?\s*;?\s*$`)

type cosmosCopyPlan struct {
	dst, src string
	query    string // 读源容器的查询(网关约定:FROM 后面写容器名)
}

// cosmosCopyParse 解析备份句,并确认读的那一半是一条只读的查询。
func cosmosCopyParse(cmd string) (*cosmosCopyPlan, error) {
	m := cosmosCopyRe.FindStringSubmatch(cmd)
	if m == nil {
		return nil, apimsg.Errorf("Cosmos DB 的备份只收 INSERT INTO 备份容器 SELECT * FROM 源容器 [WHERE …](由网关读出再写入)")
	}
	p := &cosmosCopyPlan{dst: m[1], src: m[2], query: "SELECT * FROM " + m[2] + m[3]}
	if p.dst == p.src {
		return nil, apimsg.Errorf("备份不能写回源容器 %s", p.src)
	}
	c, err := cosmosParse(p.query)
	if err != nil {
		return nil, err
	}
	if c.Query == nil || c.Query.Container != p.src || StatementCapability("Azure Cosmos DB", p.query) != "select" {
		return nil, apimsg.Errorf("备份的条件只能是一条读的 WHERE")
	}
	return p, nil
}

// cosmosSystemProps:服务器生成的属性,写进新容器时由服务器重新生成。
var cosmosSystemProps = []string{"_rid", "_self", "_etag", "_attachments", "_ts"}

// cosmosPKOf 按分区键路径(/a、/a/b)从文档里取分区键的值;缺这个字段时按 null。
func cosmosPKOf(doc map[string]any, paths []string) azcosmos.PartitionKey {
	pk := azcosmos.NewPartitionKey()
	for _, p := range paths {
		var v any = doc
		for _, seg := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
			m, ok := v.(map[string]any)
			if !ok {
				v = nil
				break
			}
			v = m[seg]
		}
		switch x := v.(type) {
		case string:
			pk = pk.AppendString(x)
		case bool:
			pk = pk.AppendBool(x)
		case json.Number:
			f, _ := x.Float64()
			pk = pk.AppendNumber(f)
		default:
			pk = pk.AppendNull()
		}
	}
	return pk
}

// cosmosBackupCopy 按计划复制,返回复制的文档数。maxRows 是条数上限。
func cosmosBackupCopy(ctx context.Context, conn *model.Connection, cmd string, maxRows int) (int64, error) {
	p, err := cosmosCopyParse(cmd)
	if err != nil {
		return 0, err
	}
	r, err := sharedRunner(conn)
	if err != nil {
		return 0, err
	}
	cr, ok := r.(*cosmosRunner)
	if !ok {
		return 0, apimsg.Errorf("%s 的备份点暂不支持", conn.Engine)
	}
	paths, err := cr.partitionPaths(ctx, p.src)
	if err != nil {
		return 0, err
	}
	src, err := cr.container(p.src)
	if err != nil {
		return 0, err
	}

	// 1. 读:先全部读出来,超过上限就不建容器
	var docs [][]byte
	pager := src.NewQueryItemsPager(p.query, azcosmos.NewPartitionKey(), &azcosmos.QueryOptions{PageSizeHint: 1000})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return 0, cosmosErr(ctx, err)
		}
		docs = append(docs, page.Items...)
		if len(docs) > maxRows {
			return 0, apimsg.Errorf("要备份的文档超过上限 %d 条,未建备份容器;请缩小条件,或在备份点上调高 maxRows", maxRows)
		}
	}

	// 2. 建备份容器:同样的分区键
	def := azcosmos.PartitionKeyDefinition{Paths: paths}
	if len(paths) > 1 {
		def.Kind = azcosmos.PartitionKeyKindMultiHash
		def.Version = 2
	}
	db, err := cr.client.NewDatabase(cr.db)
	if err != nil {
		return 0, err
	}
	if _, err := db.CreateContainer(ctx, azcosmos.ContainerProperties{ID: p.dst, PartitionKeyDefinition: def}, nil); err != nil {
		return 0, cosmosErr(ctx, err)
	}
	dst, err := cr.container(p.dst)
	if err != nil {
		return 0, err
	}

	// 3. 写:途中失败就删掉备份容器
	fail := func(err error) (int64, error) {
		_, _ = dst.Delete(context.Background(), nil)
		return 0, apimsg.Errorf("写备份容器失败,已删掉不完整的备份容器 %s:%w", p.dst, err)
	}
	for _, raw := range docs {
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber() // 数字原样写回,不经 float64
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			return fail(err)
		}
		for _, k := range cosmosSystemProps {
			delete(doc, k)
		}
		body, err := json.Marshal(doc)
		if err != nil {
			return fail(err)
		}
		if _, err := dst.CreateItem(ctx, cosmosPKOf(doc, paths), body, nil); err != nil {
			return fail(cosmosErr(ctx, err))
		}
	}
	return int64(len(docs)), nil
}
