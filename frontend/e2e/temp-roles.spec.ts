import { test, expect, type Page } from '@playwright/test'
import { autoConfirm, envelope, failure, stubCommon, ME } from './helpers'

// 权限申请自助化 · 前端(#477):我的临时角色(申请、撤回、续期、放弃、本人标签的提示),
// 权限页的「临时申请」设置与「临时角色」分页(按状态筛、撤销)。

const REQ = (override = false) => ({
  maxDaysCap: 30, ownTagsOverride: override,
  roles: [
    { id: 11, code: 'tmp-orders', name: '订单库临时', description: '订单库只读排查', maxDays: 7, tags: ['orders'], held: false, pending: false },
    { id: 12, code: 'tmp-held', name: '已持有的', description: '', maxDays: 3, tags: ['x'], held: true, pending: false },
    { id: 13, code: 'tmp-pend', name: '申请中的', description: '', maxDays: 3, tags: ['y'], held: false, pending: true },
  ],
})
const MINE = [
  { id: 21, roleId: 13, roleName: '申请中的', days: 2, status: 'pending', startsAt: '', endsAt: '', apNo: 'AP-21', reason: 'r', approver: '' },
  { id: 22, roleId: 12, roleName: '已持有的', days: 3, status: 'active', startsAt: '2026-12-10T09:00:00Z', endsAt: '2026-12-13T09:00:00Z', apNo: 'AP-22', reason: 'r', approver: 'Wang Min' },
  { id: 23, roleId: 12, roleName: '已持有的', days: 2, status: 'merged', startsAt: '', endsAt: '', apNo: 'AP-23', reason: 'r', approver: '' },
  { id: 24, roleId: 11, roleName: '订单库临时', days: 4, status: 'rejected', startsAt: '0001-01-01T00:00:00Z', endsAt: '0001-01-01T00:00:00Z', apNo: 'AP-24', reason: 'r', approver: '' },
]

async function openMine(page: Page, override = false) {
  const posts: { url: string; body: any }[] = []
  await stubCommon(page)
  await autoConfirm(page)
  await page.route('**/api/v1/temp-roles/requestable', (r) => r.fulfill(envelope(REQ(override))))
  await page.route('**/api/v1/temp-roles/mine', (r) => r.fulfill(envelope(MINE)))
  await page.route(/\/api\/v1\/temp-roles\/(apply|\d+\/(cancel|renew|relinquish))$/, (r) => {
    posts.push({ url: new URL(r.request().url()).pathname, body: r.request().postDataJSON() })
    return r.fulfill(envelope({ apNo: 'AP-99', approvalId: 99, grantId: 30 }))
  })
  await page.goto('/#/temp-roles')
  return posts
}

test('我的临时角色:可申请的角色与状态、申请提交的内容、续期记录不单列', async ({ page }) => {
  const posts = await openMine(page)
  await expect(page.getByTestId('tr-role')).toHaveCount(3)
  await expect(page.getByTestId('tr-role').filter({ hasText: '已持有的' })).toContainText('已持有')
  await expect(page.getByTestId('tr-role').filter({ hasText: '申请中的' })).toContainText('申请中')
  await expect(page.getByTestId('tr-override')).toHaveCount(0)
  await expect(page.getByTestId('tr-mine')).toHaveCount(3) // merged 的续期记录不单列
  // 被驳回的没有起止时间,只说申请了几天
  await expect(page.getByTestId('tr-mine').filter({ hasText: '已驳回' })).toContainText('4 天')

  await page.getByTestId('tr-role').filter({ hasText: '订单库临时' }).getByTestId('tr-apply').click()
  await expect(page.getByTestId('tr-form-submit')).toBeDisabled() // 理由必填
  await page.getByTestId('tr-form-days').fill('5')
  await page.getByTestId('tr-form-reason').fill('排查对账差异')
  await page.getByTestId('tr-form-submit').click()
  await expect.poll(() => posts.length).toBe(1)
  expect(posts[0]).toEqual({ url: '/api/v1/temp-roles/apply', body: { roleId: 11, days: 5, reason: '排查对账差异' } })
  await expect(page.getByText('已提交,审批单 AP-99')).toBeVisible()
})

