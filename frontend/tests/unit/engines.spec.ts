import { test, expect } from '@playwright/test'

import fs from 'node:fs'
import path from 'node:path'

import { catalogue } from '../../src/lib/engineCatalogue'
import { CATALOGUE, ENGINES, engineDefaultPort, engineDisplay, engineFamily, engineFields, engineLabels, engineSupports, isDrivable, resolveEngine, isSqlEngine, engineScriptExts, allScriptExts, acceptFor } from '../../src/lib/engines'

// The console must not offer an engine the gateway cannot actually execute
// against: such a connection saves fine and then silently behaves as a simulated
// one, so an operator believes an instance is attached when nothing is.
test('every offered engine maps to a wire protocol the gateway can drive', () => {
  for (const e of ENGINES) {
    expect(engineFamily(e.id), e.id).not.toBe('')
    expect(isDrivable(e.id), e.id).toBe(true)
  }
})

test('the catalogue covers the engines in use', () => {
  const ids = ENGINES.map((e) => e.id)
  for (const want of ['mysql', 'tidb', 'polardb', 'postgres', 'dws', 'oracle']) {
    expect(ids, want).toContain(want)
  }
})

// Families mirror the backend's engineFamily: the label a user picks is free
// text, so both ends have to agree on what protocol it means.
test('engine ids resolve to the same families the backend uses', () => {
  expect(engineFamily('mysql')).toBe('mysql')
  expect(engineFamily('mariadb')).toBe('mysql')
  expect(engineFamily('tidb')).toBe('mysql')
  expect(engineFamily('polardb')).toBe('mysql') // PolarDB is MySQL-compatible
  expect(engineFamily('postgres')).toBe('postgres')
  expect(engineFamily('dws')).toBe('postgres')
  expect(engineFamily('oracle')).toBe('oracle')
})

// Anything the gateway cannot speak must be reported as such rather than being
// quietly attached to the nearest driver.
test('engines the gateway cannot drive are not drivable', () => {
  for (const e of ['neo4j', '']) {
    expect(engineFamily(e), e).toBe('')
    expect(isDrivable(e), e).toBe(false)
  }
})

// MongoDB 接入之后可以驱动(#257):命令由网关按 mongosh 的写法解析、判定后执行
test('MongoDB is drivable', () => {
  for (const e of ['mongodb', 'MongoDB 7.0', 'mongo']) {
    expect(engineFamily(e), e).toBe('mongo')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'mongodb')).toBe(true)
  expect(engineDefaultPort('mongodb')).toBe(27017)
})

// Elasticsearch 接入之后可以驱动(#263):命令按 Kibana Dev Tools 的写法,由网关解析、判定后执行
test('Elasticsearch is drivable', () => {
  for (const e of ['elasticsearch', 'Elasticsearch 8', 'OpenSearch 2']) {
    expect(engineFamily(e), e).toBe('elasticsearch')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'elasticsearch')).toBe(true)
  expect(engineDefaultPort('elasticsearch')).toBe(9200)
})

// Redis 接入之后可以驱动(#259):命令按 redis-cli 的写法,由网关解析、判定后执行
test('Redis is drivable', () => {
  for (const e of ['redis', 'Redis 7', 'Valkey 8']) {
    expect(engineFamily(e), e).toBe('redis')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'redis')).toBe(true)
  expect(engineDefaultPort('redis')).toBe(6379)
})

// ClickHouse 接入之后可以驱动(#243);标签里带着兼容端口的 mysql / postgres 也认成 ClickHouse
test('ClickHouse is drivable', () => {
  for (const e of ['clickhouse', 'ClickHouse Cloud', 'ClickHouse (MySQL 兼容端口)']) {
    expect(engineFamily(e), e).toBe('clickhouse')
    expect(isDrivable(e), e).toBe(true)
  }
})

// Snowflake 接入之后可以驱动(#245),下拉里有它
test('Snowflake is drivable', () => {
  for (const e of ['snowflake', 'Snowflake', 'Snowflake (AWS us-east-1)']) {
    expect(engineFamily(e), e).toBe('snowflake')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'snowflake')).toBe(true)
})

// Trino 接入之后可以驱动(#247);Starburst 是它的发行版
test('Trino is drivable', () => {
  for (const e of ['trino', 'Trino 470', 'Starburst Galaxy']) {
    expect(engineFamily(e), e).toBe('trino')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'trino')).toBe(true)
  for (const f of ['bizQuery', 'schemaDiff', 'execWindow', 'osc'] as const) {
    expect(engineSupports('Trino', f), f).toBe(false)
  }
  for (const f of ['exec', 'cancel', 'browse', 'explain', 'precheck', 'export', 'review', 'readOnly'] as const) {
    expect(engineSupports('Trino', f), f).toBe(true)
  }
})

