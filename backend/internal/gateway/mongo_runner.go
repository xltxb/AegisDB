package gateway

// MongoDB 的 Runner(#257,ADR 0042):把解析好的 mongosh 命令(mongo_parse.go)翻译成数据库命令,经
// mongo-driver v2 执行。
//
// 每条命令都翻译成一份数据库命令文档(find / aggregate / insert / update / delete / findAndModify /
// createIndexes …)再交给服务器,而不是调驱动的集合方法:
//   - 选项按方法列白名单,写进命令文档的固定位置。白名单之外的选项报错,不悄悄丢、也不原样拼进去 ——
//     拼进去的键可能盖掉网关自己放的过滤条件。
//   - 每条命令带一个网关生成的 comment。取消(ctx 结束)时按它在 $currentOp 里找到这条操作,killOp 停掉
//     (驱动只会断开连接,服务器上的操作照样跑完)。
//
// 只读执行没有数据库层面的手段(MongoDB 没有只读会话);网关只执行它解析过的命令,于是只读执行就是
// "只放行判定为读、且不跑服务器端 JavaScript 的命令"(mongoReadOnlyCmd)。

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/engines"
	"aegisdb/internal/model"
)

func init() { RegisterRunner(engines.MongoDB, newMongoRunner) }

type mongoRunner struct {
	client *mongo.Client
	db     string // 连接的默认库
}

// mongoNameRe:认证库、副本集名、库名的写法(不让它们夹带别的东西)。
var mongoNameRe = regexp.MustCompile(`^[A-Za-z0-9_\-.$]{1,120}$`)

// mongoHosts 把地址字段(可以是逗号分隔的副本集成员)展成 host:port 列表。
func mongoHosts(host string, port int) ([]string, error) {
	if port <= 0 {
		port = 27017
	}
	var out []string
	for _, h := range strings.Split(host, ",") {
		h = strings.TrimSpace(h)
		if h == "" {
			continue
		}
		hostPart, portPart, err := net.SplitHostPort(h)
		if err != nil { // 没写端口
			hostPart, portPart = strings.Trim(h, "[]"), strconv.Itoa(port)
		}
		if p, perr := strconv.Atoi(portPart); perr != nil || p <= 0 || p > 65535 || hostPart == "" || !ValidHost(hostPart) {
			return nil, apimsg.Errorf("MongoDB 地址写法不对:%s", h)
		}
		out = append(out, net.JoinHostPort(hostPart, portPart))
	}
	if len(out) == 0 {
		return nil, apimsg.Errorf("MongoDB 地址写法不对:%s", host)
	}
	return out, nil
}

// CheckMongoHost 检查地址字段(保存连接时与连接时)。
func CheckMongoHost(host string) error {
	_, err := mongoHosts(host, 27017)
	return err
}

// CheckMongoDatabase 检查库字段(可以不填)。
func CheckMongoDatabase(db string) error {
	if db != "" && !mongoNameRe.MatchString(db) {
		return apimsg.Errorf("MongoDB 库名写法不对:%s", db)
	}
	return nil
}

// CheckMongoOptions 检查引擎参数:认证库、副本集名的写法,tls 只能是 true / false。
func CheckMongoOptions(opts map[string]string) error {
	if s := strings.TrimSpace(opts["authSource"]); s != "" && !mongoNameRe.MatchString(s) {
		return apimsg.Errorf("MongoDB 认证库写法不对:%s", s)
	}
	if s := strings.TrimSpace(opts["replicaSet"]); s != "" && !mongoNameRe.MatchString(s) {
		return apimsg.Errorf("MongoDB 副本集名写法不对:%s", s)
	}
	if _, err := mongoTLS(opts["tls"]); err != nil {
		return err
	}
	return nil
}

func mongoTLS(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "false", "0", "no", "off":
		return false, nil
	case "true", "1", "yes", "on":
		return true, nil
	}
	return false, apimsg.Errorf("MongoDB 的 tls 只能填 true 或 false")
}

func newMongoRunner(conn *model.Connection) (Runner, error) {
	pw, _, err := ConnCredentials(conn)
	if err != nil {
		return nil, err
	}
	hosts, err := mongoHosts(conn.Host, conn.Port)
	if err != nil {
		return nil, err
	}
	db := strings.TrimSpace(conn.Database)
	if err := CheckMongoDatabase(db); err != nil {
		return nil, err
	}
	if err := CheckMongoOptions(conn.EngineOptions); err != nil {
		return nil, err
	}
	opts := options.Client().SetHosts(hosts).SetAppName("aegisdb").
		SetConnectTimeout(10 * time.Second).SetServerSelectionTimeout(10 * time.Second).SetMaxPoolSize(20)
	if conn.Username != "" {
		src := strings.TrimSpace(conn.EngineOptions["authSource"])
		if src == "" {
			src = "admin"
		}
		opts.SetAuth(options.Credential{Username: conn.Username, Password: pw, PasswordSet: true, AuthSource: src})
	}
	if useTLS, _ := mongoTLS(conn.EngineOptions["tls"]); useTLS {
		opts.SetTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	if rs := strings.TrimSpace(conn.EngineOptions["replicaSet"]); rs != "" {
		opts.SetReplicaSet(rs)
	} else if len(hosts) == 1 {
		opts.SetDirect(true) // 单个地址又没写副本集名:就连这一台(不去发现别的成员)
	}
	client, err := mongo.Connect(opts)
	if err != nil {
		return nil, err
	}
	return &mongoRunner{client: client, db: db}, nil
}

func (r *mongoRunner) Caps() RunnerCaps { return RunnerCaps{ReadOnly: true} }

func (r *mongoRunner) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.client.Disconnect(ctx)
}

func (r *mongoRunner) Ping(ctx context.Context) error {
	err := r.client.Ping(ctx, readpref.PrimaryPreferred())
	if err != nil && mongoAuthErr(err) {
		return fmt.Errorf("%w: %v", ErrRunnerAuth, err)
	}
	return err
}

