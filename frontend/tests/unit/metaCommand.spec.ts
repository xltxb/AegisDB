import { test, expect } from '@playwright/test'

import { translateMetaSql, translateDescribe } from '../../src/lib/metaCommand'

// Describing a relation is answered by querying the catalog for its columns, and
// a name that does not exist simply yields ZERO ROWS. The terminal then drew an
// empty bordered grid — indistinguishable from "this relation exists but has no
// columns you can see", so an operator could reasonably conclude the object was
// there. Real psql says: Did not find any relation named "…".
//
// The translator therefore has to tell the caller what an empty result MEANS for
// this particular command, so the terminal can report it instead of rendering a
// header with nothing under it.
test('describing a specific relation carries a not-found notice', () => {
  for (const engine of ['postgres', 'dws', 'gaussdb', 'oracle']) {
    const r = translateMetaSql('\\d g_big_dwd_user_oneid_result_df', engine)
    expect(r, engine).not.toBeNull()
    // The notice must be a TRANSLATABLE descriptor — a message id plus its
    // parameters — not baked-in text. Returning a literal string meant the
    // terminal printed Chinese even with the UI switched to English, because this
    // module has no way to know the active locale.
    expect(r!.emptyNotice, engine).toBeTruthy()
    expect(r!.emptyNotice!.id, engine).toBe('termRelationNotFound')
    expect(r!.emptyNotice!.params, engine).toEqual({ name: 'g_big_dwd_user_oneid_result_df' })
    // No human-language text may appear in this module at all.
    expect(JSON.stringify(r!.emptyNotice), engine).not.toMatch(/[一-鿿]/)
  }
})

// Listing commands legitimately return nothing (an empty schema has no tables),
// so they must NOT claim the object was not found.
test('listing commands have no not-found notice', () => {
  for (const cmd of ['\\dt', '\\dn', '\\l', '\\dv', '\\di', '\\d']) {
    const r = translateMetaSql(cmd, 'postgres')
    expect(r, cmd).not.toBeNull()
    expect(r!.emptyNotice, cmd).toBeUndefined()
  }
})

test('the translations still resolve to the same queries', () => {
  expect(translateMetaSql('\\dt', 'postgres')!.sql).toContain('information_schema.tables')
  expect(translateMetaSql('\\l', 'postgres')!.sql).toContain('pg_database')
  // 这里曾经钉的是 information_schema.columns —— 而它的 data_type 只给基础类型名,
  // varchar(128) 变成 "character varying",numeric(38,6) 变成 "numeric"。那是这条
  // 命令最要紧的信息,所以现在走 pg_catalog + format_type,和 psql 给的一致。
  expect(translateMetaSql('\\d users', 'postgres')!.sql).toContain('format_type')
  expect(translateMetaSql('\\d users', 'mysql')!.sql).toBe('SHOW COLUMNS FROM `users`')
  expect(translateMetaSql('\\dt', 'mysql')!.sql).toContain('SHOW FULL TABLES')
  expect(translateMetaSql('\\d users', 'oracle')!.sql).toContain('all_tab_columns')
  expect(translateMetaSql('\\nope', 'postgres')).toBeNull()
})

// The argument is interpolated into the query as a literal, so its sanitiser is
// a security control: only identifier characters may survive.
test('the identifier sanitiser strips anything that could break out of the literal', () => {
  const hostile = [
    `users' OR '1'='1`,
    `users'; DROP TABLE t; --`,
    'users`',
    'users"',
    'users\\',
    'users; SELECT 1',
  ]
  for (const arg of hostile) {
    const sql = translateMetaSql('\\d ' + arg, 'postgres')!.sql
    // The interpolated table name must consist solely of identifier characters,
    // so nothing can terminate the literal it sits inside.
    const literal = /relname='([^']*)'/.exec(sql)
    expect(literal, arg).not.toBeNull()
    expect(literal![1], arg).toMatch(/^[A-Za-z0-9_$.]*$/)
    // And the statement stays a single one: no separator survives.
    expect(sql, arg).not.toContain(';')
  }
})

// A schema-qualified name still targets that schema.
test('a schema-qualified relation keeps its schema filter', () => {
  const sql = translateMetaSql('\\d public.users', 'postgres')!.sql
  expect(sql).toContain("nspname='public'")
  expect(sql).toContain("relname='users'")
})

