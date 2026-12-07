// 诊断单(.scratch/ai-incident 一期,依据《AI 诊断 Agent 闭环系统前端 UI/UX 规范》)。
//
// 一个页面两种视图,由地址参数决定(刷新、分享链接回到同一处):
//   - 无参数:诊断列表,按 诊断中 / 待处置 / 已闭环 筛;
//   - ?id=N :诊断详情 —— 顶部态势摘要条 + 左 65% 证据与分析 / 右 35% 吸顶处置台。
//
// 一期没有任何执行能力:AI 的建议(含 SQL)只能复制;处置台只有"闭环 / 忽略"。
// 诊断中的单子每 2 秒拉一次(SSE 在三期)。
import { useEffect, useMemo, useRef, useState } from 'react'
import clsx from 'clsx'
import { ChevronLeft, Copy, RefreshCw, ScrollText, Plus, BellOff } from 'lucide-react'
import api from '@/api'
import { localizeText, CODE_MFA_REQUIRED } from '@/api/http'
import { useUIStore } from '@/stores/ui'
import { useI18n } from '@/hooks/useI18n'
import { nav, useRoute } from '@/hooks/useNav'
import { useEvent } from '@/hooks/useEvent'
import { useLiveEvents } from '@/hooks/useLiveEvents'
import { useUpdateEffect } from '@/hooks/effects'
import { useEnvParam } from '@/stores/envFilter'
import { copyText } from '@/lib/clipboard'
import VButton from '@/components/common/VButton'
import VSelect from '@/components/common/VSelect'
import LockTree, { fmtSec, buildLockGraph } from '@/components/incident/LockTree'
import PlanTree from '@/components/incident/PlanTree'
import type { Alert, AlertSummary, Incident, IncidentList, IncidentStatus, IncidentStep, ExplainResult, IncidentChange, InspectionLatestRow } from '@/types'
import './IncidentsView.scoped.css'

const FILTERS = ['', 'diagnosing', 'pending', 'rechecking', 'closed'] as const
const PRIO = { high: 0, medium: 1, low: 2 } as const

/** 置信度档位:≥ 85 绿,70–84 琥珀,< 70 灰(降级为纯参考) */
export const confTier = (c?: number | null) => (c === undefined || c === null ? 'none' : c >= 85 ? 'high' : c >= 70 ? 'mid' : 'low')

const durationOf = (inc: Incident, now: number) => {
  const end = inc.closedAt ? new Date(inc.closedAt).getTime() : now
  return fmtSec(Math.max(0, Math.round((end - new Date(inc.createdAt).getTime()) / 1000)))
}

function ConfRing({ value, size = 44 }: { value?: number | null; size?: number }) {
  const tier = confTier(value)
  const r = size / 2 - 4
  const c = 2 * Math.PI * r
  const pct = value ?? 0
  return (
    <svg width={size} height={size} className={clsx('ring', tier)} data-testid="conf-ring">
      <circle cx={size / 2} cy={size / 2} r={r} className="ring-bg" />
      <circle cx={size / 2} cy={size / 2} r={r} className="ring-fg" strokeDasharray={`${(c * pct) / 100} ${c}`} transform={`rotate(-90 ${size / 2} ${size / 2})`} />
      <text x="50%" y="50%" dominantBaseline="central" textAnchor="middle">{value === undefined || value === null ? '—' : (value / 100).toFixed(2)}</text>
    </svg>
  )
}

export default function IncidentsView() {
  const route = useRoute()
  const id = Number(route.query.id) || 0
  return id ? <IncidentDetail key={id} id={id} /> : <Hub />
}

// 三期:诊断页三栏 —— 告警 / 诊断单 / 知识库(?tab=alerts|kb),页头统计活跃告警、待处置、AI 诊断采纳率
const TABS = ['alerts', 'incidents', 'kb'] as const
function Hub() {
  const { t } = useI18n()
  const route = useRoute()
  const tab = (TABS as readonly string[]).includes(route.query.tab) ? route.query.tab : 'incidents'
  const [newOpen, setNewOpen] = useState(false)
  const [sum, setSum] = useState<AlertSummary | null>(null)
  const loadSum = useEvent(async () => { try { setSum(await api.alertsSummary()) } catch { /* 统计拿不到不挡页面 */ } })
  useEffect(() => { void loadSum() }, [loadSum])
  useLiveEvents(() => void loadSum())
  return (
    <div className="scy page">
      <div className="v-head">
        <div className="v-head-l">
          <div className="v-eyebrow">INCIDENTS</div>
          <div className="v-h1">{t('t_incidents')}</div>
          <div className="v-sub">{t('t_incidentsSub')}</div>
        </div>
        <div className="v-head-acts">
          <VButton variant="primary" height="34px" onClick={() => setNewOpen(!newOpen)} data-testid="inc-new"><Plus size={14} />{t('incNew')}</VButton>
        </div>
      </div>
      {sum && (
        <div className="hubstats" data-testid="hub-stats">
          <div className={clsx('hs', sum.critical && 'crit')}><b className="mono">{sum.critical}</b><span>{t('hubCritical')}</span></div>
          <div className={clsx('hs', sum.warning && 'warn')}><b className="mono">{sum.warning}</b><span>{t('hubWarning')}</span></div>
          <div className="hs"><b className="mono">{sum.pending}</b><span>{t('hubPending')}</span></div>
          <div className="hs" title={t('hubAdoptionTip')}><b className="mono" data-testid="hub-adoption">{sum.adoption === undefined || sum.adoption === null ? '—' : sum.adoption + '%'}</b>
            <span>{t('hubAdoption', { n: sum.cases })}</span></div>
        </div>
      )}
      {newOpen && <NewIncident onClose={() => setNewOpen(false)} />}
      <div className="hubtabs">
        {TABS.map((k) => (
          <button key={k} className={clsx(tab === k && 'on')} data-testid={'hub-' + k} onClick={() => nav.push({ query: k === 'incidents' ? {} : { tab: k } })}>
            {t('hubTab_' + k)}</button>
        ))}
      </div>
      {tab === 'alerts' ? <AlertsTab /> : tab === 'kb' ? <KBTab /> : <IncidentListView />}
    </div>
  )
}

// ---------------- 列表 ----------------

