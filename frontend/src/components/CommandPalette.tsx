// Cmd+K / Ctrl+K 全局搜索(.scratch/layout):页面、实例、单号,外加最近访问。
//
// 只搜调用者本来就看得见的东西:页面清单是 AppLayout 按权限过滤好传进来的,实例清单来自
// /connections(后端已按权限收窄)。单号只做跳转,能不能打开由目标页自己判。
import { useEffect, useMemo, useRef, useState, type KeyboardEvent } from 'react'
import clsx from 'clsx'
import type { ComponentType } from 'react'
type Icon = ComponentType<any>
import { ArrowRight, Clock, Database, Hash, Search } from 'lucide-react'
import api from '@/api'
import { nav } from '@/hooks/useNav'
import { useI18n } from '@/hooks/useI18n'
import { requestTerminalOpen } from '@/lib/terminalBus'
import { parseTicket } from '@/lib/ticketNo'
import type { Connection } from '@/types'
import './CommandPalette.scoped.css'

const RECENT_KEY = 'aegisdb_recent_pages'
const RECENT_MAX = 6

/** 记一次页面访问(只记路径;展示时按当前可见的页面清单还原名字,看不见的就不显示)。 */
export function rememberVisit(path: string) {
  if (!path || path === '/' || path.startsWith('/login')) return
  try {
    const l = JSON.parse(localStorage.getItem(RECENT_KEY) || '[]') as string[]
    const next = [path, ...l.filter((p) => p !== path)].slice(0, RECENT_MAX)
    localStorage.setItem(RECENT_KEY, JSON.stringify(next))
  } catch { /* 隐私模式 / 坏数据:不记 */ }
}
function readRecent(): string[] {
  try { const l = JSON.parse(localStorage.getItem(RECENT_KEY) || '[]'); return Array.isArray(l) ? l.filter((x) => typeof x === 'string') : [] } catch { return [] }
}

export interface PaletteDest { path: string; label: string; group: string; icon: Icon }

interface Props {
  pages: PaletteDest[]
  canTerminal: boolean
  canInspect: boolean
  canApprove: boolean
  canRelease: boolean
  onClose(): void
}

interface Item {
  id: string
  section: 'recent' | 'ticket' | 'page' | 'instance'
  icon: Icon
  title: string
  sub?: string
  hint?: string
  run(): void
}

// 实例清单在一次页面生命周期里缓存:每按一次 Cmd+K 都去拉没必要,新加的实例刷新页面就有。
let connCache: Connection[] | null = null

