// Cmd+K 里的单号直达:INC-12 / AP-000123 / REL-8,大小写、有无连字符都认。
export function parseTicket(q: string): { kind: 'inc' | 'ap' | 'rel'; no: string } | null {
  const s = q.trim().toUpperCase()
  let m = /^INC-?(\d+)$/.exec(s)
  if (m) return { kind: 'inc', no: String(Number(m[1])) }
  m = /^AP-?(\d+)$/.exec(s)
  if (m) return { kind: 'ap', no: 'AP-' + m[1] }
  m = /^REL-?(\d+)$/.exec(s)
  if (m) return { kind: 'rel', no: String(Number(m[1])) }
  return null
}
