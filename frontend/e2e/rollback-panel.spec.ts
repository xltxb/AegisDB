import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon } from './helpers'

// 回滚快照面板(.scratch/rollback 工单 08):已执行的审批单详情里列出快照,可预览回滚语句、填原因发起回滚单;
// 没有快照时整块不显示。

const AP = {
  id: 11, apNo: 'AP-9301', type: 'cmd', connectionId: 1, env: 'prod', tierCode: 'prod', instance: 'prod-order-01', database: 'orders',
  command: "UPDATE orders SET status = 'x' WHERE id <= 2;", keyword: 'UPDATE', riskLevel: 'high', initiatorId: 2, initiator: 'Chen Hao',
  reason: 'fix', status: 'approved', createdAt: '2026-12-09T08:00:00Z', decidedAt: '2026-12-09T09:00:00Z', executedAt: '2026-12-09T09:10:00Z',
  execStatus: 'success', steps: [], result: '', resultRows: 2, canDecide: false, canExecute: false, canCancel: false,
}
const SNAP = {
  id: 5, sourceKind: 'approval', sourceId: 11, stageId: 0, stmtPos: 1, connectionId: 1, engine: 'MySQL', schemaName: 'orders',
  tableName: 'orders', verb: 'UPDATE', pkCols: 'id', setCols: 'status', rowCount: 2, sizeBytes: 812,
  status: 'available', rollbackApprovalId: 0, createdAt: '2026-12-09T09:10:00Z', expiresAt: '2026-12-16T09:10:00Z',
}

async function open(page: Page, snaps: unknown[]) {
  const posts: any[] = []
  await stubCommon(page)
  await page.route((u) => u.pathname.endsWith('/api/v1/approvals'), (r) =>
    r.fulfill(envelope({ items: [AP], total: 1, pending: 0, page: 1, pageSize: 20 })))
  await page.route('**/api/v1/rollback-snapshots?*', (r) => r.fulfill(envelope(snaps)))
  await page.route('**/api/v1/rollback-snapshots/5/preview', (r) => r.fulfill(envelope({
    snapshot: SNAP, total: 2, truncated: false,
    steps: [
      { row: 0, kind: 'update', preview: "UPDATE `orders`.`orders` SET `status` = 'new' WHERE `id` = '1' AND `status` <=> 'x'" },
      { row: 1, kind: 'update', preview: "UPDATE `orders`.`orders` SET `status` = 'paid' WHERE `id` = '2' AND `status` <=> 'x'" },
    ],
  })))
  await page.route('**/api/v1/rollback-snapshots/5/rollback', (r) => {
    posts.push(r.request().postDataJSON())
    return r.fulfill(envelope({ id: 12, approvalNo: 'AP-9302' }))
  })
  await page.goto('/#/approvals')
  await page.locator('.tr', { hasText: 'AP-9301' }).click()
  return posts
}

test('已执行的审批单:列出回滚快照,预览回滚语句,填原因发起回滚单', async ({ page }) => {
  const posts = await open(page, [SNAP])
  await expect(page.getByTestId('rb-panel')).toContainText('回滚快照')
  await expect(page.getByTestId('rb-snap-5')).toContainText('第 1 条')
  await expect(page.getByTestId('rb-snap-5')).toContainText('2 行')
  await expect(page.getByTestId('rb-status-5')).toHaveText('可回滚')

  await page.getByTestId('rb-preview-5').click()
  await expect(page.getByTestId('rb-sql-5')).toContainText("SET `status` = 'paid'")

  await page.getByTestId('rb-request-5').click()
  await expect(page.getByTestId('rb-submit-5')).toBeDisabled()
  await page.getByTestId('rb-reason-5').fill('状态改错了')
  await page.getByTestId('rb-submit-5').click()
  await expect.poll(() => posts.length).toBe(1)
  expect(posts[0]).toEqual({ reason: '状态改错了' })
  await expect(page.locator('.toast', { hasText: 'AP-9302' })).toBeVisible()
})

test('回滚过的快照不再给「发起回滚」,仍可预览', async ({ page }) => {
  await open(page, [{ ...SNAP, status: 'rolled_back', rollbackApprovalId: 12 }])
  await expect(page.getByTestId('rb-status-5')).toHaveText('已回滚')
  await expect(page.getByTestId('rb-request-5')).toHaveCount(0)
  await expect(page.getByTestId('rb-preview-5')).toBeVisible()
})