// ---------------------------------------------------------------- DESC / DESCRIBE
//
// DESC 是 SQL*Plus 的客户端命令,不是 SQL。原样发给 Oracle 服务端会得到
// ORA-00900: invalid SQL statement —— 而它是每个 DBA 的肌肉记忆,不能只回一句
// 报错了事。MySQL 家族的 DESC 本来就是合法 SQL,那里必须原样放行,别去修一个
// 没坏的东西。
test('DESC 在没有该语法的引擎上被翻译,在 MySQL 家族原样放行', () => {
  for (const engine of ['oracle', 'postgres', 'dws']) {
    const r = translateDescribe('desc emp', engine)
    expect(r, engine).not.toBeNull()
    expect(r!.sql.toLowerCase(), engine).not.toContain('desc emp')
    expect(r!.emptyNotice?.id, engine).toBe('termRelationNotFound')
  }
  // MySQL / TiDB / PolarDB / MariaDB:DESC 是原生语法
  for (const engine of ['MySQL 8.0', 'TiDB 7', 'PolarDB', 'MariaDB']) {
    expect(translateDescribe('desc emp', engine), engine).toBeNull()
  }
})

test('DESCRIBE 全拼与大小写、结尾分号都认', () => {
  for (const cmd of ['DESCRIBE emp', 'Desc emp;', 'desc   emp  ;']) {
    const r = translateDescribe(cmd, 'oracle')
    expect(r, cmd).not.toBeNull()
    expect(r!.sql, cmd).toContain("'EMP'")
  }
})

// ORDER BY … DESC 不是描述命令 —— 拦错了会把一条正常查询变成目录查询。
test('DESC 作为排序关键字不被误拦', () => {
  for (const cmd of ['SELECT * FROM t ORDER BY id DESC', 'select a desc, b from t']) {
    expect(translateDescribe(cmd, 'oracle'), cmd).toBeNull()
  }
  expect(translateDescribe('desc', 'oracle')).toBeNull() // 没有对象名
})

// v$session 是公共同义词,ALL_TAB_COLUMNS 里的真名是 V_$SESSION。只按名字直查
// 会返回零行 —— 用户看到的是"空表格",而不是这个视图的列。
test('Oracle 的描述要能穿透同义词', () => {
  const r = translateDescribe('desc v$session', 'oracle')
  expect(r).not.toBeNull()
  expect(r!.sql.toLowerCase()).toContain('all_synonyms')
  expect(r!.sql).toContain("'V$SESSION'")
})

// SQL*Plus 的 DESCRIBE 会给出长度/精度;只显示 VARCHAR2 而不说多长,等于没描述。
test('Oracle 的描述带出长度与精度', () => {
  const sql = translateDescribe('desc emp', 'oracle')!.sql.toLowerCase()
  expect(sql).toContain('char_length')
  expect(sql).toContain('data_precision')
})

// owner.table 要按属主限定,否则同名表会混在一起。
test('限定名按属主过滤', () => {
  const r = translateDescribe('desc scott.emp', 'oracle')
  expect(r!.sql).toContain("'SCOTT'")
  expect(r!.sql).toContain("'EMP'")
})

// 现场:COLORGAME_UAT 下 desc T_BINGO_GIFT_SETUP 每列出两遍 —— 不带 schema 时从前不限属主,
// 同名表在两个 schema 各一份,两份列按 column_id 交错。要先把名字解析成**一个**属主。
// (实库验证见 backend/internal/gateway/oracle_desc_test.go,同一份解析。)
test('Oracle 不带 schema 的 desc 钉在当前 schema,只解析出一个属主', () => {
  for (const cmd of ['desc t_bingo_gift_setup;', '\\d t_bingo_gift_setup']) {
    const sql = translateDescribe(cmd, 'oracle')?.sql ?? translateMetaSql(cmd, 'oracle')!.sql
    expect(sql, cmd).toContain(`owner = SYS_CONTEXT('USERENV','CURRENT_SCHEMA')`)
    expect(sql, cmd).toContain('WHERE ROWNUM = 1')
    // 旧写法 (owner, table_name) IN (…) 会把所有属主的同名表一起取回来
    expect(sql, cmd).not.toMatch(/\(owner, table_name\) IN/i)
  }
})

test('Oracle 带 schema 的 desc 只查那个 schema,不回落到公共同义词', () => {
  const sql = translateDescribe('desc colorgame_uat.t_bingo_gift_setup', 'oracle')!.sql
  expect(sql).toContain(`owner = 'COLORGAME_UAT'`)
  expect(sql).not.toContain(`'PUBLIC'`)
  expect(sql).not.toContain('CURRENT_SCHEMA')
})

