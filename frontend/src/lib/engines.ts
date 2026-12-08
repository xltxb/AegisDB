// engines — the database types the console offers, and the wire protocol each
// one speaks.
//
// The catalogue itself is engineCatalogue.ts, generated from the backend's
// (backend/internal/engines) by `go test ./internal/engines -run
// TestFrontendCatalogue -update`; the backend test fails when the file drifts.
// It carries each engine's id, label, family, default port and connection
// fields (ADR 0026), plus label samples that resolveEngine must resolve the way
// the backend does. Keeping the two in step matters: the
// console must never offer an engine the gateway cannot execute against, because
// such a connection saves without complaint and then behaves as a SIMULATED one
// — the operator believes an instance is attached when nothing is.
//
// Code that needs to know an engine's protocol asks engineFamily() rather than
// matching the label itself: hand-written regexes drifted (PolarDB for
// PostgreSQL was "MySQL" to the terminal, a bare "aurora" was not).
//
// Non-SQL engines need their own judgement model, not just a dropdown entry: the
// risk engine reads SQL, and an unrecognised verb must never resolve to READ
// (`db.orders.drop()` judged a harmless read). MongoDB has one (backend
// gateway/mongo_*.go, ADR 0042), and so do Redis (gateway/redis_*.go, ADR 0043) and
// Elasticsearch (gateway/es_*.go, ADR 0044) DynamoDB (gateway/dynamo_*.go, ADR 0045)
// Cassandra (gateway/cql_*.go, ADR 0046) and Cosmos DB (gateway/cosmos_*.go, ADR 0047).

import { catalogue } from './engineCatalogue'

/** Wire protocols the gateway can speak; '' means "not drivable". */
export type EngineFamily = 'mysql' | 'postgres' | 'oracle' | 'mssql' | 'clickhouse' | 'snowflake' | 'trino' | 'hive' | 'spanner' | 'bigquery' | 'databricks' | 'mongo' | 'redis' | 'elasticsearch' | 'dynamodb' | 'cassandra' | 'cosmosdb' | ''

/** Where a connection field is kept (backend engines.Store, ADR 0026). */
export type FieldStore = 'column' | 'option' | 'secret'

/** One input of a connection form, as the backend catalogue defines it. */
export interface EngineField {
  key: string
  store: FieldStore
  kind: 'text' | 'number' | 'password' | 'json'
  required?: boolean
  /** Says where credentials are sent: changing it means entering them again. */
  locates?: boolean
}

/** A catalogue entry, offered or not (engineCatalogue.ts). */
export interface EngineEntry {
  id: string
  label: string
  family: string
  defaultPort: number
  offered: boolean
  credential: string
  fields: EngineField[]
  /** What the gateway can do with it (backend engines.Feature, ADR 0028). */
  features: EngineFeature[]
  /** Script file extensions this engine accepts (backend engines.ScriptExts, #319). */
  scriptExts: string[]
}

/** A gateway feature an engine may or may not have (backend engines.Feature). */
export type EngineFeature =
  | 'exec' | 'cancel' | 'browse' | 'explain' | 'precheck' | 'export'
  | 'bizQuery' | 'schemaDiff' | 'review' | 'execWindow' | 'readOnly' | 'osc' | 'inspect'

export interface EngineOption {
  /** Canonical id stored on the connection and accepted by the CSV importer. */
  id: string
  /** What the dropdown shows. */
  label: string
  family: Exclude<EngineFamily, ''>
}

/** Every catalogue entry, generated from the backend (see engineCatalogue.ts). */
export const CATALOGUE: EngineEntry[] = catalogue.engines as EngineEntry[]

const DRIVABLE = new Set<string>(['mysql', 'postgres', 'oracle', 'mssql', 'clickhouse', 'snowflake', 'trino', 'hive', 'spanner', 'bigquery', 'databricks', 'mongo', 'redis', 'elasticsearch', 'dynamodb', 'cassandra', 'cosmosdb'])

/** The engines the console offers, in dropdown order. */
export const ENGINES: EngineOption[] = CATALOGUE
  .filter((e) => e.offered)
  .map((e) => ({ id: e.id, label: e.label, family: e.family as EngineOption['family'] }))

/** The shape of a connection to an unrecognised label (backend StandardFields). */
const STANDARD = CATALOGUE.find((e) => e.id === 'mysql')!.fields

const byId = (id: string) => CATALOGUE.find((e) => e.id === id)

/** resolveEngine maps any engine label — canonical id or free text stored on an
 *  existing connection — to its catalogue entry, exactly as the backend's
 *  engines.Resolve does (a unit test checks the samples in engineCatalogue.ts).
 *  Order matters: a label can contain more than one product word. Undefined for
 *  a label the catalogue does not know. */
