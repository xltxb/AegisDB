// 慢查询与风险语句周报(#465)。
//
// 地址里的 ?week=YYYY-MM-DD 决定看哪一周(刷新、分享链接都回到同一处);没带时看最新的一份。
// 管理员与审计员看全部实例;其他人只拿得到自己能访问的实例,合计按这些实例重算 —— 过滤在服务端做,
// 这里只是照着显示,并说明看到的是一部分。
// 语句都是服务端抹过字面量的;非 SQL 引擎只留命令名。
import { useState } from 'react'
import clsx from 'clsx'
import { RefreshCw } from 'lucide-react'
import api from '@/api'
import { useUIStore } from '@/stores/ui'
import { useI18n } from '@/hooks/useI18n'
import { nav, useRoute } from '@/hooks/useNav'
import { useMountEffect, useUpdateEffect } from '@/hooks/effects'
import type { WeeklyCounts, WeeklyInstance, WeeklyList, WeeklyReport } from '@/types'
import './WeeklyReportView.scoped.css'

const COUNT_KEYS: (keyof WeeklyCounts)[] = ['executed', 'slow', 'blocked', 'toApproval', 'approvedExec', 'rejected', 'highDirect', 'denied']

/** 上一周的周一(本地日期),手动生成的默认值。 */
function lastMonday(): string {
  const d = new Date()
  const back = (d.getDay() + 6) % 7 + 7
  d.setDate(d.getDate() - back)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}`
}

export default function WeeklyReportView() {
  const { t } = useI18n()
  const route = useRoute()
  const week = route.query.week || ''

  const [list, setList] = useState<WeeklyList | null>(null)
  const [report, setReport] = useState<WeeklyReport | null>(null)
  const [missing, setMissing] = useState(false)
  const [genWeek, setGenWeek] = useState(lastMonday())
  const [notify, setNotify] = useState(false)
  const [busy, setBusy] = useState(false)

  async function loadList() {
    try { setList(await api.weeklyList()) } catch (e) { useUIStore.getState().notifyError(e, t('loadFailed')) }
  }
  async function loadReport(w: string) {
    setMissing(false)
    try { setReport(await api.weeklyReport(w)) } catch { setReport(null); setMissing(true) }
  }
  useMountEffect(() => { void loadList() })
  // 没指定周时看最新的一份
  const shown = week || list?.items[0]?.weekStart || ''
  useUpdateEffect(() => { if (shown) void loadReport(shown); else setReport(null) }, [shown])
  useMountEffect(() => { if (shown) void loadReport(shown) })

  async function generate() {
    setBusy(true)
    try {
      const r = await api.weeklyGenerate(genWeek, notify)
      useUIStore.getState().notify(t(notify ? 'wkGeneratedPushed' : 'wkGenerated', { week: r.weekStart }), 'success')
      await loadList()
      if (r.weekStart === shown) await loadReport(shown)
      else nav.push({ path: '/weekly-reports', query: { week: r.weekStart } })
    } catch (e) { useUIStore.getState().notifyError(e, t('wkGenerateFailed')) } finally { setBusy(false) }
  }

  const sched = list?.schedule
  return (
    <div className="scy page">
      <div className="v-head">
        <div className="v-head-l">
          <div className="v-eyebrow">WEEKLY</div>
          <div className="v-h1">{t('t_weekly')}</div>
          {sched && (
            <div className="v-sub" data-testid="wk-schedule">
              {sched.enabled ? t('wkScheduleOn', { day: t('wkDay' + sched.weekday), at: sched.at }) : t('wkScheduleOff')}
            </div>
          )}
        </div>
      </div>

      <div className="toolbar">
        <label className="field">
          <span>{t('wkWeek')}</span>
          <select data-testid="wk-week" value={shown} onChange={e => nav.push({ path: '/weekly-reports', query: { week: e.target.value } })}>
            {!list?.items.length && <option value="">{t('wkNone')}</option>}
            {list?.items.map(w => <option key={w.weekStart} value={w.weekStart}>{w.weekStart}</option>)}
          </select>
        </label>
        {list?.canGenerate && (
          <div className="gen" data-testid="wk-gen">
            <input type="date" value={genWeek} onChange={e => setGenWeek(e.target.value)} data-testid="wk-gen-week" />
            <label className="chk"><input type="checkbox" checked={notify} onChange={e => setNotify(e.target.checked)} data-testid="wk-gen-notify" />{t('wkNotify')}</label>
            <button className="ghostbtn" disabled={busy || !genWeek} onClick={generate} data-testid="wk-gen-run">
              <RefreshCw size={13} />{busy ? t('wkGenerating') : t('wkGenerate')}</button>
          </div>
        )}
      </div>

      {missing && <div className="card"><div className="empty">{t('wkMissing', { week: shown })}</div></div>}
      {!shown && list && <div className="card"><div className="empty" data-testid="wk-empty">{t('wkEmpty')}</div></div>}

      {report && (
        <>
          <div className="card" data-testid="wk-overview">
            <div className="chead">
              <div className="ct">{t('wkRange', { from: report.weekStart, to: report.weekEnd })}</div>
              <div className="cs grow">{t('wkParams', { ms: report.slowMs, n: report.topN })}</div>
            </div>
            {!report.full && <div className="note" data-testid="wk-partial">{t('wkPartial')}</div>}
            {report.dbTopHidden && <div className="note" data-testid="wk-dbtop-hidden">{t('wkDbTopHidden')}</div>}
            {report.truncated && <div className="note" data-testid="wk-truncated">{t('wkTruncated', { n: report.topN })}</div>}
            <Counts cur={report.overview} prev={report.prev} />
          </div>
          {report.instances.length === 0 && <div className="card"><div className="empty">{t('wkNoInstances')}</div></div>}
          {report.instances.map(i => <Instance key={i.connectionId} inst={i} />)}
        </>
      )}
    </div>
  )
}

function Counts({ cur, prev }: { cur: WeeklyCounts; prev: WeeklyCounts }) {
  const { t } = useI18n()
  return (
    <div className="metrics">
      {COUNT_KEYS.map(k => {
        const d = cur[k] - prev[k]
        return (
          <div key={k} className="mcell" data-testid={'wk-count-' + k}>
            <div className="ml">{t('wkCount_' + k)}</div>
            <div className="mv">{cur[k]}</div>
            <div className={clsx('md', d > 0 && 'up', d < 0 && 'down')}>{d === 0 ? t('wkSame') : t('wkDelta', { d: d > 0 ? '+' + d : String(d) })}</div>
          </div>
        )
      })}
    </div>
  )
}

function Instance({ inst }: { inst: WeeklyInstance }) {
  const { t } = useI18n()
  const empty = !inst.slow.length && !inst.dbTop.length && !inst.risky.length && !inst.denials.length
  return (
    <div className="card" data-testid="wk-inst">
      <div className="chead">
        <div className="ct" data-testid="wk-inst-name">{inst.name}</div>
        <div className="cs grow">{inst.engine}</div>
      </div>
      <Counts cur={inst.counts} prev={inst.prev} />
      {empty && <div className="empty small">{t('wkInstQuiet')}</div>}
      {inst.slow.length > 0 && (
        <Section title={t('wkSlow')}>
          <table className="tbl" data-testid="wk-slow">
            <thead><tr><th>{t('wkSql')}</th><th>{t('wkTimes')}</th><th>{t('wkMax')}</th><th>{t('wkAvg')}</th><th>{t('wkActors')}</th></tr></thead>
            <tbody>{inst.slow.map((s, i) => (
              <tr key={i}><td className="sql mono">{s.sql}</td><td>{s.count}</td><td>{s.maxMs} ms</td><td>{s.avgMs} ms</td><td>{s.actors.join(', ')}</td></tr>
            ))}</tbody>
          </table>
        </Section>
      )}
      {inst.dbTop.length > 0 && (
        <Section title={t('wkDbTop')} sub={t('wkDbTopSub', { days: inst.dbTopDays.join(', ') })}>
          <table className="tbl" data-testid="wk-dbtop">
            <thead><tr><th>{t('wkSql')}</th><th>{t('wkDb')}</th><th>{t('wkCalls')}</th><th>{t('wkTotal')}</th><th>{t('wkAvg')}</th><th>{t('wkDays')}</th></tr></thead>
            <tbody>{inst.dbTop.map((s, i) => (
              <tr key={i}><td className="sql mono">{s.sql}</td><td>{s.db || '—'}</td><td>{s.calls}</td><td>{s.totalSec.toFixed(1)} s</td><td>{s.avgMs.toFixed(1)} ms</td><td>{s.days}</td></tr>
            ))}</tbody>
          </table>
        </Section>
      )}
      {inst.risky.length > 0 && (
        <Section title={t('wkRisky')}>
          <table className="tbl" data-testid="wk-risky">
            <thead><tr><th>{t('wkActor')}</th><th>{t('wkSql')}</th><th>{t('wkCount_blocked')}</th><th>{t('wkCount_toApproval')}</th><th>{t('wkCount_approvedExec')}</th><th>{t('wkCount_rejected')}</th><th>{t('wkDirect')}</th></tr></thead>
            <tbody>{inst.risky.map((r, i) => (
              <tr key={i}><td>{r.actor}</td><td className="sql mono">{r.sql}</td><td>{r.blocked}</td><td>{r.toApproval}</td><td>{r.approvedExec}</td><td>{r.rejected}</td><td>{r.direct ?? 0}</td></tr>
            ))}</tbody>
          </table>
        </Section>
      )}
      {inst.denials.length > 0 && (
        <Section title={t('wkDenials')}>
          <table className="tbl" data-testid="wk-denials">
            <thead><tr><th>{t('wkActor')}</th><th>{t('wkSource')}</th><th>{t('wkTimes')}</th></tr></thead>
            <tbody>{inst.denials.map((d, i) => (
              <tr key={i}><td>{d.actor}</td><td>{d.source ? t('auditSrc_' + d.source) : t('auditSrc_unknown')}</td><td>{d.count}</td></tr>
            ))}</tbody>
          </table>
        </Section>
      )}
    </div>
  )
}

function Section({ title, sub, children }: { title: string; sub?: string; children: React.ReactNode }) {
  return (
    <div className="sec">
      <div className="sech"><span className="sect">{title}</span>{sub && <span className="secs">{sub}</span>}</div>
      {children}
    </div>
  )
}