function IncidentListView() {
  const { t } = useI18n()
  const route = useRoute()
  const status = (route.query.status || '') as IncidentStatus | ''
  const [data, setData] = useState<IncidentList | null>(null)
  const [page, setPage] = useState(1)
  const [now, setNow] = useState(Date.now())
  const env = useEnvParam()
  const load = useEvent(async () => {
    try { setData(await api.incidents(status, page, 20, 0, env.envs)) } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  })
  useUpdateEffect(() => { setPage(1) }, [env.key])
  useEffect(() => { void load() }, [status, page, env.key, load])
  // 列表上有诊断中的单子:隔几秒刷新,耗时一栏也跟着走
  useEffect(() => {
    const busy = data?.items.some((i) => i.status === 'diagnosing')
    const tick = setInterval(() => { setNow(Date.now()); if (busy) void load() }, busy ? 3000 : 1000)
    return () => clearInterval(tick)
  }, [data, load])

  // 实时推送:任何诊断单有变化就刷新这一页(轮询仍在,兜底)
  useLiveEvents((e) => { if (e.kind === 'incident') void load() })
  const total = data ? Object.values(data.counts).reduce((a, b) => a + (b || 0), 0) : 0
  return (
    <>
      <div className="chips">
        {FILTERS.map((f) => (
          <button key={f || 'all'} className={clsx('chip', status === f && 'on')} data-testid={'inc-filter-' + (f || 'all')}
            onClick={() => { setPage(1); void nav.push({ query: f ? { status: f } : {} }) }}>
            {t('incStatus_' + (f || 'all'))} {f ? data?.counts[f] || 0 : total}
          </button>
        ))}
      </div>
      <div className="card">
        {data && !data.items.length && <div className="empty">{t('incNone')}</div>}
        {data?.items.map((i) => (
          <div key={i.id} className="irow" data-testid="inc-row" onClick={() => nav.push({ query: { id: String(i.id) } })}>
            <span className="mono ino">{i.no}</span>
            <span className={clsx('cap', i.status)}>{t('incStatus_' + i.status)}</span>
            <span className={clsx('rl mono', i.riskLevel)} data-testid="inc-risk-cell">{i.riskLevel || '—'}</span>
            <span className="iname"><b>{i.instanceName}</b><span className="muted"> · {i.engine}</span></span>
            <span className="tags">{i.symptoms.split(',').filter(Boolean).map((s) => <span key={s} className="tag">{t('incSym_' + s)}</span>)}</span>
            <span className="rc mono">{i.rootCause || '—'}</span>
            <span className={clsx('conf mono', confTier(i.confidence))} data-testid="inc-conf">{i.confidence !== undefined && i.confidence !== null ? (i.confidence / 100).toFixed(2) : '—'}</span>
            <span className={clsx('lv', i.level)}>{i.level ? t('inspLevel_' + i.level) : '—'}</span>
            <span className="mono muted">{durationOf(i, now)}</span>
            <span className="muted small">{new Date(i.createdAt).toLocaleString()} · {i.createdByName}</span>
          </div>
        ))}
        {data && data.total > 20 && (
          <div className="pager">
            <button className="ghostbtn" disabled={page <= 1} onClick={() => setPage(page - 1)}>{t('inspPrevPage')}</button>
            <span>{page} / {Math.ceil(data.total / 20)}</span>
            <button className="ghostbtn" disabled={page * 20 >= data.total} onClick={() => setPage(page + 1)}>{t('inspNextPage')}</button>
          </div>
        )}
      </div>
    </>
  )
}

/** 发起诊断:选一台支持巡检的实例,描述现象(可选) */
export function NewIncident({ onClose, instanceId = 0 }: { onClose: () => void; instanceId?: number }) {
  const { t } = useI18n()
  const [rows, setRows] = useState<InspectionLatestRow[]>([])
  const [inst, setInst] = useState('')
  const [q, setQ] = useState('')
  const [busy, setBusy] = useState(false)
  useEffect(() => {
    if (instanceId) return
    api.inspectionLatest().then((r) => setRows((r.items || []).filter((x) => x.inspectable))).catch(() => {})
  }, [instanceId])
  const chosen = instanceId || rows.find((r) => r.instance === inst)?.connectionId || 0
  async function go() {
    if (!chosen || busy) return
    setBusy(true)
    try {
      const inc = await api.incidentCreate(chosen, q.trim())
      onClose()
      void nav.push({ path: '/incidents', query: { id: String(inc.id) } })
    } catch (e) { useUIStore.getState().notifyError(e, t('incCreateFailed')) } finally { setBusy(false) }
  }
  return (
    <div className="card newinc" data-testid="inc-new-form">
      {!instanceId && (
        <div className="nrow"><span className="nl">{t('incInstance')}</span>
          <VSelect value={inst} onChange={setInst} options={rows.map((r) => r.instance)} placeholder={t('incPickInstance')} data-testid="inc-new-inst" /></div>
      )}
      <textarea className="dq" rows={3} maxLength={1000} value={q} onChange={(e) => setQ(e.target.value)} placeholder={t('inspDiagPh')} data-testid="inc-new-q" />
      <div className="nbar">
        <span className="muted small">{t('incNewNote')}</span>
        <VButton height="32px" onClick={onClose}>{t('cancel')}</VButton>
        <VButton variant="primary" height="32px" disabled={!chosen || busy} onClick={go} data-testid="inc-new-go">{t('inspDiagRun')}</VButton>
      </div>
    </div>
  )
}

// ---------------- 详情 ----------------

function lastSteps(tl: IncidentStep[] = []) {
  // 最近一轮:从最后一个 created / rerun 起
  let start = 0
  tl.forEach((s, i) => { if (s.step === 'created' || s.step === 'rerun') start = i })
  const run = tl.slice(start)
  const pick = (k: IncidentStep['step']) => run.find((s) => s.step === k)
  const last = (k: IncidentStep['step']) => [...run].reverse().find((s) => s.step === k)
  return { start: tl[start], collect: pick('collect'), ai: pick('ai'), pending: pick('pending'), exec: last('exec'), recheck: last('recheck'),
    closed: tl.find((s) => s.step === 'closed') }
}

