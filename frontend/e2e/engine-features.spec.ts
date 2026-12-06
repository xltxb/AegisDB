import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon } from './helpers'

// 功能矩阵(#226,ADR 0028):界面按引擎目录里的功能表隐藏入口,不出现"点了才报错"。
// Snowflake 在目录里只声明了执行 / 取消 / 审核:库表树、库归属、元数据同步、业务查询源这些
// 入口都不该出现,也不该去问网关。MySQL 的同一批入口照旧。

const CONNS = [
  { id: 7, name: 'orders', env: 'prod', engine: 'mysql', database: 'orders', bizQuery: false },
  { id: 9, name: 'sf-wh', env: 'prod', engine: 'Snowflake', database: 'ANALYTICS', bizQuery: false },
].map((c) => ({ ...c, host: '10.0.0.7', port: 3306, policy: 'strict', defaultRole: 'ro', layer: 'core', tags: '', status: 'online', username: 'gw' }))

async function stub(page: Page) {
  const schemaAsked: string[] = []
  await stubCommon(page)
  await page.route('**/api/v1/connections', (r) => r.fulfill(envelope(CONNS)))
  await page.route('**/api/v1/connections/*/schema*', (r) => {
    schemaAsked.push(r.request().url())
    return r.fulfill(envelope({ connectionId: 7, databases: [{ name: 'orders', tables: [] }] }))
  })
  return schemaAsked
}

test('数据源页:不支持的引擎没有库归属、元数据同步、业务查询源入口', async ({ page }) => {
  await stub(page)
  await page.goto('/#/connections')
  await expect(page.getByTestId('biz-7')).toBeVisible()
  await expect(page.getByTestId('dbs-7')).toBeVisible()
  await expect(page.getByTestId('meta-sync-7')).toBeVisible()
  await expect(page.getByTestId('biz-9')).toHaveCount(0)
  await expect(page.getByTestId('dbs-9')).toHaveCount(0)
  await expect(page.getByTestId('meta-sync-9')).toHaveCount(0)
})

test('终端库表树:不支持浏览的引擎说明原因,不去拉库表', async ({ page }) => {
  const schemaAsked = await stub(page)
  await page.goto('/#/terminal')
  await page.locator('.tree .inst', { hasText: 'sf-wh' }).click()
  await expect(page.getByTestId('tree-no-browse')).toBeVisible()
  await page.waitForTimeout(300)
  expect(schemaAsked.filter((u) => u.includes('/connections/9/'))).toEqual([])
})