func mongoAuthErr(err error) bool {
	var ce mongo.CommandError
	if errors.As(err, &ce) && (ce.Code == 18 || ce.Code == 13) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "AuthenticationFailed") || strings.Contains(s, "auth error") || strings.Contains(s, "Authentication failed")
}

// mongoCtl 是一次执行的上下文:目标库、取消用的标记、读取上限。
type mongoCtl struct {
	r      *mongoRunner
	db     *mongo.Database
	tag    string
	maxRow int
}

func (r *mongoRunner) Run(ctx context.Context, cmd string, opts RunOptions) (RunResult, error) {
	c, err := mongoParse(cmd)
	if err != nil {
		return RunResult{}, err
	}
	if opts.ReadOnly && !mongoReadOnlyCmd(c) {
		return RunResult{}, apimsg.Errorf("只读执行只能运行读命令(而且不能带 $where、$function、$accumulator)")
	}
	name := c.DB
	if name == "" {
		name = r.db
	}
	if name == "" {
		name = "test" // 与 mongosh 一样
	}
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	x := &mongoCtl{r: r, db: r.client.Database(name), tag: "aegisdb:" + hex.EncodeToString(b), maxRow: opts.MaxRows}
	res, err := x.run(ctx, c)
	if err != nil && ctx.Err() != nil {
		go r.killTagged(x.tag) // 驱动只是断开连接;服务器上的操作按标记停掉
	}
	return res, err
}