// Hive 接入之后可以驱动(#249)
test('Hive is drivable', () => {
  for (const e of ['hive', 'Apache Hive 4.0']) {
    expect(engineFamily(e), e).toBe('hive')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'hive')).toBe(true)
  for (const f of ['bizQuery', 'schemaDiff', 'execWindow', 'osc'] as const) {
    expect(engineSupports('Hive', f), f).toBe(false)
  }
  for (const f of ['exec', 'cancel', 'browse', 'explain', 'precheck', 'export', 'review', 'readOnly'] as const) {
    expect(engineSupports('Hive', f), f).toBe(true)
  }
})

// A stored connection may carry any historical label; grouping and driver choice
// must still work for those.
test('free-text labels are recognised, not just canonical ids', () => {
  expect(engineFamily('MySQL 8.0')).toBe('mysql')
  expect(engineFamily('GaussDB (DWS)')).toBe('postgres')
  expect(engineFamily('PolarDB-X')).toBe('mysql')
  expect(engineFamily('Oracle 19c')).toBe('oracle')
})

test('labels are offered for the dropdown in catalogue order', () => {
  const labels = engineLabels()
  expect(labels).toHaveLength(ENGINES.length)
  expect(labels[0]).toBe(ENGINES[0].label)
})

// Aurora / PolarDB 都有 MySQL 版与 PostgreSQL 版:按协议分,显示时归到各自的产品下
test('Aurora and PolarDB editions resolve by protocol and group under their product', () => {
  expect(engineFamily('Aurora MySQL')).toBe('mysql')
  expect(engineFamily('aurora')).toBe('mysql')
  expect(engineFamily('Aurora PostgreSQL')).toBe('postgres')
  expect(engineFamily('PolarDB for PostgreSQL')).toBe('postgres')
  expect(engineFamily('PolarDB MySQL 8.0')).toBe('mysql')
  expect(engineDisplay('Aurora MySQL 3')).toBe('Aurora MySQL')
  expect(engineDisplay('PolarDB MySQL 8.0')).toBe('PolarDB')
  expect(engineDisplay('MySQL 8.0')).toBe('MySQL')
})

// resolveEngine 必须与后端 engines.Resolve 逐一相同:样例由后端生成(engineCatalogue.ts)。
test('resolveEngine resolves every backend sample the way the backend does', () => {
  expect(catalogue.resolve.length).toBeGreaterThan(20)
  for (const s of catalogue.resolve) {
    expect(resolveEngine(s.label)?.id ?? '', s.label).toBe(s.id)
  }
})

// DynamoDB 接入之后可以驱动(#269):PartiQL 与「API 名 + JSON 参数」,由网关解析、判定后执行
test('DynamoDB is drivable', () => {
  for (const e of ['dynamodb', 'Amazon DynamoDB']) {
    expect(engineFamily(e), e).toBe('dynamodb')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'dynamodb')).toBe(true)
})

// 引擎参数与凭据的输入框按 ef_<key> 取标签:每个键都得有词条,否则界面露出键名。
test('every engine parameter and secret field has a label', () => {
  const zh = fs.readFileSync(path.resolve('src/locales/zh.json5'), 'utf8')
  const en = fs.readFileSync(path.resolve('src/locales/en.json5'), 'utf8')
  for (const e of CATALOGUE) {
    for (const f of e.fields.filter((x) => x.store !== 'column')) {
      expect(zh, `zh ef_${f.key}`).toMatch(new RegExp(`\\bef_${f.key}:`))
      expect(en, `en ef_${f.key}`).toMatch(new RegExp(`\\bef_${f.key}:`))
    }
  }
})

test('default ports come from the engine', () => {
  expect(engineDefaultPort('PostgreSQL')).toBe(5432)
  expect(engineDefaultPort('Oracle 19c')).toBe(1521)
  expect(engineDefaultPort('TiDB')).toBe(4000)
  expect(engineDefaultPort('something else')).toBe(3306)
  expect(engineFields('BigQuery').some((f) => f.key === 'host')).toBe(false)
})