export default function CommandPalette({ pages, canTerminal, canInspect, canApprove, canRelease, onClose }: Props) {
  const { t } = useI18n()
  const [q, setQ] = useState('')
  const [sel, setSel] = useState(0)
  const [conns, setConns] = useState<Connection[]>(connCache ?? [])
  const input = useRef<HTMLInputElement>(null)
  const list = useRef<HTMLDivElement>(null)
  const wantInstances = canTerminal || canInspect

  useEffect(() => { input.current?.focus() }, [])
  useEffect(() => {
    if (!wantInstances || connCache) return
    let gone = false
    api.connections().then((l) => { connCache = Array.isArray(l) ? l : []; if (!gone) setConns(connCache) }).catch(() => { /* 只是少了实例这一栏 */ })
    return () => { gone = true }
  }, [wantInstances])

  function go(to: Parameters<typeof nav.push>[0]) { onClose(); void nav.push(to) }

  const items = useMemo<Item[]>(() => {
    const kw = q.trim().toLowerCase()
    const out: Item[] = []
    const ticket = parseTicket(q)
    if (ticket) {
      if (ticket.kind === 'inc' && canInspect) out.push({ id: 't-inc', section: 'ticket', icon: Hash, title: `INC-${ticket.no}`, sub: t('cmdkOpenIncident'), run: () => go({ path: '/incidents', query: { id: ticket.no } }) })
      if (ticket.kind === 'ap' && canApprove) out.push({ id: 't-ap', section: 'ticket', icon: Hash, title: ticket.no, sub: t('cmdkOpenApproval'), run: () => go({ path: '/approvals', query: { ap: ticket.no } }) })
      if (ticket.kind === 'rel' && canRelease) out.push({ id: 't-rel', section: 'ticket', icon: Hash, title: `REL-${ticket.no}`, sub: t('cmdkOpenRelease'), run: () => go({ path: '/releases', query: { rel: ticket.no } }) })
    }
    if (!kw) {
      const byPath = new Map(pages.map((p) => [p.path, p]))
      for (const p of readRecent()) {
        const d = byPath.get(p)
        if (d) out.push({ id: 'r-' + p, section: 'recent', icon: Clock, title: d.label, sub: d.group, run: () => go(p) })
      }
    }
    for (const p of pages) {
      if (kw && !p.label.toLowerCase().includes(kw) && !p.group.toLowerCase().includes(kw) && !p.path.toLowerCase().includes(kw)) continue
      out.push({ id: 'p-' + p.path, section: 'page', icon: p.icon, title: p.label, sub: p.group, run: () => go(p.path) })
    }
    if (kw && wantInstances) {
      const hits = conns.filter((c) => [c.name, c.host, `${c.host}:${c.port}`, c.env, c.engine].some((v) => String(v ?? '').toLowerCase().includes(kw))).slice(0, 8)
      for (const c of hits) {
        const sub = `${c.env} · ${c.engine} · ${c.host}:${c.port}`
        if (canTerminal) out.push({ id: 'i-t-' + c.id, section: 'instance', icon: Database, title: c.name, sub, hint: t('cmdkInTerminal'), run: () => { requestTerminalOpen(c.id); go('/terminal') } })
        if (canInspect) out.push({ id: 'i-i-' + c.id, section: 'instance', icon: Database, title: c.name, sub, hint: t('cmdkInInspection'), run: () => go({ path: '/inspection', query: { instance: String(c.id) } }) })
      }
    }
    return out
  }, [q, pages, conns, canTerminal, canInspect, canApprove, canRelease, wantInstances, t])

  useEffect(() => { setSel(0) }, [q])
  useEffect(() => {
    list.current?.querySelector<HTMLElement>(`[data-idx="${sel}"]`)?.scrollIntoView({ block: 'nearest' })
  }, [sel])

  function onKey(e: KeyboardEvent<HTMLInputElement>) {
    if (e.nativeEvent.isComposing) return
    if (e.key === 'ArrowDown') { e.preventDefault(); setSel((s) => (items.length ? (s + 1) % items.length : 0)) }
    else if (e.key === 'ArrowUp') { e.preventDefault(); setSel((s) => (items.length ? (s - 1 + items.length) % items.length : 0)) }
    else if (e.key === 'Enter') { e.preventDefault(); items[sel]?.run() }
    else if (e.key === 'Escape') { e.preventDefault(); onClose() }
  }

  const sectionTitle: Record<Item['section'], string> = {
    recent: t('cmdkRecent'), ticket: t('cmdkTickets'), page: t('cmdkPages'), instance: t('cmdkInstances'),
  }

  return (
    <div className="cmdk-mask" data-testid="cmdk" onMouseDown={(e) => { if (e.target === e.currentTarget) onClose() }}>
      <div className="cmdk" role="dialog" aria-label={t('cmdkSearch')}>
        <div className="cmdk-in">
          <Search size={16} />
          <input ref={input} value={q} onChange={(e) => setQ(e.target.value)} onKeyDown={onKey}
            placeholder={t('cmdkPlaceholder')} data-testid="cmdk-input" spellCheck={false} autoComplete="off" />
          <kbd>Esc</kbd>
        </div>
        <div className="cmdk-list" ref={list}>
          {items.length === 0 && <div className="cmdk-empty">{t('cmdkEmpty')}</div>}
          {items.map((it, i) => {
            const head = i === 0 || items[i - 1].section !== it.section
            const I = it.icon
            return (
              <div key={it.id}>
                {head && <div className="cmdk-sec">{sectionTitle[it.section]}</div>}
                <div className={clsx('cmdk-item', i === sel && 'on')} data-idx={i} data-testid="cmdk-item"
                  onMouseMove={() => { if (sel !== i) setSel(i) }} onClick={() => it.run()}>
                  <I size={16} className="ci" />
                  <span className="ct">{it.title}</span>
                  {it.sub && <span className="cs">{it.sub}</span>}
                  <span className="ch">{it.hint}{i === sel && <ArrowRight size={13} />}</span>
                </div>
              </div>
            )
          })}
        </div>
        <div className="cmdk-foot">
          <span><kbd>↑</kbd><kbd>↓</kbd> {t('cmdkNav')}</span>
          <span><kbd>Enter</kbd> {t('cmdkGo')}</span>
          <span className="tip">{t('cmdkTicketTip')}</span>
        </div>
      </div>
    </div>
  )
}
