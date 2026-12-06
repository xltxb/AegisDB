import { test, expect } from '@playwright/test'

import { connFieldsBody, locatingChanged, missingFields, type ConnDraft } from '../../src/lib/connFields'

// 新建 / 编辑表单按引擎的字段定义收集与校验(ADR 0026)。

const draft = (p: Partial<ConnDraft>): ConnDraft => ({
  name: 'n', host: '', engine: 'MySQL', envLabel: 'dev', username: '', password: '', database: '', options: {}, secret: '', ...p,
})

test('a request carries only the fields of the picked engine', () => {
  // 切到 BigQuery 之前填过地址、账号:不能跟着发出去。
  const b = connFieldsBody(draft({ engine: 'BigQuery', host: '10.0.0.1', username: 'u', password: 'p', database: 'events',
    options: { project: ' acme ', account: 'stale' }, secret: '{"type":"service_account"}' }))
  expect(b).toEqual({ host: '', username: '', password: '', database: 'events', options: { project: 'acme' }, secret: '{"type":"service_account"}' })
})

test('MySQL sends no parameters and no secret', () => {
  const b = connFieldsBody(draft({ host: 'h:3306', username: 'u', options: { region: 'x' }, secret: 's' }))
  expect(b).toMatchObject({ host: 'h:3306', username: 'u', options: {}, secret: '' })
})

test('required fields follow the engine', () => {
  expect(missingFields(draft({}))).toEqual(['host'])
  expect(missingFields(draft({ host: 'h' }))).toEqual([])
  expect(missingFields(draft({ engine: 'BigQuery' }))).toEqual(['project', 'credentials'])
  expect(missingFields(draft({ engine: 'DynamoDB', options: { region: 'r' } }))).toEqual(['accessKeyId', 'secretAccessKey'])
  expect(missingFields(draft({ engine: 'Snowflake', options: { account: 'a' } }))).toEqual(['username'])
  expect(missingFields(draft({ engine: 'Databricks', host: 'h', options: { httpPath: '/p' } }))).toEqual(['token'])
  // 编辑时 secret 已存:留空 = 沿用,不算缺
  expect(missingFields(draft({ engine: 'Databricks', host: 'h', options: { httpPath: '/p' } }), true)).toEqual([])
})

test('a locating field or the engine changing means credentials must be entered again', () => {
  const sf = draft({ engine: 'Snowflake', options: { account: 'a', warehouse: 'w' } })
  expect(locatingChanged(sf, { ...sf, options: { account: 'a', warehouse: 'w2' } })).toBe(false)
  expect(locatingChanged(sf, { ...sf, options: { account: 'b', warehouse: 'w' } })).toBe(true)
  expect(locatingChanged(sf, { ...sf, engine: 'BigQuery' })).toBe(true)
  const db = draft({ engine: 'Databricks', host: 'a.cloud.databricks.com' })
  expect(locatingChanged(db, { ...db, host: 'evil.example.com' })).toBe(true)
  expect(locatingChanged(db, { ...db, host: 'A.cloud.databricks.com' })).toBe(false)
})
