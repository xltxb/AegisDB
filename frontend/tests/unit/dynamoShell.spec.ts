import { test, expect } from '@playwright/test'

import { dynamoStatementComplete, dynamoMeta, dynamoComplete } from '../../src/lib/dynamoShell'
import { translateMetaSql, translateDescribe } from '../../src/lib/metaCommand'
import type { CompletionSource } from '../../src/lib/sqlComplete'

// PartiQL 到分号执行;API 调用的 JSON 合上就执行,光写 API 名回车就执行。
test('a DynamoDB command completes at ; or when its JSON closes', () => {
  const done = (s: string) => dynamoStatementComplete(s, 'dynamodb')
  expect(done('SELECT * FROM orders')).toBe(false)
  expect(done("SELECT * FROM orders WHERE pk = 'a;b'")).toBe(false)
  expect(done("SELECT * FROM orders WHERE pk = 'a';")).toBe(true)
  expect(done("INSERT INTO t VALUE {'pk': 'a'")).toBe(false)
  expect(done('ListTables')).toBe(true)
  expect(done('DescribeTable {"TableName": "t"')).toBe(false)
  expect(done('DescribeTable {\n  "TableName": "t"\n}')).toBe(true)
  expect(done('GetItem {"TableName": "t", "Key": {"pk": {"S": "a}"}}}')).toBe(true)
  expect(done('\\dt')).toBe(true)
  expect(dynamoStatementComplete('SELECT 1', 'mysql')).toBeUndefined()
})

// 元命令翻成 API 调用(照常经网关判定与审计);表名里不合法的字符去掉。
test('meta-commands translate to DynamoDB API calls', () => {
  expect(translateMetaSql('\\l', 'dynamodb')?.sql).toBe('ListTables')
  expect(translateMetaSql('\\dt', 'dynamodb')?.sql).toBe('ListTables')
  expect(translateMetaSql('\\d orders', 'dynamodb')?.sql).toBe('DescribeTable {"TableName": "orders"}')
  expect(translateMetaSql('\\d a"}, "x": {"', 'dynamodb')?.sql).toBe('DescribeTable {"TableName": "ax"}')
  expect(translateMetaSql('\\conninfo', 'dynamodb')?.sql).toBe('DescribeEndpoints')
  expect(translateMetaSql('\\du', 'dynamodb')).toBeNull()
  expect(translateDescribe('desc orders', 'dynamodb')).toBeNull()
  expect(dynamoMeta('dt', '', 'redis')).toBeUndefined()
})

const src: CompletionSource = {
  keywords: [], metas: ['\\dt', '\\d'], databases: ['us-east-1'], quote: '"',
  tables: async () => ['orders', 'order_items', 'users'],
  columns: async () => [],
}

test('Tab completes API names and table names', async () => {
  expect((await dynamoComplete('DescribeT', src))?.text).toBe('DescribeT')
  expect((await dynamoComplete('DescribeTi', src))?.text).toBe('DescribeTimeToLive')
  expect((await dynamoComplete('Sca', src))?.text).toBe('Scan')
  expect((await dynamoComplete('sel', src))?.text).toBe('select')
  expect((await dynamoComplete('GetItem {"TableName": "us', src))?.text).toBe('users')
  expect(await dynamoComplete('GetItem {"Key": {"p', src)).toBeNull()
  expect(await dynamoComplete('SELECT * FROM or', src)).toBeUndefined()
})
