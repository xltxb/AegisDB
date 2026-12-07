import { test, expect } from '@playwright/test'

import { redisStatementComplete, redisMeta, redisComplete, redisArg } from '../../src/lib/redisShell'
import { translateMetaSql, translateDescribe } from '../../src/lib/metaCommand'
import type { CompletionSource } from '../../src/lib/sqlComplete'

// 与 redis-cli 一样:回车就执行;引号没合上时接着输。
test('a Redis command completes at the end of the line unless a quote is open', () => {
  const done = (s: string) => redisStatementComplete(s, 'redis')
  expect(done('GET k')).toBe(true)
  expect(done('SET k "a b"')).toBe(true)
  expect(done('SET k "a b')).toBe(false)
  expect(done('SET k "a \\" b"')).toBe(true)
  expect(done("SET k 'it\\'s'")).toBe(true)
  expect(done("SET k 'a")).toBe(false)
  expect(done('')).toBe(false)
  expect(done('\\dt')).toBe(true)
  expect(redisStatementComplete('SELECT 1', 'mysql')).toBeUndefined()
})

// 元命令翻成 Redis 命令(照常经网关判定与审计);键按 redis-cli 的引号写法。
test('meta-commands translate to Redis commands', () => {
  expect(translateMetaSql('\\l', 'redis')?.sql).toBe('INFO keyspace')
  expect(translateMetaSql('\\dt', 'redis')?.sql).toBe('SCAN 0 MATCH * COUNT 1000')
  expect(translateMetaSql('\\dt user:', 'redis')?.sql).toBe('SCAN 0 MATCH user:* COUNT 1000')
  expect(translateMetaSql('\\dt us*r', 'redis')?.sql).toBe('SCAN 0 MATCH us*r COUNT 1000')
  expect(translateMetaSql('\\d user:1', 'redis')?.sql).toBe('TYPE user:1')
  expect(translateMetaSql('\\d a "b', 'redis')?.sql).toBe('TYPE "a \\"b"')
  expect(translateMetaSql('\\du', 'redis')?.sql).toBe('ACL LIST')
  expect(translateMetaSql('\\conninfo', 'redis')?.sql).toBe('CLIENT INFO')
  expect(translateMetaSql('\\dn', 'redis')).toBeNull()
  expect(translateDescribe('desc user:1', 'redis')).toBeNull()
  expect(redisMeta('dt', '', 'postgres')).toBeUndefined()
  expect(redisArg('a b')).toBe('"a b"')
  expect(redisArg('a:b')).toBe('a:b')
})

const src: CompletionSource = {
  keywords: [], metas: ['\\dt', '\\d'], databases: ['0', '1'], quote: '"',
  tables: async () => ['user:*', 'queue', 'counter'],
  columns: async (k) => (k === 'user:1' ? ['name', 'phone'] : []),
}

test('Tab completes commands, subcommands, keys and hash fields', async () => {
  expect((await redisComplete('HGETA', src))?.text).toBe('HGETALL')
  expect((await redisComplete('hgeta', src))?.text).toBe('hgetall')
  expect((await redisComplete('CONFIG G', src))?.text).toBe('GET')
  expect((await redisComplete('GET u', src))?.text).toBe('user:')
  expect((await redisComplete('LRANGE q', src))?.text).toBe('queue')
  expect((await redisComplete('MEMORY USAGE c', src))?.text).toBe('counter')
  expect((await redisComplete('HGET user:1 p', src))?.text).toBe('phone')
  expect(await redisComplete('SCAN 0 MATCH u', src)).toBeNull()
  expect(await redisComplete('SET k "u', src)).toBeNull()
  expect(await redisComplete('\\d', src)).toBeUndefined()
})
