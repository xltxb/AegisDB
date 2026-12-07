import { test, expect, type Page } from '@playwright/test'
import { envelope, stubCommon, ME } from './helpers'

// 诊断单(.scratch/ai-incident 一期):列表、详情页的摘要条 / 根因卡 / 时间轴 / 证据 / 锁阻塞树 / 处置台。

const ADMIN = { ...ME, menus: { ...ME.menus, inspection: true } }
const AT = '2026-12-07T03:00:00Z'

const base = (over: Record<string, unknown> = {}) => ({
  id: 12, no: 'INC-12', traceId: 'abcdef0123456789abcdef0123456789', connectionId: 2, instanceName: 'prod-order', engine: 'MySQL 8.0', env: 'prod',
  status: 'pending', trigger: 'manual', question: '订单更新卡住', level: 'critical', score: 58, symptoms: 'locks,sessions',
  rootCause: 'LOCK_CONTENTION', confidence: 92, runs: 1, createdByName: '林伟', createdAt: AT, updatedAt: AT, inspectable: true,
  ...over,
})

const lockNodes = [
  { id: '100', user: 'app_order_rw', client: '10.1.2.3', db: 'shop', state: 'idle in transaction', trxSec: 192, querySec: 190, sql: "UPDATE orders SET status = '?' WHERE id = ?" },
  { id: '101', user: 'app_order_rw', db: 'shop', state: 'active', trxSec: 42, querySec: 42, sql: 'UPDATE orders SET paid = ? WHERE id = ?' },
  { id: '102', user: 'app_report', db: 'shop', state: 'active', trxSec: 30, querySec: 30, sql: 'SELECT ... FOR UPDATE' },
]
const lockEdges = [
  { waiter: '101', blocker: '100', waitSec: 42, lockMode: 'X,REC_NOT_GAP', object: 'shop.orders', kind: 'row' },
  { waiter: '102', blocker: '101', waitSec: 30, lockMode: 'X', object: 'shop.orders', kind: 'row' },
]

const detail = (over: Record<string, unknown> = {}) => ({
  ...base(),
  snapshot: {
    family: 'mysql', version: '8.0.36', uptimeSec: 9000, connections: 120, maxConnections: 500, activeSessions: 14, cacheHitPct: 99.2,
    sessions: [], blocked: [], replicas: [{ name: 'default', ioRunning: true, sqlRunning: true, lagSec: 3 }],
    topSql: [{ digest: 'd1', db: 'shop', sql: 'SELECT * FROM `orders` WHERE `phone` = ?', calls: 900, totalSec: 120, avgMs: 133, rows: 1e6 },
             { db: 'shop', sql: 'UPDATE `orders` SET `paid` = ? WHERE `id` = ?', calls: 50, totalSec: 40, avgMs: 800, rows: 50 }],
    skipped: [], tookMs: 35, lockEdges, lockNodes, collectedAt: AT,
  },
  findings: [{ severity: 'critical', category: 'locks', title: '存在锁等待', object: '会话 101', detail: '2 个会话在等锁' }],
  ai: {
    ran: true, model: 'claude-opus-5-5', category: 'LOCK_CONTENTION', confidence: 0.92, keyObjects: ['100', 'shop.orders'],
    summary: '会话 100 持有 orders 行锁未提交,阻塞两级共 2 个会话。', rootCause: '会话 100 在事务中空闲,持有 shop.orders 的行锁。',
    findings: [{ severity: 'warning', title: '事务未及时提交', object: '会话 100' }],
    recommendations: [
      { priority: 'low', title: '设置事务超时', detail: '调整 innodb_lock_wait_timeout', sql: '' },
      { priority: 'high', title: '终止根阻塞会话', detail: '与业务确认后终止会话 100', sql: 'KILL 100;' },
    ],
    inputTokens: 5200, outputTokens: 800, tookMs: 4800,
  },
  timeline: [
    { step: 'created', at: AT, ok: true, by: '林伟' },
    { step: 'collect', at: AT, ok: true, tookMs: 1200 },
    { step: 'ai', at: AT, ok: true, tookMs: 4800, model: 'claude-opus-5-5', inputTokens: 5200, outputTokens: 800 },
    { step: 'pending', at: AT, ok: true },
  ],
  ...over,
})