// 现场(非 23ai)报 ORA-00904: "PRI":ORDER BY 直接挂在 UNION ALL 上,老版本 Oracle 在内联视图里
// 认不出复合查询的别名。排序必须作用在包了一层的视图上。
test('Oracle desc 的排序不直接挂在 UNION ALL 上', () => {
  for (const cmd of ['desc t_bingo_gift_setup', 'desc colorgame_uat.t_bingo_gift_setup']) {
    const sql = translateDescribe(cmd, 'oracle')!.sql
    expect(sql, cmd).toContain(') ORDER BY pri) WHERE ROWNUM = 1')
    expect(sql, cmd).not.toMatch(/(= 1|IS NULL) ORDER BY/)
  }
})

// 参数是拼进 SQL 字符串字面量的,注入必须挡住。
test('对象名里的引号与分号不得穿透', () => {
  const r = translateDescribe(`desc emp'; DROP TABLE users --`, 'oracle')
  // 要么直接不认(原样交给服务端去拒),要么翻译出来但注入不得穿透 —— 两者都安全
  expect(r === null || (!r.sql.includes(';') && !/drop\s+table/i.test(r.sql))).toBe(true)
})

// psql 的 \\d 与平台的 \\d 对不上:平台丢了类型的长度与精度,也没有索引段。
//
// 类型丢精度不是"少显示一点",是**给错信息** —— 一个把 numeric(38,6) 读成
// numeric 的人,会以为这一列没有标度。
test('\\d 的类型带长度与精度(不是光一个基础类型名)', () => {
  const m = translateMetaSql('\\d t_order', 'dws')!
  expect(m).toBeTruthy()
  // format_type 给的就是 psql 那一列:character varying(128) / numeric(38,6)
  expect(m.sql).toContain('format_type')
  // information_schema.columns 的 data_type 正是丢精度的那条路,不能再用
  expect(m.sql).not.toContain('information_schema.columns')
})

test('\\d 带上排序规则一列', () => {
  const m = translateMetaSql('\\d t_order', 'postgres')!
  expect(m.sql).toContain('Collation')
})

test('\\d 有第二段:索引', () => {
  const m = translateMetaSql('\\d t_order', 'dws')!
  expect(m.follow).toBeTruthy()
  expect(m.follow!.sql).toContain('pg_get_indexdef')
  // 两段查的必须是同一张表
  expect(m.follow!.sql).toContain("c.relname='t_order'")
})

test('\\d 带 schema 时两段都按 schema 过滤', () => {
  const m = translateMetaSql('\\d public.t_order', 'dws')!
  expect(m.sql).toContain("n.nspname='public'")
  expect(m.follow!.sql).toContain("n.nspname='public'")
})

// 名字仍然要被 ident() 洗过 —— 它进的是字符串字面量,这条是安全边界不是格式化。
test('\\d 的表名不会把引号或分号带进 SQL', () => {
  const m = translateMetaSql("\\d t'; DROP TABLE x; --", 'dws')!
  expect(m.sql).not.toContain(';')
  expect(m.sql).not.toContain("'; DROP")
})

// 列表类命令没有第二段 —— 只有"描述一张表"才既有列又有索引。
test('列表类命令不带第二段', () => {
  for (const cmd of ['\\dt', '\\l', '\\dn', '\\du']) {
    expect(translateMetaSql(cmd, 'dws')!.follow).toBeUndefined()
  }
})

