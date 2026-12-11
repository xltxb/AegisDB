import { test, expect, type Page } from '@playwright/test'
import { envelope, failure, stubCommon, ME } from './helpers'

// 慢查询与风险语句周报(#465):列表、详情、按权限过滤的提示、管理员手动生成,以及设置页的周报设置项。

const C = (o: Partial<Record<string, number>> = {}) => ({ executed: 0, slow: 0, blocked: 0, toApproval: 0, approvedExec: 0, rejected: 0, highDirect: 0, denied: 0, ...o })
const INST = (id: number, name: string, extra: Record<string, unknown> = {}) => ({
  connectionId: id, name, engine: 'PostgreSQL', counts: C({ executed: 10, slow: 3, denied: 1 }), prev: C({ executed: 8, slow: 5, denied: 1 }),
  slow: [], dbTop: [], dbTopDays: [], risky: [], denials: [], ...extra,
})
const REPORT = (week: string, full = true) => ({
  weekStart: week, weekEnd: '2026-12-06', generatedAt: '2026-12-07T06:00:00Z', slowMs: 1000, topN: 20, full, dbTopHidden: !full,
  overview: C({ executed: 20, slow: 4, blocked: 1, denied: 2 }), prev: C({ executed: 15, slow: 6, blocked: 1, denied: 0 }),
  instances: [
    INST(2, 'prod-pg', {
      slow: [{ sql: "SELECT * FROM t WHERE phone = '?'", count: 3, maxMs: 2500, avgMs: 1733, actors: ['张三', '李四'] }],
      dbTop: [{ sql: 'UPDATE t SET a = $1', calls: 2, totalSec: 20, avgMs: 10, days: 1, asOf: '2026-12-03' }], dbTopDays: ['2026-12-01', '2026-12-03'],
      risky: [{ actor: '王五', sql: 'DROP TABLE t', blocked: 1, toApproval: 0, approvedExec: 0, rejected: 0 }],
      denials: [{ actor: '王五', source: 'terminal', count: 1 }],
    }),
    ...(full ? [INST(3, 'order-mysql')] : []),
  ],
})
const LIST = (canGenerate: boolean, full: boolean, items = ['2026-11-30', '2026-11-23']) => ({
  items: items.map(w => ({ weekStart: w, generatedAt: '2026-12-07T06:00:00Z' })),
  schedule: { enabled: true, weekday: 1, at: '06:00' }, canGenerate, full,
})

async function open(page: Page, opts: { admin: boolean; full: boolean; items?: string[] }) {
  const gets: string[] = []
  const posts: any[] = []
  await stubCommon(page)
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(opts.admin ? ME : { ...ME, roles: ['ro'], roleCodes: ['ro'] })))
  await page.route((u) => u.pathname.endsWith('/api/v1/weekly-reports'), (r) => r.fulfill(envelope(LIST(opts.admin, opts.full, opts.items))))
  await page.route('**/api/v1/weekly-reports/generate', (r) => { posts.push(r.request().postDataJSON()); return r.fulfill(envelope(REPORT('2026-11-30'))) })
  await page.route(/\/api\/v1\/weekly-reports\/\d{4}-\d{2}-\d{2}$/, (r) => {
    const week = r.request().url().split('/').pop()!
    gets.push(week)
    if (week === '2026-11-16') return r.fulfill(failure('这一周还没有周报'))
    return r.fulfill(envelope(REPORT(week, opts.full)))
  })
  return { gets, posts }
}

