import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon, ME } from './helpers'

// 三期(.scratch/ai-incident/PRD-phase3.md):告警栏、知识库、顶栏徽标、告警触发的诊断单、案例编辑、实时推送。

const ADMIN = { ...ME, menus: { ...ME.menus, inspection: true } }
const AT = '2026-12-07T03:00:00Z'
const SUMMARY = { critical: 2, warning: 1, info: 0, pending: 3, adoption: 75, cases: 8 }

const alert = (over: Record<string, unknown>) => ({
  id: 1, source: 'alertmanager', fingerprint: 'f', name: 'MySQLLockWait', severity: 'critical', status: 'firing', connectionId: 2, instanceName: 'prod-order',
  instanceHint: '', matchedBy: 'name', summary: '锁等待超过 30 秒', incidentId: 0, count: 1, startsAt: AT, createdAt: AT, updatedAt: AT, ...over,
})
const ALERTS = [
  alert({ id: 1, incidentId: 12, count: 3 }),
  alert({ id: 2, name: 'ReplicationLag', severity: 'warning', matchedBy: 'hostport' }),
  alert({ id: 3, name: 'DiskFull', connectionId: 0, instanceName: '', instanceHint: '10.1.1.1:9104', matchedBy: '' }),
]

const inc = (over: Record<string, unknown> = {}) => ({
  id: 12, no: 'INC-12', traceId: 't12', connectionId: 2, instanceName: 'prod-order', engine: 'MySQL 8.0', env: 'prod', status: 'pending',
  trigger: 'alert', alertCount: 2, question: '告警:MySQLLockWait', level: 'warning', score: 84, symptoms: 'locks', rootCause: 'LOCK_CONTENTION',
  confidence: 90, runs: 1, createdByName: 'alertmanager', createdAt: AT, updatedAt: AT, inspectable: true, findings: [],
  timeline: [{ step: 'created', at: AT, ok: true, by: 'alertmanager', note: '告警 MySQLLockWait(critical)' }, { step: 'collect', at: AT, ok: true, tookMs: 900 },
    { step: 'ai', at: AT, ok: true, tookMs: 3000, model: 'claude-opus-5-5' }, { step: 'alert', at: AT, ok: true, note: '告警 SlowQueries(critical)' }, { step: 'pending', at: AT, ok: true }],
  ...over,
})

async function base(page: Page) {
  const calls = { silence: [] as unknown[], diagnose: 0, kbq: [] as string[], case: [] as unknown[], incidentGets: 0 }
  await stubCommon(page)
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(ADMIN)))
  await page.route('**/api/v1/alerts/summary', (r) => r.fulfill(envelope(SUMMARY)))
  await page.route((u) => u.pathname.endsWith('/api/v1/alerts'), (r) => r.fulfill(envelope({ items: ALERTS, total: 3, counts: { firing: 3, resolved: 0, unmatched: 1 } })))
  await page.route(/\/api\/v1\/alerts\/\d+\/silence$/, (r) => { calls.silence.push(r.request().postDataJSON()); return r.fulfill(envelope(ALERTS[0])) })
  await page.route(/\/api\/v1\/alerts\/2\/diagnose$/, (r) => { calls.diagnose++; return r.fulfill(envelope({ incidentId: 12 })) })
  await page.route((u) => u.pathname.endsWith('/api/v1/knowledge'), (r) => {
    calls.kbq.push(new URL(r.request().url()).searchParams.get('q') || '')
    return r.fulfill(envelope({ items: [
      inc({ id: 9, no: 'INC-9', status: 'closed', kbArchived: true, kbRootCause: 'LONG_TRANSACTION', rootCause: 'LOCK_CONTENTION', kbNote: '批处理持锁,已改分批提交', closedAt: AT }),
      inc({ id: 8, no: 'INC-8', status: 'closed', kbArchived: true, kbRootCause: 'SLOW_QUERY', rootCause: 'SLOW_QUERY', closeNote: '加索引', closedAt: AT }),
    ], total: 2 }))
  })
  await page.route((u) => u.pathname.endsWith('/api/v1/incidents'), (r) => r.fulfill(envelope({ items: [inc()], total: 1, counts: { pending: 1 } })))
  await page.route('**/api/v1/incidents/12/alerts', (r) => r.fulfill(envelope(ALERTS.slice(0, 1).concat([alert({ id: 4, name: 'SlowQueries', incidentId: 12 })]))))
  await page.route('**/api/v1/incidents/12/case', (r) => { calls.case.push(r.request().postDataJSON()); return r.fulfill(envelope(inc({ status: 'closed', kbArchived: true, kbRootCause: 'LONG_TRANSACTION' }))) })
  return calls
}

