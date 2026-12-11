package gateway

// 发布流水线的备份点:非 SQL 引擎的备份命令(#327,PRD 非 SQL 引擎接入审批与发布)。
//
// 备份点的命令写在流水线模板里,运行时打到发布选中的那台实例,这条通道不经风险引擎。SQL 引擎靠动词
// 白名单(CREATE / INSERT / SELECT)把它限定成"复制数据";非 SQL 引擎没有这些动词,各引擎给一份自己的
// 白名单,只放行原生的复制写法。备份写到新的目标(集合 / 键 / 索引 / 表),执行前确认目标还不存在:
// 备份不能覆盖已有的数据(Mongo 的 $out 会整个替换目标集合,不像 CREATE TABLE 在表已存在时报错)。

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

// NonSQLBackupCheck 检查一条非 SQL 引擎的备份命令是否在白名单里,返回备份的目标名(执行前要确认它不存在)。
// 不在白名单里时返回说明原因的错误。
func NonSQLBackupCheck(engine, cmd string) (target string, err error) {
	switch engineFamily(engine) {
	case familyMongo:
		return mongoBackupCheck(cmd)
	case familyRedis:
		return redisBackupCheck(cmd)
	case familyES:
		return esBackupCheck(cmd)
	case familyDynamo:
		return dynamoBackupCheck(cmd)
	case familyCassandra:
		p, err := cqlCopyParse(cmd)
		if err != nil {
			return "", err
		}
		return p.dst, nil
	case familyCosmos:
		p, err := cosmosCopyParse(cmd)
		if err != nil {
			return "", err
		}
		return p.dst, nil
	}
	return "", apimsg.Errorf("%s 的备份点暂不支持", engine)
}

// NonSQLBackupByGateway:这个引擎的备份句由网关执行(读出再写入),不发给服务器。Cassandra、Cosmos DB 在服务器上
// 复制不了数据(#335)。
func NonSQLBackupByGateway(engine string) bool {
	f := engineFamily(engine)
	return f == familyCassandra || f == familyCosmos
}

// NonSQLBackupRun 由网关执行一条备份句,返回复制的行数;maxRows 是行数上限,超过时整段失败、不建目标。
func NonSQLBackupRun(ctx context.Context, conn *model.Connection, cmd string, maxRows int) (int64, error) {
	switch engineFamily(conn.Engine) {
	case familyCassandra:
		return cassandraBackupCopy(ctx, conn, cmd, maxRows)
	case familyCosmos:
		return cosmosBackupCopy(ctx, conn, cmd, maxRows)
	}
	return 0, apimsg.Errorf("%s 的备份点暂不支持", conn.Engine)
}

// NonSQLBackupClaim 在执行备份前先建出空的目标、占住名字(#442):MongoDB 建集合、ES 建索引。目标已存在时报错,
// 这一条不执行。"确认目标不存在"与执行之间若有人抢先建了同名目标,$out 会整个替换它、_reindex 会覆盖同 _id 的
// 文档;先占住就不会。占住之后 $out 原子地替换这个空集合、_reindex 往这个空索引里写。其余引擎不需要:
// Redis 的 COPY 不覆盖、Cassandra / Cosmos 由网关建目标(已存在即失败)、DynamoDB 的备份不覆盖。
func NonSQLBackupClaim(conn *model.Connection, target string) error {
	r, err := sharedRunner(conn)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	switch rr := r.(type) {
	case *mongoRunner:
		// MongoDB 7 起,用相同选项建已存在的集合直接返回成功;带一个与默认不同、但对备份无影响的选项
		// (关掉校验的空 validator),别人先用普通方式建了同名集合时才会因选项不一致报 NamespaceExists。
		err := rr.client.Database(rr.db).CreateCollection(ctx, target,
			options.CreateCollection().SetValidator(bson.D{}).SetValidationLevel("off"))
		var ce mongo.CommandError
		if errors.As(err, &ce) && ce.Code == 48 { // NamespaceExists
			return apimsg.Errorf("备份目标 %s 已经存在(检查之后被人建了),这一条没有执行", target)
		}
		return err
	case *esRunner:
		status, body, err := rr.do(ctx, "PUT", "/"+target, nil, nil, "")
		if err != nil {
			return err
		}
		if status == 400 && strings.Contains(string(body), "resource_already_exists_exception") {
			return apimsg.Errorf("备份目标 %s 已经存在(检查之后被人建了),这一条没有执行", target)
		}
		if status >= 300 {
			return apimsg.Errorf("占住备份目标 %s 失败:%s", target, clipText(string(body), 300))
		}
	}
	return nil
}

