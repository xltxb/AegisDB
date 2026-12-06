package gateway

// Snowflake(#245,ADR 0036):gosnowflake 驱动,按 account 连接(<account>.snowflakecomputing.com:443)。
//
// 驱动与服务器的几处行为决定了这里的写法:
//
//   - 服务器按参数 MULTI_STATEMENT_COUNT 校验一次请求里的语句条数。账号管理员可以把默认值改成 0(不限),
//     所以每条语句都在请求上带 1:多出来的语句服务器直接拒绝,不依赖账号的设置。
//   - PUT / GET 由驱动在本机读写文件(PUT 把网关主机上的文件传上去,GET 下载到网关主机)。判定已经禁止,
//     这里再拒绝一次,不交给驱动。
//   - ctx 结束时驱动向服务器发 abort-request,服务器上的查询也停下。
//   - USE、ALTER SESSION、SET 改的是连接上的会话。连接池里的一条连接被单独一条 USE ROLE 改过之后
//     再回到池里,下一个借到它的人就带着那个角色;所以从共享连接池上执行这类语句时,执行完把那条连接丢掉。
//   - NUMBER 列交来的是字符串,类型名是 FIXED;VARIANT / OBJECT / ARRAY 交来的是 JSON 文本。

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	sf "github.com/snowflakedb/gosnowflake"

	"aegisdb/internal/apimsg"
	"aegisdb/internal/model"
)

func isSnowflake(engine string) bool { return engineFamily(engine) == familySnowflake }

// IsSnowflake 供 service 层分辨引擎。
func IsSnowflake(engine string) bool { return isSnowflake(engine) }

