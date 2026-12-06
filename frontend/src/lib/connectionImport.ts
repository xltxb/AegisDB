// connectionImport — parse a CSV sheet of instances into rows the connections
// API can create.
//
// Importing is a bulk privileged action: each row becomes a real instance the
// gateway will proxy commands to. Parsing and validation therefore happen here,
// as pure logic, so they can be tested and so the whole sheet is checked BEFORE
// anything is created — a sheet that is half-applied and then fails leaves the
// estate in a state nobody asked for.
//
// The server still validates every row (environment whitelist,
// credential encryption). This is the earlier, friendlier gate, not a substitute:
// it reports the offending LINE so a long sheet can be corrected in one pass.

/**
 * The environments accepted when no list is supplied — the four built-ins.
 *
 * Environments are rows an administrator creates, so the real list is whatever
 * `tbl_environment` holds; callers pass it in (see parseConnectionImport). This
 * constant is only the fallback for a caller that has none loaded, and it stays
 * deliberately narrow: accepting anything would move the first real check to the
 * server, after some rows of the sheet had already been created.
 */
export const IMPORT_ENVS = ['prod', 'gli', 'staging', 'dev'] as const

export interface ImportRow {
  /** 1-based line in the pasted text, so a server-side failure can point at it. */
  line: number
  name: string
  engine: string
  env: string
  host: string
  database: string
  username: string
  password: string
  /** Engine parameters (account, region…), from the columns named after them. */
  options: Record<string, string>
  /** The engine's long credential (service-account JSON, access key, token). */
  secret: string
}

export interface ImportError {
  /** 1-based line in the pasted text, header included, so the user can find it. */
  line: number
  message: string
}

export interface ImportParse {
  rows: ImportRow[]
  errors: ImportError[]
}

/** Columns without which a row cannot describe an instance. Which of the rest a
 *  row needs depends on its engine (ADR 0026): BigQuery has no host, but needs a
 *  project and a service-account key. */
const REQUIRED = ['name', 'engine', 'env'] as const
/** Engine parameters, as columns named after them (account, region, …). */
const OPTION_COLUMNS = [...new Set(CATALOGUE.flatMap((e) => e.fields.filter((f) => f.store === 'option').map((f) => f.key)))]
/** Every column the importer understands; anything else is ignored — including the
 *  `policy` column of older sheets, which never took part in any judgement. */
const KNOWN = [...REQUIRED, 'host', 'database', 'username', 'password', 'secret', ...OPTION_COLUMNS]

/** A ready-to-edit example, also used as the UI's "download template". */
export const IMPORT_TEMPLATE = [
  'name,engine,env,host,database,username,password',
  'orders-primary,mysql,prod,10.20.3.12:3306,orders,app_ro,change-me',
  'analytics-read,postgres,dev,10.20.3.13:5432,analytics,readonly,change-me',
].join('\n')

/** splitCsvLine handles quoted fields and doubled quotes inside them, which any
 *  sheet exported from Excel/Sheets will contain (a password may hold a comma). */
function splitCsvLine(line: string): string[] {
  const out: string[] = []
  let cur = ''
  let quoted = false
  for (let i = 0; i < line.length; i++) {
    const ch = line[i]
    if (quoted) {
      if (ch === '"') {
        if (line[i + 1] === '"') { cur += '"'; i++ } // doubled quote = literal "
        else quoted = false
      } else cur += ch
      continue
    }
    if (ch === '"') { quoted = true; continue }
    if (ch === ',') { out.push(cur); cur = ''; continue }
    cur += ch
  }
  out.push(cur)
  return out.map((f) => f.trim())
}

/**
 * @param envs the environment codes an instance may be placed in. Pass the live
 *   list; omitting it falls back to the four built-ins (IMPORT_ENVS). An empty
 *   array is treated as "not loaded" and falls back too, so a failed fetch
 *   cannot turn into a sheet that rejects every row.
 */
