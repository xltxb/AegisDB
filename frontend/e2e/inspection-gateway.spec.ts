import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon, ME } from './helpers'

// 网关巡检与智能诊断(.scratch/db-inspect):定时状态、立即巡检、智能诊断面板、报告来源。

const TODAY = '2026-12-07'
const rep = (id: number, source = 'gateway') => ({
  id, connectionId: 2, instanceName: 'prod-pg', reportDate: TODAY, level: 'warning', score: 84,
  criticalCount: 0, warningCount: 2, infoCount: 0, sizeBytes: 1000, updatedAt: '2026-12-07T03:00:00Z', source,
})
const LATEST = (ai: boolean) => ({
  today: TODAY,
  schedule: { enabled: true, dailyAt: '03:00', ai },
  items: [
    { connectionId: 2, instance: 'prod-pg', env: 'prod', engine: 'PostgreSQL 16', inspectable: true, report: rep(21) },
    { connectionId: 3, instance: 'prod-ora', env: 'prod', engine: 'Oracle', inspectable: false, report: null },
  ],
})
const ADMIN = { ...ME, menus: { ...ME.menus, inspection: true } }

const DIAG = (aiRan: boolean) => ({
  connectionId: 2, instance: 'prod-pg', engine: 'PostgreSQL 16', score: 84, level: 'warning',
  findings: [{ severity: 'warning', category: 'locks', title: '存在锁等待', object: '会话 42', detail: '1 个会话在等锁,最长 2 分 0 秒。' }],
  snapshot: {
    family: 'postgres', version: '16.4', uptimeSec: 7200, connections: 30, maxConnections: 100, activeSessions: 4, cacheHitPct: 99.1,
    sessions: [{ kind: 'idle-trx', id: '41', seconds: 300, sql: "UPDATE t SET v = '?' WHERE id = 1" }],
    blocked: [{ kind: 'lock-wait', id: '42', seconds: 120, blockers: '41', sql: 'UPDATE t SET v = ? WHERE id = 1' }],
    topSql: [], skipped: [], tookMs: 35,
  },
  ai: aiRan
    ? {
        ran: true, model: 'claude-opus-5-5', summary: '会话 41 开着事务不提交,阻塞了 42。', rootCause: '应用在事务中等待外部调用。',
        findings: [{ severity: 'warning', title: '事务未及时提交', object: '会话 41' }],
        recommendations: [
          { priority: 'low', title: '加超时', detail: '设置 idle_in_transaction_session_timeout', sql: '' },
          { priority: 'high', title: '结束阻塞会话', detail: '确认后终止会话 41', sql: 'SELECT pg_terminate_backend(41);' },
        ],
      }
    : { ran: false, error: 'AI 巡检诊断未开启(管理后台 · 系统设置 · AI 辅助)' },
})

async function open(page: Page, ai = true) {
  const calls = { run: 0, diag: [] as unknown[] }
  await stubCommon(page)
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(ADMIN)))
  await page.route('**/api/v1/inspection-reports/latest', (r) => r.fulfill(envelope(LATEST(ai))))
  await page.route((u) => u.pathname.endsWith('/api/v1/inspection-reports'), (r) => r.fulfill(envelope({ items: [rep(21)], total: 1 })))
  await page.route('**/api/v1/inspection-reports/21', (r) => r.fulfill(envelope({ ...rep(21), findings: [] })))
  await page.route('**/api/v1/inspection-reports/21/view', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: '<h1>r</h1>' }))
  await page.route('**/api/v1/inspection-reports/run', (r) => { calls.run++; return r.fulfill(envelope(rep(21))) })
  await page.route('**/api/v1/inspection-reports/diagnose', (r) => {
    calls.diag.push(r.request().postDataJSON())
    return r.fulfill(envelope(DIAG(ai)))
  })
  return calls
}

test('页头显示定时巡检状态;支持巡检的实例有立即巡检,巡完打开今天的报告并标出来源', async ({ page }) => {
  const calls = await open(page)
  await page.goto('/#/inspection')
  await expect(page.getByTestId('insp-schedule')).toContainText('网关定期巡检:每天 03:00')
  await expect(page.getByTestId('insp-schedule')).toContainText('AI 诊断已开启')

  await page.getByTestId('insp-row').filter({ hasText: 'prod-pg' }).click()
  await page.getByTestId('insp-run').click()
  await expect(page).toHaveURL(/instance=2&report=21/)
  expect(calls.run).toBe(1)
  await expect(page.getByTestId('insp-source')).toHaveText('网关巡检')
})

test('不支持巡检的实例没有立即巡检与智能诊断', async ({ page }) => {
  await open(page)
  await page.goto('/#/inspection?instance=3')
  await expect(page.getByTestId('insp-run')).toHaveCount(0)
  await expect(page.getByTestId('insp-diag-open')).toHaveCount(0)
})

test('智能诊断:带着描述发出,显示 AI 结论、按优先级排的建议、规则与 AI 的问题、会话', async ({ page }) => {
  const calls = await open(page)
  await page.goto('/#/inspection?instance=2')
  await page.getByTestId('insp-diag-open').click()
  await page.getByTestId('insp-diag-q').fill('10 点后变慢')
  await page.getByTestId('insp-diag-run').click()
  const res = page.getByTestId('insp-diag-result')
  await expect(res).toBeVisible()
  expect(calls.diag).toEqual([{ instanceId: 2, question: '10 点后变慢' }])
  const ai = page.getByTestId('insp-diag-ai')
  await expect(ai).toContainText('会话 41 开着事务不提交')
  await expect(ai).toContainText('应用在事务中等待外部调用')
  // 高优先级的在前,带建议语句
  await expect(ai.locator('.adv').first()).toContainText('结束阻塞会话')
  await expect(ai.locator('pre').first()).toHaveText('SELECT pg_terminate_backend(41);')
  await expect(res).toContainText('存在锁等待')
  await expect(res).toContainText('事务未及时提交')
  await expect(res).toContainText('30 / 100')
  await expect(res).toContainText("UPDATE t SET v = '?' WHERE id = 1")
})

test('AI 没开:页头和面板都说明,诊断只给规则结论', async ({ page }) => {
  await open(page, false)
  await page.goto('/#/inspection?instance=2')
  await expect(page.getByTestId('insp-schedule')).toContainText('AI 诊断未开启')
  await page.getByTestId('insp-diag-open').click()
  await expect(page.getByTestId('insp-diag')).toContainText('只给出规则结论')
  await page.getByTestId('insp-diag-run').click()
  await expect(page.getByTestId('insp-diag-noai')).toContainText('AI 未参与')
  await expect(page.getByTestId('insp-diag-result')).toContainText('存在锁等待')
})