// killTagged 找出带这个标记的操作(只看自己的操作,不需要额外权限),逐个 killOp。尽力而为。
func (r *mongoRunner) killTagged(tag string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	admin := r.client.Database("admin")
	for range 3 {
		cur, err := admin.Aggregate(ctx, bson.A{
			bson.D{{Key: "$currentOp", Value: bson.D{{Key: "idleConnections", Value: false}}}},
			bson.D{{Key: "$match", Value: bson.D{{Key: "$or", Value: bson.A{
				bson.D{{Key: "command.comment", Value: tag}},
				bson.D{{Key: "cursor.originatingCommand.comment", Value: tag}},
			}}}}},
		})
		if err != nil {
			return
		}
		var ops []bson.M
		_ = cur.All(ctx, &ops)
		if len(ops) == 0 {
			return
		}
		for _, op := range ops {
			_ = admin.RunCommand(ctx, bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: op["opid"]}}).Err()
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// ---------------------------------------------------------------- 翻译

func mongoUnsupported(what string) error {
	return apimsg.Errorf("网关不支持 MongoDB 的 %s", what)
}

func mongoBadArg(method, what string) error {
	return apimsg.Errorf("%s 的参数不对:%s", method, what)
}

// mongoOpts 把选项文档按白名单分到 top(命令顶层)与 stmt(语句里)。名字不在两边的报错。
func mongoOpts(method string, d bson.D, top, stmt []string) (bson.D, bson.D, error) {
	in := func(list []string, k string) bool {
		for _, x := range list {
			if x == k {
				return true
			}
		}
		return false
	}
	var t, s bson.D
	for _, e := range d {
		switch {
		case e.Key == "comment":
			// 网关的 comment 是取消用的标记,用户的 comment 不下发
		case in(stmt, e.Key):
			s = append(s, e)
		case in(top, e.Key):
			t = append(t, e)
		default:
			return nil, nil, apimsg.Errorf("%s 不认识选项 %s", method, e.Key)
		}
	}
	return t, s, nil
}

func (x *mongoCtl) run(ctx context.Context, c *mongoCmd) (RunResult, error) {
	switch c.Shell {
	case "show":
		return x.show(ctx, strings.ToLower(c.ShellArg))
	case "use":
		return RunResult{}, apimsg.Errorf("网关的终端不能用 use 切换库:请在连接上改库,或写 db.getSiblingDB(\"库名\").集合.方法(…)")
	}
	if c.Coll == "" {
		return x.dbMethod(ctx, c)
	}
	return x.collMethod(ctx, c)
}

func (x *mongoCtl) show(ctx context.Context, what string) (RunResult, error) {
	switch what {
	case "dbs", "databases":
		res, err := x.r.client.ListDatabases(ctx, bson.D{})
		if err != nil {
			return RunResult{}, err
		}
		docs := make([]bson.D, 0, len(res.Databases))
		for _, d := range res.Databases {
			docs = append(docs, bson.D{{Key: "name", Value: d.Name}, {Key: "sizeOnDisk", Value: d.SizeOnDisk}, {Key: "empty", Value: d.Empty}})
		}
		return mongoDocsResult(docs), nil
	case "collections", "tables":
		return x.collectionNames(ctx)
	}
	return RunResult{}, mongoUnsupported("show " + what)
}

func (x *mongoCtl) collectionNames(ctx context.Context) (RunResult, error) {
	names, err := x.db.ListCollectionNames(ctx, bson.D{}, options.ListCollections().SetAuthorizedCollections(true))
	if err != nil {
		return RunResult{}, err
	}
	docs := make([]bson.D, 0, len(names))
	sort.Strings(names)
	for _, n := range names {
		docs = append(docs, bson.D{{Key: "name", Value: n}})
	}
	return mongoDocsResult(docs), nil
}

// noTail:库级与集合级的方法后面只能接 pretty() / toArray()(不改变什么)。
func noTail(c *mongoCmd) error {
	for _, t := range c.Calls[1:] {
		if n := strings.ToLower(t.Name); n != "pretty" && n != "toarray" {
			return mongoUnsupported(c.Calls[0].Name + "(…)." + t.Name + "()")
		}
	}
	return nil
}

func (x *mongoCtl) dbMethod(ctx context.Context, c *mongoCmd) (RunResult, error) {
	call := c.Calls[0]
	if strings.ToLower(call.Name) == "aggregate" {
		return x.aggregate(ctx, c, int32(1))
	}
	if err := noTail(c); err != nil {
		return RunResult{}, err
	}
	m := strings.ToLower(call.Name)
	switch m {
	case "getcollectionnames":
		return x.collectionNames(ctx)
	case "getcollectioninfos":
		f, _ := mongoDocArg(call.Args, 0)
		return x.cursorCmd(ctx, x.db, bson.D{{Key: "listCollections", Value: 1}, {Key: "filter", Value: f}, {Key: "authorizedCollections", Value: true}})
	case "getname":
		return mongoDocsResult([]bson.D{{{Key: "name", Value: x.db.Name()}}}), nil
	case "version":
		var info bson.M
		if err := x.r.client.Database("admin").RunCommand(ctx, bson.D{{Key: "buildInfo", Value: 1}, {Key: "comment", Value: x.tag}}).Decode(&info); err != nil {
			return RunResult{}, err
		}
		return mongoDocsResult([]bson.D{{{Key: "version", Value: info["version"]}}}), nil
	case "stats":
		return x.replyCmd(ctx, x.db, bson.D{{Key: "dbStats", Value: 1}}, "")
	case "serverstatus":
		return x.replyCmd(ctx, x.db, bson.D{{Key: "serverStatus", Value: 1}}, "")
	case "hostinfo":
		return x.replyCmd(ctx, x.db, bson.D{{Key: "hostInfo", Value: 1}}, "")
	case "currentop":
		return x.replyCmd(ctx, x.r.client.Database("admin"), bson.D{{Key: "currentOp", Value: 1}}, "inprog")
	case "getusers":
		return x.replyCmd(ctx, x.db, bson.D{{Key: "usersInfo", Value: 1}}, "users")
	case "getroles":
		return x.replyCmd(ctx, x.db, bson.D{{Key: "rolesInfo", Value: 1}}, "roles")
	case "runcommand", "admincommand":
		db := x.db
		if m == "admincommand" {
			db = x.r.client.Database("admin")
		}
		name, doc := mongoCommandName(call)
		if name == "" || len(call.Args) > 1 {
			return RunResult{}, mongoBadArg(call.Name, "要一个命令文档")
		}
		switch strings.ToLower(name) {
		case "find", "aggregate", "listcollections", "listindexes":
			return x.cursorCmd(ctx, db, doc)
		}
		return x.replyCmd(ctx, db, doc, "")
	case "createcollection":
		n, ok := mongoStrArg(call.Args, 0)
		if !ok {
			return RunResult{}, mongoBadArg(call.Name, "要集合名")
		}
		o, _ := mongoDocArg(call.Args, 1)
		return x.ddl(ctx, x.db, append(bson.D{{Key: "create", Value: n}}, mongoWithout(o, "create")...))
	case "createview":
		n, ok1 := mongoStrArg(call.Args, 0)
		src, ok2 := mongoStrArg(call.Args, 1)
		p, ok3 := mongoArrArg(call.Args, 2)
		if !ok1 || !ok2 || !ok3 {
			return RunResult{}, mongoBadArg(call.Name, "要视图名、源集合与管道")
		}
		o, _ := mongoDocArg(call.Args, 3)
		cmd := bson.D{{Key: "create", Value: n}, {Key: "viewOn", Value: src}, {Key: "pipeline", Value: p}}
		return x.ddl(ctx, x.db, append(cmd, mongoWithout(o, "create", "viewOn", "pipeline")...))
	case "dropdatabase":
		return x.ddl(ctx, x.db, bson.D{{Key: "dropDatabase", Value: 1}})
	case "createuser", "createrole":
		d, ok := mongoDocArg(call.Args, 0)
		key := map[string]string{"createuser": "user", "createrole": "role"}[m]
		v, has := mongoLookup(d, key)
		if !ok || !has {
			return RunResult{}, mongoBadArg(call.Name, "文档里要有 "+key)
		}
		cmdName := map[string]string{"createuser": "createUser", "createrole": "createRole"}[m]
		return x.ddl(ctx, x.db, append(bson.D{{Key: cmdName, Value: v}}, mongoWithout(d, key)...))
	case "dropuser", "droprole":
		n, ok := mongoStrArg(call.Args, 0)
		if !ok {
			return RunResult{}, mongoBadArg(call.Name, "要名字")
		}
		return x.ddl(ctx, x.db, bson.D{{Key: map[string]string{"dropuser": "dropUser", "droprole": "dropRole"}[m], Value: n}})
	case "updateuser":
		n, ok := mongoStrArg(call.Args, 0)
		d, ok2 := mongoDocArg(call.Args, 1)
		if !ok || !ok2 {
			return RunResult{}, mongoBadArg(call.Name, "要用户名与更新文档")
		}
		return x.ddl(ctx, x.db, append(bson.D{{Key: "updateUser", Value: n}}, mongoWithout(d, "updateUser")...))
	case "grantrolestouser", "revokerolesfromuser":
		n, ok := mongoStrArg(call.Args, 0)
		roles, ok2 := mongoArrArg(call.Args, 1)
		if !ok || !ok2 {
			return RunResult{}, mongoBadArg(call.Name, "要用户名与角色数组")
		}
		cmdName := map[string]string{"grantrolestouser": "grantRolesToUser", "revokerolesfromuser": "revokeRolesFromUser"}[m]
		return x.ddl(ctx, x.db, bson.D{{Key: cmdName, Value: n}, {Key: "roles", Value: roles}})
	case "killop":
		if len(call.Args) != 1 {
			return RunResult{}, mongoBadArg(call.Name, "要操作号")
		}
		return x.ddl(ctx, x.r.client.Database("admin"), bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: call.Args[0]}})
	}
	return RunResult{}, mongoUnsupported("db." + call.Name + "()")
}

