// redisShell — the terminal side of Redis (ADR 0043).
//
// Commands are written as in redis-cli: one per line, arguments separated by
// whitespace, "…" with backslash escapes and '…'. The gateway parses, judges and
// runs exactly that (backend gateway/redis_*.go); the terminal only needs to know
// when a line is complete, how the backslash meta-commands translate, and what to
// offer on Tab.

import { engineFamily } from './engines'
import { longestCommonPrefix, type Completion, type CompletionSource } from './sqlComplete'

const isRedis = (engine: string) => engineFamily(engine) === 'redis'

/**
 * redisStatementComplete — like redis-cli, Enter runs the line, unless a quote is
 * still open (the value continues on the next line). Undefined for other engines.
 */
export function redisStatementComplete(full: string, engine: string): boolean | undefined {
  if (!isRedis(engine)) return undefined
  const s = full.trim()
  if (!s) return false
  if (s.startsWith('\\')) return true
  let quote = ''
  for (let i = 0; i < s.length; i++) {
    const ch = s[i]
    if (quote) {
      if (ch === '\\' && (quote === '"' || s[i + 1] === "'")) i++
      else if (ch === quote) quote = ''
    } else if (ch === '"' || ch === "'") {
      quote = ch
    }
  }
  return quote === ''
}

/** A key as one redis-cli argument: bare when it needs no quoting, else "…". */
export function redisArg(s: string): string {
  if (s && /^[^\s"'\\]+$/.test(s)) return s
  return '"' + s.replace(/\\/g, '\\\\').replace(/"/g, '\\"').replace(/\n/g, '\\n') + '"'
}

/** Escape SCAN MATCH wildcards so a typed prefix matches literally. */
const globEscape = (s: string) => s.replace(/[*?[\]\\]/g, (c) => '\\' + c)

/**
 * redisMeta — psql-style meta-commands as Redis commands. What they return is
 * still a command: it goes through the gateway's judgement and audit like one
 * typed by hand. Undefined when the engine is not Redis; null for a meta-command
 * Redis has no equivalent for.
 */
export function redisMeta(verb: string, arg: string, engine: string): { sql: string } | null | undefined {
  if (!isRedis(engine)) return undefined
  const name = arg.trim()
  switch (verb) {
    case 'l': case 'list': return { sql: 'INFO keyspace' }
    case 'dt': return { sql: `SCAN 0 MATCH ${redisArg(name ? (name.includes('*') ? name : globEscape(name) + '*') : '*')} COUNT 1000` }
    case 'du': return { sql: 'ACL LIST' }
    case 'conninfo': return { sql: 'CLIENT INFO' }
    case 'd':
      if (!name) return { sql: 'SCAN 0 COUNT 1000' }
      return { sql: `TYPE ${redisArg(name)}` }
  }
  return null
}

// ---------------------------------------------------------------- Tab 补全

/** Commands offered on Tab — the common ones; the gateway knows the full table. */
const COMMANDS = [
  'GET', 'SET', 'MGET', 'MSET', 'GETRANGE', 'STRLEN', 'APPEND', 'INCR', 'INCRBY', 'DECR', 'DECRBY', 'GETDEL', 'GETEX', 'SETNX', 'SETEX',
  'DEL', 'UNLINK', 'EXISTS', 'TYPE', 'TTL', 'PTTL', 'EXPIRE', 'PEXPIRE', 'PERSIST', 'RENAME', 'COPY', 'DUMP', 'TOUCH',
  'SCAN', 'KEYS', 'DBSIZE', 'RANDOMKEY',
  'HGET', 'HSET', 'HMGET', 'HGETALL', 'HKEYS', 'HVALS', 'HLEN', 'HEXISTS', 'HDEL', 'HINCRBY', 'HSCAN',
  'LRANGE', 'LINDEX', 'LLEN', 'LPUSH', 'RPUSH', 'LPOP', 'RPOP', 'LSET', 'LREM', 'LTRIM', 'LPOS',
  'SMEMBERS', 'SISMEMBER', 'SCARD', 'SADD', 'SREM', 'SSCAN', 'SINTER', 'SUNION', 'SDIFF',
  'ZRANGE', 'ZREVRANGE', 'ZRANGEBYSCORE', 'ZSCORE', 'ZRANK', 'ZCARD', 'ZCOUNT', 'ZADD', 'ZREM', 'ZINCRBY', 'ZSCAN',
  'XRANGE', 'XREVRANGE', 'XLEN', 'XADD', 'XDEL', 'XINFO', 'XPENDING',
  'PFCOUNT', 'PFADD', 'GEOPOS', 'GEODIST', 'GEOSEARCH', 'GEOADD', 'BITCOUNT', 'GETBIT', 'SETBIT',
  'INFO', 'PING', 'TIME', 'ROLE', 'CONFIG', 'CLIENT', 'SLOWLOG', 'MEMORY', 'OBJECT', 'LATENCY', 'COMMAND', 'ACL', 'PUBLISH',
]

/** Subcommands of the container commands. */
const SUBCOMMANDS: Record<string, string[]> = {
  CONFIG: ['GET', 'SET', 'RESETSTAT', 'REWRITE'],
  CLIENT: ['LIST', 'INFO', 'ID', 'GETNAME', 'KILL'],
  SLOWLOG: ['GET', 'LEN', 'RESET'],
  MEMORY: ['USAGE', 'STATS', 'DOCTOR'],
  OBJECT: ['ENCODING', 'FREQ', 'IDLETIME', 'REFCOUNT'],
  LATENCY: ['LATEST', 'HISTORY', 'DOCTOR'],
  COMMAND: ['COUNT', 'DOCS', 'INFO', 'LIST'],
  ACL: ['WHOAMI', 'LIST', 'USERS', 'GETUSER', 'CAT', 'LOG'],
  XINFO: ['STREAM', 'GROUPS', 'CONSUMERS'],
}

/** Commands whose first argument (after any subcommand) is a key. */
const KEY_SUBS = new Set(['MEMORY USAGE', 'OBJECT ENCODING', 'OBJECT FREQ', 'OBJECT IDLETIME', 'OBJECT REFCOUNT', 'XINFO STREAM', 'XINFO GROUPS', 'XINFO CONSUMERS'])
const NOT_KEY = new Set(['SCAN', 'KEYS', 'DBSIZE', 'RANDOMKEY', 'INFO', 'PING', 'TIME', 'ROLE', 'PUBLISH', ...Object.keys(SUBCOMMANDS)])
/** Hash commands whose arguments after the key are fields. */
const HASH_FIELDS = new Set(['HGET', 'HMGET', 'HEXISTS', 'HDEL', 'HSTRLEN', 'HINCRBY', 'HINCRBYFLOAT'])

/**
 * mongoComplete 的 Redis 版:行首补命令,容器命令后补子命令,键的位置补键(浏览树里的键,
 * 「前缀:*」补成「前缀:」),hash 命令的键之后补字段。不认得的位置返回 null(不补);
 * 反斜杠元命令交还给 SQL 的补全(返回 undefined)。
 */
export async function redisComplete(stmt: string, src: CompletionSource, cursor = stmt.length): Promise<Completion | null | undefined> {
  const before = stmt.slice(0, cursor)
  if (before.trimStart().startsWith('\\')) return undefined
  const done = (prefix: string, xs: string[], upper = false): Completion | null => {
    const lower = prefix.toLowerCase()
    let cands = [...new Set(xs)].filter((x) => x.toLowerCase().startsWith(lower)).sort((a, b) => a.localeCompare(b))
    // 敲的是小写就补小写(redis-cli 不分大小写)
    if (upper && prefix && prefix === prefix.toLowerCase()) cands = cands.map((x) => x.toLowerCase())
    if (!cands.length) return null
    if (cands.length === 1) return { replace: prefix.length, text: cands[0], candidates: cands }
    const lcp = longestCommonPrefix(cands)
    return { replace: prefix.length, text: lcp.length > prefix.length ? prefix + lcp.slice(prefix.length) : prefix, candidates: cands }
  }
  const words = before.trimStart().split(/\s+/)
  const prefix = words[words.length - 1]
  if (/["']/.test(prefix)) return null // 引号里不补
  const args = words.slice(0, -1)
  if (args.length === 0) return done(prefix, COMMANDS, true)
  const cmd = args[0].toUpperCase()
  if (SUBCOMMANDS[cmd] && args.length === 1) return done(prefix, SUBCOMMANDS[cmd], true)
  const sub = SUBCOMMANDS[cmd] && args.length > 1 ? `${cmd} ${args[1].toUpperCase()}` : ''
  const keyPos = sub ? (KEY_SUBS.has(sub) ? 2 : -1) : (NOT_KEY.has(cmd) ? -1 : 1)
  if (args.length === keyPos) {
    const keys = (await src.tables('')).map((k) => (k.endsWith(':*') ? k.slice(0, -1) : k))
    return done(prefix, keys)
  }
  if (HASH_FIELDS.has(cmd) && args.length >= 2) return done(prefix, await src.columns(args[1]))
  return null
}
