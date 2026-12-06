// connFields — the fields of a connection form, as the engine catalogue defines
// them (ADR 0026). New, edit and import share these, so the three forms ask for
// the same things the server checks. Pure logic, unit-tested.
import { engineDefaultPort, engineFields, resolveEngine, type EngineField } from '@/lib/engines'

export interface ConnDraft {
  name: string; host: string; engine: string; envLabel: string
  username: string; password: string; database: string
  /** Engine parameters (account, region…) and the engine's long credential (ADR 0026). */
  options: Record<string, string>; secret: string
}

// 字段由引擎目录定义(ADR 0026):新建、编辑、导入按同一份定义渲染与校验。

/** Whether the engine's form has this field. */
export const hasField = (engine: string, key: string) => engineFields(engine).some((f) => f.key === key)

/** Whether the engine requires this field. */
export const isRequired = (engine: string, key: string) => engineFields(engine).some((f) => f.key === key && f.required)

/** The engine's parameter and secret fields, rendered after the standard ones. */
export const extraFields = (engine: string): EngineField[] => engineFields(engine).filter((f) => f.store !== 'column')

/** Placeholder for the address: the engine's default port. */
export const hostHint = (engine: string) => `10.20.3.12:${engineDefaultPort(engine)}`

/**
 * The connection fields of a request, for the engine the draft has picked: fields
 * the engine does not use are left out (a value typed before switching engine
 * must not be sent), parameters trimmed, empty ones dropped.
 */
export function connFieldsBody(d: ConnDraft) {
  const has = (k: string) => hasField(d.engine, k)
  const options: Record<string, string> = {}
  for (const f of extraFields(d.engine)) {
    const v = (d.options[f.key] ?? '').trim()
    if (f.store === 'option' && v) options[f.key] = v
  }
  return {
    host: has('host') ? d.host.trim() : '',
    username: has('username') ? d.username.trim() : '',
    password: has('password') ? d.password : '',
    database: has('database') ? d.database.trim() : '',
    options,
    secret: extraFields(d.engine).some((f) => f.store === 'secret') ? d.secret : '',
  }
}

/**
 * Required fields the draft leaves empty. `secretStored`: editing, and a secret
 * is already saved (a blank one keeps it).
 */
export function missingFields(d: ConnDraft, secretStored = false): string[] {
  const out: string[] = []
  for (const f of engineFields(d.engine)) {
    if (!f.required) continue
    const v = f.store === 'option' ? d.options[f.key] ?? ''
      : f.store === 'secret' ? (secretStored ? 'kept' : d.secret)
      : String((d as unknown as Record<string, string>)[f.key] ?? '')
    if (!v.trim()) out.push(f.key)
  }
  return out
}

/** Whether a field that says where credentials go differs between two drafts. */
export function locatingChanged(before: ConnDraft, after: ConnDraft): boolean {
  if (resolveEngine(before.engine)?.id !== resolveEngine(after.engine)?.id) return true
  const same = (a: string, b: string) => a.trim().toLowerCase() === b.trim().toLowerCase()
  return engineFields(after.engine).some((f) => f.locates && (f.store === 'option'
    ? !same(before.options[f.key] ?? '', after.options[f.key] ?? '')
    : f.key === 'host' && !same(before.host, after.host)))
}