// SQL Server(#241):\ 命令翻成 sys 目录查询,不能掉进 MySQL 的 SHOW 分支 —— T-SQL 没有 SHOW。
test('SQL Server 的 \\ 命令翻成 sys 目录查询', () => {
  for (const cmd of ['\\l', '\\dn', '\\dt', '\\dv', '\\df', '\\ds', '\\di', '\\du', '\\conninfo', '\\d']) {
    const r = translateMetaSql(cmd, 'SQL Server')
    expect(r, cmd).not.toBeNull()
    expect(r!.sql, cmd).not.toMatch(/^\s*SHOW\b|`/i)
  }
  const d = translateMetaSql('\\d aegis.orders', 'SQL Server')!
  expect(d.sql).toContain("table_schema = 'aegis'")
  expect(d.emptyNotice).toEqual({ id: 'termRelationNotFound', params: { name: 'aegis.orders' } })
  // 不带 schema:按会话的默认 schema 找
  expect(translateDescribe('desc orders', 'SQL Server')!.sql).toContain('table_schema = SCHEMA_NAME()')
  // 名字里的引号去掉,拼不进字面量
  expect(translateDescribe("desc o'rders", 'SQL Server')!.sql).toContain("table_name = 'orders'")
})

// ClickHouse(#243):\ 命令翻成 system 库的查询;DESC 是它自己的语法,不翻译。
test('ClickHouse 的 \\ 命令翻成 system 目录查询', () => {
  for (const cmd of ['\\l', '\\dn', '\\dt', '\\dv', '\\df', '\\di', '\\du', '\\dg', '\\conninfo', '\\d']) {
    expect(translateMetaSql(cmd, 'ClickHouse'), cmd).not.toBeNull()
  }
  expect(translateMetaSql('\\d db.orders', 'ClickHouse')!.sql).toBe('DESCRIBE TABLE `db`.`orders`')
  // 名字里的引号去掉,拼不进标识符
  expect(translateMetaSql("\\d o'rd`ers", 'ClickHouse')!.sql).toBe('DESCRIBE TABLE `orders`')
  expect(translateDescribe('desc orders', 'ClickHouse')).toBeNull()
})

// Snowflake(#245):\ 命令翻成 SHOW;DESC 要跟对象类型,desc t 翻成 DESCRIBE TABLE
test('Snowflake 的 \\ 命令翻成 SHOW', () => {
  for (const cmd of ['\\l', '\\dn', '\\dt', '\\dv', '\\df', '\\du', '\\dg', '\\conninfo', '\\d']) {
    expect(translateMetaSql(cmd, 'Snowflake'), cmd).not.toBeNull()
  }
  expect(translateMetaSql('\\dt', 'Snowflake')!.sql).toBe('SHOW TABLES')
  expect(translateMetaSql('\\d db.aegis.orders', 'Snowflake')!.sql).toBe('DESCRIBE TABLE db.aegis.orders')
  // 名字里的引号与分号去掉,拼不出第二条语句
  expect(translateMetaSql("\\d o'rd\"ers;drop", 'Snowflake')!.sql).toBe('DESCRIBE TABLE ordersdrop')
  expect(translateDescribe('desc orders', 'Snowflake')!.sql).toBe('DESCRIBE TABLE orders')
  // 已经写了对象类型的 DESC 是合法语法,原样交给服务端
  expect(translateDescribe('desc table orders', 'Snowflake')).toBeNull()
})

// Trino(#247):库是 catalog;DESC / DESCRIBE 是它自己的语法,原样交给服务端
test('Trino 的 \\ 命令', () => {
  for (const cmd of ['\\l', '\\dn', '\\dt', '\\dv', '\\df', '\\conninfo', '\\d']) {
    expect(translateMetaSql(cmd, 'Trino'), cmd).not.toBeNull()
  }
  expect(translateMetaSql('\\l', 'Trino')!.sql).toBe('SHOW CATALOGS')
  expect(translateMetaSql('\\df sales', 'Trino')!.sql).toBe('SHOW FUNCTIONS FROM sales')
  expect(translateMetaSql('\\d hive.sales.orders', 'Trino')!.sql).toBe('DESCRIBE hive.sales.orders')
  // 名字里的引号与分号去掉,拼不出第二条语句
  expect(translateMetaSql("\\d o'rd\"ers;drop", 'Trino')!.sql).toBe('DESCRIBE ordersdrop')
  expect(translateMetaSql('\\du', 'Trino')).toBeNull()
  expect(translateDescribe('desc orders', 'Trino')).toBeNull()
})

// Hive(#249):没有 information_schema,\\ 命令翻成 SHOW / DESCRIBE;DESC 是它自己的语法
test('Hive 的 \\ 命令', () => {
  for (const cmd of ['\\l', '\\dn', '\\dt', '\\dv', '\\df', '\\conninfo', '\\d']) {
    expect(translateMetaSql(cmd, 'Hive'), cmd).not.toBeNull()
  }
  expect(translateMetaSql('\\l', 'Hive')!.sql).toBe('SHOW DATABASES')
  expect(translateMetaSql('\\d sales.orders', 'Hive')!.sql).toBe('DESCRIBE `sales`.`orders`')
  expect(translateMetaSql("\\d o'rd`ers;drop", 'Hive')!.sql).toBe('DESCRIBE `ordersdrop`')
  expect(translateMetaSql('\\du', 'Hive')).toBeNull()
  expect(translateDescribe('desc orders', 'Hive')).toBeNull()
})

// Spanner(#251):INFORMATION_SCHEMA;默认 schema 名字是空串,名字不区分大小写;DESC 不是它的语法
test('Spanner 的 \\ 命令', () => {
  for (const cmd of ['\\l', '\\dn', '\\dt', '\\dv', '\\di', '\\ds', '\\conninfo', '\\d']) {
    expect(translateMetaSql(cmd, 'Cloud Spanner'), cmd).not.toBeNull()
  }
  expect(translateMetaSql('\\dt', 'Cloud Spanner')!.sql).toContain("TABLE_TYPE = 'BASE TABLE'")
  const d = translateMetaSql('\\d Sch.Items', 'Cloud Spanner')!
  expect(d.sql).toContain("LOWER(TABLE_NAME) = 'items' AND LOWER(TABLE_SCHEMA) = 'sch'")
  expect(d.emptyNotice).toBeTruthy()
  expect(translateMetaSql("\\d o'rd`ers;drop", 'Cloud Spanner')!.sql).toContain("LOWER(TABLE_NAME) = 'ordersdrop' AND LOWER(TABLE_SCHEMA) = ''")
  expect(translateMetaSql('\\du', 'Cloud Spanner')).toBeNull()
  expect(translateMetaSql('\\df', 'Cloud Spanner')).toBeNull()
  expect(translateDescribe('desc orders', 'Cloud Spanner')!.sql).toContain('INFORMATION_SCHEMA.COLUMNS')
})

// BigQuery(#253):当前数据集的 INFORMATION_SCHEMA;带数据集时查那个数据集的;名字区分大小写。
// \l 与 \dn 要按区域限定,在终端本地列,这里不翻译
test('BigQuery 的 \\ 命令', () => {
  for (const cmd of ['\\dt', '\\dv', '\\di', '\\df', '\\conninfo', '\\d']) {
    expect(translateMetaSql(cmd, 'BigQuery'), cmd).not.toBeNull()
  }
  for (const cmd of ['\\l', '\\dn', '\\du', '\\ds']) {
    expect(translateMetaSql(cmd, 'BigQuery'), cmd).toBeNull()
  }
  expect(translateMetaSql('\\dt', 'BigQuery')!.sql).toContain("FROM INFORMATION_SCHEMA.TABLES WHERE table_type IN ('BASE TABLE'")
  const d = translateMetaSql('\\d sales.Orders', 'BigQuery')!
  expect(d.sql).toContain("FROM `sales`.INFORMATION_SCHEMA.COLUMNS WHERE table_name = 'Orders'")
  expect(d.emptyNotice).toBeTruthy()
  expect(translateMetaSql("\\d o'rd`ers;drop", 'BigQuery')!.sql).toContain("FROM INFORMATION_SCHEMA.COLUMNS WHERE table_name = 'ordersdrop'")
  expect(translateDescribe('desc orders', 'BigQuery')!.sql).toContain('INFORMATION_SCHEMA.COLUMNS')
})

// Databricks(#255):SHOW / DESCRIBE;带参数时限定到那个 catalog / schema,各段加反引号;DESC 原样交给服务器
test('Databricks 的 \\ 命令', () => {
  const t = (cmd: string) => translateMetaSql(cmd, 'Databricks')?.sql
  expect(t('\\l')).toBe('SHOW CATALOGS')
  expect(t('\\dn')).toBe('SHOW SCHEMAS')
  expect(t('\\dn main')).toBe('SHOW SCHEMAS IN `main`')
  expect(t('\\dt main.sales')).toBe('SHOW TABLES IN `main`.`sales`')
  expect(t('\\dv')).toBe('SHOW VIEWS')
  expect(t('\\df sales')).toBe('SHOW USER FUNCTIONS IN `sales`')
  expect(t('\\d main.sales.orders')).toBe('DESCRIBE TABLE `main`.`sales`.`orders`')
  expect(t('\\d x`; DROP TABLE t')).toBe('DESCRIBE TABLE `xDROPTABLEt`')
  expect(t('\\conninfo')).toContain('current_catalog()')
  for (const cmd of ['\\du', '\\ds', '\\di']) expect(translateMetaSql(cmd, 'Databricks'), cmd).toBeNull()
  expect(translateDescribe('desc orders', 'Databricks')).toBeNull()
})