async function stub(page: Page, inc: Record<string, unknown> | (() => Record<string, unknown>)) {
  const calls = { close: [] as unknown[], explain: [] as unknown[] }
  await stubCommon(page)
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(ADMIN)))
  await page.route((u) => u.pathname.endsWith('/api/v1/incidents'), (r) => r.fulfill(envelope({
    items: [base(), base({ id: 11, no: 'INC-11', status: 'closed', confidence: 64, rootCause: 'SLOW_QUERY', level: 'warning', closedAt: AT })],
    total: 2, counts: { pending: 1, closed: 1 },
  })))
  await page.route('**/api/v1/incidents/12', (r) => r.fulfill(envelope(typeof inc === 'function' ? inc() : inc)))
  await page.route('**/api/v1/incidents/12/changes', (r) => r.fulfill(envelope([
    { at: AT, actor: '陈浩', kind: 'ddl', command: 'ALTER TABLE orders ADD COLUMN memo VARCHAR(64)' },
  ])))
  await page.route('**/api/v1/incidents/12/explain', (r) => {
    calls.explain.push(r.request().postDataJSON())
    return r.fulfill(envelope({ sql: 'SELECT * FROM orders WHERE phone = ?', plan: {
      op: 'query_block', rows: 0, cost: 102.5, children: [{ op: 'table (ALL)', table: 'orders', rows: 98000, warn: ['full-scan'], detail: "(`orders`.`phone` = '?')" }],
    }, warnings: ['Cannot use ref access on index idx_phone due to type or collation conversion'] }))
  })
  await page.route('**/api/v1/incidents/12/close', (r) => {
    calls.close.push(r.request().postDataJSON())
    return r.fulfill(envelope(detail({ status: 'closed', closeKind: 'resolved', closeNote: '已与业务确认并提交', closedByName: '林伟', closedAt: AT })))
  })
  return calls
}

