// AI 巡检报告(.scratch/inspection-report 工单 04)。
//
// 一个页面三种视图,由地址里的参数决定 —— 刷新、分享链接都回到同一处:
//   - 无参数:实例列表,每个实例一行,异常的在前;
//   - ?instance=ID:这个实例的报告历史;
//   - ?instance=ID&report=ID:报告查看器。
//
// 报告有两个来源:外部巡检系统经开放接口推来的,与网关自己采集生成的(.scratch/db-inspect,source = gateway)。
// 支持巡检的实例在报告历史页有"立即巡检"与"智能诊断"两个按钮;诊断结果只在页面上看,不入报告表。
//
// 报告是外部系统生成的 HTML,放进 sandbox="allow-scripts" 的 iframe 里显示(地址是 .../view,不用 srcdoc:
// srcdoc 会继承控制台页面的 CSP,报告里的脚本就跑不了了):脚本能跑
// (内联图表照常画),但报告运行在"无来源"的隔离环境里,读不到平台的登录凭证和本地存储、
// 动不了父页面、不能跳走或弹窗。**不要**给它加 allow-same-origin。
import { useEffect, useState } from 'react'
import clsx from 'clsx'
import { Search, ChevronLeft, Download, CircleAlert, TriangleAlert, CircleCheck, CircleHelp, Play, Sparkles, Copy } from 'lucide-react'
import api from '@/api'
import { localizeText } from '@/api/http'
import { copyText } from '@/lib/clipboard'
import VButton from '@/components/common/VButton'
import { useUIStore } from '@/stores/ui'
import { useEnvTierStore } from '@/stores/envtier'
import { saveBlob } from '@/lib/download'
import { useI18n } from '@/hooks/useI18n'
import { nav, useRoute } from '@/hooks/useNav'
import { useEvent } from '@/hooks/useEvent'
import { useStateRef } from '@/hooks/useStateRef'
import { useMountEffect, useUpdateEffect } from '@/hooks/effects'
import type { InspectionLatestRow, InspectionReport, InspectSchedule, DiagnoseResult, InspectionFinding } from '@/types'
import './InspectionView.scoped.css'

const FILTERS = ['all', 'critical', 'warning', 'missing', 'ok'] as const
type Filter = (typeof FILTERS)[number]

// 状态:严重 > 警告 > 今天没收到 > 正常。今天没收到 = 从没收到过,或最新一份不是今天的。
type State = 'critical' | 'warning' | 'missing' | 'ok'
const rank: Record<State, number> = { critical: 0, warning: 1, missing: 2, ok: 3 }
const STATE_ICON = { critical: CircleAlert, warning: TriangleAlert, missing: CircleHelp, ok: CircleCheck }

const pageSize = 30
const scoreText = (s?: number | null) => (s === undefined || s === null ? '—' : String(s))

