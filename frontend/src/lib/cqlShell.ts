// cqlShell — the terminal side of Cassandra (ADR 0046).
//
// CQL reads like SQL, so completion is the SQL one (keywords, keyspaces, tables,
// columns). What differs: a statement runs at a trailing `;` outside strings and
// comments, except that BEGIN BATCH … runs only at APPLY BATCH; — the statements
// inside a batch carry their own semicolons. The gateway parses, judges and runs
// exactly that (backend gateway/cql_*.go).

import { engineFamily } from './engines'

const isCassandra = (engine: string) => engineFamily(engine) === 'cassandra'

/** Strip strings, $$…$$ bodies and comments, leaving the statement's skeleton. */
function skeleton(s: string): string {
  return s
    .replace(/\$\$[\s\S]*?\$\$/g, "''")
    .replace(/'(?:[^']|'')*'/g, "''")
    .replace(/"(?:[^"]|"")*"/g, '""')
    .replace(/\/\*[\s\S]*?\*\//g, ' ')
    .replace(/(--|\/\/)[^\n]*/g, ' ')
}

/** cqlStatementComplete — Undefined for other engines. */
export function cqlStatementComplete(full: string, engine: string): boolean | undefined {
  if (!isCassandra(engine)) return undefined
  const s = full.trim()
  if (!s) return false
  if (s.startsWith('\\')) return true
  // 字符串、$$、块注释没合上:接着输
  if ((s.match(/\$\$/g)?.length ?? 0) % 2 === 1) return false
  const sk = skeleton(s).trim()
  if (/'|"|\/\*/.test(sk.replace(/''|""/g, ''))) return false
  if (/^BEGIN\s+((UNLOGGED|COUNTER|LOGGED)\s+)?BATCH\b/i.test(sk)) return /\bAPPLY\s+BATCH\s*;$/i.test(sk)
  return sk.endsWith(';')
}

/** A CQL name: bare when it can be, else double-quoted. */
const cqlName = (s: string) => s.split('.').map((p) => (/^[a-z_][a-z0-9_]*$/.test(p) ? p : `"${p.replace(/"/g, '""')}"`)).join('.')

/**
 * cqlMeta — psql-style meta-commands as CQL. What they return is still a command:
 * it goes through the gateway's judgement and audit like one typed by hand.
 * Undefined when the engine is not Cassandra; null for a meta-command Cassandra has
 * no equivalent for.
 */
export function cqlMeta(verb: string, arg: string, engine: string): { sql: string } | null | undefined {
  if (!isCassandra(engine)) return undefined
  const name = arg.trim().replace(/[^\w.]/g, '')
  switch (verb) {
    case 'l': case 'list': case 'dn': return { sql: 'DESCRIBE KEYSPACES' }
    case 'dt': return { sql: 'DESCRIBE TABLES' }
    case 'd': return name ? { sql: `DESCRIBE TABLE ${cqlName(name)}` } : { sql: 'DESCRIBE TABLES' }
    case 'du': case 'dg': return { sql: 'LIST ROLES' }
    case 'conninfo': return { sql: 'SELECT cluster_name, release_version, data_center FROM system.local' }
  }
  return null
}
