// 锁阻塞树(.scratch/ai-incident 一期,UI 规范第三节)。
//
// 左到右的树:最左是根阻塞源(自己不等任何人、却挡着别人),右边是等它的会话,再往右是等那些会话的。
// 一个会话可能同时等几个人(DAG),它画在最深的那一列,每条边都画出来。
//
// 自绘:节点是 DOM 卡片(好放徽标与文字),连线是底下一层 SVG 的贝塞尔曲线。不引图表库 ——
// 节点超过 50 个时默认切到"按根阻塞源分组"的表格,用不着一张能画几千个节点的画布。
import { useMemo, useState, type ReactNode } from 'react'
import clsx from 'clsx'
import { X } from 'lucide-react'
import { useI18n } from '@/hooks/useI18n'
import type { InspectLockEdge, InspectLockNode } from '@/types'
import './LockTree.scoped.css'

const NODE_W = 240
const NODE_H = 88
const COL_GAP = 170 // 边上的"等待 42s · X,REC_NOT_GAP"要放得下
const ROW_GAP = 18
export const LOCK_STORM = 50

export interface LockGraph {
  nodes: Map<string, InspectLockNode>
  /** waiter → 它在等的人 */
  waitsOn: Map<string, InspectLockEdge[]>
  /** blocker → 等它的人 */
  blocks: Map<string, InspectLockEdge[]>
  roots: string[]
}

export function buildLockGraph(edges: InspectLockEdge[], nodes: InspectLockNode[]): LockGraph {
  const g: LockGraph = { nodes: new Map(), waitsOn: new Map(), blocks: new Map(), roots: [] }
  for (const n of nodes) g.nodes.set(n.id, n)
  const ids = new Set<string>()
  for (const e of edges) {
    ids.add(e.waiter); ids.add(e.blocker)
    g.waitsOn.set(e.waiter, [...(g.waitsOn.get(e.waiter) || []), e])
    g.blocks.set(e.blocker, [...(g.blocks.get(e.blocker) || []), e])
  }
  for (const id of ids) {
    if (!g.nodes.has(id)) g.nodes.set(id, { id, trxSec: 0, querySec: 0 })
    if (!g.waitsOn.has(id)) g.roots.push(id)
  }
  // 死锁环里没有"不等任何人"的会话:每个环取编号最小的那个当根,免得整张图画不出来
  if (!g.roots.length && ids.size) g.roots.push([...ids].sort()[0])
  g.roots.sort((a, b) => downstream(g, b).size - downstream(g, a).size)
  return g
}

/** 被 id 直接或间接挡住的全部会话 */
export function downstream(g: LockGraph, id: string): Set<string> {
  const seen = new Set<string>()
  const walk = (x: string) => {
    for (const e of g.blocks.get(x) || []) {
      if (!seen.has(e.waiter) && e.waiter !== id) { seen.add(e.waiter); walk(e.waiter) }
    }
  }
  walk(id)
  return seen
}

/** id 一路往上等到根的全部会话与边(悬停高亮用) */
function upstream(g: LockGraph, id: string): { nodes: Set<string>; edges: Set<string> } {
  const nodes = new Set([id])
  const edges = new Set<string>()
  const walk = (x: string) => {
    for (const e of g.waitsOn.get(x) || []) {
      edges.add(e.waiter + '>' + e.blocker)
      if (!nodes.has(e.blocker)) { nodes.add(e.blocker); walk(e.blocker) }
    }
  }
  walk(id)
  return { nodes, edges }
}

export const fmtSec = (s: number) => {
  if (s >= 3600) return `${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`
  if (s >= 60) return `${Math.floor(s / 60)}m ${s % 60}s`
  return `${s}s`
}

const idleInTrx = (n?: InspectLockNode) => !!n?.state && /idle in transaction/i.test(n.state)

/** 树的布局:列 = 深度(最长等待链),行按根的子树依次排开 */
function layout(g: LockGraph, only?: string) {
  const depth = new Map<string, number>()
  const roots = only ? [only] : g.roots
  const visit = (id: string, d: number, path: Set<string>) => {
    if (path.has(id)) return
    if ((depth.get(id) ?? -1) < d) depth.set(id, d)
    path.add(id)
    for (const e of g.blocks.get(id) || []) visit(e.waiter, d + 1, path)
    path.delete(id)
  }
  for (const r of roots) visit(r, 0, new Set())
  const placed = new Map<string, { x: number; y: number }>()
  let row = 0
  const place = (id: string) => {
    if (placed.has(id)) return
    placed.set(id, { x: (depth.get(id) || 0) * (NODE_W + COL_GAP), y: row * (NODE_H + ROW_GAP) })
    const kids = (g.blocks.get(id) || []).map((e) => e.waiter).filter((w) => !placed.has(w) && (depth.get(w) || 0) > (depth.get(id) || 0))
    if (!kids.length) row++
    else for (const k of kids) place(k)
    // 父节点放到子节点中间
    const ks = (g.blocks.get(id) || []).map((e) => placed.get(e.waiter)).filter(Boolean) as { y: number }[]
    if (ks.length) placed.get(id)!.y = (Math.min(...ks.map((k) => k.y)) + Math.max(...ks.map((k) => k.y))) / 2
  }
  for (const r of roots) place(r)
  let w = 0, h = 0
  for (const p of placed.values()) { w = Math.max(w, p.x + NODE_W); h = Math.max(h, p.y + NODE_H) }
  return { placed, w, h }
}