test('列表:按状态筛选的计数、置信度分档着色,点一行进详情', async ({ page }) => {
  await stub(page, detail())
  await page.goto('/#/incidents')
  await expect(page.getByTestId('inc-filter-all')).toContainText('2')
  await expect(page.getByTestId('inc-filter-pending')).toContainText('1')
  const rows = page.getByTestId('inc-row')
  await expect(rows).toHaveCount(2)
  await expect(rows.nth(0)).toContainText('INC-12')
  await expect(rows.nth(0)).toContainText('锁等待')
  await expect(rows.nth(0).getByTestId('inc-conf')).toHaveClass(/high/)
  await expect(rows.nth(1).getByTestId('inc-conf')).toHaveClass(/low/)
  await rows.nth(0).click()
  await expect(page).toHaveURL(/#\/incidents\?id=12/)
})

test('详情:摘要条、根因卡(分类 + 置信度环)、关键对象跳转到锁树、时间轴展开原始采集', async ({ page }) => {
  await stub(page, detail())
  await page.goto('/#/incidents?id=12')
  const hdr = page.getByTestId('inc-header')
  await expect(page.getByTestId('inc-status')).toHaveText('待处置')
  await expect(hdr).toContainText('INC-12')
  await expect(hdr).toContainText('120/500')
  await expect(page.getByTestId('inc-category')).toHaveText('LOCK_CONTENTION')
  await expect(page.getByTestId('conf-ring')).toContainText('0.92')
  await expect(page.getByTestId('inc-lowconf')).toHaveCount(0)
  // 有锁等待时默认打开锁树,根阻塞源一个
  await expect(page.getByTestId('lock-root')).toHaveCount(1)
  await expect(page.getByTestId('lock-waiter')).toHaveCount(2)
  await expect(page.getByTestId('lock-root')).toContainText('事务空闲未提交')
  await expect(page.getByTestId('lock-root')).toContainText('阻塞 2 个会话')
  // 关键对象:先切到问题清单,再点关键对象回到锁树
  await page.getByTestId('tab-findings').click()
  await expect(page.getByTestId('inc-finding')).toHaveCount(2)
  await page.getByTestId('inc-keyobj').first().click()
  await expect(page.getByTestId('lock-tree')).toBeVisible()
  // 时间轴
  await expect(page.getByTestId('tl-collect')).toContainText('1.2s')
  await expect(page.getByTestId('tl-ai')).toContainText('4.8s')
  await page.getByTestId('tl-collect').click()
  await expect(page.getByTestId('tl-raw')).toContainText('"lockEdges"')
  // 审计链路
  await page.getByTestId('inc-audit').click()
  await expect(page).toHaveURL(/#\/audit\?trace=abcdef0123456789abcdef0123456789/)
})

test('锁阻塞树:悬停回溯高亮到根,点节点出抽屉(含客户端、锁关系);可切表格', async ({ page }) => {
  await stub(page, detail())
  await page.goto('/#/incidents?id=12')
  const leaf = page.getByTestId('lock-waiter').filter({ hasText: 'PID: 102' })
  await leaf.hover()
  // 102 → 101 → 100 一条链都亮着,没有被压暗的节点
  await expect(page.locator('.lt-node.dim')).toHaveCount(0)
  await page.getByTestId('lock-waiter').filter({ hasText: 'PID: 101' }).hover()
  await expect(page.locator('.lt-node.dim')).toHaveCount(1) // 102 不在 101 的回溯路径上
  await page.getByTestId('lock-root').click()
  const drawer = page.getByTestId('lock-drawer')
  await expect(drawer).toContainText('10.1.2.3')
  await expect(drawer).toContainText('阻塞 101')
  await page.getByTestId('lock-view-table').click()
  await expect(page.getByTestId('lock-edges').locator('tbody tr')).toHaveCount(2)
})

test('锁风暴:超过 50 个会话默认按根阻塞源分组,点一组展开局部树', async ({ page }) => {
  const nodes = [{ id: '1', user: 'u', state: 'idle in transaction', trxSec: 600, querySec: 600 }, { id: '2', user: 'u', trxSec: 5, querySec: 5 }]
  const edges = []
  for (let i = 0; i < 60; i++) {
    const id = String(1000 + i)
    nodes.push({ id, user: 'w', trxSec: 1, querySec: 1 })
    edges.push({ waiter: id, blocker: i < 50 ? '1' : '2', waitSec: 10, lockMode: 'X', object: 'shop.t' })
  }
  const d = detail()
  await stub(page, { ...d, snapshot: { ...d.snapshot, lockNodes: nodes, lockEdges: edges } })
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('lock-storm')).toContainText('62')
  const groups = page.getByTestId('lock-groups').locator('tbody tr')
  await expect(groups).toHaveCount(2)
  await expect(groups.first()).toContainText('50')
  await groups.first().click()
  await expect(page.getByTestId('lock-root')).toHaveCount(1)
  await expect(page.getByTestId('lock-waiter')).toHaveCount(50)
})

test('Top SQL:按需取执行计划,标红全表扫描与隐式转换;近期变更', async ({ page }) => {
  const calls = await stub(page, detail())
  await page.goto('/#/incidents?id=12')
  await page.getByTestId('tab-sql').click()
  await expect(page.getByTestId('sql-row').first()).toContainText('75%')
  await page.getByTestId('sql-explain').click()
  expect(calls.explain).toEqual([{ digest: 'd1' }])
  const plan = page.getByTestId('plan-tree')
  await expect(plan).toContainText('全表扫描')
  await expect(plan.locator('.pt-row.bad')).toHaveCount(1)
  await expect(page.locator('.warnbox')).toContainText('conversion')
  // 没有摘要标识的语句不能取计划
  await page.getByTestId('sql-row').nth(1).click()
  await expect(page.getByTestId('sql-explain')).toBeDisabled()

  await page.getByTestId('tab-changes').click()
  await expect(page.getByTestId('inc-changes')).toContainText('ALTER TABLE orders')
})

test('处置台:建议按优先级排、只能复制;闭环必须写说明', async ({ page }) => {
  const calls = await stub(page, detail())
  await page.goto('/#/incidents?id=12')
  const adv = page.getByTestId('inc-advice')
  await expect(adv.first()).toContainText('终止根阻塞会话')
  await expect(adv.first()).toContainText('KILL 100;')
  // 没有处置方案(一期的单子):处置台没有执行入口
  await expect(page.getByTestId('inc-exec-open')).toHaveCount(0)
  await expect(page.getByTestId('inc-console').getByRole('button', { name: /执行/ })).toHaveCount(0)
  await expect(page.getByTestId('inc-close')).toBeDisabled()
  await page.getByTestId('inc-close-note').fill('已与业务确认并提交')
  await page.getByTestId('inc-close').click()
  expect(calls.close).toEqual([{ kind: 'resolved', note: '已与业务确认并提交' }])
  await expect(page.getByTestId('inc-closed')).toContainText('已处置')
  await expect(page.getByTestId('inc-rerun')).toBeDisabled()
})

test('低置信度:降级为纯参考的横幅;诊断中轮询到完成', async ({ page }) => {
  let n = 0
  await stub(page, () => (++n < 2 ? base({ status: 'diagnosing', timeline: [{ step: 'created', at: AT, ok: true }] }) : detail({ confidence: 55, ai: { ...detail().ai, confidence: 0.55 } })))
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('inc-status')).toHaveText('诊断中')
  await expect(page.getByTestId('inc-status')).toHaveText('待处置', { timeout: 8000 })
  await expect(page.getByTestId('inc-lowconf')).toContainText('置信度不足')
  await expect(page.getByTestId('inc-rca')).toHaveClass(/low/)
})

