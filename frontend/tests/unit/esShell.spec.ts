import { test, expect } from '@playwright/test'

import { esStatementComplete, esMeta, esComplete } from '../../src/lib/esShell'
import { translateMetaSql, translateDescribe } from '../../src/lib/metaCommand'
import type { CompletionSource } from '../../src/lib/sqlComplete'

// 请求行单独一行回车就执行;请求体的括号与字符串都合上了才执行;SQL 简写到分号;_bulk 到空行。
test('an Elasticsearch command completes when its body closes', () => {
  const done = (s: string) => esStatementComplete(s, 'elasticsearch')
  expect(done('GET /orders/_search')).toBe(true)
  expect(done('POST /orders/_search {')).toBe(false)
  expect(done('POST /orders/_search {\n  "query": {"match_all": {}}\n}')).toBe(true)
  expect(done('POST /o/_search {"q": "a}')).toBe(false)
  expect(done('POST /o/_search {"q": "a\\"}"}')).toBe(true)
  expect(done('POST /o/_search {"a": 1,')).toBe(false)
  expect(done('SELECT * FROM orders')).toBe(false)
  expect(done('SELECT * FROM orders;')).toBe(true)
  expect(done('POST /_bulk')).toBe(false)
  expect(done('POST /_bulk\n{"index": {"_index": "o"}}\n{"a": 1}')).toBe(false)
  expect(done('POST /_bulk\n{"index": {"_index": "o"}}\n{"a": 1}\n')).toBe(true)
  expect(done('\\dt')).toBe(true)
  expect(esStatementComplete('SELECT 1', 'mysql')).toBeUndefined()
})

// 元命令翻成 REST 请求(照常经网关判定与审计);索引名里能跳出路径段的字符去掉。
test('meta-commands translate to Elasticsearch requests', () => {
  expect(translateMetaSql('\\l', 'elasticsearch')?.sql).toBe('GET /_cat/indices?h=index,health,status,docs.count,store.size&s=index')
  expect(translateMetaSql('\\dt ord', 'elasticsearch')?.sql).toBe('GET /_cat/indices/ord*?h=index,health,status,docs.count,store.size&s=index')
  expect(translateMetaSql('\\d orders', 'elasticsearch')?.sql).toBe('GET /orders/_mapping')
  expect(translateMetaSql('\\d ../_security/user?x', 'elasticsearch')?.sql).toBe('GET /.._securityuserx/_mapping')
  expect(translateMetaSql('\\du', 'elasticsearch')?.sql).toBe('GET /_security/user')
  expect(translateMetaSql('\\conninfo', 'elasticsearch')?.sql).toBe('GET /_security/_authenticate')
  expect(translateMetaSql('\\dn', 'elasticsearch')).toBeNull()
  expect(translateDescribe('desc orders', 'elasticsearch')).toBeNull()
  expect(esMeta('dt', '', 'redis')).toBeUndefined()
})

const src: CompletionSource = {
  keywords: [], metas: ['\\dt', '\\d'], databases: ['c'], quote: '"',
  tables: async () => ['orders', 'order_items', 'users'],
  columns: async (t) => (t === 'orders' ? ['name', 'phone', 'addr.city'] : []),
}

test('Tab completes methods, indices, endpoints and fields', async () => {
  expect((await esComplete('PO', src))?.text).toBe('POST')
  expect((await esComplete('ge', src))?.text).toBe('get')
  expect((await esComplete('GET /us', src))?.text).toBe('users')
  expect((await esComplete('GET /_cl', src))?.text).toBe('_cluster')
  expect((await esComplete('GET /orders/_sea', src))?.text).toBe('_search')
  expect((await esComplete('GET /_cat/ind', src))?.text).toBe('indices')
  expect((await esComplete('POST /orders/_search {"query": {"term": {"ph', src))?.text).toBe('phone')
  expect(await esComplete('POST /o*/_search {"query": {"term": {"ph', src)).toBeNull()
  expect(await esComplete('SELECT na', src)).toBeUndefined()
})
