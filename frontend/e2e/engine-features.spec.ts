import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon } from './helpers'

// 功能矩阵(#226,ADR 0028):界面按引擎目录里的功能表隐藏入口,不出现"点了才报错"。
// DynamoDB(#269)声明了执行 / 取消 / 浏览 / 只读执行,没有业务查询源:库归属、元数据同步照常有,
// 业务查询源的入口不该出现;库表树照常去拉库表。MySQL 的同一批入口照旧。
// (库表树"不支持浏览"的那条说明,目前目录里没有能驱动却不支持浏览的引擎,e2e 走不到;接入这样的
// 引擎时在这里补回用例。)

const CONNS = [
  { id: 7, name: 'orders', env: 'prod', engine: 'mysql', database: 'orders', bizQuery: false },
  { id: 9, name: 'ddb-wh', env: 'prod', engine: 'DynamoDB', database: '', bizQuery: false },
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

test('数据源页:不支持业务查询源的引擎没有那个入口,库归属与元数据同步照常有', async ({ page }) => {
  await stub(page)
  await page.goto('/#/connections')
  await expect(page.getByTestId('biz-7')).toBeVisible()
  await expect(page.getByTestId('dbs-7')).toBeVisible()
  await expect(page.getByTestId('meta-sync-7')).toBeVisible()
  await expect(page.getByTestId('biz-9')).toHaveCount(0)
  await expect(page.getByTestId('dbs-9')).toBeVisible()
  await expect(page.getByTestId('meta-sync-9')).toBeVisible()
})

test('终端库表树:支持浏览的 DynamoDB 去拉库表,不显示"不支持浏览"', async ({ page }) => {
  const schemaAsked = await stub(page)
  await page.goto('/#/terminal')
  await page.locator('.tree .inst', { hasText: 'ddb-wh' }).click()
  await expect.poll(() => schemaAsked.filter((u) => u.includes('/connections/9/')).length).toBeGreaterThan(0)
  await expect(page.getByTestId('tree-no-browse')).toHaveCount(0)
})