// NonSQLBackupTargetExists 报告备份目标在实例上是否已经存在。
func NonSQLBackupTargetExists(conn *model.Connection, target string) (bool, error) {
	r, err := sharedRunner(conn)
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	switch rr := r.(type) {
	case *mongoRunner:
		colls, err := rr.collections(ctx, rr.db)
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(colls, func(c mongoCollInfo) bool { return c.Name == target }), nil
	case *redisRunner:
		n, err := rr.client.Exists(ctx, target).Result()
		return n > 0, err
	case *cassandraRunner:
		ks, t, err := rr.backupQualified(target)
		if err != nil {
			return false, err
		}
		ts, err := rr.tables(ctx, ks)
		if err != nil {
			return false, err
		}
		return slices.ContainsFunc(ts, func(x cqlTable) bool { return x.name == t }), nil
	case *cosmosRunner:
		names, err := rr.containers(ctx)
		if err != nil {
			return false, err
		}
		return slices.Contains(names, target), nil
	case *dynamoRunner:
		// DynamoDB 的按需备份按 ARN 区分,同名的备份可以并存,建备份不会覆盖任何已有的数据
		return false, nil
	case *esRunner:
		status, body, err := rr.do(ctx, "HEAD", "/"+target, nil, nil, "")
		switch {
		case err != nil:
			return false, err
		case status == 404:
			return false, nil
		case status < 300:
			return true, nil // 索引或同名的别名
		}
		return false, apimsg.Errorf("确认索引 %s 是否存在时 Elasticsearch 回了 %d:%s", target, status, clipText(string(body), 200))
	}
	return false, apimsg.Errorf("%s 的备份点暂不支持", conn.Engine)
}

// mongoBackupCheck:`db.源集合.aggregate([{$match: …}, {$project: …}, {$out: "新集合"}])`。
// 只许 $match / $project,最后一步是 $out 到同库的另一个集合;不许 getSiblingDB 换库、$out 到别的库、
// 链式调用,也不许命中 Mongo 的高危规则($where / $function 等在服务器上执行代码)。
// $merge 会写进已有的集合,不放行。
func mongoBackupCheck(src string) (string, error) {
	c, err := mongoParse(src)
	if err != nil {
		return "", err
	}
	if c.Shell != "" || c.DB != "" || c.Coll == "" || len(c.Calls) != 1 || c.Calls[0].Name != "aggregate" {
		return "", apimsg.Errorf("MongoDB 的备份只收 db.集合.aggregate([… {$out: \"新集合\"}])")
	}
	if op := MongoHighRisk(src); op != "" {
		return "", apimsg.Errorf("备份命令不能用 %s", op)
	}
	args := c.Calls[0].Args
	if len(args) == 0 {
		return "", apimsg.Errorf("MongoDB 的备份只收 db.集合.aggregate([… {$out: \"新集合\"}])")
	}
	stages, ok := args[0].(bson.A)
	if !ok || len(stages) == 0 {
		return "", apimsg.Errorf("MongoDB 的备份只收 db.集合.aggregate([… {$out: \"新集合\"}])")
	}
	for i, st := range stages {
		d, ok := st.(bson.D)
		if !ok || len(d) != 1 {
			return "", apimsg.Errorf("备份管道的第 %d 步写法认不出", i+1)
		}
		key := d[0].Key
		if i < len(stages)-1 {
			if key != "$match" && key != "$project" {
				return "", apimsg.Errorf("备份管道只许 $match / $project,第 %d 步是 %s", i+1, key)
			}
			// $project 只许 0 / 1 取舍字段:计算、改名会让副本的列名与源对不上,跟到副本上的脱敏规则就漏了(#434)
			if key == "$project" && !mongoPlainProjection(d[0].Value) {
				return "", apimsg.Errorf("备份管道的 $project 只许用 0 / 1 选取字段,不许计算或改名")
			}
			continue
		}
		if key != "$out" {
			return "", apimsg.Errorf("备份管道的最后一步要是 $out,实际是 %s", key)
		}
		target, ok := d[0].Value.(string)
		if !ok || strings.TrimSpace(target) == "" {
			return "", apimsg.Errorf("$out 只能写同库的集合名")
		}
		if target == c.Coll {
			return "", apimsg.Errorf("备份不能写回源集合 %s", target)
		}
		if strings.HasPrefix(target, "system.") || strings.ContainsAny(target, "$\x00") {
			return "", apimsg.Errorf("备份目标 %s 不是普通集合名", target)
		}
		return target, nil
	}
	return "", apimsg.Errorf("MongoDB 的备份只收 db.集合.aggregate([… {$out: \"新集合\"}])")
}

