// mongoShell — the terminal side of MongoDB (ADR 0042).
//
// The gateway parses a subset of mongosh (backend gateway/mongo_parse.go) and
// judges and runs exactly what it parsed; the terminal only needs to know when a
// command has been typed in full, and how the backslash meta-commands translate.

import { engineFamily } from './engines'
import { longestCommonPrefix, type Completion, type CompletionSource } from './sqlComplete'

const isMongo = (engine: string) => engineFamily(engine) === 'mongo'

/**
 * mongoStatementComplete — like mongosh, Enter runs the command once every
 * bracket outside a string or comment is closed (no `;` needed). A trailing `.`
 * or `,` means the user is still writing a chain or an argument list. Undefined
 * for other engines (the caller keeps its own rule).
 */
export function mongoStatementComplete(full: string, engine: string): boolean | undefined {
  if (!isMongo(engine)) return undefined
  const s = full.trim()
  if (!s) return false
  if (s.startsWith('\\')) return true
  let depth = 0
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (ch === '"' || ch === "'" || ch === '`') {
      let j = i + 1
      while (j < s.length && s[j] !== ch) {
        if (s[j] === '\\') j++
        j++
      }
      if (j >= s.length) return false // 字符串没写完
      i = j
    } else if (ch === '/' && s[i + 1] === '/') {
      const nl = s.indexOf('\n', i)
      if (nl < 0) break
      i = nl
    } else if (ch === '/' && s[i + 1] === '*') {
      const end = s.indexOf('*/', i + 2)
      if (end < 0) return false
      i = end + 1
    } else if (ch === '(' || ch === '[' || ch === '{') {
      depth++
    } else if (ch === ')' || ch === ']' || ch === '}') {
      depth--
    }
  }
  if (depth > 0) return false
  const code = s.replace(/\/\/[^\n]*$/, '').trimEnd()
  return !(code.endsWith('.') || code.endsWith(','))
}

/** A collection name, as a JavaScript string literal (quotes and escapes are not kept). */
const collLit = (s: string) => JSON.stringify(s.replace(/[^\w.$\-]/g, ''))

/**
 * mongoMeta — psql-style meta-commands as mongosh commands. What they return is
 * still a command: it goes through the gateway's judgement and audit like one
 * typed by hand. Undefined when the engine is not MongoDB; null for a
 * meta-command MongoDB has no equivalent for.
 */
export function mongoMeta(verb: string, arg: string, engine: string): { sql: string; coll?: string } | null | undefined {
  if (!isMongo(engine)) return undefined
  const name = arg.replace(/[^\w.$\-]/g, '')
  switch (verb) {
    case 'l': case 'list': return { sql: 'show dbs' }
    case 'dt': return { sql: 'show collections' }
    case 'dv': return { sql: 'db.getCollectionInfos({type: "view"})' }
    case 'di': return name ? { sql: `db.getCollection(${collLit(name)}).getIndexes()` } : null
    case 'du': return { sql: 'db.getUsers()' }
    case 'dg': return { sql: 'db.getRoles()' }
    case 'conninfo': return { sql: 'db.runCommand({connectionStatus: 1})' }
    case 'd':
      if (!name) return { sql: 'show collections' }
      return { sql: `db.getCollectionInfos({name: ${collLit(name)}})`, coll: name }
  }
  return null
}

// ---------------------------------------------------------------- Tab 补全

const DB_METHODS = [
  'getCollection', 'getSiblingDB', 'getCollectionNames', 'getCollectionInfos', 'getName', 'stats', 'version',
  'runCommand', 'adminCommand', 'aggregate', 'createCollection', 'createView', 'dropDatabase', 'getUsers', 'getRoles',
  'currentOp', 'serverStatus', 'hostInfo',
]
const COLL_METHODS = [
  'find', 'findOne', 'countDocuments', 'estimatedDocumentCount', 'distinct', 'aggregate',
  'insertOne', 'insertMany', 'updateOne', 'updateMany', 'replaceOne', 'deleteOne', 'deleteMany',
  'findOneAndUpdate', 'findOneAndReplace', 'findOneAndDelete',
  'createIndex', 'createIndexes', 'dropIndex', 'dropIndexes', 'getIndexes', 'drop', 'renameCollection', 'stats',
]
const CURSOR_METHODS = ['sort', 'limit', 'skip', 'projection', 'hint', 'batchSize', 'maxTimeMS', 'collation', 'allowDiskUse', 'explain', 'count', 'pretty', 'toArray']

/**
 * mongoComplete — Tab 补全 mongosh 的写法:`db.` 后是集合与库级方法,`db.集合.` 后是集合方法,
 * `find(…).` 后是游标方法,`{` / `,` 后的键是集合里抽样到的字段,`show` / `use` 后是关键字 / 库名。
 * 不认得的位置返回 null(不补);反斜杠元命令交还给 SQL 的补全(返回 undefined)。
 */
export async function mongoComplete(stmt: string, src: CompletionSource, cursor = stmt.length): Promise<Completion | null | undefined> {
  const before = stmt.slice(0, cursor)
  if (before.trimStart().startsWith('\\')) return undefined
  const done = (prefix: string, xs: string[]): Completion | null => {
    const lower = prefix.toLowerCase()
    const cands = [...new Set(xs)].filter((x) => x.toLowerCase().startsWith(lower)).sort((a, b) => a.localeCompare(b))
    if (!cands.length) return null
    if (cands.length === 1) return { replace: prefix.length, text: cands[0], candidates: cands }
    const lcp = longestCommonPrefix(cands)
    return { replace: prefix.length, text: lcp.length > prefix.length ? prefix + lcp.slice(prefix.length) : prefix, candidates: cands }
  }
  let m: RegExpMatchArray | null
  if ((m = before.match(/^\s*show\s+(\w*)$/i))) return done(m[1], ['dbs', 'databases', 'collections', 'tables'])
  if ((m = before.match(/^\s*use\s+([\w$.-]*)$/i))) return done(m[1], src.databases)
  if ((m = before.match(/getCollection\(\s*["']([\w$.-]*)$/))) return done(m[1], await src.tables(''))
  if ((m = before.match(/(?:^|[^\w$.])db\.([\w$]*)$/))) return done(m[1], [...(await src.tables('')), ...DB_METHODS])
  if ((m = before.match(/(?:^|[^\w$.])db\.(?:getCollection\(\s*["'][\w$.-]+["']\s*\)|[\w$]+)\.([\w$]*)$/))) return done(m[1], COLL_METHODS)
  if ((m = before.match(/\)\s*\.([\w$]*)$/))) return done(m[1], CURSOR_METHODS)
  if ((m = before.match(/[{,]\s*([\w$]*)$/))) {
    const coll = before.match(/(?:^|[^\w$.])db\.(?:getCollection\(\s*["']([\w$.-]+)["']\s*\)|([\w$]+))\./)
    const name = coll?.[1] ?? coll?.[2]
    if (!name) return null
    return done(m[1], await src.columns(name))
  }
  return null
}