// mongoWithout:去掉会盖住网关所放字段的键。
func mongoWithout(d bson.D, keys ...string) bson.D {
	var out bson.D
next:
	for _, e := range d {
		for _, k := range keys {
			if e.Key == k {
				continue next
			}
		}
		if e.Key == "comment" {
			continue
		}
		out = append(out, e)
	}
	return out
}

var (
	findTop   = []string{"sort", "limit", "skip", "hint", "batchSize", "maxTimeMS", "collation", "allowDiskUse", "let", "readConcern", "min", "max", "returnKey", "showRecordId", "noCursorTimeout", "projection"}
	aggTop    = []string{"allowDiskUse", "maxTimeMS", "hint", "collation", "let", "readConcern", "writeConcern", "bypassDocumentValidation", "batchSize"}
	writeTop  = []string{"writeConcern", "bypassDocumentValidation", "let", "ordered"}
	updStmt   = []string{"upsert", "arrayFilters", "hint", "collation"}
	delStmt   = []string{"hint", "collation"}
	countTop  = []string{"limit", "skip", "hint", "maxTimeMS", "collation", "readConcern"}
	famTop    = []string{"projection", "sort", "upsert", "returnDocument", "returnNewDocument", "arrayFilters", "collation", "hint", "maxTimeMS", "writeConcern", "bypassDocumentValidation", "let"}
	cursorMod = map[string]bool{"sort": true, "limit": true, "skip": true, "projection": true, "hint": true, "batchsize": true,
		"maxtimems": true, "comment": true, "allowdiskuse": true, "collation": true, "pretty": true, "toarray": true, "explain": true, "count": true}
)