test('申请中的可撤回,生效中的可续期、可放弃', async ({ page }) => {
  const posts = await openMine(page)
  await page.getByTestId('tr-mine').filter({ hasText: '申请中的' }).getByTestId('tr-cancel').click()
  await expect.poll(() => posts.length).toBe(1)
  expect(posts[0].url).toBe('/api/v1/temp-roles/21/cancel')

  const active = page.getByTestId('tr-mine').filter({ hasText: '生效中' })
  await active.getByTestId('tr-renew').click()
  await page.getByTestId('tr-form-days').fill('2')
  await page.getByTestId('tr-form-reason').fill('还没查完')
  await page.getByTestId('tr-form-submit').click()
  await expect.poll(() => posts.length).toBe(2)
  expect(posts[1]).toEqual({ url: '/api/v1/temp-roles/22/renew', body: { days: 2, reason: '还没查完' } })

  await active.getByTestId('tr-relinquish').click()
  await expect.poll(() => posts.length).toBe(3)
  expect(posts[2].url).toBe('/api/v1/temp-roles/22/relinquish')
})

test('自己设了实例范围的人:提示角色的实例范围对他不起作用', async ({ page }) => {
  await openMine(page, true)
  await expect(page.getByTestId('tr-override')).toContainText('实例范围对你不起作用')
})

const ROLES = [{ id: 11, code: 'tmp-orders', name: '订单库临时', layer: 'L3', icon: 'eye', members: 0 }]
const DETAIL = (requestable: boolean, days: number) => ({
  ...ROLES[0], menus: {}, matrix: {}, members: [], memberIds: [], tags: ['orders'], requestable, tempMaxDays: days, canApprove: false, deletable: true,
})

async function openPerms(page: Page) {
  const puts: any[] = []
  const revokes: { url: string; body: any }[] = []
  await stubCommon(page)
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(ME)))
  await page.route('**/api/v1/roles', (r) => r.fulfill(envelope(ROLES)))
  await page.route('**/api/v1/roles/11', (r) => r.fulfill(envelope(DETAIL(false, 0))))
  await page.route('**/api/v1/users', (r) => r.fulfill(envelope([])))
  await page.route('**/api/v1/roles/11/requestable', (r) => {
    const b = r.request().postDataJSON()
    puts.push(b)
    if (b.maxDays > 30) return r.fulfill(failure('参数错误: 最长天数应在 1 到 30 之间'))
    return r.fulfill(envelope(DETAIL(b.requestable, b.maxDays)))
  })
  await page.route((u) => u.pathname.endsWith('/api/v1/temp-roles'), (r) => {
    const st = new URL(r.request().url()).searchParams.get('status')
    return r.fulfill(envelope([
      { id: 31, userId: 5, roleId: 11, userName: 'Zhao Lei', email: 'zhaolei@aegisdb.io', roleName: '订单库临时', status: st === 'expired' ? 'expired' : 'active',
        startsAt: '2026-12-10T09:00:00Z', endsAt: '2026-12-13T09:00:00Z', apNo: 'AP-31', reason: '对账', approver: 'Wang Min', days: 3 },
    ]))
  })
  await page.route('**/api/v1/temp-roles/*/revoke', (r) => {
    revokes.push({ url: new URL(r.request().url()).pathname, body: r.request().postDataJSON() })
    return r.fulfill(envelope(null))
  })
  await page.goto('/#/admin/permissions')
  return { puts, revokes }
}

test('权限页 · 角色详情的临时申请:打开并设最长天数;越界时显示服务端原因', async ({ page }) => {
  const { puts } = await openPerms(page)
  await page.locator('.ritem', { hasText: '订单库临时' }).click()
  const box = page.getByTestId('tr-requestable')
  await expect(box.getByTestId('tr-req-state')).toHaveText('不可申请')
  await box.getByTestId('tr-req-switch').click()
  await box.getByTestId('tr-req-days').fill('45')
  await box.getByTestId('tr-req-save').click()
  await expect(page.getByText('最长天数应在 1 到 30 之间')).toBeVisible()
  await box.getByTestId('tr-req-days').fill('7')
  await box.getByTestId('tr-req-save').click()
  await expect(box.getByTestId('tr-req-state')).toHaveText('可申请 · 每次最长 7 天')
  expect(puts[puts.length - 1]).toEqual({ requestable: true, maxDays: 7 })
})

test('权限页 · 临时角色分页:按状态筛、撤销时带上原因', async ({ page }) => {
  const { revokes } = await openPerms(page)
  page.on('dialog', (d) => void d.accept('已离岗'))
  await page.getByTestId('tab-temproles').click()
  await expect(page.getByTestId('tr-row')).toContainText('Zhao Lei')
  await page.getByTestId('tr-revoke').click()
  await expect.poll(() => revokes.length).toBe(1)
  expect(revokes[0]).toEqual({ url: '/api/v1/temp-roles/31/revoke', body: { reason: '已离岗' } })
  await page.getByTestId('tr-status').selectOption('expired')
  await expect(page.getByTestId('tr-row')).toContainText('已过期')
  await expect(page.getByTestId('tr-revoke')).toHaveCount(0) // 已过期的不能撤销
})