function IncidentDetail({ id }: { id: number }) {
  const { t } = useI18n()
  const [inc, setInc] = useState<Incident | null>(null)
  const [now, setNow] = useState(Date.now())
  const [tab, setTab] = useState<'locks' | 'sql' | 'changes' | 'findings' | 'alerts'>('locks')
  const [openStep, setOpenStep] = useState<string | null>(null)
  const evidenceRef = useRef<HTMLDivElement>(null)

  const load = useEvent(async () => {
    try { setInc(await api.incident(id)) } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  })
  useEffect(() => { void load() }, [load])
  // 三期实时推送:这张单子一变就刷新(采集完成、AI 出结论、告警收敛进来、复检结果)
  useLiveEvents((e) => { if (e.kind === 'incident' && e.id === id) void load() })
  useEffect(() => {
    const tick = setInterval(() => setNow(Date.now()), 1000)
    return () => clearInterval(tick)
  }, [])
  useEffect(() => {
    if (inc?.status !== 'diagnosing' && inc?.status !== 'rechecking') return
    const p = setInterval(() => void load(), inc.status === 'diagnosing' ? 2000 : 5000)
    return () => clearInterval(p)
  }, [inc?.status, load])
  // 有锁等待时默认打开锁树;没有就看问题清单
  const hasLocks = !!inc?.snapshot?.lockEdges?.length
  useEffect(() => { if (inc && inc.status !== 'diagnosing') setTab(hasLocks ? 'locks' : 'findings') }, [inc?.status, hasLocks]) // eslint-disable-line react-hooks/exhaustive-deps

  if (!inc) return <div className="scy page"><div className="empty">{t('incLoading')}</div></div>

  const s = inc.snapshot
  const ai = inc.ai
  const steps = lastSteps(inc.timeline)
  const maxLag = Math.max(0, ...(s?.replicas || []).map((r) => r.lagSec || 0))
  const graph = s ? buildLockGraph(s.lockEdges || [], s.lockNodes || []) : null

  // 静默收敛进这张单子的、仍在告警的全部告警 60 分钟
  async function silenceAll() {
    try {
      const list = await api.incidentAlerts(id)
      await Promise.all(list.filter((a) => a.status === 'firing').map((a) => api.alertSilence(a.id, 60)))
      useUIStore.getState().notify(t('incSilenced'), 'success')
    } catch (e) { useUIStore.getState().notifyError(e, t('actionFailed')) }
  }
  async function rerun() {
    try { setInc(await api.incidentRediagnose(id)) } catch (e) { useUIStore.getState().notifyError(e, t('incRerunFailed')) }
  }
  async function copyNo() {
    useUIStore.getState().notify(t((await copyText(inc!.no)) ? 'inspDiagCopied' : 'inspDiagCopyFailed'), 'success')
  }
  // 根因卡里的关键对象:锁树上的会话 / 表 → 锁树;出现在 Top SQL 里 → 语句页
  function jump(obj: string) {
    const o = obj.replace(/^(会话|PID|pid)\s*/i, '')
    if (graph && (graph.nodes.has(o) || (s?.lockEdges || []).some((e) => e.object?.includes(o)))) setTab('locks')
    else if ((s?.topSql || []).some((q) => q.sql.includes(o))) setTab('sql')
    else setTab('findings')
    evidenceRef.current?.scrollIntoView({ behavior: 'smooth', block: 'start' })
  }

  const stepNode = (key: string, label: string, st: IncidentStep | undefined, current: boolean) => {
    const state = st ? (st.ok ? 'done' : 'fail') : current ? 'cur' : 'todo'
    return (
      <button key={key} className={clsx('tl-node', state, openStep === key && 'open')} data-testid={'tl-' + key}
        disabled={!st || !['collect', 'ai', 'exec', 'recheck'].includes(key)} onClick={() => setOpenStep(openStep === key ? null : key)}>
        <span className="tl-dot" />
        <span className="tl-l">{label}</span>
        <span className="tl-t mono">{st?.tookMs ? (st.tookMs / 1000).toFixed(1) + 's' : current ? t('incCurrent') : ''}</span>
      </button>
    )
  }

  return (
    <div className="scy page detail">
      <button className="backlink" onClick={() => nav.push({ query: {} })}><ChevronLeft size={14} />{t('incBackList')}</button>

      {/* 顶部态势摘要条 */}
      <div className="hdr card" data-testid="inc-header">
        <div className="hl">
          <span className={clsx('cap', inc.status, inc.status === 'pending' && 'pulse')} data-testid="inc-status">{t('incStatus_' + inc.status)}</span>
          <button className="mono ino big" onClick={copyNo} title={t('inspDiagCopy')}>{inc.no}<Copy size={12} /></button>
          <span className="iname"><b>{inc.instanceName}</b><span className="muted"> · {inc.engine}{s?.version ? ' · v' + s.version : ''}</span></span>
          <span className="muted small mono">{new Date(inc.createdAt).toLocaleString()} · {t('incLasted')} {durationOf(inc, now)}</span>
        </div>
        <div className="hr">
          {s && (
            <div className="mini mono">
              <span>{t('inspMConn')} <b>{s.connections ?? '—'}/{s.maxConnections ?? '—'}</b></span>
              <span>{t('inspMActive')} <b>{s.activeSessions ?? '—'}</b></span>
              <span>{t('incLag')} <b>{s.replicas?.length ? fmtSec(maxLag) : '—'}</b></span>
            </div>
          )}
          <VButton height="32px" disabled={inc.status !== 'pending' || !inc.inspectable} onClick={rerun} data-testid="inc-rerun">
            <RefreshCw size={13} />{t('incRerun')}</VButton>
          <VButton height="32px" onClick={() => nav.push({ path: '/audit', query: { trace: inc.traceId } })} data-testid="inc-audit"><ScrollText size={13} />{t('incAudit')}</VButton>
          {inc.trigger === 'alert' && inc.status !== 'closed' && (
            <VButton height="32px" onClick={silenceAll} data-testid="inc-silence"><BellOff size={13} />{t('incSilence')}</VButton>
          )}
        </div>
      </div>

      <OnCallStrip inc={inc} onChange={setInc} />

      <div className="cols">
        <div className="left">
          {/* AI 根因结论卡 */}
          <div className={clsx('card rca', inc.status === 'diagnosing' ? 'busy' : ai?.ran ? confTier(inc.confidence) : 'none')} data-testid="inc-rca">
            {inc.status === 'diagnosing' ? (
              <div className="rca-busy">{t('incDiagnosing')}</div>
            ) : ai?.ran ? (
              <>
                {confTier(inc.confidence) === 'low' && <div className="lowconf" data-testid="inc-lowconf">{t('incLowConf')}</div>}
                <div className="rca-h">
                  <span className="cat mono" data-testid="inc-category">{ai.category || 'UNKNOWN'}</span>
                  <span className="muted small">{t('incCat_' + (ai.category || 'UNKNOWN'))}</span>
                  <span className="grow" />
                  <ConfRing value={inc.confidence} />
                </div>
                {ai.summary && <p className="rca-sum">{ai.summary}</p>}
                {ai.rootCause && <p className="rca-why"><HighlightObjects text={ai.rootCause} objs={ai.keyObjects || []} onPick={jump} /></p>}
                {!!ai.keyObjects?.length && (
                  <div className="objs">{ai.keyObjects.map((o) => <button key={o} className="obj mono" onClick={() => jump(o)} data-testid="inc-keyobj">{o}</button>)}</div>
                )}
              </>
            ) : (
              <div className="rca-noai" data-testid="inc-noai">
                {inc.error ? <><b>{t('incCollectFailed')}</b> {inc.error}</> : <>{t('inspDiagNoAI')}{localizeText(ai?.error, ai?.errorRef)}</>}
              </div>
            )}
            {inc.question && <div className="q"><span className="muted small">{t('incQuestion')}</span> {inc.question}</div>}
          </div>

          {/* 闭环状态时间轴 */}
          <div className="card tl" data-testid="inc-timeline">
            <div className="tl-row">
              {stepNode('created', inc.trigger === 'alert' ? t('incStep_alert', { n: inc.alertCount || 1 }) : t('incStep_created'), steps.start, false)}
              {stepNode('collect', t('incStep_collect'), steps.collect, inc.status === 'diagnosing' && !steps.collect)}
              {stepNode('ai', t('incStep_ai'), steps.ai, inc.status === 'diagnosing' && !!steps.collect && !steps.ai)}
              {/* 二期:网关审批(止血 / 人工闭环)→ 自动复检 */}
              {stepNode('exec', t('incStep_exec'), steps.exec || (inc.status === 'closed' ? steps.closed : undefined), inc.status === 'pending')}
              {stepNode('recheck', t('incStep_recheck'), steps.recheck, inc.status === 'rechecking')}
            </div>
            {openStep === 'collect' && s && <pre className="raw mono" data-testid="tl-raw">{JSON.stringify(s, null, 2)}</pre>}
            {(openStep === 'exec' || openStep === 'recheck') && (steps[openStep] || steps.closed) && (
              <div className="raw small" data-testid="tl-note">{(steps[openStep] || steps.closed)!.by} · {(steps[openStep] || steps.closed)!.note}</div>
            )}
            {openStep === 'ai' && steps.ai && (
              <div className="raw small" data-testid="tl-ai">
                {steps.ai.ok
                  ? t('incAICall', { model: steps.ai.model || '', ms: steps.ai.tookMs || 0, i: steps.ai.inputTokens || 0, o: steps.ai.outputTokens || 0 })
                  : steps.ai.note}
              </div>
            )}
          </div>

          {/* 多维度证据 */}
          <div className="card ev" ref={evidenceRef}>
            <div className="tabs">
              <button className={clsx(tab === 'locks' && 'on')} onClick={() => setTab('locks')} data-testid="tab-locks">
                {t('incTabLocks')}{hasLocks && <span className="reddot">{(graph?.nodes.size || 0) - (graph?.roots.length || 0)}</span>}</button>
              <button className={clsx(tab === 'sql' && 'on')} onClick={() => setTab('sql')} data-testid="tab-sql">{t('incTabSQL')}</button>
              <button className={clsx(tab === 'changes' && 'on')} onClick={() => setTab('changes')} data-testid="tab-changes">{t('incTabChanges')}</button>
              <button className={clsx(tab === 'findings' && 'on')} onClick={() => setTab('findings')} data-testid="tab-findings">
                {t('incTabFindings')} {(inc.findings?.length || 0) + (ai?.findings?.length || 0)}</button>
              {!!inc.alertCount && (
                <button className={clsx(tab === 'alerts' && 'on')} onClick={() => setTab('alerts')} data-testid="tab-alerts">{t('incTabAlerts')} {inc.alertCount}</button>
              )}
            </div>
            <div className="tabbody">
              {tab === 'alerts' ? <IncidentAlertList id={inc.id} />
                : !s ? <div className="empty">{inc.status === 'diagnosing' ? t('incDiagnosing') : t('incNoSnapshot')}</div>
                : tab === 'locks' ? <LockTree edges={s.lockEdges || []} nodes={s.lockNodes || []} collectedAt={s.collectedAt} />
                : tab === 'sql' ? <TopSQL inc={inc} />
                : tab === 'changes' ? <Changes id={inc.id} />
                : <Findings inc={inc} />}
            </div>
          </div>
        </div>

        {/* 右侧吸顶:人工处置台 */}
        <div className="right">
          <Console inc={inc} onChange={setInc} now={now} />
        </div>
      </div>
    </div>
  )
}