export function resolveEngine(label: string): EngineEntry | undefined {
  const e = (label || '').toLowerCase().trim()
  const has = (...w: string[]) => w.some((x) => e.includes(x))
  if (!e) return undefined
  // OceanBase 的 Oracle 模式是私有协议,MySQL 与 Oracle 驱动都连不上:认不出
  if (has('oceanbase')) return has('oracle') ? undefined : byId('oceanbase')
  if (has('oracle')) return byId('oracle')
  if (has('mongo')) return byId('mongodb')
  // ClickHouse 也开 MySQL / PostgreSQL 兼容端口,标签里可能带着这两个词:先认它
  if (has('clickhouse')) return byId('clickhouse')
  if (has('snowflake')) return byId('snowflake')
  // Starburst 是 Trino 的商业发行版
  if (has('trino', 'starburst')) return byId('trino')
  if (has('hive')) return byId('hive')
  if (has('spanner')) return byId('spanner')
  if (has('bigquery')) return byId('bigquery')
  if (has('dynamo')) return byId('dynamodb')
  if (has('redis', 'valkey')) return byId('redis')
  if (has('cosmos')) return byId('cosmosdb')
  if (has('cassandra', 'scylla')) return byId('cassandra')
  if (has('elasticsearch', 'elastic search', 'opensearch')) return byId('elasticsearch')
  if (has('databricks')) return byId('databricks')
  // PolarDB / Aurora 各有 PostgreSQL 版:PG 标记先认
  // CockroachDB 走 PostgreSQL 协议;标签里写了 PostgreSQL 也是它
  if (has('cockroach', 'crdb')) return byId('cockroachdb')
  // Redshift 同样走 PostgreSQL 协议(8.0 基线)
  if (has('redshift')) return byId('redshift')
  if (has('postgre', 'dws', 'gauss')) {
    if (has('dws', 'gauss')) return byId('dws')
    if (has('polardb')) return byId('polardb-postgres')
    return byId('postgres')
  }
  if (has('tidb')) return byId('tidb')
  if (has('mariadb')) return byId('mariadb')
  if (has('starrocks')) return byId('starrocks')
  if (has('doris', 'selectdb', 'velodb')) return byId('doris')
  if (has('aurora')) return byId('aurora')
  if (has('polardb')) return byId('polardb')
  if (has('mysql')) return byId('mysql')
  // 放在最后:"MySQL Server"、"PostgreSQL Server" 里也有 "sql server"
  if (has('sql server', 'sqlserver', 'mssql', 'azure sql', 't-sql', 'tsql')) return byId('mssql')
  return undefined
}

/** engineFamily resolves a label to the wire protocol the gateway speaks for
 *  it, '' when it cannot drive it. */
export function engineFamily(engine: string): EngineFamily {
  const f = resolveEngine(engine)?.family ?? ''
  return DRIVABLE.has(f) ? (f as EngineFamily) : ''
}

/** The fields of a connection to this engine (the standard five for an
 *  unrecognised label, as on the backend). */
export const engineFields = (engine: string): EngineField[] => resolveEngine(engine)?.fields ?? STANDARD

/** The port assumed when none is written. */
export const engineDefaultPort = (engine: string): number => resolveEngine(engine)?.defaultPort || 3306

/** Whether the gateway can actually execute against this engine. */
export const isDrivable = (engine: string) => engineFamily(engine) !== ''

/** engineSupports reports whether a connection's engine has a feature (the
 *  backend's capability matrix, ADR 0028): the console hides an entry the
 *  gateway would refuse, rather than letting it fail when clicked. A label the
 *  catalogue does not know (an old connection, a blank engine) keeps every
 *  entry, as on the backend, which leaves such connections to their old path. */
export function engineSupports(engine: string, feature: EngineFeature): boolean {
  const e = resolveEngine(engine)
  return !e || e.features.includes(feature)
}

/** Dropdown labels, in catalogue order. */
export const engineLabels = () => ENGINES.map((e) => e.label)

/** The catalogue entry whose label matches, for mapping a picked label back. */
export const engineByLabel = (label: string) => ENGINES.find((e) => e.label === label)

/** A display name for grouping: the catalogue label when recognised, else the
 *  stored text so an unknown engine still groups under something meaningful. */
export function engineDisplay(engine: string): string {
  const e = (engine || '').toLowerCase()
  // 先认具体产品(Aurora MySQL、PolarDB MySQL 里都含 mysql,不该归到 MySQL 那一组)
  const hit = ENGINES.find((o) => o.id !== 'mysql' && e.includes(o.id)) || ENGINES.find((o) => e.includes(o.id))
    || ENGINES.find((o) => engineFamily(engine) === o.family)
  return hit ? hit.label : engine || '—'
}

/** Families whose commands are not SQL (backend gateway.nonSQL). */
const NON_SQL_FAMILIES = new Set(['mongo', 'redis', 'elasticsearch', 'dynamodb', 'cassandra', 'cosmosdb'])

/** isSqlEngine: false for the non-SQL engines (MongoDB, Redis, Elasticsearch,
 *  DynamoDB, Cassandra, Cosmos DB), whose commands get no SQL highlighting and
 *  no "SQL" wording. An unknown label counts as SQL, as before. */
export function isSqlEngine(engine: string): boolean {
  return !NON_SQL_FAMILIES.has(resolveEngine(engine)?.family ?? '')
}

/** The script file extensions an engine accepts (#319); an unknown label gets
 *  the SQL list. */
export function engineScriptExts(engine: string): string[] {
  return resolveEngine(engine)?.scriptExts ?? CATALOGUE.find((e) => e.id === 'mysql')?.scriptExts ?? ['.sql', '.txt']
}

/** Every extension any engine accepts: the upload page, which does not know the
 *  target yet, takes these (the backend checks the engine at scan time). */
export function allScriptExts(): string[] {
  return [...new Set(CATALOGUE.flatMap((e) => e.scriptExts))].sort()
}

/** The accept= attribute for a file input taking these extensions. */
export const acceptFor = (exts: string[]) => [...exts, 'text/plain'].join(',')