export function parseConnectionImport(text: string, envs?: readonly string[]): ImportParse {
  const errors: ImportError[] = []
  const rows: ImportRow[] = []
  const validEnvs: readonly string[] = envs && envs.length ? envs : IMPORT_ENVS

  const rawLines = text.split(/\r?\n/)
  const firstIdx = rawLines.findIndex((l) => l.trim() !== '')
  if (firstIdx < 0) return { rows, errors } // nothing pasted yet — not an error

  const header = splitCsvLine(rawLines[firstIdx]).map((h) => h.toLowerCase())
  const missing = REQUIRED.filter((c) => !header.includes(c))
  if (missing.length) {
    return {
      rows,
      errors: [{ line: firstIdx + 1, message: tr('ciMissingCols', { cols: missing.join(', ') }) }],
    }
  }
  // 表头不分大小写(参数列名是 accessKeyId、httpPath 这样的驼峰,表格软件里常被改写)
  const columnAt = (name: string) => header.indexOf(name.toLowerCase())

  for (let i = firstIdx + 1; i < rawLines.length; i++) {
    const raw = rawLines[i]
    if (raw.trim() === '') continue
    const line = i + 1
    const cells = splitCsvLine(raw)
    const get = (name: string) => {
      const at = columnAt(name)
      return at >= 0 ? (cells[at] ?? '') : ''
    }

    const row: ImportRow = {
      line,
      name: get('name'), engine: get('engine').toLowerCase(), env: get('env').toLowerCase(),
      host: get('host'),
      database: get('database'), username: get('username'), password: get('password'),
      options: {}, secret: get('secret'),
    }

    const blank: string[] = REQUIRED.filter((c) => !String(row[c as keyof ImportRow]).trim())
    // 其余的列按引擎的字段定义:用到的必填项不能空,用不到的列不能有值(填了却被丢掉,导进去的就不是表里那台)。
    const fields = engineFields(row.engine)
    const used = new Set(fields.map((f) => f.key))
    const unused: string[] = []
    const cell = (key: string) => (key === 'secret' ? row.secret : OPTION_COLUMNS.includes(key) ? get(key) : String(row[key as keyof ImportRow] ?? ''))
    for (const key of ['host', 'database', 'username', 'password', 'secret', ...OPTION_COLUMNS]) {
      const usedHere = key === 'secret' ? fields.some((f) => f.store === 'secret') : used.has(key)
      if (!usedHere && cell(key).trim()) unused.push(key)
    }
    for (const f of fields) {
      const v = f.store === 'secret' ? row.secret : f.store === 'option' ? get(f.key) : cell(f.key)
      if (f.store === 'option' && v.trim()) row.options[f.key] = v.trim()
      if (f.required && !v.trim()) blank.push(f.store === 'secret' ? 'secret' : f.key)
    }
    if (blank.length) {
      errors.push({ line, message: tr('ciRowMissing', { line, cols: blank.join(', ') }) })
      continue
    }
    if (unused.length && row.engine) {
      errors.push({ line, message: tr('ciUnusedField', { line, engine: get('engine'), cols: unused.join(', ') }) })
      continue
    }
    if (!validEnvs.includes(row.env)) {
      errors.push({ line, message: tr('ciBadEnv', { line, v: `"${row.env}"`, list: validEnvs.join(' / ') }) })
      continue
    }
    rows.push(row)
  }

  return { rows, errors }
}

/** Columns the importer reads, for the UI's help text. */
export const IMPORT_COLUMNS = KNOWN

import { i18n } from '@/locales'
import { CATALOGUE, engineFields } from '@/lib/engines'

// Validation messages are read by whoever pasted the sheet, so they follow the
// console's language. A lib has no component context, so it goes through the
// i18n instance directly — the same way the ui store does.
const tr = (k: string, p?: Record<string, unknown>) => i18n.global.t(k as never, p as never) as string