func (x *mongoCtl) collMethod(ctx context.Context, c *mongoCmd) (RunResult, error) {
	call := c.Calls[0]
	coll := c.Coll
	m := strings.ToLower(call.Name)
	switch m {
	case "find", "findone":
		return x.find(ctx, c)
	case "aggregate":
		return x.aggregate(ctx, c, coll)
	}
	if err := noTail(c); err != nil {
		return RunResult{}, err
	}
	switch m {
	case "countdocuments":
		f, _ := mongoDocArg(call.Args, 0)
		o, _ := mongoDocArg(call.Args, 1)
		top, _, err := mongoOpts(call.Name, o, []string{"limit", "skip", "hint", "maxTimeMS", "collation"}, nil)
		if err != nil {
			return RunResult{}, err
		}
		p := bson.A{bson.D{{Key: "$match", Value: f}}}
		var agg bson.D
		for _, e := range top {
			switch e.Key {
			case "skip":
				p = append(p, bson.D{{Key: "$skip", Value: e.Value}})
			case "limit":
				p = append(p, bson.D{{Key: "$limit", Value: e.Value}})
			default:
				agg = append(agg, e)
			}
		}
		p = append(p, bson.D{{Key: "$group", Value: bson.D{{Key: "_id", Value: int32(1)}, {Key: "n", Value: bson.D{{Key: "$sum", Value: int32(1)}}}}}})
		docs, err := x.cursorDocs(ctx, x.db, append(bson.D{{Key: "aggregate", Value: coll}, {Key: "pipeline", Value: p}, {Key: "cursor", Value: bson.D{}}}, agg...), 0)
		if err != nil {
			return RunResult{}, err
		}
		var n any = int32(0)
		if len(docs) > 0 {
			n, _ = mongoLookup(docs[0], "n")
		}
		return mongoDocsResult([]bson.D{{{Key: "count", Value: n}}}), nil
	case "estimateddocumentcount", "count":
		f, _ := mongoDocArg(call.Args, 0)
		o, _ := mongoDocArg(call.Args, 1)
		top, _, err := mongoOpts(call.Name, o, countTop, nil)
		if err != nil {
			return RunResult{}, err
		}
		cmd := bson.D{{Key: "count", Value: coll}}
		if len(f) > 0 {
			cmd = append(cmd, bson.E{Key: "query", Value: f})
		}
		return x.countCmd(ctx, append(cmd, top...))
	case "distinct":
		field, ok := mongoStrArg(call.Args, 0)
		if !ok {
			return RunResult{}, mongoBadArg(call.Name, "要字段名")
		}
		f, _ := mongoDocArg(call.Args, 1)
		o, _ := mongoDocArg(call.Args, 2)
		top, _, err := mongoOpts(call.Name, o, []string{"collation", "maxTimeMS", "readConcern", "hint"}, nil)
		if err != nil {
			return RunResult{}, err
		}
		var reply bson.D
		if err := x.db.RunCommand(ctx, x.tagged(append(bson.D{{Key: "distinct", Value: coll}, {Key: "key", Value: field}, {Key: "query", Value: f}}, top...))).Decode(&reply); err != nil {
			return RunResult{}, err
		}
		vals, _ := mongoLookup(reply, "values")
		arr, _ := vals.(bson.A)
		docs := make([]bson.D, 0, len(arr))
		for _, v := range arr {
			docs = append(docs, bson.D{{Key: field, Value: v}})
		}
		res := mongoDocsResult(docs)
		if len(res.Columns) == 0 {
			res.Columns = []string{field}
		}
		return res, nil

	case "insertone", "insertmany", "insert":
		var docs bson.A
		if m == "insertone" {
			d, ok := mongoDocArg(call.Args, 0)
			if !ok || len(call.Args) == 0 {
				return RunResult{}, mongoBadArg(call.Name, "要一个文档")
			}
			docs = bson.A{d}
		} else if a, ok := mongoArrArg(call.Args, 0); ok && len(call.Args) > 0 {
			docs = a
		} else if d, ok := mongoDocArg(call.Args, 0); ok && m == "insert" && len(call.Args) > 0 {
			docs = bson.A{d}
		} else {
			return RunResult{}, mongoBadArg(call.Name, "要文档数组")
		}
		for _, d := range docs {
			if _, ok := d.(bson.D); !ok {
				return RunResult{}, mongoBadArg(call.Name, "数组里要是文档")
			}
		}
		o, _ := mongoDocArg(call.Args, 1)
		top, _, err := mongoOpts(call.Name, o, writeTop, nil)
		if err != nil {
			return RunResult{}, err
		}
		return x.write(ctx, append(bson.D{{Key: "insert", Value: coll}, {Key: "documents", Value: docs}}, top...))

	case "updateone", "updatemany", "replaceone", "update":
		f, ok := mongoDocArg(call.Args, 0)
		if !ok || len(call.Args) < 2 {
			return RunResult{}, mongoBadArg(call.Name, "要过滤条件与更新内容")
		}
		u := call.Args[1]
		ud, isDoc := u.(bson.D)
		_, isPipe := u.(bson.A)
		ops := isDoc && len(ud) > 0 && strings.HasPrefix(ud[0].Key, "$")
		switch {
		case m == "replaceone" && (!isDoc || ops):
			return RunResult{}, mongoBadArg(call.Name, "第二个参数是替换后的整份文档(不带 $ 操作符)")
		case m != "replaceone" && m != "update" && !ops && !isPipe:
			return RunResult{}, mongoBadArg(call.Name, "第二个参数要用 $set 等更新操作符或管道;整份替换用 replaceOne")
		case m == "update" && !isDoc && !isPipe:
			return RunResult{}, mongoBadArg(call.Name, "第二个参数要是文档或管道")
		}
		if isDoc {
			for _, e := range ud {
				if strings.HasPrefix(e.Key, "$") != ops {
					return RunResult{}, mongoBadArg(call.Name, "更新文档不能混用 $ 操作符与普通字段")
				}
			}
		}
		o, ok := mongoDocArg(call.Args, 2)
		if !ok {
			return RunResult{}, mongoBadArg(call.Name, "第三个参数要是选项文档")
		}
		stmtKeys := updStmt
		if m == "update" {
			stmtKeys = append(append([]string(nil), updStmt...), "multi")
		}
		top, st, err := mongoOpts(call.Name, o, writeTop, stmtKeys)
		if err != nil {
			return RunResult{}, err
		}
		multi := m == "updatemany"
		if m == "update" {
			for _, e := range st {
				if e.Key == "multi" {
					multi, _ = e.Value.(bool)
				}
			}
			st = mongoWithout(st, "multi")
		}
		stmt := append(bson.D{{Key: "q", Value: f}, {Key: "u", Value: u}, {Key: "multi", Value: multi}}, st...)
		return x.write(ctx, append(bson.D{{Key: "update", Value: coll}, {Key: "updates", Value: bson.A{stmt}}}, top...))

	case "deleteone", "deletemany", "remove":
		f, ok := mongoDocArg(call.Args, 0)
		if !ok {
			return RunResult{}, mongoBadArg(call.Name, "要过滤条件")
		}
		if m != "remove" && len(call.Args) == 0 {
			return RunResult{}, mongoBadArg(call.Name, "要过滤条件(删全部写 {})")
		}
		limit := int32(0)
		if m == "deleteone" {
			limit = 1
		}
		var o bson.D
		if m == "remove" && len(call.Args) > 1 {
			switch v := call.Args[1].(type) {
			case bool:
				if v {
					limit = 1
				}
			case bson.D:
				if j, has := mongoLookup(v, "justOne"); has {
					if b, _ := j.(bool); b {
						limit = 1
					}
				}
				o = mongoWithout(v, "justOne")
			default:
				return RunResult{}, mongoBadArg(call.Name, "第二个参数是 justOne")
			}
		} else {
			o, _ = mongoDocArg(call.Args, 1)
		}
		top, st, err := mongoOpts(call.Name, o, writeTop, delStmt)
		if err != nil {
			return RunResult{}, err
		}
		stmt := append(bson.D{{Key: "q", Value: f}, {Key: "limit", Value: limit}}, st...)
		return x.write(ctx, append(bson.D{{Key: "delete", Value: coll}, {Key: "deletes", Value: bson.A{stmt}}}, top...))

	case "findoneandupdate", "findoneandreplace", "findoneanddelete":
		f, ok := mongoDocArg(call.Args, 0)
		if !ok || len(call.Args) == 0 {
			return RunResult{}, mongoBadArg(call.Name, "要过滤条件")
		}
		cmd := bson.D{{Key: "findAndModify", Value: coll}, {Key: "query", Value: f}}
		oi := 2
		if m == "findoneanddelete" {
			cmd = append(cmd, bson.E{Key: "remove", Value: true})
			oi = 1
		} else {
			if len(call.Args) < 2 {
				return RunResult{}, mongoBadArg(call.Name, "要更新内容")
			}
			u := call.Args[1]
			ud, isDoc := u.(bson.D)
			_, isPipe := u.(bson.A)
			ops := isDoc && len(ud) > 0 && strings.HasPrefix(ud[0].Key, "$")
			if m == "findoneandreplace" && (!isDoc || ops) || m == "findoneandupdate" && !ops && !isPipe {
				return RunResult{}, mongoBadArg(call.Name, "更新内容的写法不对")
			}
			cmd = append(cmd, bson.E{Key: "update", Value: u})
		}
		o, ok := mongoDocArg(call.Args, oi)
		if !ok {
			return RunResult{}, mongoBadArg(call.Name, "选项要是文档")
		}
		top, _, err := mongoOpts(call.Name, o, famTop, nil)
		if err != nil {
			return RunResult{}, err
		}
		for _, e := range top {
			switch e.Key {
			case "projection":
				cmd = append(cmd, bson.E{Key: "fields", Value: e.Value})
			case "returnDocument":
				cmd = append(cmd, bson.E{Key: "new", Value: e.Value == "after"})
			case "returnNewDocument":
				cmd = append(cmd, bson.E{Key: "new", Value: e.Value})
			default:
				cmd = append(cmd, e)
			}
		}
		var reply bson.D
		if err := x.db.RunCommand(ctx, x.tagged(cmd)).Decode(&reply); err != nil {
			return RunResult{}, err
		}
		v, _ := mongoLookup(reply, "value")
		if d, ok := v.(bson.D); ok {
			return mongoDocsResult([]bson.D{d}), nil
		}
		return RunResult{Affected: 0, Notice: "没有匹配的文档"}, nil

	case "createindex", "createindexes":
		var keys bson.A
		if m == "createindex" {
			k, ok := mongoDocArg(call.Args, 0)
			if !ok || len(k) == 0 {
				return RunResult{}, mongoBadArg(call.Name, "要索引键")
			}
			keys = bson.A{k}
		} else if a, ok := mongoArrArg(call.Args, 0); ok && len(a) > 0 {
			keys = a
		} else {
			return RunResult{}, mongoBadArg(call.Name, "要索引键数组")
		}
		o, _ := mongoDocArg(call.Args, 1)
		o = mongoWithout(o, "key", "ns")
		var specs bson.A
		for _, k := range keys {
			kd, ok := k.(bson.D)
			if !ok || len(kd) == 0 {
				return RunResult{}, mongoBadArg(call.Name, "索引键要是文档")
			}
			spec := bson.D{{Key: "key", Value: kd}}
			if _, named := mongoLookup(o, "name"); !named || len(keys) > 1 {
				spec = append(spec, bson.E{Key: "name", Value: mongoIndexName(kd)})
			}
			for _, e := range o {
				if e.Key == "name" && len(keys) > 1 {
					continue
				}
				spec = append(spec, e)
			}
			specs = append(specs, spec)
		}
		return x.ddl(ctx, x.db, bson.D{{Key: "createIndexes", Value: coll}, {Key: "indexes", Value: specs}})
	case "dropindex", "dropindexes":
		var idx any = "*"
		if len(call.Args) > 0 {
			idx = call.Args[0]
		} else if m == "dropindex" {
			return RunResult{}, mongoBadArg(call.Name, "要索引名或索引键")
		}
		return x.ddl(ctx, x.db, bson.D{{Key: "dropIndexes", Value: coll}, {Key: "index", Value: idx}})
	case "getindexes":
		return x.cursorCmd(ctx, x.db, bson.D{{Key: "listIndexes", Value: coll}})
	case "drop":
		return x.ddl(ctx, x.db, bson.D{{Key: "drop", Value: coll}})
	case "renamecollection":
		to, ok := mongoStrArg(call.Args, 0)
		if !ok || to == "" {
			return RunResult{}, mongoBadArg(call.Name, "要新集合名")
		}
		cmd := bson.D{{Key: "renameCollection", Value: x.db.Name() + "." + coll}, {Key: "to", Value: x.db.Name() + "." + to}}
		if len(call.Args) > 1 {
			b, ok := call.Args[1].(bool)
			if !ok {
				return RunResult{}, mongoBadArg(call.Name, "第二个参数是 dropTarget")
			}
			cmd = append(cmd, bson.E{Key: "dropTarget", Value: b})
		}
		return x.ddl(ctx, x.r.client.Database("admin"), cmd)
	case "stats":
		return x.replyCmd(ctx, x.db, bson.D{{Key: "collStats", Value: coll}}, "")
	}
	return RunResult{}, mongoUnsupported("db.<collection>." + call.Name + "()")
}

