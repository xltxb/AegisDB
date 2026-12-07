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

async function open(page: Page, ai = true) {
  const calls = { run: 0 }
  await stubCommon(page)
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(ADMIN)))
  await page.route('**/api/v1/inspection-reports/latest', (r) => r.fulfill(envelope(LATEST(ai))))
  await page.route((u) => u.pathname.endsWith('/api/v1/inspection-reports'), (r) => r.fulfill(envelope({ items: [rep(21)], total: 1 })))
  await page.route('**/api/v1/inspection-reports/21', (r) => r.fulfill(envelope({ ...rep(21), findings: [] })))
  await page.route('**/api/v1/inspection-reports/21/view', (r) => r.fulfill({ status: 200, contentType: 'text/html', body: '<h1>r</h1>' }))
  await page.route('**/api/v1/inspection-reports/run', (r) => { calls.run++; return r.fulfill(envelope(rep(21))) })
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

test('智能诊断:建一张诊断单,带着描述发出,跳到诊断详情', async ({ page }) => {
  await open(page)
  const created: unknown[] = []
  await page.route((u) => u.pathname.endsWith('/api/v1/incidents'), (r) => {
    created.push(r.request().postDataJSON())
    return r.fulfill(envelope({ id: 7, no: 'INC-7', status: 'diagnosing' }))
  })
  await page.route('**/api/v1/incidents/7', (r) => r.fulfill(envelope({
    id: 7, no: 'INC-7', traceId: 't7', connectionId: 2, instanceName: 'prod-pg', engine: 'PostgreSQL 16', env: 'prod',
    status: 'diagnosing', trigger: 'manual', level: '', symptoms: '', rootCause: '', runs: 0, createdByName: 'a',
    createdAt: '2026-12-07T03:00:00Z', updatedAt: '2026-12-07T03:00:00Z', timeline: [{ step: 'created', at: '2026-12-07T03:00:00Z', ok: true }],
  })))
  await page.goto('/#/inspection?instance=2')
  await page.getByTestId('insp-diag-open').click()
  await page.getByTestId('inc-new-q').fill('10 点后变慢')
  await page.getByTestId('inc-new-go').click()
  await expect(page).toHaveURL(/#\/incidents\?id=7/)
  expect(created).toEqual([{ instanceId: 2, question: '10 点后变慢' }])
  await expect(page.getByTestId('inc-status')).toHaveText('诊断中')
})

test('AI 没开:页头说明 AI 诊断未开启', async ({ page }) => {
  await open(page, false)
  await page.goto('/#/inspection')
  await expect(page.getByTestId('insp-schedule')).toContainText('AI 诊断未开启')
})