test('顶栏告警徽标:严重 + 警告的数,有严重就红;点进告警栏', async ({ page }) => {
  await base(page)
  await page.route('**/api/v1/incidents/12', (r) => r.fulfill(envelope(inc())))
  await page.goto('/#/dashboard')
  const b = page.getByTestId('alert-badge')
  await expect(b).toContainText('3')
  await expect(b).toHaveClass(/crit/)
  await b.click()
  await expect(page).toHaveURL(/#\/incidents\?tab=alerts/)
  await expect(page.getByTestId('al-row')).toHaveCount(3)
})

test('诊断页页头统计与三栏;告警栏:匹配方式、未关联、诊断与静默', async ({ page }) => {
  const calls = await base(page)
  await page.route('**/api/v1/incidents/12', (r) => r.fulfill(envelope(inc())))
  await page.goto('/#/incidents?tab=alerts')
  await expect(page.getByTestId('hub-stats')).toContainText('待处置诊断单')
  await expect(page.getByTestId('hub-adoption')).toHaveText('75%')
  const rows = page.getByTestId('al-row')
  await expect(rows.nth(0)).toContainText('×3')
  await expect(rows.nth(0).getByTestId('al-incident')).toHaveText('INC-12')
  await expect(rows.nth(1)).toContainText('按 host:port')
  await expect(rows.nth(2).getByTestId('al-unmatched')).toContainText('10.1.1.1:9104')
  await expect(rows.nth(2).getByTestId('al-diagnose')).toHaveCount(0)
  await rows.nth(2).getByTestId('al-silence').click()
  await expect.poll(() => calls.silence).toEqual([{ minutes: 60 }])
  await rows.nth(1).getByTestId('al-diagnose').click()
  await expect(page).toHaveURL(/#\/incidents\?id=12/)
  expect(calls.diagnose).toBe(1)
})

test('知识库栏:人工修正过的标出 AI 当时的判断;回车搜索', async ({ page }) => {
  const calls = await base(page)
  await page.goto('/#/incidents?tab=kb')
  const rows = page.getByTestId('kb-row')
  await expect(rows).toHaveCount(2)
  await expect(rows.nth(0)).toContainText('LONG_TRANSACTION')
  await expect(rows.nth(0).getByTestId('kb-corrected')).toContainText('AI 当时判为 LOCK_CONTENTION')
  await expect(rows.nth(1).getByTestId('kb-corrected')).toHaveCount(0)
  await page.getByTestId('kb-q').fill('分批')
  await page.getByTestId('kb-q').press('Enter')
  await expect.poll(() => calls.kbq[calls.kbq.length - 1]).toBe('分批')
})

test('告警触发的诊断单:时间轴首节点是告警收敛、告警证据栏、静默此告警', async ({ page }) => {
  const calls = await base(page)
  await page.route('**/api/v1/incidents/12', (r) => r.fulfill(envelope(inc())))
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('tl-created')).toContainText('告警收敛 · 2 条')
  await page.getByTestId('tab-alerts').click()
  await expect(page.getByTestId('inc-alerts')).toContainText('SlowQueries')
  await page.getByTestId('inc-silence').click()
  await expect.poll(() => calls.silence.length).toBe(2)
})

test('闭环后编辑知识库案例:修正根因、写结论', async ({ page }) => {
  const calls = await base(page)
  await page.route('**/api/v1/incidents/12', (r) => r.fulfill(envelope(inc({ status: 'closed', closeKind: 'resolved', closedByName: '林伟', closedAt: AT, kbArchived: true, kbRootCause: 'LOCK_CONTENTION' }))))
  await page.goto('/#/incidents?id=12')
  const ed = page.getByTestId('kb-editor')
  await expect(page.getByTestId('kb-archived')).toBeChecked()
  await ed.getByTestId('kb-edit-rc').click()
  await page.getByText('LONG_TRANSACTION · 长事务').click()
  await page.getByTestId('kb-note').fill('批处理持锁')
  await page.getByTestId('kb-save').click()
  await expect.poll(() => calls.case).toEqual([{ archived: true, rootCause: 'LONG_TRANSACTION', note: '批处理持锁' }])
})

test('实时推送:收到这张单子的事件就刷新,不等轮询', async ({ page }) => {
  await base(page)
  let n = 0
  await page.route('**/api/v1/incidents/12', (r) => { n++; return r.fulfill(envelope(n === 1 ? inc() : inc({ status: 'closed', closeKind: 'resolved', closedByName: '自动复检', closedAt: AT }))) })
  let sent = false
  await page.route('**/api/v1/events', async (r) => {
    // 第一次连上时先停一下,等页面把单子取完,再推一条
    if (!sent) { sent = true; await new Promise((ok) => setTimeout(ok, 800)) }
    return r.fulfill({ status: 200, contentType: 'text/event-stream', body: ': connected\n\nevent: incident\ndata: {"kind":"incident","id":12,"status":"closed"}\n\n' })
  })
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('inc-status')).toHaveText('待处置')
  await expect(page.getByTestId('inc-status')).toHaveText('已闭环', { timeout: 4000 })
})
