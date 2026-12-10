import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon, gotoTerminal } from './helpers'

// 终端直接执行做了回滚快照(#391):终端下方出现「本标签的回滚快照」,展开后列出那次执行的快照,可预览、发起回滚。
// 没做快照的执行不出现这一块。

const conn = { id: 1, name: 'mysql-dev', engine: 'MySQL 8.0', env: 'dev', tierCode: 'dev', status: 'online', host: 'h', port: 1,
  database: 'app', policy: 'audit-only', defaultRole: 'dba_l2', tags: '' }
const SNAP = { id: 9, sourceKind: 'terminal', sourceId: 501, stageId: 0, stmtPos: 1, connectionId: 1, engine: 'MySQL', schemaName: 'app',
  tableName: 'orders', verb: 'UPDATE', pkCols: 'id', setCols: 'v', rowCount: 1, statement: '', sizeBytes: 300, status: 'available',
  rollbackApprovalId: 0, createdAt: '2026-12-09T09:10:00Z', expiresAt: '2026-12-16T09:10:00Z' }

async function openTerm(page: Page) {
  await stubCommon(page, {
    tiers: [{ code: 'dev', displayName: 'DEV', sortOrder: 0, requireMfa: false, dangerBanner: false, countsInPending: false, scanBaseline: false, connLayer: 'L3', defaultRole: 'dba_l2' }],
    envs: [{ code: 'dev', displayName: 'DEV', tierCode: 'dev', sortOrder: 0 }],
  })
  await page.route('**/api/v1/connections', (r) => r.fulfill(envelope([conn])))
  await page.route(/\/api\/v1\/connections\/\d+\/schema/, (r) => r.fulfill(envelope({ connectionId: 1, databases: [] })))
  await page.route('**/api/v1/risk/check', (r) => r.fulfill(envelope({ action: 'allow', risk: 'low', requiresApproval: false })))
  await page.route('**/api/v1/terminal/exec', (r) => {
    const sql: string = r.request().postDataJSON().sql
    const snap = sql.startsWith('UPDATE')
    return r.fulfill(envelope({ intercepted: false, risk: 'low', ms: 3, rows: 1,
      output: snap ? '执行成功 · 1 行受影响 · 已生成回滚快照 1 份,可在结果下方预览、发起回滚' : '执行成功 · 0 行受影响',
      rollbackSourceId: snap ? 501 : undefined }))
  })
  await page.route('**/api/v1/rollback-snapshots?*', (r) => r.fulfill(envelope([SNAP])))
  await gotoTerminal(page)
  await page.locator('.xterm:visible').waitFor()
  await page.locator('.xterm:visible').click()
}

async function type(page: Page, line: string) {
  await page.keyboard.type(line)
  await page.keyboard.press('Enter')
  await page.waitForTimeout(250)
}

test('终端执行做了快照:下方出现本标签的回滚快照,展开可发起回滚', async ({ page }) => {
  await openTerm(page)
  await type(page, 'SELECT 1;')
  await expect(page.getByTestId('term-rb')).toHaveCount(0)
  await type(page, "UPDATE orders SET v = 'x' WHERE id = 1;")
  await expect(page.getByTestId('term-rb-toggle')).toContainText('本标签的回滚快照(1)')
  await page.getByTestId('term-rb-toggle').click()
  await expect(page.getByTestId('rb-snap-9')).toContainText('UPDATE')
  await expect(page.getByTestId('rb-request-9')).toBeVisible()
})
