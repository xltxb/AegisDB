// dynamoShell — the terminal side of DynamoDB (ADR 0045).
//
// Two ways to write a command: PartiQL (SELECT / INSERT / UPDATE / DELETE), which
// runs at a trailing `;` like SQL, and "API name + JSON parameters" (DescribeTable
// {"TableName": "orders"}), which runs once its JSON closes. The gateway parses,
// judges and runs exactly that (backend gateway/dynamo_*.go).

import { engineFamily } from './engines'
import { longestCommonPrefix, type Completion, type CompletionSource } from './sqlComplete'

const isDynamo = (engine: string) => engineFamily(engine) === 'dynamodb'

const PARTIQL = /^\s*(select|insert|update|delete|exists)\b/i

/** API names the gateway runs (backend dynamoAPIs). */
export const DYNAMO_APIS = [
  'ListTables', 'DescribeTable', 'DescribeTimeToLive', 'DescribeContinuousBackups', 'ListTagsOfResource', 'DescribeLimits',
  'ListBackups', 'DescribeBackup', 'ListGlobalTables', 'DescribeGlobalTable', 'DescribeGlobalTableSettings', 'ListExports',
  'DescribeExport', 'ListImports', 'DescribeImport', 'DescribeKinesisStreamingDestination', 'DescribeContributorInsights',
  'ListContributorInsights', 'DescribeTableReplicaAutoScaling', 'GetResourcePolicy', 'DescribeEndpoints',
  'GetItem', 'BatchGetItem', 'Query', 'Scan', 'TransactGetItems',
  'PutItem', 'UpdateItem', 'DeleteItem', 'BatchWriteItem', 'TransactWriteItems',
  'CreateTable', 'UpdateTable', 'DeleteTable', 'UpdateTimeToLive', 'UpdateContinuousBackups', 'TagResource', 'UntagResource',
  'CreateBackup', 'DeleteBackup', 'RestoreTableFromBackup', 'RestoreTableToPointInTime', 'CreateGlobalTable', 'UpdateGlobalTable',
  'UpdateGlobalTableSettings', 'ExportTableToPointInTime', 'ImportTable', 'EnableKinesisStreamingDestination',
  'DisableKinesisStreamingDestination', 'UpdateKinesisStreamingDestination', 'UpdateContributorInsights',
  'UpdateTableReplicaAutoScaling', 'PutResourcePolicy', 'DeleteResourcePolicy',
  'ExecuteStatement', 'BatchExecuteStatement', 'ExecuteTransaction',
]

/**
 * dynamoStatementComplete — PartiQL runs at a trailing `;` (outside strings);
 * an API call runs once its JSON parameters close (a bare `ListTables` runs
 * straight away). Undefined for other engines.
 */
export function dynamoStatementComplete(full: string, engine: string): boolean | undefined {
  if (!isDynamo(engine)) return undefined
  const s = full.trim()
  if (!s) return false
  if (s.startsWith('\\')) return true
  let depth = 0
  let quote = ''
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (quote) {
      if (ch === '\\' && quote === '"') i++
      else if (ch === quote) quote = ''
    } else if (ch === '"' || ch === "'") quote = ch
    else if (ch === '{' || ch === '[' || ch === '(') depth++
    else if (ch === '}' || ch === ']' || ch === ')') depth--
  }
  if (quote || depth > 0) return false
  if (PARTIQL.test(s)) return s.endsWith(';')
  return !/[,:]$/.test(s)
}

/** A table name as a JSON string (characters a table name cannot have are dropped). */
const tableLit = (s: string) => JSON.stringify(s.replace(/[^\w.\-]/g, ''))

/**
 * dynamoMeta — psql-style meta-commands as DynamoDB API calls. What they return is
 * still a command: it goes through the gateway's judgement and audit like one typed
 * by hand. Undefined when the engine is not DynamoDB; null for a meta-command
 * DynamoDB has no equivalent for.
 */
export function dynamoMeta(verb: string, arg: string, engine: string): { sql: string } | null | undefined {
  if (!isDynamo(engine)) return undefined
  const name = arg.trim()
  switch (verb) {
    case 'l': case 'list': case 'dt': return { sql: 'ListTables' }
    case 'd': return name ? { sql: `DescribeTable {"TableName": ${tableLit(name)}}` } : { sql: 'ListTables' }
    case 'conninfo': return { sql: 'DescribeEndpoints' }
  }
  return null
}

/**
 * Tab 补全:行首补 API 名(PartiQL 的关键字交还给 SQL 的补全);JSON 参数里 "TableName": " 之后补表名,
 * 其余位置的 JSON 不补。反斜杠元命令与 PartiQL 交还给 SQL 的补全(返回 undefined)。
 */
export async function dynamoComplete(stmt: string, src: CompletionSource, cursor = stmt.length): Promise<Completion | null | undefined> {
  const before = stmt.slice(0, cursor)
  if (before.trimStart().startsWith('\\') || PARTIQL.test(before)) return undefined
  const done = (prefix: string, xs: string[]): Completion | null => {
    const lower = prefix.toLowerCase()
    const cands = [...new Set(xs)].filter((x) => x.toLowerCase().startsWith(lower)).sort((a, b) => a.localeCompare(b))
    if (!cands.length) return null
    if (cands.length === 1) return { replace: prefix.length, text: cands[0], candidates: cands }
    const lcp = longestCommonPrefix(cands)
    return { replace: prefix.length, text: lcp.length > prefix.length ? prefix + lcp.slice(prefix.length) : prefix, candidates: cands }
  }
  let m: RegExpMatchArray | null
  if ((m = before.match(/^\s*([A-Za-z]*)$/))) {
    // 敲的是小写开头:可能是 PartiQL 的关键字,两边都给
    const sql = m[1] && m[1] === m[1].toLowerCase() ? ['select', 'insert', 'update', 'delete'] : []
    return done(m[1], [...DYNAMO_APIS, ...sql])
  }
  if ((m = before.match(/"(?:TableName|TargetTableName|SourceTableName)"\s*:\s*"([\w.\-]*)$/))) return done(m[1], await src.tables(''))
  return null
}