// mongoIndexName:与服务器 / mongosh 同样的默认索引名(a_1_b_-1)。
func mongoIndexName(k bson.D) string {
	parts := make([]string, 0, 2*len(k))
	for _, e := range k {
		parts = append(parts, e.Key, mongoScalar(e.Value))
	}
	return strings.Join(parts, "_")
}

func (x *mongoCtl) find(ctx context.Context, c *mongoCmd) (RunResult, error) {
	call := c.Calls[0]
	one := strings.ToLower(call.Name) == "findone"
	f, ok := mongoDocArg(call.Args, 0)
	if !ok {
		return RunResult{}, mongoBadArg(call.Name, "过滤条件要是文档")
	}
	proj, ok := mongoDocArg(call.Args, 1)
	if !ok {
		return RunResult{}, mongoBadArg(call.Name, "投影要是文档")
	}
	o, ok := mongoDocArg(call.Args, 2)
	if !ok {
		return RunResult{}, mongoBadArg(call.Name, "选项要是文档")
	}
	top, _, err := mongoOpts(call.Name, o, findTop, nil)
	if err != nil {
		return RunResult{}, err
	}
	set := map[string]any{}
	order := []string{}
	put := func(k string, v any) {
		if _, had := set[k]; !had {
			order = append(order, k)
		}
		set[k] = v
	}
	if len(proj) > 0 {
		put("projection", proj)
	}
	for _, e := range top {
		put(e.Key, e.Value)
	}
	explain, count := "", false
	for _, t := range c.Calls[1:] {
		n := strings.ToLower(t.Name)
		if !cursorMod[n] || one {
			return RunResult{}, mongoUnsupported(call.Name + "(…)." + t.Name + "()")
		}
		arg := func() (any, error) {
			if len(t.Args) != 1 {
				return nil, mongoBadArg(t.Name, "要一个参数")
			}
			return t.Args[0], nil
		}
		switch n {
		case "pretty", "toarray", "comment":
		case "explain":
			explain = "queryPlanner"
			if s, ok := mongoStrArg(t.Args, 0); ok {
				explain = s
			} else if b, ok := mongoArgBool(t.Args); ok && b {
				explain = "allPlansExecution"
			}
		case "count":
			count = true
		default:
			v, err := arg()
			if err != nil {
				return RunResult{}, err
			}
			key := map[string]string{"sort": "sort", "limit": "limit", "skip": "skip", "projection": "projection", "hint": "hint",
				"batchsize": "batchSize", "maxtimems": "maxTimeMS", "allowdiskuse": "allowDiskUse", "collation": "collation"}[n]
			put(key, v)
		}
	}
	if count {
		cmd := bson.D{{Key: "count", Value: c.Coll}, {Key: "query", Value: f}}
		for _, k := range []string{"hint", "maxTimeMS", "collation"} {
			if v, ok := set[k]; ok {
				cmd = append(cmd, bson.E{Key: k, Value: v})
			}
		}
		return x.countCmd(ctx, cmd)
	}
	cmd := bson.D{{Key: "find", Value: c.Coll}, {Key: "filter", Value: f}}
	var userLimit int64
	for _, k := range order {
		v := set[k]
		if k == "limit" {
			n, ok := mongoNum(v)
			if !ok {
				return RunResult{}, mongoBadArg("limit", "要数字")
			}
			userLimit = int64(math.Abs(n))
			continue
		}
		cmd = append(cmd, bson.E{Key: k, Value: v})
	}
	if one {
		userLimit = 1
		cmd = append(cmd, bson.E{Key: "singleBatch", Value: true})
	}
	if explain != "" {
		if userLimit > 0 {
			cmd = append(cmd, bson.E{Key: "limit", Value: userLimit})
		}
		return x.replyCmd(ctx, x.db, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: explain}}, "")
	}
	limit := userLimit
	if x.maxRow > 0 && (limit == 0 || limit > int64(x.maxRow)+1) {
		limit = int64(x.maxRow) + 1 // 网关最多读这么多(多一行用来判断截断)
	}
	if limit > 0 {
		cmd = append(cmd, bson.E{Key: "limit", Value: limit})
	}
	docs, err := x.cursorDocs(ctx, x.db, cmd, int(limit))
	if err != nil {
		return RunResult{}, err
	}
	return mongoDocsResult(docs, mongoProjOrder(set["projection"])...), nil
}