test('审计页按处置链路筛:请求带 trace,页头有提示可清除', async ({ page }) => {
  await stubCommon(page)
  await page.route('**/api/v1/auth/me', (r) => r.fulfill(envelope(ADMIN)))
  const seen: string[] = []
  await page.route((u) => u.pathname.endsWith('/api/v1/audit'), (r) => {
    seen.push(new URL(r.request().url()).searchParams.get('trace') || '')
    return r.fulfill(envelope({ items: [], total: 0, page: 1, pageSize: 50, groups: {} }))
  })
  await page.goto('/#/audit?trace=abc123')
  await expect(page.getByTestId('audit-trace')).toContainText('abc123')
  await expect.poll(() => seen.includes('abc123')).toBe(true)
  await page.getByTestId('audit-trace-clear').click()
  await expect(page.getByTestId('audit-trace')).toHaveCount(0)
  await expect.poll(() => seen[seen.length - 1]).toBe('')
})

// ---- 二期:分级处置台 ----

const future = () => new Date(Date.now() + 4 * 60_000 + 12_000).toISOString()
const killPlan = (over: Record<string, unknown> = {}) => ({
  level: 'L2', kind: 'kill_session', source: 'ai', title: '终止根阻塞会话', target: '100', statement: 'KILL 100', blocked: 2,
  expiresAt: future(), print: { user: 'app_order_rw', client: '10.1.2.3' },
  guards: [{ key: 'consistent', ok: true }, { key: 'whitelist', ok: true }, { key: 'nonsystem', ok: true }, { key: 'fingerprint', ok: false, note: 'pending' }],
  ...over,
})
const GUARDS_OK = [{ key: 'consistent', ok: true }, { key: 'whitelist', ok: true }, { key: 'nonsystem', ok: true }, { key: 'fingerprint', ok: true, note: '仍在阻塞 2 个会话' }]