export default function InspectionView() {
  const { t } = useI18n()
  const route = useRoute()
  const envtier = useEnvTierStore()

  const instanceId = Number(route.query.instance) || 0
  const reportId = Number(route.query.report) || 0

  // ---- 实例列表 ----
  const [rows, setRows] = useState<InspectionLatestRow[]>([])
  const [today, setToday] = useState('')
  const [loaded, setLoaded] = useState(false)
  const [kw, setKw] = useState('')
  const [filter, setFilter] = useState<Filter>('all')
  const [schedule, setSchedule] = useState<InspectSchedule | null>(null)

  function state(r: InspectionLatestRow): State {
    if (r.report && r.report.reportDate === today) {
      if (r.report.level === 'critical') return 'critical'
      if (r.report.level === 'warning') return 'warning'
      return 'ok'
    }
    return 'missing'
  }
  const tierCode = (env: string) => (envtier.tierOf(env)?.code || env || '').toUpperCase()

  const counts: Record<State, number> = { critical: 0, warning: 0, missing: 0, ok: 0 }
  for (const r of rows) counts[state(r)]++
  const received = rows.length - counts.missing
  const q = kw.trim().toLowerCase()
  const shown = rows
    .filter((r) => (filter === 'all' || state(r) === filter) && (!q || r.instance.toLowerCase().includes(q)))
    .sort((a, b) => rank[state(a)] - rank[state(b)] || a.instance.localeCompare(b.instance))

  async function loadLatest() {
    try {
      await useEnvTierStore.getState().load().catch(() => {})
      const r = await api.inspectionLatest()
      setRows(r.items ?? [])
      setToday(r.today)
      setSchedule(r.schedule ?? null)
    } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) } finally { setLoaded(true) }
  }

  // ---- 报告历史 ----
  const [history, setHistory] = useState<InspectionReport[]>([])
  const [historyTotal, setHistoryTotal] = useState(0)
  const [page, setPage, pageRef] = useStateRef(1)
  const currentRow = rows.find((r) => r.connectionId === instanceId) || null
  const loadHistory = useEvent(async () => {
    if (!instanceId) return
    try {
      const r = await api.inspectionHistory(instanceId, pageRef.current, pageSize)
      setHistory(r.items ?? [])
      setHistoryTotal(r.total)
    } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  })

  // ---- 查看器 ----
  const [report, setReport] = useState<InspectionReport | null>(null)
  const [showAllFindings, setShowAllFindings] = useState(false)
  const order: Record<string, number> = { critical: 0, warning: 1, info: 2 }
  const allFindings = (report?.findings || []).slice().sort((a, b) => (order[a.severity] ?? 9) - (order[b.severity] ?? 9))
  const findings = showAllFindings ? allFindings : allFindings.slice(0, 5)
  const loadReport = useEvent(async () => {
    setReport(null); setShowAllFindings(false)
    if (!reportId) return
    try { setReport(await api.inspectionReport(reportId)) } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  })
  async function download() {
    if (!report) return
    let html: string
    try { html = await api.inspectionHtml(report.id) } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')); return }
    saveBlob(new Blob([html], { type: 'text/html;charset=utf-8' }), `${report.instanceName}-${report.reportDate}.html`)
  }

  // ---- 网关巡检与智能诊断 ----
  const [running, setRunning] = useState(false)
  const [diagOpen, setDiagOpen] = useState(false)
  const [question, setQuestion] = useState('')
  const [diagBusy, setDiagBusy] = useState(false)
  const [diag, setDiag] = useState<DiagnoseResult | null>(null)
  async function runNow() {
    if (!instanceId || running) return
    setRunning(true)
    try {
      const rep = await api.inspectionRun(instanceId)
      useUIStore.getState().notify(t('inspRunDone', { score: scoreText(rep.score), level: levelText(rep.level) }), 'success')
      void loadLatest()
      void loadHistory()
      openReport(rep.id)
    } catch (e) { useUIStore.getState().notifyError(e, t('inspRunFailed')) } finally { setRunning(false) }
  }
  async function diagnose() {
    if (!instanceId || diagBusy) return
    setDiagBusy(true); setDiag(null)
    try { setDiag(await api.inspectionDiagnose(instanceId, question.trim())) } catch (e) { useUIStore.getState().notifyError(e, t('inspDiagFailed')) } finally { setDiagBusy(false) }
  }
  useEffect(() => { setDiagOpen(false); setDiag(null); setQuestion('') }, [instanceId])

  function openInstance(id: number) { void nav.push({ query: { instance: String(id) } }) }
  function openReport(id: number) { void nav.push({ query: { instance: String(instanceId), report: String(id) } }) }
  function back() {
    if (reportId) void nav.push({ query: { instance: String(instanceId) } })
    else void nav.push({ query: {} })
  }

  useMountEffect(() => { void loadLatest() })
  useEffect(() => { setPage(1); void loadHistory() }, [instanceId, setPage, loadHistory])
  useEffect(() => { void loadReport() }, [reportId, loadReport])
  useUpdateEffect(() => { void loadHistory() }, [page])

  const levelText = (l?: string) => t('inspLevel_' + (l || 'none'))

  return (
    <div className="scy page">
      <div className="v-head">
        <div className="v-head-l">
          <div className="v-eyebrow">INSPECTION</div>
          <div className="v-h1">{t('t_inspection')}</div>
          <div className="v-sub" data-testid="insp-summary">
            {t('inspSummary', { got: received, total: rows.length, c: counts.critical, w: counts.warning })}
          </div>
          {schedule && (
            <div className="v-sub" data-testid="insp-schedule">
              {schedule.enabled ? t('inspScheduleOn', { at: schedule.dailyAt }) : t('inspScheduleOff')}
              {' · '}{schedule.ai ? t('inspScheduleAI') : t('inspScheduleNoAI')}
            </div>
          )}
        </div>
      </div>

      {reportId ? (
        // 查看器
        <>
          <button className="backlink" onClick={back}><ChevronLeft size={14} />{t('inspBackHistory')}</button>
          {report && (
            <div className="card viewer" data-testid="insp-viewer">
              <div className="vhead">
                <div className="grow">
                  <div className="vt">{report.instanceName} · {report.reportDate}</div>
                  <div className="vs">
                    <span className={clsx('lv', report.level)}>{levelText(report.level)}</span>
                    <span>{t('inspScore')} {scoreText(report.score)}</span>
                    <span>{t('inspCounts', { c: report.criticalCount, w: report.warningCount, i: report.infoCount })}</span>
                    {report.source && <span className="src" data-testid="insp-source">{t('inspSource_' + report.source)}</span>}
                  </div>
                </div>
                <button className="ghostbtn" data-testid="insp-download" onClick={download}><Download size={14} />{t('inspDownload')}</button>
              </div>
              {findings.length > 0 && (
                <div className="findings">
                  {findings.map((f, i) => (
                    <div key={i} className={clsx('frow', f.severity)}>
                      <span className={clsx('lv', f.severity === 'info' ? 'ok' : f.severity)}>{t('inspSev_' + f.severity)}</span>
                      {f.category && <span className="fcat">{f.category}</span>}
                      <span className="ftitle">{f.title}</span>
                      {f.object && <span className="fobj mono">{f.object}</span>}
                    </div>
                  ))}
                  {(report.findings || []).length > 5 && (
                    <button className="morebtn" onClick={() => setShowAllFindings(!showAllFindings)}>
                      {showAllFindings ? t('inspFindingsLess') : t('inspFindingsAll', { n: (report.findings || []).length })}
                    </button>
                  )}
                </div>
              )}
              {/* 沙箱:只给 allow-scripts。不要加 allow-same-origin / allow-top-navigation / allow-popups(见文件头)。 */}
              <iframe className="frame" sandbox="allow-scripts" src={api.inspectionViewUrl(report.id)} title={report.instanceName} data-testid="insp-frame" />
            </div>
          )}
        </>
      ) : instanceId ? (
        // 报告历史
        <>
          <button className="backlink" onClick={back}><ChevronLeft size={14} />{t('inspBackList')}</button>
          <div className="card">
            <div className="chead">
              <div className="ct">{currentRow?.instance || ''}</div>
              <div className="cs grow">{t('inspHistorySub', { n: historyTotal })}</div>
              {currentRow?.inspectable && (
                <div className="acts">
                  <button className="ghostbtn" data-testid="insp-run" disabled={running} onClick={runNow}>
                    <Play size={13} />{running ? t('inspRunning') : t('inspRunNow')}</button>
                  <button className={clsx('ghostbtn', diagOpen && 'on')} data-testid="insp-diag-open" onClick={() => setDiagOpen(!diagOpen)}>
                    <Sparkles size={13} />{t('inspDiagnose')}</button>
                </div>
              )}
            </div>
            {diagOpen && (
              <DiagnosePanel question={question} setQuestion={setQuestion} busy={diagBusy} result={diag} onRun={diagnose} aiOn={!!schedule?.ai} levelText={levelText} />
            )}
            {!history.length && <div className="empty">{t('inspHistoryNone')}</div>}
            {history.map((h) => (
              <div key={h.id} className="hrow" data-testid="insp-history" onClick={() => openReport(h.id)}>
                <span className="hdate mono">{h.reportDate}</span>
                <span className={clsx('lv', h.level)}>{levelText(h.level)}</span>
                <span className="hscore">{t('inspScore')} {scoreText(h.score)}</span>
                <span className="hcnt">{t('inspCounts', { c: h.criticalCount, w: h.warningCount, i: h.infoCount })}</span>
              </div>
            ))}
            {historyTotal > pageSize && (
              <div className="pager">
                <button className="ghostbtn" disabled={page <= 1} onClick={() => setPage((p) => p - 1)}>{t('inspPrevPage')}</button>
                <span>{page} / {Math.ceil(historyTotal / pageSize)}</span>
                <button className="ghostbtn" disabled={page * pageSize >= historyTotal} onClick={() => setPage((p) => p + 1)}>{t('inspNextPage')}</button>
              </div>
            )}
          </div>
        </>
      ) : (
        // 实例列表
        <>
          <div className="toolbar">
            <div className="search"><Search size={14} /><input value={kw} onChange={(e) => setKw(e.target.value)} placeholder={t('inspSearchPh')} data-testid="insp-search" /></div>
            <div className="chips">
              {FILTERS.map((f) => (
                <button key={f} className={clsx('chip', filter === f && 'on')} data-testid={'insp-filter-' + f} onClick={() => setFilter(f)}>
                  {t('inspFilter_' + f)}{f !== 'all' && counts[f]}
                </button>
              ))}
            </div>
          </div>
          <div className="card">
            {loaded && !rows.length ? <div className="empty">{t('inspNoInstances')}</div>
              : loaded && rows.every((r) => !r.report) ? <div className="empty">{t('inspNoReportsYet')}</div> : null}
            {shown.map((r) => {
              const st = state(r)
              const Icon = STATE_ICON[st]
              return (
                <div key={r.connectionId} className={clsx('irow', st)} data-testid="insp-row" onClick={() => openInstance(r.connectionId)}>
                  <Icon size={15} className="hi" />
                  <span className="iname">{r.instance}</span>
                  <span className="itier">{tierCode(r.env)}</span>
                  <span className="ieng">{r.engine}</span>
                  <span className="idate mono">{r.report ? r.report.reportDate : '—'}</span>
                  <span className={clsx('lv', st === 'missing' ? 'missing' : r.report?.level)}>{st === 'missing' ? t('inspMissing') : levelText(r.report?.level)}</span>
                  <span className="iscore">{scoreText(r.report?.score)}</span>
                  <span className="icnt">{r.report ? t('inspCounts', { c: r.report.criticalCount, w: r.report.warningCount, i: r.report.infoCount }) : ''}</span>
                </div>
              )
            })}
          </div>
        </>
      )}
    </div>
  )
}

