import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon, ME, TIERS, ENVS } from './helpers'

// 全站布局改版(.scratch/layout):分组侧栏(可折叠、记忆)、顶栏全局环境筛选、Cmd+K 全局搜索。

const ADMIN = { ...ME, menus: { ...ME.menus, inspection: true } }
const TIERS2 = [...TIERS, { ...TIERS[0], code: 'dev', displayName: '开发 · DEV', sortOrder: 1, requireMfa: false, dangerBanner: false }]
const ENVS2 = [...ENVS, { code: 'dev', displayName: '开发', tierCode: 'dev', sortOrder: 1 }]
const CONNS = [
  { id: 1, name: 'ORDER-PROD', env: 'prod', engine: 'MySQL 8.0', host: '10.0.0.1', port: 3306, database: 'shop', defaultRole: 'dba_l2', status: 'online' },
  { id: 2, name: 'ORDER-DEV', env: 'dev', engine: 'MySQL 8.0', host: '10.0.0.2', port: 3306, database: 'shop', defaultRole: 'dba_l2', status: 'online' },
]

// 快捷键的监听在布局挂载时注册,布局要等登录信息加载完才出来。页面刚跳转就按 Ctrl+K,按键可能落在
// 布局挂载之前、被丢掉(这正是这两条用例偶发失败的原因):先等顶栏的搜索按钮出现,再按。
async function pressCmdK(page: Page) {
  await expect(page.getByTestId('cmdk-open')).toBeVisible()
  await page.keyboard.press('Control+K')
}

async function stub(page: Page) {
  await stubCommon(page, { tiers: TIERS2, envs: ENVS2 })
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(ADMIN)))
  await page.route('**/api/v1/connections', (r) => r.fulfill(envelope(CONNS)))
  await page.route(/\/api\/v1\/connections\/\d+\/schema/, (r) => r.fulfill(envelope({ connectionId: 1, databases: [{ name: 'shop', tables: [] }] })))
  await page.route('**/api/v1/alerts/summary', (r) => r.fulfill(envelope({ critical: 0, warning: 0, info: 0, pending: 0, cases: 0 })))
  await page.route((u) => u.pathname.endsWith('/api/v1/events'), (r) => r.fulfill({ status: 204, body: '' }))
}

test('侧栏按组显示,组可收起,侧栏可收成图标栏,刷新后记得', async ({ page }) => {
  await stub(page)
  await page.goto('/#/approvals')
  const rail = page.locator('.rail')
  for (const g of ['ops', 'work', 'change', 'log']) await expect(page.getByTestId('nav-group-' + g)).toBeVisible()
  await expect(page.getByTestId('nav-group-work').locator('.rail-gh')).toHaveText('工作台')
  await expect(page.getByTestId('nav-group-change').locator('.rail-item.active .rl')).toHaveText('审批')

  // 收起「工作台」组:它的项藏起来;当前页所在的组收不起来(否则人找不到自己在哪)
  await page.getByTestId('nav-group-work').locator('.rail-gh').click()
  await expect(page.getByTestId('nav-group-work').locator('.rail-item')).toHaveCount(0)
  await page.getByTestId('nav-group-change').locator('.rail-gh').click()
  await expect(page.getByTestId('nav-group-change').locator('.rail-item.active')).toBeVisible()

  await page.getByTestId('rail-toggle').click()
  await expect(rail).toHaveClass(/narrow/)
  await page.reload()
  await expect(rail).toHaveClass(/narrow/)
  await page.getByTestId('rail-toggle').click()
  await expect(rail).not.toHaveClass(/narrow/)
  await expect(page.getByTestId('nav-group-work').locator('.rail-item')).toHaveCount(0)
})

test('全局环境筛选:终端实例树与诊断单列表按分层收窄,刷新后记得', async ({ page }) => {
  await stub(page)
  const incQ: string[] = []
  await page.route((u) => u.pathname.endsWith('/api/v1/incidents'), (r) => {
    incQ.push(new URL(r.request().url()).search)
    return r.fulfill(envelope({ items: [], total: 0, counts: {} }))
  })
  await page.goto('/#/terminal')
  await expect(page.locator('.inst', { hasText: 'ORDER-PROD' })).toBeVisible()
  const sel = page.getByTestId('env-switch').locator('select')
  await sel.selectOption('dev')
  await expect(page.locator('.inst', { hasText: 'ORDER-PROD' })).toHaveCount(0)
  await expect(page.locator('.inst', { hasText: 'ORDER-DEV' })).toBeVisible()

  await page.goto('/#/incidents')
  await expect.poll(() => incQ.at(-1)).toContain('envs=dev')
  await page.reload()
  await expect(sel).toHaveValue('dev')
  await sel.selectOption('')
  await expect.poll(() => incQ.at(-1)).not.toContain('envs')
})

test('Cmd+K:搜页面、搜实例、单号直达,方向键与回车', async ({ page }) => {
  await stub(page)
  await page.route((u) => u.pathname.endsWith('/api/v1/incidents'), (r) => r.fulfill(envelope({ items: [], total: 0, counts: {} })))
  await page.route('**/api/v1/inspection-reports/latest', (r) => r.fulfill(envelope({ items: [], today: '2026-12-07' })))
  await page.goto('/#/approvals')

  await pressCmdK(page)
  const box = page.getByTestId('cmdk')
  await expect(box).toBeVisible()
  // 没输入:最近访问(刚才的审批页)排在最前
  await expect(box.locator('.cmdk-sec').first()).toHaveText('最近访问')
  await page.getByTestId('cmdk-input').fill('诊断')
  await expect(page.getByTestId('cmdk-item').first()).toContainText('诊断')
  await page.keyboard.press('Enter')
  await expect(box).toHaveCount(0)
  await expect(page).toHaveURL(/#\/incidents/)

  // 单号直达
  await page.getByTestId('cmdk-open').click()
  await page.getByTestId('cmdk-input').fill('inc-12')
  await expect(page.getByTestId('cmdk-item').first()).toContainText('INC-12')
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/#\/incidents\?id=12/)

  // 实例:每个实例两条(终端 / 巡检),方向键选第二条进巡检
  await pressCmdK(page)
  await page.getByTestId('cmdk-input').fill('10.0.0.2')
  const items = page.getByTestId('cmdk-item')
  await expect(items).toHaveCount(2)
  await expect(items.nth(0)).toContainText('在终端打开')
  await page.keyboard.press('ArrowDown')
  await expect(items.nth(1)).toHaveClass(/on/)
  await page.keyboard.press('Enter')
  await expect(page).toHaveURL(/#\/inspection\?instance=2/)

  // Esc 关闭
  await pressCmdK(page)
  await expect(box).toBeVisible()
  await page.keyboard.press('Escape')
  await expect(box).toHaveCount(0)
})

test('Cmd+K「在终端打开」:进终端并打开那个实例的标签', async ({ page }) => {
  await stub(page)
  await page.goto('/#/dashboard')
  await pressCmdK(page)
  await page.getByTestId('cmdk-input').fill('order-dev')
  await page.getByTestId('cmdk-item').filter({ hasText: '在终端打开' }).click()
  await expect(page).toHaveURL(/#\/terminal/)
  await expect(page.locator('.xterm:visible')).toHaveCount(1)
  await expect(page.locator('.tb-sub')).toContainText('ORDER-DEV')
})