const REVIEW = {
  generatedAt: '2026-12-11T10:00:00Z', staleDays: 90,
  rows: [
    { userId: 1, name: 'Lin Wei', email: 'linwei@aegisdb.io', dept: 'DBA 组', status: 'active', kind: 'human', roles: ['平台管理员'], tags: [],
      tempRoles: [], queryGrants: [], lastLogin: '2026-12-11T09:00:00Z', stale: false, expiring: false },
    { userId: 5, name: 'Zhao Lei', email: 'zhaolei@aegisdb.io', dept: '研发一部', status: 'active', kind: 'human', roles: ['研发只读'], tags: ['analytics'],
      tempRoles: [{ role: '订单库临时', endsAt: '2026-12-13T09:00:00Z' }], queryGrants: [{ source: 'analytics-ro', db: 'events', endsAt: '2027-01-10T00:00:00Z' }],
      lastLogin: '2026-12-10T09:00:00Z', stale: false, expiring: true },
    { userId: 6, name: 'Sun Qi', email: 'sunqi@aegisdb.io', dept: '数据平台', status: 'active', kind: 'human', roles: ['DBA L2'], tags: [],
      tempRoles: [], queryGrants: [], stale: true, expiring: false },
  ],
}

test('权限页 · 复核:各项权限与最近活动、按很久没用 / 快到期筛、导出 CSV', async ({ page }) => {
  await openPerms(page)
  let exported = ''
  await page.route('**/api/v1/access-review', (r) => r.fulfill(envelope(REVIEW)))
  await page.route('**/api/v1/access-review/export*', (r) => {
    exported = new URL(r.request().url()).searchParams.get('lang') || ''
    return r.fulfill({ status: 200, contentType: 'text/csv', body: '﻿用户,邮箱\n' })
  })
  await page.getByTestId('tab-review').click()
  await expect(page.getByTestId('ar-row')).toHaveCount(3)
  const zl = page.getByTestId('ar-row').filter({ hasText: 'Zhao Lei' })
  await expect(zl).toContainText('订单库临时(2026-12-13)')
  await expect(zl).toContainText('analytics-ro/events(2027-01-10)')
  await expect(zl).toContainText('单独设的标签: analytics')
  await expect(zl.getByTestId('ar-expiring')).toBeVisible()

  await page.getByTestId('ar-f-stale').click()
  await expect(page.getByTestId('ar-row')).toHaveCount(1)
  await expect(page.getByTestId('ar-row')).toContainText('Sun Qi')
  await page.getByTestId('ar-f-expiring').click()
  await expect(page.getByTestId('ar-row')).toHaveText([/Zhao Lei/])
  await page.getByTestId('ar-f-all').click()
  await page.getByTestId('ar-search').fill('数据平台')
  await expect(page.getByTestId('ar-row')).toHaveText([/Sun Qi/])

  const dl = page.waitForEvent('download')
  await page.getByTestId('ar-export').click()
  expect((await dl).suggestedFilename()).toMatch(/^access-review-\d{4}-\d{2}-\d{2}\.csv$/)
  expect(exported).toBe('zh')
})

test('设置页 · 安全:临时角色上限与复核阈值读出,越界的值保存时夹回范围', async ({ page }) => {
  const saved: any[] = []
  await stubCommon(page)
  await page.route('**/api/v1/settings', (r) => {
    if (r.request().method() === 'GET') {
      return r.fulfill(envelope({ settings: { 'tempRole.maxDays': '14', 'review.staleDays': '60', 'review.tempExpiringDays': '2', 'review.grantExpiringDays': '10' }, secretsSet: {} }))
    }
    saved.push(r.request().postDataJSON())
    return r.fulfill(envelope({}))
  })
  await page.goto('/#/admin/settings')
  await page.locator('.tabs .tab', { hasText: '安全' }).click()
  await expect(page.getByTestId('set-temprole-max')).toHaveValue('14')
  await expect(page.getByTestId('set-review-stale')).toHaveValue('60')
  await page.getByTestId('set-review-temp').fill('200')
  await page.getByTestId('set-review-grant').fill('30')
  await page.locator('button', { hasText: '保存' }).first().click()
  await expect.poll(() => saved.length).toBeGreaterThan(0)
  expect(saved[saved.length - 1]).toMatchObject({ 'tempRole.maxDays': 14, 'review.staleDays': 60, 'review.tempExpiringDays': 90, 'review.grantExpiringDays': 30 })
})