const PRIO_ORDER = { high: 0, medium: 1, low: 2 } as const

// 智能诊断:描述现象 → 网关现采快照、规则给结论、AI 分析根因。结果只在这里看,不入报告表。
function DiagnosePanel(p: {
  question: string; setQuestion: (v: string) => void; busy: boolean; result: DiagnoseResult | null
  onRun: () => void; aiOn: boolean; levelText: (l?: string) => string
}) {
  const { t } = useI18n()
  const r = p.result
  const s = r?.snapshot
  const findings: InspectionFinding[] = r ? [...r.findings, ...(r.ai.findings || []).map((f) => ({ ...f, category: 'ai' }))] : []
  const order: Record<string, number> = { critical: 0, warning: 1, info: 2 }
  findings.sort((a, b) => (order[a.severity] ?? 9) - (order[b.severity] ?? 9))
  const advice = (r?.ai.recommendations || []).slice().sort((a, b) => PRIO_ORDER[a.priority] - PRIO_ORDER[b.priority])
  const metric = (label: string, v: string | number | undefined | null) => (
    <div className="mcell"><div className="ml">{t(label)}</div><div className="mv">{v === undefined || v === null || v === '' ? '—' : v}</div></div>
  )
  async function copy(sql: string) {
    useUIStore.getState().notify(t(await copyText(sql) ? 'inspDiagCopied' : 'inspDiagCopyFailed'), 'success')
  }
  return (
    <div className="diag" data-testid="insp-diag">
      <textarea className="dq" rows={3} value={p.question} maxLength={1000} onChange={(e) => p.setQuestion(e.target.value)}
        placeholder={t('inspDiagPh')} data-testid="insp-diag-q" />
      <div className="dbar">
        <span className="dnote">{p.aiOn ? t('inspDiagNote') : t('inspDiagNoteNoAI')}</span>
        <VButton height="32px" onClick={p.onRun} disabled={p.busy} data-testid="insp-diag-run">
          {p.busy ? t('inspDiagBusy') : t('inspDiagRun')}</VButton>
      </div>
      {r && s && (
        <div className="dres" data-testid="insp-diag-result">
          <div className="dhead">
            <span className={clsx('lv', r.level)}>{p.levelText(r.level)}</span>
            <span>{t('inspScore')} {r.score}</span>
            <span className="muted">{s.version} · {t('inspDiagTook', { ms: s.tookMs })}</span>
          </div>
          {r.ai.ran ? (
            <div className="aibox" data-testid="insp-diag-ai">
              {r.ai.summary && <p>{r.ai.summary}</p>}
              {r.ai.rootCause && <p><b>{t('inspDiagRootCause')}</b>{r.ai.rootCause}</p>}
              {advice.map((a, i) => (
                <div key={i} className="adv">
                  <div className="advh"><span className={clsx('prio', a.priority)}>{t('inspPrio_' + a.priority)}</span><b>{a.title}</b></div>
                  <div className="advd">{a.detail}</div>
                  {a.sql && (
                    <div className="advsql"><pre className="mono">{a.sql}</pre>
                      <button className="cpy" title={t('inspDiagCopy')} onClick={() => copy(a.sql!)}><Copy size={12} /></button></div>
                  )}
                </div>
              ))}
              <div className="muted small">{t('inspDiagAIFoot', { model: r.ai.model || '' })}</div>
            </div>
          ) : (
            <div className="muted small" data-testid="insp-diag-noai">{t('inspDiagNoAI')}{localizeText(r.ai.error, r.ai.errorRef)}</div>
          )}
          <div className="metrics">
            {metric('inspMConn', s.connections !== undefined ? `${s.connections} / ${s.maxConnections ?? '—'}` : null)}
            {metric('inspMActive', s.activeSessions)}
            {metric('inspMCache', s.cacheHitPct !== undefined ? s.cacheHitPct.toFixed(2) + '%' : null)}
            {metric('inspMLong', s.sessions.length)}
            {metric('inspMBlocked', s.blocked.length)}
            {metric('inspMUptime', s.uptimeSec !== undefined ? Math.floor(s.uptimeSec / 3600) + 'h' : null)}
          </div>
          {findings.length > 0 ? (
            <div className="findings">
              {findings.map((f, i) => (
                <div key={i} className={clsx('frow', f.severity)}>
                  <span className={clsx('lv', f.severity === 'info' ? 'ok' : f.severity)}>{t('inspSev_' + f.severity)}</span>
                  {f.category && <span className="fcat">{f.category}</span>}
                  <span className="ftitle">{f.title}</span>
                  {f.object && <span className="fobj mono">{f.object}</span>}
                  {f.detail && <div className="fdet">{f.detail}</div>}
                </div>
              ))}
            </div>
          ) : <div className="empty">{t('inspDiagHealthy')}</div>}
          {[...s.blocked, ...s.sessions].length > 0 && (
            <div className="sess">
              {[...s.blocked, ...s.sessions].slice(0, 12).map((x, i) => (
                <div key={i} className="srow2">
                  <span className="lv">{t('inspKind_' + x.kind)}</span>
                  <span className="mono">#{x.id}</span>
                  <span className="muted">{x.seconds}s</span>
                  <span className="mono sql">{x.sql}</span>
                </div>
              ))}
            </div>
          )}
        </div>
      )}
    </div>
  )
}