// 功能矩阵(ADR 0028)由后端生成:界面按它隐藏入口。现有引擎一项不少;只会执行命令的引擎
// 没有库表树、导出、业务查询等入口;认不出的标签(老连接)照旧全有,与后端一致。
test('the feature matrix hides what an engine cannot do', () => {
  for (const f of ['exec', 'cancel', 'browse', 'explain', 'precheck', 'export', 'bizQuery', 'schemaDiff', 'review', 'execWindow', 'readOnly'] as const) {
    for (const label of ['MySQL 8.0', 'PostgreSQL', 'Oracle 19c', 'TiDB', 'GaussDB (DWS)']) {
      expect(engineSupports(label, f), `${label} ${f}`).toBe(true)
    }
  }
  expect(engineSupports('MySQL', 'osc')).toBe(true)
  expect(engineSupports('TiDB', 'osc')).toBe(false)
  expect(engineSupports('PostgreSQL', 'osc')).toBe(false)
  // Snowflake 逐项声明(#245):库表树、导出、只读有;业务查询、结构对比、执行窗口没有
  for (const f of ['bizQuery', 'schemaDiff', 'execWindow', 'osc'] as const) {
    expect(engineSupports('Snowflake', f), f).toBe(false)
  }
  for (const f of ['exec', 'cancel', 'browse', 'explain', 'export', 'readOnly'] as const) {
    expect(engineSupports('Snowflake', f), f).toBe(true)
  }
  expect(engineSupports('ClickHouse', 'export')).toBe(true)
  expect(engineSupports('', 'browse')).toBe(true)
})

// Spanner 接入之后可以驱动(#251)
test('Spanner is drivable', () => {
  for (const e of ['spanner', 'Cloud Spanner', 'Google Cloud Spanner (GoogleSQL)']) {
    expect(engineFamily(e), e).toBe('spanner')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'spanner')).toBe(true)
  for (const f of ['bizQuery', 'schemaDiff', 'execWindow', 'osc'] as const) {
    expect(engineSupports('Cloud Spanner', f), f).toBe(false)
  }
  for (const f of ['exec', 'cancel', 'browse', 'explain', 'precheck', 'export', 'review', 'readOnly'] as const) {
    expect(engineSupports('Cloud Spanner', f), f).toBe(true)
  }
})

// BigQuery 接入之后可以驱动(#253)
test('BigQuery is drivable', () => {
  for (const e of ['bigquery', 'BigQuery', 'Google BigQuery']) {
    expect(engineFamily(e), e).toBe('bigquery')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'bigquery')).toBe(true)
  for (const f of ['bizQuery', 'schemaDiff', 'execWindow', 'osc'] as const) {
    expect(engineSupports('BigQuery', f), f).toBe(false)
  }
  for (const f of ['exec', 'cancel', 'browse', 'explain', 'precheck', 'export', 'review', 'readOnly'] as const) {
    expect(engineSupports('BigQuery', f), f).toBe(true)
  }
})

// Databricks 接入之后可以驱动(#255)
test('Databricks is drivable', () => {
  for (const e of ['databricks', 'Databricks', 'Databricks SQL']) {
    expect(engineFamily(e), e).toBe('databricks')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'databricks')).toBe(true)
  for (const f of ['bizQuery', 'schemaDiff', 'execWindow', 'osc'] as const) {
    expect(engineSupports('Databricks', f), f).toBe(false)
  }
  for (const f of ['exec', 'cancel', 'browse', 'explain', 'precheck', 'export', 'review', 'readOnly'] as const) {
    expect(engineSupports('Databricks', f), f).toBe(true)
  }
})

test('非 SQL 引擎不按 SQL 显示,脚本按引擎收扩展名(#319)', () => {
  for (const e of ['MongoDB', 'Redis', 'Elasticsearch', 'DynamoDB', 'Cassandra', 'Azure Cosmos DB']) {
    expect(isSqlEngine(e), e).toBe(false)
  }
  for (const e of ['MySQL', 'PostgreSQL', 'Oracle', 'SQL Server', 'BigQuery', '', 'SomethingNew']) {
    expect(isSqlEngine(e), e).toBe(true)
  }
  expect(engineScriptExts('MongoDB')).toEqual(['.js', '.txt'])
  expect(engineScriptExts('Cassandra')).toEqual(['.cql', '.txt'])
  expect(engineScriptExts('MySQL')).toContain('.sql')
  expect(engineScriptExts('MySQL')).not.toContain('.js')
  expect(engineScriptExts('SomethingNew')).toContain('.sql')
  const all = allScriptExts()
  for (const x of ['.sql', '.pck', '.js', '.redis', '.http', '.json', '.cql', '.txt']) expect(all).toContain(x)
  expect(new Set(all).size).toBe(all.length)
  expect(acceptFor(['.js', '.txt'])).toBe('.js,.txt,text/plain')
})