test('默认看最新一周:概览计数与较上周的增减,每台实例一节,各张表都在', async ({ page }) => {
  const { gets } = await open(page, { admin: true, full: true })
  await page.goto('/#/weekly-reports')
  await expect(page.getByTestId('wk-schedule')).toContainText('每周一 06:00')
  await expect(page.getByTestId('wk-overview')).toContainText('2026-11-30 ~ 2026-12-06')
  await expect(page.getByTestId('wk-overview').getByTestId('wk-count-slow')).toContainText('4')
  await expect(page.getByTestId('wk-overview').getByTestId('wk-count-slow')).toContainText('较上周 -2')
  await expect(page.getByTestId('wk-overview').getByTestId('wk-count-denied')).toContainText('较上周 +2')
  await expect(page.getByTestId('wk-overview').getByTestId('wk-count-blocked')).toContainText('与上周持平')
  await expect(page.getByTestId('wk-partial')).toHaveCount(0)
  await expect(page.getByTestId('wk-dbtop-hidden')).toHaveCount(0)
  await expect(page.getByTestId('wk-overview').getByTestId('wk-count-highDirect')).toContainText('0')
  await expect(page.getByTestId('wk-inst-name')).toHaveText(['prod-pg', 'order-mysql'])
  const pg = page.getByTestId('wk-inst').filter({ hasText: 'prod-pg' })
  await expect(pg.getByTestId('wk-slow')).toContainText("SELECT * FROM t WHERE phone = '?'")
  await expect(pg.getByTestId('wk-slow')).toContainText('张三, 李四')
  await expect(pg.getByTestId('wk-dbtop')).toContainText('UPDATE t SET a = $1')
  await expect(pg).toContainText('覆盖 2026-12-01, 2026-12-03')
  await expect(pg.getByTestId('wk-risky')).toContainText('DROP TABLE t')
  await expect(pg.getByTestId('wk-denials')).toContainText('Web 命令行')
  await expect(page.getByTestId('wk-inst').filter({ hasText: 'order-mysql' })).toContainText('这一周没有慢语句')
  expect(gets).toEqual(['2026-11-30'])

  // 换一周:地址跟着变,读那一周
  await page.getByTestId('wk-week').selectOption('2026-11-23')
  await expect(page).toHaveURL(/week=2026-11-23/)
  await expect(page.getByTestId('wk-overview')).toContainText('2026-11-23')
})

test('只看得到部分实例的人:提示合计只覆盖可访问的实例,没有生成按钮', async ({ page }) => {
  await open(page, { admin: false, full: false })
  await page.goto('/#/weekly-reports?week=2026-11-30')
  await expect(page.getByTestId('wk-partial')).toContainText('只显示你能访问的实例')
  await expect(page.getByTestId('wk-dbtop-hidden')).toContainText('只对有巡检权限的人显示')
  await expect(page.getByTestId('wk-inst-name')).toHaveText(['prod-pg'])
  await expect(page.getByTestId('wk-gen')).toHaveCount(0)
})

test('没有的那一周与还没有任何周报', async ({ page }) => {
  await open(page, { admin: true, full: true, items: [] })
  await page.goto('/#/weekly-reports')
  await expect(page.getByTestId('wk-empty')).toContainText('还没有周报')
  await page.goto('/#/weekly-reports?week=2026-11-16')
  await expect(page.locator('.empty', { hasText: '2026-11-16 那一周还没有周报' })).toBeVisible()
})

test('管理员手动生成某一周并推送', async ({ page }) => {
  const { posts } = await open(page, { admin: true, full: true })
  await page.goto('/#/weekly-reports')
  await page.getByTestId('wk-gen-week').fill('2026-12-02')
  await page.getByTestId('wk-gen-notify').check()
  await page.getByTestId('wk-gen-run').click()
  await expect.poll(() => posts.length).toBe(1)
  expect(posts[0]).toEqual({ week: '2026-12-02', notify: true })
  await expect(page.getByText('已生成 2026-11-30 那一周的周报,正在推送')).toBeVisible()
})

test('设置页:周报设置项读出、打开后出现周几与几点、保存时夹到服务端范围', async ({ page }) => {
  const saved: any[] = []
  await stubCommon(page)
  await page.route('**/api/v1/settings', (r) => {
    if (r.request().method() === 'GET') {
      return r.fulfill(envelope({ settings: { 'weekly.enabled': 'false', 'weekly.slowMs': '1500', 'weekly.topN': '10', 'weekly.retentionWeeks': '26' }, secretsSet: {} }))
    }
    saved.push(r.request().postDataJSON())
    return r.fulfill(envelope({}))
  })
  await page.goto('/#/settings')
  await page.locator('.tabs .tab', { hasText: '元数据同步' }).click()
  await expect(page.getByTestId('weekly-slow')).toHaveValue('1500')
  await expect(page.getByTestId('weekly-day')).toHaveCount(0)
  await page.getByTestId('weekly-enabled').click()
  await page.getByTestId('weekly-day').fill('9')
  await page.getByTestId('weekly-at').fill('07:30')
  await page.locator('button', { hasText: '保存' }).first().click()
  await expect.poll(() => saved.length).toBeGreaterThan(0)
  expect(saved[saved.length - 1]).toMatchObject({ 'weekly.enabled': true, 'weekly.weekday': 7, 'weekly.at': '07:30', 'weekly.slowMs': 1500, 'weekly.topN': 10, 'weekly.retentionWeeks': 26 })
})
