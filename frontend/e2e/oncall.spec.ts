import { test, expect } from '@playwright/test'
import { envelope, stubCommon, TIERS, ENVS } from './helpers'

// 值班排班(#289 第一批):此刻值班人及来源、PagerDuty 退回说明、新建排班(成员按顺序)、临时换班、两周预览。

const TIERS2 = [...TIERS, { ...TIERS[0], code: 'dev', displayName: '开发 · DEV', sortOrder: 1 }]
const ENVS2 = [...ENVS, { code: 'dev', displayName: '开发', tierCode: 'dev', sortOrder: 1 }]
const USERS = [
  { id: 1, name: 'Lin Wei', email: 'linwei@aegisdb.io', status: 'active', roles: [], roleIds: [], initials: 'LW', dept: '' },
  { id: 2, name: '张伟', email: 'zhangwei@aegisdb.io', status: 'active', roles: [], roleIds: [], initials: 'ZW', dept: '' },
  { id: 3, name: '赵磊', email: 'zhaolei@aegisdb.io', status: 'active', roles: [], roleIds: [], initials: 'ZL', dept: '' },
]
const SCHED = {
  id: 7, name: '生产值班', tierCodes: 'prod', tiers: ['prod'], rotation: 'weekly', handoffTime: '09:00', startDate: '2026-12-07',
  pdPrimaryId: 'PABC123', pdSecondaryId: '', enabled: true,
  primary: [{ userId: 2, name: '张伟', email: 'zhangwei@aegisdb.io', active: true }, { userId: 1, name: 'Lin Wei', email: 'linwei@aegisdb.io', active: true }],
  secondary: [{ userId: 1, name: 'Lin Wei', email: 'linwei@aegisdb.io', active: true }],
  overrides: [{ id: 3, scheduleId: 7, layer: 'primary', userId: 3, startsAt: '2026-12-07T10:00:00Z', endsAt: '2026-12-07T18:00:00Z', note: '替班', createdBy: 'Lin Wei' }],
  now: {
    scheduleId: 7, scheduleName: '生产值班',
    primary: { userId: 3, name: '赵磊', email: 'zhaolei@aegisdb.io', source: 'override' },
    secondary: { userId: 1, name: 'Lin Wei', email: 'linwei@aegisdb.io', source: 'rotation' },
    notes: ['主值班:PagerDuty 不可用,按内置轮值(连不上 PagerDuty)'],
  },
}

test('值班排班:此刻值班人、新建排班、临时换班、预览', async ({ page }) => {
  await stubCommon(page, { tiers: TIERS2, envs: ENVS2 })
  const saved: unknown[] = []
  const overrides: unknown[] = []
  await page.route('**/api/v1/users', (r) => r.fulfill(envelope(USERS)))
  const settingsPut: Record<string, unknown>[] = []
  await page.route('**/api/v1/settings', (r) => {
    if (r.request().method() === 'PUT') { settingsPut.push(r.request().postDataJSON()); return r.fulfill(envelope(null)) }
    return r.fulfill(envelope({ settings: { 'oncall.escalateMinutes': '15' }, webhook: null, secretsSet: { 'oncall.pagerdutyToken': true } }))
  })
  await page.route('**/api/v1/oncall/schedules', (r) => {
    if (r.request().method() === 'POST') { saved.push(r.request().postDataJSON()); return r.fulfill(envelope({ ...SCHED, id: 8 })) }
    return r.fulfill(envelope([SCHED]))
  })
  await page.route('**/api/v1/oncall/schedules/7/overrides', (r) => { overrides.push(r.request().postDataJSON()); return r.fulfill(envelope({ id: 9 })) })
  await page.route('**/api/v1/oncall/schedules/7/preview*', (r) => r.fulfill(envelope([
    { start: '2026-12-07T10:00:00Z', end: '2026-12-07T18:00:00Z', primary: SCHED.now.primary, secondary: SCHED.now.secondary },
    { start: '2026-12-07T18:00:00Z', end: '2026-12-14T01:00:00Z', primary: { userId: 2, name: '张伟', email: '', source: 'rotation' }, secondary: SCHED.now.secondary },
  ])))

  await page.goto('/#/admin/oncall')
  await expect(page.locator('.tb-title')).toHaveText('值班排班')
  const card = page.getByTestId('oc-schedule')
  await expect(card.getByTestId('oc-now')).toContainText('赵磊')
  await expect(card.getByTestId('oc-now')).toContainText('换班')
  await expect(card.getByTestId('oc-now')).toContainText('PagerDuty 不可用')
  await expect(card.getByTestId('oc-ov')).toContainText('替班')
  await expect(page.getByTestId('oc-pd-token')).toHaveAttribute('placeholder', '已配置(留空不改)')
  // 外发通知开关与升级等待
  await expect(page.getByTestId('oc-esc-min')).toHaveValue('15')
  await page.getByTestId('oc-esc-min').fill('5')
  await page.getByTestId('oc-esc-save').click()
  await expect.poll(() => settingsPut.length).toBe(1)
  expect(settingsPut[0]).toEqual({ 'oncall.pageEnabled': true, 'oncall.escalateMinutes': 5 })

  await card.getByTestId('oc-preview').click()
  await expect(card.locator('.pvr')).toHaveCount(2)

  // 新建:两个主值班,顺序可调
  await page.getByTestId('oc-new').click()
  const ed = page.getByTestId('oc-editor')
  await ed.getByTestId('oc-name').fill('开发值班')
  for (const who of ['赵磊', '张伟']) {
    await ed.getByTestId('oc-add-primary').locator('.control').click()
    await ed.getByTestId('oc-add-primary').locator('.opt', { hasText: who }).click()
  }
  await expect(ed.getByTestId('oc-members-primary').locator('.mrow')).toHaveCount(2)
  await ed.getByTestId('oc-members-primary').locator('.mrow').nth(1).locator('button').first().click() // 张伟上移
  await ed.getByTestId('oc-save').click()
  await expect.poll(() => saved.length).toBe(1)
  expect(saved[0]).toMatchObject({ name: '开发值班', primary: [2, 3], rotation: 'weekly', enabled: true })

  // 临时换班
  await card.getByTestId('oc-override').click()
  const ov = page.getByTestId('oc-ov-editor')
  await ov.getByTestId('oc-ov-user').locator('.control').click()
  await ov.getByTestId('oc-ov-user').locator('.opt', { hasText: '张伟' }).click()
  await ov.getByTestId('oc-ov-save').click()
  await expect.poll(() => overrides.length).toBe(1)
  expect(overrides[0]).toMatchObject({ layer: 'primary', userId: 2 })
})

test('管理后台侧栏有「值班」,在系统组里', async ({ page }) => {
  await stubCommon(page)
  await page.route('**/api/v1/oncall/schedules', (r) => r.fulfill(envelope([])))
  await page.route('**/api/v1/users', (r) => r.fulfill(envelope([])))
  await page.route('**/api/v1/settings', (r) => r.fulfill(envelope({ settings: {}, webhook: null })))
  await page.goto('/#/admin/oncall')
  await expect(page.getByTestId('nav-group-asystem').locator('.rail-item.active .rl')).toHaveText('值班')
  await expect(page.getByText('还没有值班排班')).toBeVisible()
})