test('L2 止血:风险头、TTL 倒计时、语句由网关生成、护栏;确认时现场核对,生产要 MFA,执行后进入复检中', async ({ page }) => {
  await stub(page, detail({ riskLevel: 'L2', plan: killPlan() }))
  const bodies: unknown[] = []
  let n = 0
  await page.route('**/api/v1/incidents/12/preflight', (r) => r.fulfill(envelope({ guards: GUARDS_OK })))
  await page.route('**/api/v1/incidents/12/execute', (r) => {
    bodies.push(r.request().postDataJSON())
    if (++n === 1) return r.fulfill({ status: 200, contentType: 'application/json', body: JSON.stringify({ code: 42800, msg: '请输入 MFA 验证码', data: null }) })
    return r.fulfill(envelope(detail({ status: 'rechecking', riskLevel: 'L2', recheckAt: new Date(Date.now() + 180_000).toISOString(),
      plan: killPlan({ executedAt: new Date().toISOString() }),
      timeline: [...detail().timeline, { step: 'exec', at: AT, ok: true, by: '林伟', note: 'KILL 100(app_order_rw@10.1.2.3,阻塞 2 个会话)' }] })))
  })
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('inc-risk')).toContainText('L2 紧急止血')
  await expect(page.getByTestId('inc-ttl')).toContainText('止血单将在 04:')
  await expect(page.getByTestId('inc-statement')).toHaveText('KILL 100')
  await expect(page.getByTestId('guard-fingerprint')).toContainText('确认前实时核对')
  await page.getByTestId('inc-exec-open').click()
  const dlg = page.getByTestId('inc-confirm')
  await expect(dlg).toContainText('app_order_rw@10.1.2.3')
  await expect(dlg).toContainText('回滚其未提交事务')
  await expect(dlg.getByTestId('guard-fingerprint')).toContainText('仍在阻塞 2 个会话')
  await page.getByTestId('inc-exec').click()
  await page.getByTestId('inc-mfa').fill('123456')
  await page.getByTestId('inc-exec').click()
  expect(bodies).toEqual([{ mfaCode: '' }, { mfaCode: '123456' }])
  await expect(page.getByTestId('inc-status')).toHaveText('复检中')
  await expect(page.getByTestId('inc-rechecking')).toContainText('后自动复检')
  await expect(page.getByTestId('tl-exec')).toHaveClass(/done/)
  await expect(page.getByTestId('tl-recheck')).toHaveClass(/cur/)
})

test('L2:快照过期按钮置灰;现场核对不过时不能确认', async ({ page }) => {
  await stub(page, detail({ riskLevel: 'L2', plan: killPlan({ expiresAt: new Date(Date.now() - 1000).toISOString() }) }))
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('inc-ttl')).toHaveText('快照已过期,请重新采集')
  await expect(page.getByTestId('inc-ttl')).toHaveClass(/red/)
  await expect(page.getByTestId('inc-exec-open')).toBeDisabled()

  await page.unrouteAll({ behavior: 'ignoreErrors' })
  await stub(page, detail({ riskLevel: 'L2', plan: killPlan() }))
  await page.route('**/api/v1/incidents/12/preflight', (r) => r.fulfill(envelope({ guards: [...GUARDS_OK.slice(0, 3), { key: 'fingerprint', ok: false, note: '事务开始时间不一致(会话号被复用,或事务已换)' }] })))
  await page.goto('/#/incidents?id=12')
  await page.reload()
  await page.getByTestId('inc-exec-open').click()
  await expect(page.getByTestId('inc-confirm').getByTestId('guard-fingerprint')).toContainText('会话号被复用')
  await expect(page.getByTestId('inc-exec')).toBeDisabled()
})

test('L3:转入标准变更工单,发布单预填草稿,提交后回填关联', async ({ page }) => {
  await stub(page, detail({ riskLevel: 'L3', plan: { level: 'L3', kind: 'ddl', source: 'ai', title: '给 phone 建索引', sql: 'CREATE INDEX idx_phone ON orders(phone)' } }))
  let transferred = 0
  await page.route('**/api/v1/incidents/12/transfer', (r) => { transferred++; return r.fulfill(envelope({ connectionId: 2, title: 'INC-12 给 phone 建索引', sql: 'CREATE INDEX idx_phone ON orders(phone)', reason: '诊断单 INC-12' })) })
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('inc-risk')).toContainText('L3 结构变更')
  await expect(page.getByTestId('inc-exec-open')).toHaveCount(0)
  await page.getByTestId('inc-transfer').click()
  await expect(page).toHaveURL(/#\/releases\?fromIncident=12/)
  await expect.poll(() => transferred).toBe(1)
  await expect(page.locator('textarea').filter({ hasText: 'CREATE INDEX idx_phone' }).first()).toBeVisible()
})