func mongoArgBool(args []any) (bool, bool) {
	if len(args) == 0 {
		return false, false
	}
	b, ok := args[0].(bool)
	return b, ok
}

func mongoNum(v any) (float64, bool) {
	switch n := v.(type) {
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case float64:
		return n, true
	}
	return 0, false
}

// mongoProjOrder:投影里包含的字段,作为结果的列序(打码按列名找敏感字段)。
func mongoProjOrder(p any) []string {
	d, _ := p.(bson.D)
	var out []string
	for _, e := range d {
		if n, ok := mongoNum(e.Value); ok && n == 0 {
			continue
		}
		if b, ok := e.Value.(bool); ok && !b {
			continue
		}
		out = append(out, e.Key)
	}
	return out
}

func (x *mongoCtl) aggregate(ctx context.Context, c *mongoCmd, target any) (RunResult, error) {
	call := c.Calls[0]
	p, ok := mongoArrArg(call.Args, 0)
	if !ok || len(call.Args) == 0 {
		return RunResult{}, mongoBadArg(call.Name, "要管道数组")
	}
	o, ok := mongoDocArg(call.Args, 1)
	if !ok {
		return RunResult{}, mongoBadArg(call.Name, "选项要是文档")
	}
	top, _, err := mongoOpts(call.Name, o, aggTop, nil)
	if err != nil {
		return RunResult{}, err
	}
	explain := ""
	for _, t := range c.Calls[1:] {
		switch strings.ToLower(t.Name) {
		case "pretty", "toarray":
		case "explain":
			explain = "queryPlanner"
			if s, ok := mongoStrArg(t.Args, 0); ok {
				explain = s
			}
		default:
			return RunResult{}, mongoUnsupported(call.Name + "(…)." + t.Name + "()")
		}
	}
	out := mongoHasOut(p)
	cursor := bson.D{}
	var rest bson.D
	for _, e := range top {
		if e.Key == "batchSize" {
			cursor = bson.D{{Key: "batchSize", Value: e.Value}}
		} else {
			rest = append(rest, e)
		}
	}
	if explain != "" {
		cmd := append(bson.D{{Key: "aggregate", Value: target}, {Key: "pipeline", Value: p}, {Key: "cursor", Value: bson.D{}}}, rest...)
		return x.replyCmd(ctx, x.db, bson.D{{Key: "explain", Value: cmd}, {Key: "verbosity", Value: explain}}, "")
	}
	limit := 0
	if !out && x.maxRow > 0 {
		limit = x.maxRow + 1
		p = append(append(bson.A(nil), p...), bson.D{{Key: "$limit", Value: int64(limit)}})
	}
	cmd := append(bson.D{{Key: "aggregate", Value: target}, {Key: "pipeline", Value: p}, {Key: "cursor", Value: cursor}}, rest...)
	docs, err := x.cursorDocs(ctx, x.db, cmd, limit)
	if err != nil {
		return RunResult{}, err
	}
	if out {
		return RunResult{AffectedUnknown: true}, nil
	}
	return mongoDocsResult(docs), nil
}

// ---------------------------------------------------------------- 执行

// tagged 给命令带上取消用的 comment(盖掉用户写的)。
func (x *mongoCtl) tagged(cmd bson.D) bson.D {
	out := make(bson.D, 0, len(cmd)+1)
	for _, e := range cmd {
		if e.Key != "comment" {
			out = append(out, e)
		}
	}
	return append(out, bson.E{Key: "comment", Value: x.tag})
}

// cursorDocs 执行返回游标的命令,最多读 limit 份(0 = 不限)。
func (x *mongoCtl) cursorDocs(ctx context.Context, db *mongo.Database, cmd bson.D, limit int) ([]bson.D, error) {
	cur, err := db.RunCommandCursor(ctx, x.tagged(cmd))
	if err != nil {
		return nil, err
	}
	defer cur.Close(context.Background())
	var docs []bson.D
	for cur.Next(ctx) {
		var d bson.D
		if err := bson.Unmarshal(cur.Current, &d); err != nil {
			return nil, err
		}
		docs = append(docs, d)
		if limit > 0 && len(docs) >= limit {
			break
		}
	}
	return docs, cur.Err()
}