// mongoPlainProjection:$project 的每一项都是 0 / 1 / true / false。
func mongoPlainProjection(v any) bool {
	d, ok := v.(bson.D)
	if !ok || len(d) == 0 {
		return false
	}
	for _, e := range d {
		switch x := e.Value.(type) {
		case bool:
		case int32:
			if x != 0 && x != 1 {
				return false
			}
		case int64:
			if x != 0 && x != 1 {
				return false
			}
		case float64:
			if x != 0 && x != 1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// redisBackupCheck:`COPY 源键 目标键`(Redis 6.2+),一行一个键。不许 REPLACE(会覆盖已有的键)、DB(复制到别的库);
// 目标不能是源键本身。
func redisBackupCheck(line string) (string, error) {
	c, err := redisParse(line)
	if err != nil {
		return "", err
	}
	if c.Name != "COPY" {
		return "", apimsg.Errorf("Redis 的备份只收 COPY 源键 目标键,实际是 %s", c.Name)
	}
	if len(c.Args) != 2 {
		return "", apimsg.Errorf("Redis 的备份只收 COPY 源键 目标键,不带 REPLACE / DB 选项")
	}
	if c.Args[0] == c.Args[1] {
		return "", apimsg.Errorf("备份不能写回源键 %s", c.Args[0])
	}
	return c.Args[1], nil
}

// esBackupIndexRe:单个具体的索引名(小写,不是通配、多个索引或 _ / - / + 起头的保留写法)。
var esBackupIndexRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,254}$`)

// esBackupCheck:`POST /_reindex {"source": {"index": "源索引", "query": …}, "dest": {"index": "新索引"}}`。
// 源是本集群的单个索引(可带 query 与 _source),目标是另一个新索引;不许 remote(从别的集群搬)、
// script、ingest pipeline(管道里可以跑脚本)、路径参数,也不许命中 ES 的高危规则。
func esBackupCheck(text string) (string, error) {
	c, err := esParse(text)
	if err != nil {
		return "", err
	}
	usage := apimsg.Errorf("Elasticsearch 的备份只收 POST /_reindex {\"source\": {\"index\": \"源索引\"}, \"dest\": {\"index\": \"新索引\"}}")
	if c.Method != "POST" || c.Path != "/_reindex" || c.NDJSON || len(c.Docs) != 1 {
		return "", usage
	}
	if len(c.Query) > 0 {
		return "", apimsg.Errorf("备份的 _reindex 不带路径参数")
	}
	if op := ElasticsearchHighRisk(text); op != "" && op != "_reindex" {
		return "", apimsg.Errorf("备份命令不能用 %s", op)
	}
	body, ok := c.Docs[0].(map[string]any)
	if !ok {
		return "", usage
	}
	for k := range body {
		if k != "source" && k != "dest" {
			return "", apimsg.Errorf("备份的 _reindex 只许 source 与 dest,不许 %s", k)
		}
	}
	src, _ := body["source"].(map[string]any)
	dst, _ := body["dest"].(map[string]any)
	if src == nil || dst == nil {
		return "", usage
	}
	for k := range src {
		if k != "index" && k != "query" && k != "_source" {
			return "", apimsg.Errorf("备份的 source 只许 index、query、_source,不许 %s", k)
		}
	}
	for k := range dst {
		if k != "index" {
			return "", apimsg.Errorf("备份的 dest 只许 index,不许 %s", k)
		}
	}
	from, _ := src["index"].(string)
	to, _ := dst["index"].(string)
	if !esBackupIndexRe.MatchString(from) || !esBackupIndexRe.MatchString(to) {
		return "", apimsg.Errorf("备份的源与目标各是一个具体的索引名(不是通配、多个索引或别的集群)")
	}
	if from == to {
		return "", apimsg.Errorf("备份不能写回源索引 %s", from)
	}
	return to, nil
}

// dynamoBackupCheck:`CreateBackup {"TableName": "表", "BackupName": "备份名"}` —— DynamoDB 原生的按需备份,
// 不读也不改表里的数据。只许这两个参数;备份名就是目标(同一段备份里不许重名)。
func dynamoBackupCheck(text string) (string, error) {
	c, err := dynamoParse(text)
	if err != nil {
		return "", err
	}
	if c.API != "CreateBackup" {
		return "", apimsg.Errorf("DynamoDB 的备份只收 CreateBackup {\"TableName\": \"表\", \"BackupName\": \"备份名\"}")
	}
	for k := range c.Body {
		if k != "TableName" && k != "BackupName" {
			return "", apimsg.Errorf("CreateBackup 只许 TableName 与 BackupName,不许 %s", k)
		}
	}
	table, _ := c.Body["TableName"].(string)
	name, _ := c.Body["BackupName"].(string)
	if strings.TrimSpace(table) == "" || strings.TrimSpace(name) == "" {
		return "", apimsg.Errorf("CreateBackup 要写明 TableName 与 BackupName")
	}
	return name, nil
}