test('L4:不渲染任何执行按钮,只能复制排查建议', async ({ page }) => {
  await stub(page, detail({ riskLevel: 'L4', plan: { level: 'L4', kind: 'manual', source: 'ai', reason: 'AI 的首要建议(config)需要人工操作', title: '调大 innodb_buffer_pool_size' } }))
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('inc-risk')).toContainText('L4 高危人工')
  await expect(page.getByTestId('inc-plan-reason')).toContainText('需要人工操作')
  await expect(page.getByTestId('inc-exec-open')).toHaveCount(0)
  await expect(page.getByTestId('inc-transfer')).toHaveCount(0)
  await expect(page.getByTestId('inc-copy-advice')).toBeVisible()
})

test('自动复检通过后自动闭环:时间轴两步都完成,处置台写明由自动复检闭环', async ({ page }) => {
  await stub(page, detail({ status: 'closed', riskLevel: 'L2', plan: killPlan({ executedAt: AT }), closeKind: 'resolved', closedByName: '自动复检', closedAt: AT,
    closeNote: '止血后自动复检通过:会话 100 阻塞 0 个',
    timeline: [...detail().timeline, { step: 'exec', at: AT, ok: true, by: '林伟', note: 'KILL 100' }, { step: 'recheck', at: AT, ok: true, note: '会话 100 阻塞 0 个' }, { step: 'closed', at: AT, ok: true, by: '自动复检' }] }))
  await page.goto('/#/incidents?id=12')
  await expect(page.getByTestId('tl-exec')).toHaveClass(/done/)
  await expect(page.getByTestId('tl-recheck')).toHaveClass(/done/)
  await expect(page.getByTestId('inc-closed')).toContainText('自动复检')
  await page.getByTestId('tl-recheck').click()
  await expect(page.getByTestId('tl-note')).toContainText('阻塞 0 个')
})

test('值班通知(#289):此刻值班人、已通知到哪一级、通知记录;在控制台认领', async ({ page }) => {
  const paged = {
    pageLevel: 1, pagedAt: AT,
    onCall: { scheduleId: 1, scheduleName: '生产值班', primary: { userId: 2, name: '张伟', email: '', source: 'rotation' }, secondary: { userId: 5, name: '李娜', email: '', source: 'rotation' } },
    pages: [
      { id: 1, incidentId: 12, level: 0, reason: 'ready', userId: 2, userName: '张伟', channel: 'lark', ok: true, createdAt: AT },
      { id: 2, incidentId: 12, level: 0, reason: 'ready', userId: 0, userName: '', channel: 'lark-group', ok: true, createdAt: AT },
      { id: 3, incidentId: 12, level: 1, reason: 'escalate', userId: 5, userName: '李娜', channel: 'telegram', ok: false, error: 'blocked', createdAt: AT },
    ],
  }
  await stub(page, detail(paged))
  let acked = 0
  await page.route('**/api/v1/incidents/12/ack', (r) => { acked++; return r.fulfill(envelope(detail({ ...paged, ackedByName: '林伟', ackedAt: AT }))) })
  await page.goto('/#/incidents?id=12')
  const strip = page.getByTestId('inc-oncall')
  await expect(strip).toContainText('张伟')
  await expect(strip).toContainText('李娜')
  await expect(page.getByTestId('inc-paged')).toContainText('已通知二线')
  await page.getByTestId('inc-pages-toggle').click()
  const rows = page.getByTestId('inc-pages').locator('.oc-page')
  await expect(rows).toHaveCount(3)
  await expect(rows.nth(1)).toContainText('飞书群')
  await expect(rows.nth(2)).toHaveClass(/fail/)
  await page.getByTestId('inc-ack').click()
  await expect(page.getByTestId('inc-acked')).toContainText('林伟 已认领')
  await expect(page.getByTestId('inc-ack')).toHaveCount(0)
  expect(acked).toBe(1)
})
