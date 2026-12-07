// esShell — the terminal side of Elasticsearch (ADR 0044).
//
// Commands are written as in Kibana Dev Tools: "METHOD path[?params]" followed by an
// optional JSON body, or SELECT … for the SQL API. The gateway parses, judges and
// runs exactly that (backend gateway/es_*.go); the terminal only needs to know when
// a command is complete, how the backslash meta-commands translate, and what to
// offer on Tab.

import { engineFamily } from './engines'
import { longestCommonPrefix, type Completion, type CompletionSource } from './sqlComplete'

const isES = (engine: string) => engineFamily(engine) === 'elasticsearch'

const SQL_SHORT = /^\s*(select|show|describe|desc)\b/i
const NDJSON_API = /^\s*\S+\s+\S*\b_(bulk|msearch|msearch_template)\b/i

/**
 * esStatementComplete — when Enter runs the command:
 *   - SELECT / SHOW / DESCRIBE (the SQL API shorthand) run at a trailing `;`;
 *   - _bulk / _msearch (one JSON per line) run at an empty line;
 *   - anything else runs once every bracket and string of the JSON body is closed —
 *     a request line on its own runs straight away, so a body starts on that line
 *     (`POST /orders/_search {`) and continues below.
 * Undefined for other engines.
 */
export function esStatementComplete(full: string, engine: string): boolean | undefined {
  if (!isES(engine)) return undefined
  const s = full.trim()
  if (!s) return false
  if (s.startsWith('\\')) return true
  if (SQL_SHORT.test(s)) return s.endsWith(';')
  if (NDJSON_API.test(s)) return s.includes('\n') && /\n[ \t]*$/.test(full)
  let depth = 0
  let inStr = false
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (inStr) {
      if (ch === '\\') i++
      else if (ch === '"') inStr = false
    } else if (ch === '"') inStr = true
    else if (ch === '{' || ch === '[') depth++
    else if (ch === '}' || ch === ']') depth--
  }
  if (inStr || depth > 0) return false
  return !/[,:]$/.test(s)
}

/** An index name as a path segment: whatever could break out of the segment is dropped. */
const segment = (s: string) => s.replace(/[\s/?#\\"'<>|]/g, '')

/**
 * esMeta — psql-style meta-commands as Elasticsearch requests. What they return is
 * still a command: it goes through the gateway's judgement and audit like one typed
 * by hand. Undefined when the engine is not Elasticsearch; null for a meta-command
 * Elasticsearch has no equivalent for.
 */
export function esMeta(verb: string, arg: string, engine: string): { sql: string } | null | undefined {
  if (!isES(engine)) return undefined
  const name = segment(arg.trim())
  const indices = 'GET /_cat/indices?h=index,health,status,docs.count,store.size&s=index'
  switch (verb) {
    case 'l': case 'list': case 'dt':
      return { sql: name ? indices.replace('/_cat/indices', `/_cat/indices/${name}*`) : indices }
    case 'dv': return { sql: 'GET /_cat/aliases?h=alias,index&s=alias' }
    case 'di': return name ? { sql: `GET /_cat/shards/${name}?h=index,shard,prirep,state,docs,store,node` } : null
    case 'du': return { sql: 'GET /_security/user' }
    case 'conninfo': return { sql: 'GET /_security/_authenticate' }
    case 'd': return name ? { sql: `GET /${name}/_mapping` } : { sql: indices }
  }
  return null
}

// ---------------------------------------------------------------- Tab 补全

const METHODS = ['GET', 'POST', 'PUT', 'DELETE', 'HEAD']

/** Endpoints offered after an index (or at the root, together with indices). */
const INDEX_APIS = [
  '_search', '_count', '_doc', '_mapping', '_settings', '_alias', '_update_by_query', '_delete_by_query', '_bulk',
  '_mget', '_msearch', '_refresh', '_stats', '_field_caps', '_explain', '_validate', '_update', '_create', '_source',
]
const ROOT_APIS = [
  ...INDEX_APIS, '_cat', '_cluster', '_nodes', '_sql', '_tasks', '_security', '_aliases', '_reindex', '_ingest',
  '_index_template', '_data_stream', '_snapshot', '_query', '_eql', '_async_search', '_pit', '_analyze', '_scripts',
]
const SUB_APIS: Record<string, string[]> = {
  _cat: ['indices', 'aliases', 'shards', 'nodes', 'health', 'count', 'allocation', 'templates', 'tasks', 'segments'],
  _cluster: ['health', 'state', 'stats', 'settings', 'allocation'],
  _nodes: ['stats', 'info', 'hot_threads', 'usage'],
  _security: ['_authenticate', 'user', 'role', 'role_mapping', 'api_key', 'privilege'],
  _sql: ['translate', 'close'],
}

/**
 * Tab 补全:行首补方法;路径补索引与端点(/索引/ 之后补索引的端点,/_cat/ 一类补子端点);
 * 请求体里 `"` 之后补这个索引 mapping 里的字段。不认得的位置返回 null(不补);
 * 反斜杠元命令与 SQL 的简写交还给 SQL 的补全(返回 undefined)。
 */
export async function esComplete(stmt: string, src: CompletionSource, cursor = stmt.length): Promise<Completion | null | undefined> {
  const before = stmt.slice(0, cursor)
  if (before.trimStart().startsWith('\\') || SQL_SHORT.test(before)) return undefined
  const done = (prefix: string, xs: string[], upper = false): Completion | null => {
    const lower = prefix.toLowerCase()
    let cands = [...new Set(xs)].filter((x) => x.toLowerCase().startsWith(lower)).sort((a, b) => a.localeCompare(b))
    if (upper && prefix && prefix === prefix.toLowerCase()) cands = cands.map((x) => x.toLowerCase())
    if (!cands.length) return null
    if (cands.length === 1) return { replace: prefix.length, text: cands[0], candidates: cands }
    const lcp = longestCommonPrefix(cands)
    return { replace: prefix.length, text: lcp.length > prefix.length ? prefix + lcp.slice(prefix.length) : prefix, candidates: cands }
  }
  const firstLine = before.split('\n')[0]
  let m: RegExpMatchArray | null
  if (!before.includes('\n') && (m = firstLine.match(/^\s*(\w*)$/))) return done(m[1], METHODS, true)
  if (!before.includes('\n') && (m = firstLine.match(/^\s*\w+\s+(\/?)([^\s?]*)$/))) {
    const segs = m[2].split('/')
    const prefix = segs[segs.length - 1]
    const prev = segs.slice(0, -1).filter(Boolean)
    if (prev.length === 0) return done(prefix, [...(await src.tables('')), ...ROOT_APIS])
    const last = prev[prev.length - 1]
    if (SUB_APIS[last]) return done(prefix, SUB_APIS[last])
    if (prev.length === 1 && !last.startsWith('_')) return done(prefix, INDEX_APIS)
    return null
  }
  // 请求体里的字段名
  if (before.includes('{') && (m = before.match(/"([\w.]*)$/))) {
    const idx = firstLine.match(/^\s*\w+\s+\/?([^\s/?_][^\s/?]*)/)?.[1]
    if (!idx || /[*,]/.test(idx)) return null
    return done(m[1], await src.columns(idx))
  }
  return null
}
