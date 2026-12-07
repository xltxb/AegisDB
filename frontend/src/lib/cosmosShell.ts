// cosmosShell — the terminal side of Azure Cosmos DB (ADR 0047).
//
// Two ways to write a command: a SELECT query whose FROM names the container
// (`SELECT * FROM orders o WHERE o.userId = 'u1'`), which runs at a trailing `;`
// like SQL, and "operation name + JSON parameters" (ReadItem {"container": …}),
// which runs once its JSON closes. The gateway parses, judges and runs exactly that
// (backend gateway/cosmos_*.go).

import { engineFamily } from './engines'
import { longestCommonPrefix, type Completion, type CompletionSource } from './sqlComplete'

const isCosmos = (engine: string) => engineFamily(engine) === 'cosmosdb'

const QUERY = /^\s*select\b/i

/** Operations the gateway runs (backend cosmosOps). */
export const COSMOS_OPS = [
  'ReadItem', 'ListContainers', 'ReadContainer', 'ReadThroughput',
  'CreateItem', 'UpsertItem', 'ReplaceItem', 'PatchItem', 'DeleteItem',
  'CreateContainer', 'ReplaceContainer', 'DeleteContainer', 'ReplaceThroughput',
]

/** cosmosStatementComplete — Undefined for other engines. */
export function cosmosStatementComplete(full: string, engine: string): boolean | undefined {
  if (!isCosmos(engine)) return undefined
  const s = full.trim()
  if (!s) return false
  if (s.startsWith('\\')) return true
  let depth = 0
  let quote = ''
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (quote) {
      if (ch === '\\') i++
      else if (ch === quote) quote = ''
    } else if (ch === '"' || ch === "'") quote = ch
    else if (ch === '{' || ch === '[' || ch === '(') depth++
    else if (ch === '}' || ch === ']' || ch === ')') depth--
  }
  if (quote || depth > 0) return false
  if (QUERY.test(s)) return s.endsWith(';')
  return !/[,:]$/.test(s)
}

/** A container name as a JSON string (characters a container name cannot have are dropped). */
const containerLit = (s: string) => JSON.stringify(s.replace(/[^\w.\-]/g, ''))

/**
 * cosmosMeta — psql-style meta-commands as Cosmos DB operations. What they return is
 * still a command: it goes through the gateway's judgement and audit like one typed
 * by hand. Undefined when the engine is not Cosmos DB; null for a meta-command it
 * has no equivalent for.
 */
export function cosmosMeta(verb: string, arg: string, engine: string): { sql: string } | null | undefined {
  if (!isCosmos(engine)) return undefined
  const name = arg.trim()
  switch (verb) {
    case 'l': case 'list': case 'dt': return { sql: 'ListContainers' }
    case 'd': return name ? { sql: `ReadContainer {"container": ${containerLit(name)}}` } : { sql: 'ListContainers' }
  }
  return null
}

/**
 * Tab 补全:行首补操作名(小写开头时也给 select);JSON 参数里 "container": " 之后补容器名。
 * 反斜杠元命令与 SELECT 查询交还给 SQL 的补全(返回 undefined;FROM 之后补的表就是容器)。
 */
export async function cosmosComplete(stmt: string, src: CompletionSource, cursor = stmt.length): Promise<Completion | null | undefined> {
  const before = stmt.slice(0, cursor)
  if (before.trimStart().startsWith('\\') || QUERY.test(before)) return undefined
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
    const sql = m[1] && m[1] === m[1].toLowerCase() ? ['select'] : []
    return done(m[1], [...COSMOS_OPS, ...sql])
  }
  if ((m = before.match(/"container"\s*:\s*"([\w.\-]*)$/))) return done(m[1], await src.tables(''))
  return null
}