test('没有快照时面板不显示', async ({ page }) => {
  await open(page, [])
  await expect(page.locator('.dcard')).toBeVisible()
  await expect(page.getByTestId('rb-panel')).toHaveCount(0)
})

// 系统设置 · 网关策略:回滚快照的行数上限、保留天数、总容量、存放目录,读得回已存的值,保存时带上。
test('设置页:回滚快照各项读回已存的值,保存时带上', async ({ page }) => {
  const saved: Record<string, unknown>[] = []
  await stubCommon(page)
  await page.route('**/api/v1/settings', (r) => {
    if (r.request().method() === 'GET') {
      return r.fulfill(envelope({ settings: { 'rollback.maxRows': '5000', 'rollback.retentionDays': '14', 'rollback.maxTotalMB': '2048', 'rollback.userQuotaPct': '30', 'rollback.savePath': '"/data/rb"' }, secretsSet: {} }))
    }
    saved.push(r.request().postDataJSON())
    return r.fulfill(envelope({}))
  })
  await page.goto('/#/settings')
  await expect(page.getByTestId('set-rb-rows')).toHaveValue('5000')
  await expect(page.getByTestId('set-rb-days')).toHaveValue('14')
  await expect(page.getByTestId('set-rb-path')).toHaveValue('/data/rb')
  await expect(page.getByTestId('set-rb-quota')).toHaveValue('30')
  await page.getByTestId('set-rb-days').fill('30')
  await page.getByTestId('set-rb-quota').fill('25')
  await page.locator('button', { hasText: '保存' }).first().click()
  await expect.poll(() => saved.length).toBeGreaterThan(0)
  expect(saved[saved.length - 1]).toMatchObject({ 'rollback.maxRows': 5000, 'rollback.retentionDays': 30, 'rollback.maxTotalMB': 2048, 'rollback.userQuotaPct': 25, 'rollback.savePath': '/data/rb' })
})

// 整单回滚(#389):两份以上还能回滚的快照时给「回滚整单」,提交到 /rollback-tickets。
test('两份以上可回滚的快照:回滚整单,提交单据与原因', async ({ page }) => {
  const posts: any[] = []
  await open(page, [SNAP, { ...SNAP, id: 6, stmtPos: 2, verb: 'DELETE' }])
  await page.route('**/api/v1/rollback-tickets', (r) => {
    posts.push(r.request().postDataJSON())
    return r.fulfill(envelope({ id: 13, approvalNo: 'AP-9303' }))
  })
  await page.getByTestId('rb-request-all').click()
  await expect(page.getByTestId('rb-submit-all')).toBeDisabled()
  await page.getByTestId('rb-reason-all').fill('整单撤回')
  await page.getByTestId('rb-submit-all').click()
  await expect.poll(() => posts.length).toBe(1)
  expect(posts[0]).toEqual({ sourceKind: 'approval', sourceId: 11, reason: '整单撤回' })
  await expect(page.locator('.toast', { hasText: 'AP-9303' })).toBeVisible()
})

test('只有一份可回滚的快照时不给「回滚整单」', async ({ page }) => {
  await open(page, [SNAP, { ...SNAP, id: 6, stmtPos: 2, status: 'rolled_back' }])
  await expect(page.getByTestId('rb-snap-6')).toBeVisible()
  await expect(page.getByTestId('rb-request-all')).toHaveCount(0)
})

// 待确认的 INSERT 快照(提交结果不明)不给回滚按钮,也不算进整单(#440);待确认的 UPDATE 照常可回滚。
test('待确认的 INSERT 快照:不给回滚按钮', async ({ page }) => {
  await open(page, [
    { ...SNAP, id: 6, verb: 'INSERT', status: 'pending' },
    { ...SNAP, id: 7, verb: 'UPDATE', status: 'pending' },
  ])
  await expect(page.getByTestId('rb-snap-6')).toBeVisible()
  await expect(page.getByTestId('rb-request-6')).toHaveCount(0)
  await expect(page.getByTestId('rb-request-7')).toBeVisible()
  await expect(page.getByTestId('rb-request-all')).toHaveCount(0) // 能回滚的只有一份,不给整单
})