export default function LockTree({ edges, nodes, collectedAt }: { edges: InspectLockEdge[]; nodes: InspectLockNode[]; collectedAt?: string }) {
  const { t } = useI18n()
  const g = useMemo(() => buildLockGraph(edges, nodes), [edges, nodes])
  const storm = g.nodes.size > LOCK_STORM
  const [view, setView] = useState<'tree' | 'table'>(storm ? 'table' : 'tree')
  const [focusRoot, setFocusRoot] = useState<string | undefined>(undefined)
  const [hover, setHover] = useState<string | null>(null)
  const [open, setOpen] = useState<string | null>(null)

  if (!edges.length) return <div className="lt-empty" data-testid="lock-empty">{t('incNoLocks')}</div>

  const lit = hover ? upstream(g, hover) : null
  const showTree = view === 'tree' && (!storm || focusRoot)
  const { placed, w, h } = layout(g, storm ? focusRoot : undefined)

  const nodeCard = (id: string): ReactNode => {
    const p = placed.get(id)
    if (!p) return null
    const n = g.nodes.get(id)!
    const isRoot = !g.waitsOn.has(id)
    const blocked = downstream(g, id).size
    const obj = (g.waitsOn.get(id) || g.blocks.get(id) || [])[0]?.object
    return (
      <div key={id} className={clsx('lt-node', isRoot ? 'root' : 'waiter', lit && !lit.nodes.has(id) && 'dim')}
        style={{ left: p.x, top: p.y, width: NODE_W, height: NODE_H }} data-testid={isRoot ? 'lock-root' : 'lock-waiter'}
        onMouseEnter={() => setHover(id)} onMouseLeave={() => setHover(null)} onClick={() => setOpen(id)}>
        {isRoot && <span className="lt-badge">ROOT BLOCKER</span>}
        <div className="lt-r1">
          <b className="mono">PID: {id}</b>
          {n.user && <span className="lt-user">{n.user}</span>}
          {n.trxSec > 0 && <span className="lt-age mono">{fmtSec(n.trxSec)}</span>}
        </div>
        <div className="lt-r2 mono">{n.sql || n.state || '—'}</div>
        <div className="lt-r3">
          {idleInTrx(n) && <span className="lt-idle">{t('incIdleInTrx')}</span>}
          {obj && <span className="mono lt-obj">{obj}</span>}
          {blocked > 0 && <span className="lt-cnt">{t('incBlocksN', { n: blocked })}</span>}
        </div>
      </div>
    )
  }

  const paths = edges.filter((e) => placed.has(e.waiter) && placed.has(e.blocker)).map((e) => {
    const a = placed.get(e.blocker)!, b = placed.get(e.waiter)!
    const x1 = a.x + NODE_W, y1 = a.y + NODE_H / 2, x2 = b.x, y2 = b.y + NODE_H / 2
    const mx = (x1 + x2) / 2
    const key = e.waiter + '>' + e.blocker
    return (
      <g key={key} className={clsx('lt-edge', lit && !lit.edges.has(key) && 'dim', lit?.edges.has(key) && 'hot')}>
        <path d={`M${x1},${y1} C${mx},${y1} ${mx},${y2} ${x2 - 6},${y2}`} markerEnd="url(#lt-arrow)" />
        <text x={mx} y={(y1 + y2) / 2 - 6} textAnchor="middle">{t('incWaitFor', { s: fmtSec(e.waitSec) })}{e.lockMode ? ' · ' + e.lockMode : ''}</text>
      </g>
    )
  })

  const drawer = open ? g.nodes.get(open) : null
  const startedAt = (sec: number) => (collectedAt && sec ? new Date(new Date(collectedAt).getTime() - sec * 1000).toLocaleString() : '—')

  return (
    <div className="lt" data-testid="lock-tree">
      <div className="lt-bar">
        <span className="lt-sum">{t('incLockSummary', { roots: g.roots.length, n: g.nodes.size - g.roots.length })}</span>
        {storm && <span className="lt-storm" data-testid="lock-storm">{t('incLockStorm', { n: g.nodes.size })}</span>}
        <div className="lt-seg">
          <button className={clsx(view === 'tree' && 'on')} onClick={() => setView('tree')} data-testid="lock-view-tree">{t('incViewTree')}</button>
          <button className={clsx(view === 'table' && 'on')} onClick={() => setView('table')} data-testid="lock-view-table">{t('incViewTable')}</button>
        </div>
      </div>

      {showTree ? (
        <div className="lt-canvas">
          {storm && <button className="lt-back" onClick={() => setFocusRoot(undefined)}>{t('incBackGroups')}</button>}
          <div className="lt-stage" style={{ width: w, height: h }}>
            <svg width={w} height={h} className="lt-svg">
              <defs><marker id="lt-arrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" /></marker></defs>
              {paths}
            </svg>
            {[...placed.keys()].map(nodeCard)}
          </div>
        </div>
      ) : view === 'tree' || storm ? (
        // 锁风暴:按根阻塞源分组,点一行只展开那一棵
        <table className="lt-table" data-testid="lock-groups">
          <thead><tr><th>{t('incRootBlocker')}</th><th>{t('incUser')}</th><th>{t('incTrxAge')}</th><th>{t('incState')}</th><th>{t('incSQL')}</th><th>{t('incBlocked')}</th></tr></thead>
          <tbody>
            {g.roots.map((r) => {
              const n = g.nodes.get(r)!
              return (
                <tr key={r} onClick={() => { setFocusRoot(r); setView('tree') }} className="click">
                  <td className="mono"><b>{r}</b></td><td>{n.user}</td><td className="mono">{fmtSec(n.trxSec)}</td>
                  <td>{idleInTrx(n) ? <span className="lt-idle">{t('incIdleInTrx')}</span> : n.state}</td>
                  <td className="mono ell">{n.sql}</td><td className="mono"><b>{downstream(g, r).size}</b></td>
                </tr>
              )
            })}
          </tbody>
        </table>
      ) : (
        <table className="lt-table" data-testid="lock-edges">
          <thead><tr><th>{t('incWaiter')}</th><th>{t('incBlocker')}</th><th>{t('incWaited')}</th><th>{t('incLockMode')}</th><th>{t('incObject')}</th></tr></thead>
          <tbody>
            {edges.map((e) => (
              <tr key={e.waiter + '>' + e.blocker} className="click" onClick={() => setOpen(e.waiter)}>
                <td className="mono">{e.waiter}</td><td className="mono">{e.blocker}{!g.waitsOn.has(e.blocker) && <span className="lt-rootmini">ROOT</span>}</td>
                <td className="mono">{fmtSec(e.waitSec)}</td><td className="mono">{e.lockMode}</td><td className="mono">{e.object}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}

      {drawer && (
        <div className="lt-drawer" data-testid="lock-drawer">
          <div className="lt-dh"><b className="mono">PID {drawer.id}</b>{!g.waitsOn.has(drawer.id) && <span className="lt-badge inline">ROOT BLOCKER</span>}
            <button className="lt-x" onClick={() => setOpen(null)} aria-label="close"><X size={16} /></button></div>
          <dl>
            <dt>{t('incUser')}</dt><dd>{drawer.user || '—'}</dd>
            <dt>{t('incClient')}</dt><dd className="mono">{drawer.client || '—'}</dd>
            <dt>{t('incDB')}</dt><dd className="mono">{drawer.db || '—'}</dd>
            <dt>{t('incState')}</dt><dd>{drawer.state || '—'}</dd>
            <dt>{t('incTrxStart')}</dt><dd className="mono">{startedAt(drawer.trxSec)}{drawer.trxSec ? ` (${fmtSec(drawer.trxSec)})` : ''}</dd>
            {drawer.waitEvent && <><dt>wait_event</dt><dd className="mono">{drawer.waitEvent}</dd></>}
            {drawer.system && <><dt /><dd className="lt-sys">{t('incSystemThread')}</dd></>}
          </dl>
          <div className="lt-dsec">{t('incSQL')}</div>
          <pre className="mono lt-sql">{drawer.sql || '—'}</pre>
          <div className="lt-dsec">{t('incLocksOf')}</div>
          <ul className="lt-locks">
            {(g.waitsOn.get(drawer.id) || []).map((e) => <li key={'w' + e.blocker} className="mono">{t('incWaitsOnX', { id: e.blocker })} · {e.lockMode} · {e.object} · {fmtSec(e.waitSec)}</li>)}
            {(g.blocks.get(drawer.id) || []).map((e) => <li key={'b' + e.waiter} className="mono">{t('incBlocksX', { id: e.waiter })} · {e.lockMode} · {e.object}</li>)}
          </ul>
        </div>
      )}
    </div>
  )
}
