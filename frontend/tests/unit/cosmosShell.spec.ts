import { test, expect } from '@playwright/test'

import { cosmosStatementComplete, cosmosMeta, cosmosComplete } from '../../src/lib/cosmosShell'
import { translateMetaSql, translateDescribe } from '../../src/lib/metaCommand'
import { engineFamily, isDrivable, ENGINES, engineDefaultPort } from '../../src/lib/engines'
import type { CompletionSource } from '../../src/lib/sqlComplete'

// 查询到分号执行;操作的 JSON 合上就执行,光写操作名回车就执行。
test('a Cosmos DB command completes at ; or when its JSON closes', () => {
  const done = (s: string) => cosmosStatementComplete(s, 'cosmosdb')
  expect(done("SELECT * FROM orders o WHERE o.k = 'a'")).toBe(false)
  expect(done("SELECT * FROM orders o WHERE o.k = 'a;';")).toBe(true)
  expect(done('ListContainers')).toBe(true)
  expect(done('ReadItem {"container": "orders"')).toBe(false)
  expect(done('ReadItem {\n  "container": "orders", "id": "1", "partitionKey": "u1"\n}')).toBe(true)
  expect(done('\\dt')).toBe(true)
  expect(cosmosStatementComplete('SELECT 1', 'mysql')).toBeUndefined()
})

test('meta-commands translate to Cosmos DB operations', () => {
  expect(translateMetaSql('\\l', 'cosmosdb')?.sql).toBe('ListContainers')
  expect(translateMetaSql('\\dt', 'cosmosdb')?.sql).toBe('ListContainers')
  expect(translateMetaSql('\\d orders', 'cosmosdb')?.sql).toBe('ReadContainer {"container": "orders"}')
  expect(translateMetaSql('\\d a"}, "x": {"', 'cosmosdb')?.sql).toBe('ReadContainer {"container": "ax"}')
  expect(translateMetaSql('\\du', 'cosmosdb')).toBeNull()
  expect(translateDescribe('desc orders', 'cosmosdb')).toBeNull()
  expect(cosmosMeta('dt', '', 'redis')).toBeUndefined()
})

const src: CompletionSource = {
  keywords: [], metas: ['\\dt', '\\d'], databases: ['shop'], quote: '"',
  tables: async () => ['orders', 'order_items', 'users'],
  columns: async () => [],
}

test('Tab completes operation names and container names', async () => {
  expect((await cosmosComplete('Upse', src))?.text).toBe('UpsertItem')
  expect((await cosmosComplete('sel', src))?.text).toBe('select')
  expect((await cosmosComplete('ReadItem {"container": "us', src))?.text).toBe('users')
  expect(await cosmosComplete('ReadItem {"id": "u', src)).toBeNull()
  expect(await cosmosComplete('SELECT * FROM or', src)).toBeUndefined()
})

// Cosmos DB 接入之后可以驱动(#283)
test('Cosmos DB is drivable', () => {
  for (const e of ['cosmosdb', 'Azure Cosmos DB', 'CosmosDB NoSQL']) {
    expect(engineFamily(e), e).toBe('cosmosdb')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'cosmosdb')).toBe(true)
  expect(engineDefaultPort('cosmosdb')).toBe(443)
})