function HighlightObjects({ text, objs, onPick }: { text: string; objs: string[]; onPick: (o: string) => void }) {
  const list = objs.filter(Boolean).sort((a, b) => b.length - a.length)
  if (!list.length) return <>{text}</>
  const re = new RegExp('(' + list.map((o) => o.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')).join('|') + ')', 'g')
  return <>{text.split(re).map((part, i) => (list.includes(part)
    ? <button key={i} className="obj mono inline" onClick={() => onPick(part)}>{part}</button> : <span key={i}>{part}</span>))}</>
}

function TopSQL({ inc }: { inc: Incident }) {
  const { t } = useI18n()
  const rows = inc.snapshot?.topSql || []
  const [sel, setSel] = useState(0)
  const [plans, setPlans] = useState<Record<string, ExplainResult | string>>({})
  const [busy, setBusy] = useState(false)
  const total = rows.reduce((a, r) => a + r.totalSec, 0) || 1
  const cur = rows[sel]
  async function explain() {
    if (!cur?.digest || busy) return
    setBusy(true)
    try { const r = await api.incidentExplain(inc.id, cur.digest); setPlans((p) => ({ ...p, [cur.digest!]: r })) }
    catch (e) { setPlans((p) => ({ ...p, [cur.digest!]: e instanceof Error ? e.message : String(e) })) }
    finally { setBusy(false) }
  }
  if (!rows.length) return <div className="empty">{t('incNoTopSQL')}</div>
  const plan = cur?.digest ? plans[cur.digest] : undefined
  return (
    <div className="sqlsplit">
      <div className="sqllist">
        {rows.map((r, i) => (
          <button key={i} className={clsx('sqlrow', sel === i && 'on')} onClick={() => setSel(i)} data-testid="sql-row">
            <span className="share mono">{((r.totalSec / total) * 100).toFixed(0)}%</span>
            <span className="sqltxt mono">{r.sql}</span>
            <span className="muted small mono">{r.calls}× · {r.avgMs.toFixed(1)}ms</span>
          </button>
        ))}
      </div>
      <div className="sqlplan">
        <pre className="mono sqlfull">{cur?.sql}</pre>
        <VButton height="30px" style={{ alignSelf: 'flex-start' }} disabled={!cur?.digest || busy} onClick={explain} data-testid="sql-explain">{busy ? t('incExplaining') : t('incExplain')}</VButton>
        {typeof plan === 'string' && <div className="err small" data-testid="sql-explain-err">{plan}</div>}
        {plan && typeof plan !== 'string' && (
          <>
            {!!plan.warnings?.length && <div className="warnbox small">{plan.warnings.join(';')}</div>}
            <PlanTree plan={plan.plan} />
          </>
        )}
      </div>
    </div>
  )
}

function Changes({ id }: { id: number }) {
  const { t } = useI18n()
  const [rows, setRows] = useState<IncidentChange[] | null>(null)
  useEffect(() => { api.incidentChanges(id).then(setRows).catch(() => setRows([])) }, [id])
  if (!rows) return <div className="empty">{t('incLoading')}</div>
  if (!rows.length) return <div className="empty">{t('incNoChanges')}</div>
  return (
    <div className="changes" data-testid="inc-changes">
      {rows.map((c, i) => (
        <div key={i} className="chg">
          <span className="mono muted small">{new Date(c.at).toLocaleString()}</span>
          <span className={clsx('tag', c.kind)}>{t('incChange_' + c.kind)}</span>
          <span className="small">{c.actor}{c.approvalNo ? ' · ' + c.approvalNo : ''}</span>
          <div className="mono chgcmd">{c.command}</div>
        </div>
      ))}
      <button className="linkbtn" onClick={() => nav.push('/schema-diff')}>{t('incGoDiff')}</button>
    </div>
  )
}

function Findings({ inc }: { inc: Incident }) {
  const { t } = useI18n()
  const order: Record<string, number> = { critical: 0, warning: 1, info: 2 }
  const all = useMemo(() => [...(inc.findings || []), ...(inc.ai?.findings || []).map((f) => ({ ...f, category: 'ai', title: 'AI · ' + f.title }))]
    .sort((a, b) => (order[a.severity] ?? 9) - (order[b.severity] ?? 9)), [inc]) // eslint-disable-line react-hooks/exhaustive-deps
  if (!all.length) return <div className="empty">{t('inspDiagHealthy')}</div>
  return (
    <div className="findings">
      {all.map((f, i) => (
        <div key={i} className="frow" data-testid="inc-finding">
          <span className={clsx('lv', f.severity === 'info' ? 'ok' : f.severity)}>{t('inspSev_' + f.severity)}</span>
          {f.category && <span className="fcat">{f.category}</span>}
          <span className="ftitle">{f.title}</span>
          {f.object && <span className="mono fobj">{f.object}</span>}
          {f.detail && <div className="fdet">{f.detail}</div>}
        </div>
      ))}
    </div>
  )
}

const LEVEL_ICON: Record<string, string> = { L1: '○', L2: '⚡', L3: '◆', L4: '⛔' }

function Console({ inc, onChange, now }: { inc: Incident; onChange: (i: Incident) => void; now: number }) {
  const { t } = useI18n()
  const [kind, setKind] = useState<'resolved' | 'ignored'>('resolved')
  const [note, setNote] = useState('')
  const [busy, setBusy] = useState(false)
  const [confirm, setConfirm] = useState(false)
  const advice = (inc.ai?.recommendations || []).slice().sort((a, b) => PRIO[a.priority] - PRIO[b.priority])
  const plan = inc.plan
  const level = inc.status === 'diagnosing' ? '' : plan?.level || ''
  const left = plan?.expiresAt ? Math.max(0, Math.round((new Date(plan.expiresAt).getTime() - now) / 1000)) : 0
  const expired = plan?.kind === 'kill_session' && left <= 0
  const node = inc.snapshot?.lockNodes?.find((n) => n.id === plan?.target)
  async function close() {
    if (!note.trim() || busy) return
    setBusy(true)
    try { onChange(await api.incidentClose(inc.id, kind, note.trim())) } catch (e) { useUIStore.getState().notifyError(e, t('incCloseFailed')) } finally { setBusy(false) }
  }
  async function copy(text: string) {
    useUIStore.getState().notify(t((await copyText(text)) ? 'inspDiagCopied' : 'inspDiagCopyFailed'), 'success')
  }
  const adviceText = () => [plan?.title, plan?.detail, plan?.sql, ...advice.map((a) => `[${t('inspPrio_' + a.priority)}] ${a.title}:${a.detail}${a.sql ? '\n' + a.sql : ''}`)]
    .filter(Boolean).join('\n\n')
  const mmss = (sec: number) => `${String(Math.floor(sec / 60)).padStart(2, '0')}:${String(sec % 60).padStart(2, '0')}`
  return (
    <div className="card console" data-testid="inc-console">
      <div className="ch">{t('incConsole')}</div>

      {/* 风险等级头 */}
      {level && (
        <div className={clsx('risk', level)} data-testid="inc-risk">
          <span className="ri">{LEVEL_ICON[level]}</span><b>{level} {t('incRisk_' + level)}</b>
          <span className="rsrc small">{t('incPlanSource_' + (plan?.source || 'rule'))}</span>
        </div>
      )}
      {plan?.reason && <div className="small muted" data-testid="inc-plan-reason">{plan.reason}</div>}

      {/* 复检中 */}
      {inc.status === 'rechecking' && inc.recheckAt && (
        <div className="recheck" data-testid="inc-rechecking">{t('incRecheckIn', { t: mmss(Math.max(0, Math.round((new Date(inc.recheckAt).getTime() - now) / 1000))) })}</div>
      )}

      {/* L2 止血单 */}
      {plan?.kind === 'kill_session' && inc.status === 'pending' && (
        <div className="kill" data-testid="inc-kill">
          <div className={clsx('ttl mono', left <= 60 && 'red')} data-testid="inc-ttl">
            {expired ? t('incTTLExpired') : t('incTTLLeft', { t: mmss(left) })}</div>
          <div className="sec">{t('incStatement')}</div>
          <pre className="mono stmt" data-testid="inc-statement">{plan.statement}</pre>
          <details className="small"><summary>{t('incRollbackImpact')}</summary>
            <div>{t('incRollback')}</div><div>{plan.blocked ? t('incImpact', { n: plan.blocked }) : t('incImpactRunaway')}</div></details>
          <div className="sec">{t('incGuards')}</div>
          <Guards guards={plan.guards || []} />
          <VButton variant="primary" height="36px" fullWidth disabled={expired || busy} onClick={() => setConfirm(true)} data-testid="inc-exec-open">
            {t('incExecBtn')}</VButton>
        </div>
      )}
      {/* L3 */}
      {plan?.kind === 'ddl' && inc.status === 'pending' && (
        <div className="kill">
          {plan.sql && <><div className="sec">{t('incDDLDraft')}</div><pre className="mono stmt">{plan.sql}</pre></>}
          <VButton variant="primary" height="36px" fullWidth onClick={() => nav.push({ path: '/releases', query: { fromIncident: String(inc.id) } })} data-testid="inc-transfer">
            {t('incTransferBtn')}</VButton>
          <div className="small muted">{t('incTransferNote')}</div>
        </div>
      )}
      {!!inc.releaseId && <div className="small" data-testid="inc-release">{t('incLinkedRelease', { id: inc.releaseId })}</div>}
      {/* L4:不渲染任何执行按钮 */}
      {plan?.kind === 'manual' && (
        <VButton height="34px" fullWidth onClick={() => copy(adviceText())} data-testid="inc-copy-advice"><Copy size={13} />{t('incCopyAdvice')}</VButton>
      )}

      {inc.level && (
        <div className="verdict"><span className={clsx('lv', inc.level)}>{t('inspLevel_' + inc.level)}</span>
          <span className="small">{t('inspScore')} <b className="mono">{inc.score ?? '—'}</b></span></div>
      )}
      {advice.length > 0 && <div className="sec">{t('incAdvice')}</div>}
      {advice.map((a, i) => (
        <div key={i} className="adv" data-testid="inc-advice">
          <div className="advh"><span className={clsx('prio', a.priority)}>{t('inspPrio_' + a.priority)}</span><b>{a.title}</b>
            {a.action && a.action !== 'none' && <span className="act small mono">{a.action}</span>}</div>
          <div className="advd small">{a.detail}</div>
          {a.sql && (
            <div className="advsql"><pre className="mono">{a.sql}</pre>
              <button className="cpy" title={t('inspDiagCopy')} onClick={() => copy(a.sql!)} data-testid="inc-advice-copy"><Copy size={12} /></button></div>
          )}
        </div>
      ))}
      {inc.status === 'closed' ? (
        <div className="closedbox" data-testid="inc-closed">
          <b>{t('incClosed_' + (inc.closeKind || 'resolved'))}</b> · {inc.closedByName} · {inc.closedAt ? new Date(inc.closedAt).toLocaleString() : ''}
          <div className="small">{inc.closeNote}</div>
          <CaseEditor key={inc.updatedAt} inc={inc} onChange={onChange} />
        </div>
      ) : inc.status === 'pending' && (
        <div className="closeform">
          <div className="sec">{t('incCloseTitle')}</div>
          <div className="seg">
            <button className={clsx(kind === 'resolved' && 'on')} onClick={() => setKind('resolved')}>{t('incClosed_resolved')}</button>
            <button className={clsx(kind === 'ignored' && 'on')} onClick={() => setKind('ignored')}>{t('incClosed_ignored')}</button>
          </div>
          <textarea className="dq" rows={3} maxLength={1000} value={note} onChange={(e) => setNote(e.target.value)} placeholder={t('incCloseNotePh')} data-testid="inc-close-note" />
          <VButton height="34px" fullWidth disabled={!note.trim() || busy} onClick={close} data-testid="inc-close">{t('incCloseBtn')}</VButton>
        </div>
      )}
      {confirm && plan && <KillConfirm inc={inc} target={node} onClose={() => setConfirm(false)} onDone={(i) => { setConfirm(false); onChange(i) }} />}
    </div>
  )
}

function Guards({ guards }: { guards: { key: string; ok: boolean; note?: string }[] }) {
  const { t } = useI18n()
  return (
    <ul className="guards" data-testid="inc-guards">
      {guards.map((g) => {
        const pending = !g.ok && g.note === 'pending'
        return (
          <li key={g.key} className={clsx(g.ok ? 'ok' : pending ? 'wait' : 'bad')} data-testid={'guard-' + g.key}>
            <span className="gi">{g.ok ? '✓' : pending ? '…' : '✕'}</span>
            <span>{t('incGuard_' + g.key)}{pending ? ' · ' + t('incGuardPending') : g.note ? ' · ' + g.note : ''}</span>
          </li>
        )
      })}
    </ul>
  )
}

// 二次确认:打开即现场核对(护栏第四项),全过才可确认;生产分层收到 42800 时要 MFA 码
function KillConfirm({ inc, target, onClose, onDone }: {
  inc: Incident; target?: { id: string; user?: string; client?: string; sql?: string; trxSec: number }; onClose: () => void; onDone: (i: Incident) => void
}) {
  const { t } = useI18n()
  const plan = inc.plan!
  const [guards, setGuards] = useState(plan.guards || [])
  const [checking, setChecking] = useState(true)
  const [needMfa, setNeedMfa] = useState(false)
  const [code, setCode] = useState('')
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState('')
  useEffect(() => {
    api.incidentPreflight(inc.id).then((r) => setGuards(r.guards)).catch((e) => setErr(e instanceof Error ? e.message : String(e))).finally(() => setChecking(false))
  }, [inc.id])
  const allOK = guards.length === 4 && guards.every((g) => g.ok)
  async function go() {
    setBusy(true); setErr('')
    try { onDone(await api.incidentExecute(inc.id, code.trim())) } catch (e) {
      const c = (e as { code?: number }).code
      if (c === CODE_MFA_REQUIRED) setNeedMfa(true)
      else setErr(e instanceof Error ? e.message : String(e))
    } finally { setBusy(false) }
  }
  return (
    <div className="modal-back" onClick={onClose}>
      <div className="modal" role="dialog" aria-modal="true" onClick={(e) => e.stopPropagation()} data-testid="inc-confirm">
        <div className="mh">{t('incConfirmTitle')}</div>
        <dl className="mdl">
          <dt>{t('incTargetPID')}</dt><dd className="mono"><b>{plan.target}</b></dd>
          <dt>{t('incUser')}</dt><dd className="mono">{target?.user || plan.print?.user}@{target?.client || plan.print?.client || '—'}</dd>
          <dt>{t('incSQL')}</dt><dd className="mono ell">{target?.sql || plan.print?.state || '—'}</dd>
          <dt>{t('incStatement')}</dt><dd className="mono">{plan.statement}</dd>
        </dl>
        <div className="warnline">{t('incConfirmWarn')}</div>
        {checking ? <div className="small muted">{t('incPreflighting')}</div> : <Guards guards={guards} />}
        {needMfa && (
          <input className="mfa mono" inputMode="numeric" maxLength={6} autoFocus placeholder={t('incMfaPh')} value={code}
            onChange={(e) => setCode(e.target.value.replace(/\D/g, ''))} data-testid="inc-mfa" />
        )}
        {err && <div className="err small" data-testid="inc-exec-err">{err}</div>}
        <div className="mbar">
          <VButton height="34px" onClick={onClose}>{t('cancel')}</VButton>
          <VButton variant="danger" height="34px" disabled={checking || !allOK || busy || (needMfa && code.length !== 6)} onClick={go} data-testid="inc-exec">
            {t('incExecConfirm')}</VButton>
        </div>
      </div>
    </div>
  )
}

// ---------------- 三期:告警栏 ----------------

const ALERT_FILTERS = ['firing', 'resolved', 'unmatched', 'all'] as const

function AlertsTab() {
  const { t } = useI18n()
  const [f, setF] = useState<(typeof ALERT_FILTERS)[number]>('firing')
  const [sev, setSev] = useState('')
  const [page, setPage] = useState(1)
  const env = useEnvParam()
  const [data, setData] = useState<{ items: Alert[]; total: number; counts: Record<string, number> } | null>(null)
  const load = useEvent(async () => {
    try {
      setData(await api.alerts({ status: f === 'firing' || f === 'resolved' ? f : '', unmatched: f === 'unmatched', severity: sev, page, envs: env.envs }))
    } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  })
  useUpdateEffect(() => { setPage(1) }, [env.key])
  useEffect(() => { void load() }, [f, sev, page, env.key, load])
  useLiveEvents((e) => { if (e.kind === 'alert' || e.kind === 'incident') void load() })
  async function diagnose(a: Alert) {
    try { const r = await api.alertDiagnose(a.id); void nav.push({ query: { id: String(r.incidentId) } }) }
    catch (e) { useUIStore.getState().notifyError(e, t('incCreateFailed')) }
  }
  async function silence(a: Alert, minutes: number) {
    try { await api.alertSilence(a.id, minutes); void load() } catch (e) { useUIStore.getState().notifyError(e, t('actionFailed')) }
  }
  const now = Date.now()
  return (
    <>
      <div className="chips">
        {ALERT_FILTERS.map((k) => (
          <button key={k} className={clsx('chip', f === k && 'on')} data-testid={'al-filter-' + k} onClick={() => { setPage(1); setF(k) }}>
            {t('alFilter_' + k)}{k !== 'all' && ' ' + (data?.counts[k] || 0)}</button>
        ))}
        <span className="sep" />
        {['', 'critical', 'warning', 'info'].map((k) => (
          <button key={k || 'any'} className={clsx('chip', sev === k && 'on')} onClick={() => { setPage(1); setSev(k) }}>{t('alSev_' + (k || 'any'))}</button>
        ))}
      </div>
      <div className="card">
        {data && !data.items.length && <div className="empty">{t('alNone')}</div>}
        {data?.items.map((a) => {
          const muted = !!a.silencedUntil && new Date(a.silencedUntil).getTime() > now
          return (
            <div key={a.id} className={clsx('arow', a.status, muted && 'muted')} data-testid="al-row">
              <span className={clsx('sev', a.severity)}>{t('alSev_' + a.severity)}</span>
              <span className="aname"><span><b>{a.name}</b>{a.count > 1 && <span className="muted small mono"> ×{a.count}</span>}</span>
                {a.summary && <span className="asum">{a.summary}</span>}</span>
              <span className="ainst">{a.connectionId
                ? <><b>{a.instanceName}</b><span className="muted small"> · {t('alMatched_' + a.matchedBy)}</span></>
                : <span className="unmatched" data-testid="al-unmatched">{t('alUnmatched')}{a.instanceHint ? ' · ' + a.instanceHint : ''}</span>}</span>
              <span className="muted small mono">{a.startsAt ? new Date(a.startsAt).toLocaleString() : ''}</span>
              <span className={clsx('astat', a.status)}>{t('alStatus_' + a.status)}{muted && ' · ' + t('alSilenced')}</span>
              <span className="aacts">
                {a.incidentId
                  ? <button className="linkbtn" onClick={() => nav.push({ query: { id: String(a.incidentId) } })} data-testid="al-incident">{'INC-' + a.incidentId}</button>
                  : a.connectionId && a.status === 'firing' ? <button className="ghostbtn" onClick={() => diagnose(a)} data-testid="al-diagnose">{t('alDiagnose')}</button> : null}
                {a.status === 'firing' && (muted
                  ? <button className="ghostbtn" onClick={() => silence(a, 0)} data-testid="al-unsilence">{t('alUnsilence')}</button>
                  : <button className="ghostbtn" onClick={() => silence(a, 60)} data-testid="al-silence">{t('alSilence1h')}</button>)}
              </span>
            </div>
          )
        })}
        {data && data.total > 30 && (
          <div className="pager">
            <button className="ghostbtn" disabled={page <= 1} onClick={() => setPage(page - 1)}>{t('inspPrevPage')}</button>
            <span>{page} / {Math.ceil(data.total / 30)}</span>
            <button className="ghostbtn" disabled={page * 30 >= data.total} onClick={() => setPage(page + 1)}>{t('inspNextPage')}</button>
          </div>
        )}
      </div>
      <div className="muted small">{t('alHowTo')}</div>
    </>
  )
}

// ---------------- 三期:知识库栏 ----------------

const ROOT_CAUSES = ['LOCK_CONTENTION', 'LONG_TRANSACTION', 'SLOW_QUERY', 'CONNECTION_EXHAUSTION', 'REPLICATION_LAG', 'CACHE_PRESSURE',
  'STORAGE_BLOAT', 'CONFIGURATION', 'NO_ISSUE', 'UNKNOWN']

function KBTab() {
  const { t } = useI18n()
  const [rc, setRc] = useState('')
  const [kw, setKw] = useState('')
  const [q, setQ] = useState('')
  const [page, setPage] = useState(1)
  const env = useEnvParam()
  const [data, setData] = useState<{ items: Incident[]; total: number } | null>(null)
  const load = useEvent(async () => {
    try { setData(await api.knowledge({ rootCause: rc, q, page, envs: env.envs })) } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  })
  useUpdateEffect(() => { setPage(1) }, [env.key])
  useEffect(() => { void load() }, [rc, q, page, env.key, load])
  const label = (c: string) => c ? `${c} · ${t('incCat_' + c)}` : t('kbAllCauses')
  return (
    <>
      <div className="kbbar">
        <input className="kbq" value={kw} placeholder={t('kbSearchPh')} onChange={(e) => setKw(e.target.value)}
          onKeyDown={(e) => { if (e.key === 'Enter') { setPage(1); setQ(kw.trim()) } }} data-testid="kb-q" />
        <VSelect value={label(rc)} onChange={(v) => { setPage(1); setRc(ROOT_CAUSES.find((c) => label(c) === v) || '') }}
          options={['', ...ROOT_CAUSES].map(label)} data-testid="kb-rc" />
      </div>
      <div className="card">
        {data && !data.items.length && <div className="empty">{t('kbNone')}</div>}
        {data?.items.map((c) => (
          <div key={c.id} className="kbrow" data-testid="kb-row" onClick={() => nav.push({ query: { id: String(c.id) } })}>
            <span className="mono ino">{c.no}</span>
            <span className="iname"><b>{c.instanceName}</b><span className="muted"> · {c.engine}</span></span>
            <span className="kbrc">
              <span className="cat mono">{c.kbRootCause}</span>
              {c.rootCause && c.rootCause !== c.kbRootCause && <span className="muted small" data-testid="kb-corrected">{t('kbAIWas', { c: c.rootCause })}</span>}
            </span>
            <span className="tags">{c.symptoms.split(',').filter(Boolean).map((sym) => <span key={sym} className="tag">{t('incSym_' + sym)}</span>)}</span>
            <span className="kbnote">{c.kbNote || c.closeNote || ''}</span>
            <span className="muted small mono">{c.closedAt ? new Date(c.closedAt).toLocaleDateString() : ''}</span>
          </div>
        ))}
        {data && data.total > 20 && (
          <div className="pager">
            <button className="ghostbtn" disabled={page <= 1} onClick={() => setPage(page - 1)}>{t('inspPrevPage')}</button>
            <span>{page} / {Math.ceil(data.total / 20)}</span>
            <button className="ghostbtn" disabled={page * 20 >= data.total} onClick={() => setPage(page + 1)}>{t('inspNextPage')}</button>
          </div>
        )}
      </div>
      <div className="muted small">{t('kbHowTo')}</div>
    </>
  )
}

// 闭环后的知识库案例编辑(处置台底部)
function CaseEditor({ inc, onChange }: { inc: Incident; onChange: (i: Incident) => void }) {
  const { t } = useI18n()
  const [archived, setArchived] = useState(!!inc.kbArchived)
  const [rc, setRc] = useState(inc.kbRootCause || inc.rootCause || 'UNKNOWN')
  const [note, setNote] = useState(inc.kbNote || '')
  const [busy, setBusy] = useState(false)
  const label = (c: string) => `${c} · ${t('incCat_' + c)}`
  async function save() {
    setBusy(true)
    try { onChange(await api.incidentCase(inc.id, { archived, rootCause: rc, note: note.trim() })); useUIStore.getState().notify(t('kbSaved'), 'success') }
    catch (e) { useUIStore.getState().notifyError(e, t('actionFailed')) } finally { setBusy(false) }
  }
  return (
    <div className="caseed" data-testid="kb-editor">
      <div className="sec">{t('kbCase')}</div>
      <label className="kbck"><input type="checkbox" checked={archived} onChange={(e) => setArchived(e.target.checked)} data-testid="kb-archived" />{t('kbArchived')}</label>
      <VSelect value={label(rc)} onChange={(v) => setRc(ROOT_CAUSES.find((c) => label(c) === v) || rc)} options={ROOT_CAUSES.map(label)} data-testid="kb-edit-rc" />
      {inc.rootCause && <div className="small muted">{t('kbAIWas', { c: inc.rootCause })}</div>}
      <textarea className="dq" rows={3} maxLength={2000} value={note} onChange={(e) => setNote(e.target.value)} placeholder={t('kbNotePh')} data-testid="kb-note" />
      <VButton height="32px" fullWidth disabled={busy} onClick={save} data-testid="kb-save">{t('kbSave')}</VButton>
    </div>
  )
}

function IncidentAlertList({ id }: { id: number }) {
  const { t } = useI18n()
  const [rows, setRows] = useState<Alert[] | null>(null)
  useEffect(() => { api.incidentAlerts(id).then(setRows).catch(() => setRows([])) }, [id])
  if (!rows) return <div className="empty">{t('incLoading')}</div>
  return (
    <div className="changes" data-testid="inc-alerts">
      {rows.map((a) => (
        <div key={a.id} className="chg">
          <span className={clsx('sev', a.severity)}>{t('alSev_' + a.severity)}</span>
          <b className="small">{a.name}</b>
          <span className={clsx('astat small', a.status)}>{t('alStatus_' + a.status)}</span>
          <span className="mono muted small">{a.startsAt ? new Date(a.startsAt).toLocaleString() : ''}{a.count > 1 ? ' · ×' + a.count : ''}</span>
          {a.summary && <div className="chgcmd">{a.summary}</div>}
        </div>
      ))}
    </div>
  )
}

// 值班通知(#289):此刻谁值班、通知到了哪一级、谁认领了;没人认领时可以在这里认领(停止超时升级)。
function OnCallStrip({ inc, onChange }: { inc: Incident; onChange: (i: Incident) => void }) {
  const { t } = useI18n()
  const [open, setOpen] = useState(false)
  const [busy, setBusy] = useState(false)
  if (!inc.pagedAt && !inc.onCall) return null
  const level = (n?: number) => t('incPageLevel_' + (n ?? 0))
  async function ack() {
    setBusy(true)
    try { onChange(await api.incidentAck(inc.id)) } catch (e) { useUIStore.getState().notifyError(e, t('actionFailed')) } finally { setBusy(false) }
  }
  const pages = inc.pages || []
  return (
    <div className="card oncall" data-testid="inc-oncall">
      <div className="oc-row">
        {inc.onCall && (
          <span className="oc-now">{t('incOnCallNow')}
            <b>{inc.onCall.primary?.name || t('ocNobody')}</b>
            <span className="muted"> / {t('ocSecondary')} </span><b>{inc.onCall.secondary?.name || t('ocNobody')}</b>
          </span>
        )}
        {inc.pagedAt && <span className="oc-paged" data-testid="inc-paged">{t('incPagedTo', { level: level(inc.pageLevel) })} · {new Date(inc.pagedAt).toLocaleTimeString()}</span>}
        <span className="grow" />
        {inc.ackedAt
          ? <span className="oc-acked" data-testid="inc-acked">✓ {t('incAckedBy', { name: inc.ackedByName || '' })} · {new Date(inc.ackedAt).toLocaleTimeString()}</span>
          : inc.pagedAt && inc.status !== 'closed' && (
            <VButton height="30px" disabled={busy} onClick={ack} data-testid="inc-ack">{t('incAck')}</VButton>
          )}
        {!!pages.length && (
          <button className="oc-more" onClick={() => setOpen(!open)} data-testid="inc-pages-toggle">{t('incPagesN', { n: pages.length })}</button>
        )}
      </div>
      {open && (
        <div className="oc-pages" data-testid="inc-pages">
          {pages.map((p) => (
            <div key={p.id} className={clsx('oc-page', !p.ok && 'fail')}>
              <span className="mono">{new Date(p.createdAt).toLocaleTimeString()}</span>
              <span>{level(p.level)}</span>
              <span>{p.channel === 'lark-group' ? t('incPageGroup') : `${p.userName} · ${p.channel === 'lark' ? 'Lark' : 'Telegram'}`}</span>
              <span>{p.ok ? t('incPageOk') : t('incPageFail') + (p.error ? ' · ' + p.error : '')}</span>
            </div>
          ))}
        </div>
      )}
    </div>
  )
}
