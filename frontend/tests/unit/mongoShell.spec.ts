import { test, expect } from '@playwright/test'

import { mongoStatementComplete, mongoMeta, mongoComplete } from '../../src/lib/mongoShell'
import { translateMetaSql, translateDescribe } from '../../src/lib/metaCommand'
import type { CompletionSource } from '../../src/lib/sqlComplete'

// 与 mongosh 一样:括号都合上了回车就执行,不用分号;还在写调用链或参数时接着输。
test('a MongoDB command completes when its brackets close', () => {
  const done = (s: string) => mongoStatementComplete(s, 'mongodb')
  expect(done('db.orders.find()')).toBe(true)
  expect(done('show dbs')).toBe(true)
  expect(done('db.orders.find({')).toBe(false)
  expect(done('db.orders.find({a: 1})\n')).toBe(true)
  expect(done('db.orders.find({a: 1}).')).toBe(false)
  expect(done('db.orders.insertMany([{a: 1},')).toBe(false)
  expect(done('db.orders.find({s: "a)("})')).toBe(true)
  expect(done('db.orders.find({s: "a')).toBe(false)
  expect(done('db.orders.find() // )')).toBe(true)
  expect(done('db.orders.find(/* ) */')).toBe(false)
  expect(done('\\dt')).toBe(true)
  expect(mongoStatementComplete('SELECT 1', 'mysql')).toBeUndefined()
})

// 元命令翻成 mongosh 命令(照常经网关判定与审计);名字里的引号与别的字符去掉。
test('meta-commands translate to mongosh commands', () => {
  expect(translateMetaSql('\\l', 'mongodb')?.sql).toBe('show dbs')
  expect(translateMetaSql('\\dt', 'mongodb')?.sql).toBe('show collections')
  expect(translateMetaSql('\\du', 'mongodb')?.sql).toBe('db.getUsers()')
  const d = translateMetaSql('\\d orders"); db.x.drop(', 'mongodb')!
  expect(d.sql).toBe('db.getCollectionInfos({name: "ordersdb.x.drop"})')
  expect(d.emptyNotice?.id).toBe('termRelationNotFound')
  expect(d.follow?.sql).toBe('db.getCollection("ordersdb.x.drop").getIndexes()')
  expect(translateMetaSql('\\dn', 'mongodb')).toBeNull()
  expect(translateDescribe('desc orders', 'mongodb')).toBeNull()
  expect(mongoMeta('dt', '', 'postgres')).toBeUndefined()
})

const src: CompletionSource = {
  keywords: [], metas: ['\\dt', '\\d'], databases: ['aegis', 'other'], quote: '"',
  tables: async () => ['orders', 'order_items', 'users'],
  columns: async (t) => (t === 'orders' ? ['_id', 'name', 'phone'] : []),
}

test('Tab completes collections, methods and fields', async () => {
  const c = async (s: string) => (await mongoComplete(s, src))
  expect((await c('db.us'))?.text).toBe('users')
  expect((await c('db.ord'))?.text).toBe('order')
  expect((await c('db.getColl'))?.text).toBe('getCollection')
  expect((await c('db.orders.fin'))?.candidates).toEqual(['find', 'findOne', 'findOneAndDelete', 'findOneAndReplace', 'findOneAndUpdate'])
  expect((await c('db.getCollection("orders").count'))?.text).toBe('countDocuments')
  expect((await c('db.orders.find({}).lim'))?.text).toBe('limit')
  expect((await c('db.orders.find({na'))?.text).toBe('name')
  expect((await c('db.getCollection("orders").find({a: 1, ph'))?.text).toBe('phone')
  expect((await c('db.getCollection("use'))?.text).toBe('users')
  expect((await c('show col'))?.text).toBe('collections')
  expect((await c('use ot'))?.text).toBe('other')
  expect(await c('\\d')).toBeUndefined()
  expect(await c('db.orders.find({a: "x')).toBeNull()
})