// sfAccountRe:账号标识(orgname-account_name,或 xy12345.us-east-1.aws 这样的账号定位符)。它决定口令
// 发往哪个主机,只认这个形状。
var sfAccountRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*(\.[A-Za-z0-9][A-Za-z0-9_-]*)*$`)

// sfTestEndpoint:集成测试把连接指向本地的模拟服务(fakesnow)。只在测试里设。
var sfTestEndpoint *url.URL

// sfSplitDatabase:数据库字段可以写成 库 或 库.schema。
func sfSplitDatabase(s string) (db, schema string) {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '.'); i >= 0 {
		return s[:i], s[i+1:]
	}
	return s, ""
}

func sfOption(conn *model.Connection, key string) string {
	return strings.TrimSpace(conn.EngineOptions[key])
}

func sfDSN(conn *model.Connection, pw string) (string, bool) {
	account := sfOption(conn, "account")
	if len(account) > 255 || !sfAccountRe.MatchString(account) {
		return "", false
	}
	for _, v := range []string{sfOption(conn, "warehouse"), sfOption(conn, "role"), conn.Username} {
		if strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			return "", false
		}
	}
	db, schema := sfSplitDatabase(conn.Database)
	cfg := &sf.Config{
		Account:      account,
		User:         conn.Username,
		Password:     pw,
		Database:     db,
		Schema:       schema,
		Warehouse:    sfOption(conn, "warehouse"),
		Role:         sfOption(conn, "role"),
		Application:  "AegisDB",
		LoginTimeout: 15 * time.Second,
	}
	if u := sfTestEndpoint; u != nil {
		cfg.Protocol = u.Scheme
		cfg.Host = u.Hostname()
		cfg.Port, _ = strconv.Atoi(u.Port())
	}
	dsn, err := sf.DSN(cfg)
	if err != nil {
		return "", false
	}
	return dsn, true
}

// sfCtx:这条请求里只许有一条语句(见文件头)。
func sfCtx(ctx context.Context) context.Context {
	c, err := sf.WithMultiStatement(ctx, 1)
	if err != nil {
		return ctx
	}
	return c
}

type sharedPoolKey struct{}

// withSharedPool 标记这次执行用的是共享连接池(不是一次执行的专用连接、也不是终端标签的连接)。
func withSharedPool(ctx context.Context) context.Context {
	return context.WithValue(ctx, sharedPoolKey{}, true)
}

func sharedPool(ctx context.Context) bool {
	v, _ := ctx.Value(sharedPoolKey{}).(bool)
	return v
}

// sfChangesSession:改连接会话状态的语句(换库 / schema / 仓库 / 角色、会话参数、会话变量、开事务)。
func sfChangesSession(norm string) bool {
	switch strings.ToUpper(firstWord(norm)) {
	case "USE", "SET", "UNSET", "BEGIN", "START":
		return true
	case "ALTER":
		return alterSessionRe.MatchString(norm)
	}
	return false
}

// sfExecVerbs:走 Exec、报影响行数的语句。其余走 Query(DDL 也返回一行状态)。
var sfExecVerbs = map[string]bool{"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true}

// sfRefuse:不交给驱动的语句 —— 多于一条,或 PUT / GET(驱动在网关主机上读写文件)。
func sfRefuse(query string) error {
	units := sfExecUnits(query)
	if len(units) > 1 {
		return apimsg.Errorf("Snowflake 一次只能执行一条语句")
	}
	for _, u := range units {
		switch strings.ToUpper(firstWord(sfNorm(u))) {
		case "PUT", "GET":
			return apimsg.Errorf("网关不执行 PUT / GET:它们读写的是网关主机上的文件")
		}
	}
	return nil
}

// sfRun 执行一条语句。
func sfRun(ctx context.Context, runner sqlRunner, query string) (ExecResult, error) {
	units := sfExecUnits(query)
	if len(units) == 0 {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	if err := sfRefuse(query); err != nil {
		return ExecResult{}, err
	}
	stmt := units[0]
	norm := sfNorm(stmt)
	qctx := sfCtx(ctx)
	if db, ok := runner.(*sql.DB); ok && sharedPool(ctx) && sfChangesSession(norm) {
		sc, err := db.Conn(qctx)
		if err != nil {
			return ExecResult{}, err
		}
		defer sc.Close()
		defer func() { _ = sc.Raw(func(any) error { return driver.ErrBadConn }) }() // 先于 Close:丢掉,不回池
		runner = sc
	}
	if sfExecVerbs[strings.ToUpper(sfVerb(norm))] && !strings.EqualFold(firstWord(norm), "EXPLAIN") {
		res, err := runner.ExecContext(qctx, stmt)
		phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
		if err != nil {
			return ExecResult{}, err
		}
		aff, err := res.RowsAffected()
		if err != nil {
			return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
		}
		return ExecResult{Output: fmt.Sprintf("执行成功 · %d 行受影响", aff), Rows: int(aff),
			OutputRef: model.NewRuleRef(model.OutExecAffected, "n", strconv.FormatInt(aff, 10))}, nil
	}
	rows, err := runner.QueryContext(qctx, stmt)
	phaseMark(ctx, func(p *phaseRec) { p.sent = time.Now() })
	if err != nil {
		return ExecResult{}, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return ExecResult{}, err
	}
	if len(cols) == 0 {
		return ExecResult{Output: "执行成功", RowsUnknown: true}, nil
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	types := make([]string, len(cols))
	if cts, cerr := rows.ColumnTypes(); cerr == nil {
		for i, ct := range cts {
			types[i] = sfTypeTag + strings.ToUpper(ct.DatabaseTypeName())
		}
	}
	return collectRows(ctx, stmt, cols, &sqlRowSource{rows: rows, vals: vals, ptrs: ptrs, types: types}, "", nil)
}

// sfTypeTag:列类型名前面加上它,typedCellString / cellKind 才知道这是 Snowflake 的类型名
// (FIXED、VARIANT 这些名字别的引擎没有,但 DATE、TIME 大家都有,格式不同)。
const sfTypeTag = "SF:"

// ---------------------------------------------------------------- 只读守卫

// sfHiddenEffect:语句判成只读之后,还可能经函数越出数据库 —— 外部函数(调外部 API)、带外部访问
// 集成的函数(能联网)。账号下(当前角色看得见的)有这样的函数就不执行。SQL / JavaScript / Java /
// Python 函数本身不能执行 SQL,写不了数据。
func sfHiddenEffect(ctx context.Context, q sqlRunner) (*model.RuleRef, error) {
	rows, err := q.QueryContext(sfCtx(ctx), "SHOW USER FUNCTIONS IN ACCOUNT")
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	idx := map[string]int{}
	for i, c := range cols {
		idx[strings.ToLower(c)] = i
	}
	need := []string{"name", "catalog_name", "schema_name", "is_external_function", "external_access_integrations"}
	for _, k := range need {
		if _, ok := idx[k]; !ok {
			return model.NewRuleRef(model.BizHiddenCheckFailed, "err", "SHOW USER FUNCTIONS 没有 "+k+" 列"), nil
		}
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
		}
		get := func(k string) string { return strings.TrimSpace(vals[idx[k]].String) }
		eai := get("external_access_integrations")
		if strings.EqualFold(get("is_external_function"), "Y") || (eai != "" && eai != "[]" && !strings.EqualFold(eai, "null")) {
			return model.NewRuleRef(model.BizUDF, "name", get("catalog_name")+"."+get("schema_name")+"."+get("name")), nil
		}
	}
	if err := rows.Err(); err != nil {
		return model.NewRuleRef(model.BizHiddenCheckFailed, "err", err.Error()), nil
	}
	return nil, nil
}

// ---------------------------------------------------------------- 库表树与元数据

// sfListDatabases:账号(当前角色)看得见的库。
func sfListDatabases(conn *model.Connection) ([]SchemaGroup, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	names, err := sfShowNames(ctx, db, "SHOW TERSE DATABASES")
	if err != nil {
		return nil, err
	}
	out := []SchemaGroup{}
	for _, n := range names {
		out = append(out, SchemaGroup{Database: n})
		if len(out) >= maxSchemaRows {
			break
		}
	}
	return out, nil
}

// sfShowNames:SHOW 命令结果里 name 列的值。
func sfShowNames(ctx context.Context, q sqlRunner, show string) ([]string, error) {
	rows, err := q.QueryContext(ctx, show)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	at := -1
	for i, c := range cols {
		if strings.EqualFold(c, "name") {
			at = i
		}
	}
	if at < 0 {
		return nil, apimsg.Errorf("%s 的结果里没有 name 列", show)
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	var out []string
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		out = append(out, vals[at].String)
	}
	return out, rows.Err()
}

// sfTablesQuery:当前库的表与视图(schema, 名字)。
const sfTablesQuery = `SELECT table_schema, table_name FROM information_schema.tables
WHERE table_schema <> 'INFORMATION_SCHEMA'
ORDER BY table_schema, table_name`

const sfLiveTablesQuery = `SELECT table_schema, table_name FROM information_schema.tables
WHERE table_schema <> 'INFORMATION_SCHEMA'`

// sfColumnsQuery:不带 schema 时落在当前 schema;不加引号的名字在 Snowflake 里折成大写。
const sfColumnsQuery = `SELECT column_name FROM information_schema.columns
WHERE table_schema = COALESCE(NULLIF(?, ''), CURRENT_SCHEMA()) AND (table_name = ? OR table_name = UPPER(?))
ORDER BY ordinal_position`

// realMetadataSF:连接上的库的表、视图与列。主键要 SHOW PRIMARY KEYS,查不到(权限)就不标。
func realMetadataSF(ctx context.Context, db *sql.DB) ([]MetaTableRow, []MetaColumnRow, error) {
	trows, err := db.QueryContext(ctx, `SELECT table_catalog, table_schema, table_name, table_type, comment
		FROM information_schema.tables WHERE table_schema <> 'INFORMATION_SCHEMA'
		ORDER BY table_schema, table_name`)
	if err != nil {
		return nil, nil, err
	}
	tables := []MetaTableRow{}
	for trows.Next() {
		var dbName, schema, name, typ string
		var comment sql.NullString
		if err := trows.Scan(&dbName, &schema, &name, &typ, &comment); err != nil {
			trows.Close()
			return nil, nil, err
		}
		kind := "table"
		if strings.Contains(strings.ToUpper(typ), "VIEW") {
			kind = "view"
		}
		tables = append(tables, MetaTableRow{Database: dbName, Schema: schema, Table: name, Kind: kind, Comment: comment.String})
	}
	err = trows.Err()
	trows.Close()
	if err != nil {
		return nil, nil, err
	}
	pks := sfPrimaryKeys(ctx, db)
	crows, err := db.QueryContext(ctx, `SELECT table_catalog, table_schema, table_name, ordinal_position, column_name,
		data_type, is_nullable, column_default, comment
		FROM information_schema.columns WHERE table_schema <> 'INFORMATION_SCHEMA'
		ORDER BY table_schema, table_name, ordinal_position`)
	if err != nil {
		return nil, nil, err
	}
	defer crows.Close()
	cols := []MetaColumnRow{}
	for crows.Next() {
		if len(cols) >= maxMetaRows {
			return tables, cols, ErrMetaTruncated
		}
		var c MetaColumnRow
		var nullable string
		var def, comment sql.NullString
		if err := crows.Scan(&c.Database, &c.Schema, &c.Table, &c.Ordinal, &c.Name, &c.DataType, &nullable, &def, &comment); err != nil {
			return nil, nil, err
		}
		c.Nullable = strings.EqualFold(nullable, "YES")
		c.Default, c.Comment = def.String, comment.String
		c.IsPK = pks[c.Schema+"\x00"+c.Table+"\x00"+c.Name]
		cols = append(cols, c)
	}
	return tables, cols, crows.Err()
}

// sfPrimaryKeys:当前库的主键列(schema\x00表\x00列)。查不到就是空的。
func sfPrimaryKeys(ctx context.Context, db *sql.DB) map[string]bool {
	out := map[string]bool{}
	rows, err := db.QueryContext(ctx, "SHOW PRIMARY KEYS IN DATABASE")
	if err != nil {
		return out
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return out
	}
	idx := map[string]int{}
	for i, c := range cols {
		idx[strings.ToLower(c)] = i
	}
	si, ok1 := idx["schema_name"]
	ti, ok2 := idx["table_name"]
	ci, ok3 := idx["column_name"]
	if !ok1 || !ok2 || !ok3 {
		return out
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if rows.Scan(ptrs...) != nil {
			return out
		}
		out[vals[si].String+"\x00"+vals[ti].String+"\x00"+vals[ci].String] = true
	}
	return out
}

// sfObjects:schema 下的函数与存储过程(当前库)。
func sfObjects(conn *model.Connection, schema string) (*DbObjects, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return nil, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	out := &DbObjects{Functions: []string{}, Procedures: []string{}}
	for _, q := range []struct {
		sql string
		to  *[]string
	}{
		{`SELECT function_name FROM information_schema.functions WHERE function_schema = COALESCE(NULLIF(?, ''), CURRENT_SCHEMA()) ORDER BY function_name`, &out.Functions},
		{`SELECT procedure_name FROM information_schema.procedures WHERE procedure_schema = COALESCE(NULLIF(?, ''), CURRENT_SCHEMA()) ORDER BY procedure_name`, &out.Procedures},
	} {
		rows, err := db.QueryContext(ctx, q.sql, schema)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return nil, err
			}
			*q.to = append(*q.to, name)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// sfObjectSource:GET_DDL。函数与存储过程要带参数类型才找得到,取 information_schema 里的签名。
func sfObjectSource(conn *model.Connection, schema, typ, name string) (string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), objectQueryTimeout)
	defer cancel()
	qualified := func(n string) string {
		if schema == "" {
			return QuoteIdent(familySnowflakeEngine, n)
		}
		return QuoteIdent(familySnowflakeEngine, schema) + "." + QuoteIdent(familySnowflakeEngine, n)
	}
	var kind, obj string
	switch typ {
	case "table", "view":
		kind, obj = strings.ToUpper(typ), qualified(name)
	case "function", "procedure":
		q := `SELECT argument_signature FROM information_schema.functions
			WHERE function_schema = COALESCE(NULLIF(?, ''), CURRENT_SCHEMA()) AND function_name = ? LIMIT 1`
		kind = "FUNCTION"
		if typ == "procedure" {
			q = strings.NewReplacer("functions", "procedures", "function_", "procedure_").Replace(q)
			kind = "PROCEDURE"
		}
		var sig string
		if err := db.QueryRowContext(ctx, q, schema, name).Scan(&sig); err != nil {
			if err == sql.ErrNoRows {
				return "", apimsg.Errorf("对象不存在(数据库 %s, schema %s)", conn.Database, schema)
			}
			return "", err
		}
		obj = qualified(name) + sfSignatureTypes(sig)
	default:
		return "", apimsg.Errorf("不支持的对象类型 %q", typ)
	}
	var src string
	if err := db.QueryRowContext(ctx, "SELECT GET_DDL(?, ?)", kind, obj).Scan(&src); err != nil {
		if err == sql.ErrNoRows {
			return "", apimsg.Errorf("对象不存在(数据库 %s, schema %s)", conn.Database, schema)
		}
		return "", err
	}
	return src, nil
}

// familySnowflakeEngine:按引擎名调 QuoteIdent 时用的名字。
const familySnowflakeEngine = "snowflake"

// sfSignatureTypes:argument_signature "(A NUMBER, B VARCHAR)" → "(NUMBER, VARCHAR)"(GET_DDL 要的形状)。
func sfSignatureTypes(sig string) string {
	s := strings.TrimSpace(sig)
	s = strings.TrimSuffix(strings.TrimPrefix(s, "("), ")")
	if strings.TrimSpace(s) == "" {
		return "()"
	}
	var types []string
	depth, from := 0, 0
	split := func(part string) {
		part = strings.TrimSpace(part)
		if i := strings.IndexAny(part, " \t"); i >= 0 {
			part = strings.TrimSpace(part[i:])
		}
		types = append(types, part)
	}
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				split(s[from:i])
				from = i + 1
			}
		}
	}
	split(s[from:])
	return "(" + strings.Join(types, ", ") + ")"
}

// sfDefaultSchema:不带 schema 的名字落在当前 schema。
func sfDefaultSchema(ctx context.Context, conn *model.Connection) (string, error) {
	db, release, err := openConn(conn)
	if err != nil {
		return "", err
	}
	defer release()
	var s sql.NullString
	err = db.QueryRowContext(ctx, `SELECT CURRENT_SCHEMA()`).Scan(&s)
	return s.String, err
}

// ---------------------------------------------------------------- 语法预检

// sfCheckable:EXPLAIN 只编译、不执行。能 EXPLAIN 的是查询与 DML。
var sfCheckable = map[string]bool{"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true}

func sfSyntaxCheckable(sql string) bool {
	units := sfExecUnits(sql)
	if len(units) != 1 {
		return false
	}
	norm := sfNorm(units[0])
	return !strings.EqualFold(firstWord(norm), "EXPLAIN") && sfCheckable[sfVerb(norm)]
}

func sfCheckSyntax(ctx context.Context, db *sql.DB, stmt string) error {
	units := sfExecUnits(stmt)
	if len(units) != 1 {
		return ErrSyntaxCheckUnsupported
	}
	rows, err := db.QueryContext(sfCtx(ctx), "EXPLAIN USING TEXT "+units[0])
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
	}
	return rows.Err()
}

// ---------------------------------------------------------------- 值与字面量

// sfCellString:gosnowflake 交来的值的文本形式;typeName 不是 Snowflake 的类型时 ok = false。
func sfCellString(v any, typeName string) (string, bool) {
	tn, ok := strings.CutPrefix(typeName, sfTypeTag)
	if !ok {
		return "", false
	}
	t, isTime := v.(time.Time)
	if !isTime {
		return "", false
	}
	switch tn {
	case "DATE":
		return t.Format("2006-01-02"), true
	case "TIME":
		return t.Format("15:04:05.999999999"), true
	case "TIMESTAMP_NTZ":
		return t.Format("2006-01-02 15:04:05.999999999"), true
	}
	if strings.HasPrefix(tn, "TIMESTAMP") {
		return t.Format("2006-01-02 15:04:05.999999999 -07:00"), true
	}
	return "", false
}

// sfCellKind:Snowflake 的类型名;不是时 ok = false。
func sfCellKind(typeName string) (CellKind, bool) {
	tn, ok := strings.CutPrefix(typeName, sfTypeTag)
	if !ok {
		return KindText, false
	}
	switch tn {
	case "FIXED", "REAL":
		return KindNumber, true
	case "BOOLEAN":
		return KindBool, true
	case "BINARY":
		return KindBinary, true
	case "VARIANT", "OBJECT", "ARRAY":
		return KindRaw, true // JSON 文本,导出时写 PARSE_JSON('…')
	case "DATE", "TIME", "TIMESTAMP_NTZ", "TIMESTAMP_LTZ", "TIMESTAMP_TZ":
		return KindTime, true
	}
	return KindText, true
}

// sfQuoteString:'…'。反斜杠是转义符;引号写成 ”;控制字符写成 \n、\xHH。
func sfQuoteString(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte('\'')
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == utf8.RuneError && n <= 1:
			fmt.Fprintf(&b, `\x%02x`, s[i])
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\'':
			b.WriteString(`''`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteString(s[i : i+n])
		}
		i += n
	}
	b.WriteByte('\'')
	return b.String()
}

// sfLiteral:导出成 SQL 时一格值的字面量(用在 INSERT … SELECT 里,见 InsertStatements)。
func sfLiteral(c Cell) string {
	switch c.Kind {
	case KindNumber:
		if numberLiteralRe.MatchString(c.Text) {
			return c.Text
		}
		switch strings.ToLower(c.Text) {
		case "nan", "inf", "-inf":
			return "'" + c.Text + "'::FLOAT"
		}
	case KindBool:
		switch strings.ToLower(c.Text) {
		case "true", "1":
			return "TRUE"
		case "false", "0":
			return "FALSE"
		}
	case KindBinary:
		return "TO_BINARY('" + hex.EncodeToString([]byte(c.Text)) + "', 'HEX')"
	case KindRaw:
		return "PARSE_JSON(" + sfQuoteString(c.Text) + ")"
	}
	return sfQuoteString(c.Text)
}