func (x *mongoCtl) cursorCmd(ctx context.Context, db *mongo.Database, cmd bson.D) (RunResult, error) {
	limit := 0
	if x.maxRow > 0 {
		limit = x.maxRow + 1
	}
	docs, err := x.cursorDocs(ctx, db, cmd, limit)
	if err != nil {
		return RunResult{}, err
	}
	return mongoDocsResult(docs), nil
}

// replyCmd 执行一条命令,回复作为一行;field 非空时把回复里这个数组展成行。
func (x *mongoCtl) replyCmd(ctx context.Context, db *mongo.Database, cmd bson.D, field string) (RunResult, error) {
	var reply bson.D
	if err := db.RunCommand(ctx, x.tagged(cmd)).Decode(&reply); err != nil {
		return RunResult{}, err
	}
	if field != "" {
		v, _ := mongoLookup(reply, field)
		arr, _ := v.(bson.A)
		docs := make([]bson.D, 0, len(arr))
		for _, e := range arr {
			if d, ok := e.(bson.D); ok {
				docs = append(docs, d)
			}
		}
		return mongoDocsResult(docs), nil
	}
	return mongoDocsResult([]bson.D{mongoWithout(reply, "$clusterTime", "operationTime")}), nil
}

func (x *mongoCtl) countCmd(ctx context.Context, cmd bson.D) (RunResult, error) {
	var reply bson.D
	if err := x.db.RunCommand(ctx, x.tagged(cmd)).Decode(&reply); err != nil {
		return RunResult{}, err
	}
	n, _ := mongoLookup(reply, "n")
	return mongoDocsResult([]bson.D{{{Key: "count", Value: n}}}), nil
}

// ddl 执行一条结构 / 权限命令,只报成功。
func (x *mongoCtl) ddl(ctx context.Context, db *mongo.Database, cmd bson.D) (RunResult, error) {
	if err := db.RunCommand(ctx, x.tagged(cmd)).Err(); err != nil {
		return RunResult{}, err
	}
	return RunResult{AffectedUnknown: true}, nil
}

// write 执行 insert / update / delete 命令,影响行数取回复里的 n(更新取改动了的条数,加上新插入的)。
func (x *mongoCtl) write(ctx context.Context, cmd bson.D) (RunResult, error) {
	var reply struct {
		N           int64    `bson:"n"`
		NModified   int64    `bson:"nModified"`
		Upserted    []bson.M `bson:"upserted"`
		WriteErrors []struct {
			Index  int    `bson:"index"`
			Code   int    `bson:"code"`
			ErrMsg string `bson:"errmsg"`
		} `bson:"writeErrors"`
		WriteConcernError *struct {
			ErrMsg string `bson:"errmsg"`
		} `bson:"writeConcernError"`
	}
	if err := x.db.RunCommand(ctx, x.tagged(cmd)).Decode(&reply); err != nil {
		return RunResult{}, err
	}
	n, notice := reply.N, ""
	if cmd[0].Key == "update" {
		n = reply.NModified + int64(len(reply.Upserted))
		notice = fmt.Sprintf("匹配 %d 条,修改 %d 条,新插入 %d 条", reply.N-int64(len(reply.Upserted)), reply.NModified, len(reply.Upserted))
	}
	if len(reply.WriteErrors) > 0 {
		w := reply.WriteErrors[0]
		return RunResult{}, apimsg.Errorf("写入出错(已生效 %d 条):%s", n, w.ErrMsg)
	}
	if reply.WriteConcernError != nil {
		notice = strings.TrimSpace(notice + " " + reply.WriteConcernError.ErrMsg)
	}
	return RunResult{Affected: n, Notice: notice}, nil
}

// ---------------------------------------------------------------- 结果

// mongoDocsResult 把文档展成行列:列序是 order,再按文档里字段的原序首次出现排;取值见 mongoCell。
func mongoDocsResult(docs []bson.D, order ...string) RunResult {
	seen := map[string]bool{}
	cols := []string{}
	for _, k := range order {
		if !seen[k] {
			seen[k] = true
			cols = append(cols, k)
		}
	}
	maps := make([]map[string]any, 0, len(docs))
	for _, d := range docs {
		m := make(map[string]any, len(d))
		for _, e := range d {
			if !seen[e.Key] {
				seen[e.Key] = true
				cols = append(cols, e.Key)
			}
			m[e.Key] = mongoCell(e.Value)
		}
		maps = append(maps, m)
	}
	return DocumentsResult(maps, cols...)
}

// mongoCell:单元格的文本。标量直接写(ObjectId 写十六进制,时间写 ISO 8601 的 UTC),文档与数组写成
// relaxed 扩展 JSON。null 写 null(字段不存在留空)。
func mongoCell(v any) string {
	switch x := v.(type) {
	case nil, bson.Null:
		return "null"
	case string:
		return x
	case bson.A:
		if x == nil { // 空数组解码出来是 nil,不是 null
			x = bson.A{}
		}
		return mongoExtJSON(x)
	case bson.D, bson.M, []any:
		return mongoExtJSON(x)
	}
	return mongoScalar(v)
}

func mongoScalar(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case bool:
		return strconv.FormatBool(x)
	case int32:
		return strconv.FormatInt(int64(x), 10)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bson.ObjectID:
		return x.Hex()
	case bson.DateTime:
		return x.Time().UTC().Format("2006-01-02T15:04:05.000Z")
	case bson.Decimal128:
		return x.String()
	}
	return mongoExtJSON(v)
}

func mongoExtJSON(v any) string {
	b, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, false, false)
	if err != nil {
		return fmt.Sprint(v)
	}
	s := string(b)
	// {"v":…} → …
	if i := strings.IndexByte(s, ':'); i >= 0 && strings.HasSuffix(s, "}") {
		return s[i+1 : len(s)-1]
	}
	return s
}
