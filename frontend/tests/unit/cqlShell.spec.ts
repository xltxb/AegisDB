import { test, expect } from '@playwright/test'

import { cqlStatementComplete, cqlMeta } from '../../src/lib/cqlShell'
import { translateMetaSql } from '../../src/lib/metaCommand'
import { engineFamily, isDrivable, ENGINES, engineDefaultPort } from '../../src/lib/engines'

// 分号结束才执行(字符串、$$、注释里的不算);BATCH 要写到 APPLY BATCH;。
test('a CQL statement completes at ; and a batch at APPLY BATCH;', () => {
  const done = (s: string) => cqlStatementComplete(s, 'cassandra')
  expect(done('SELECT * FROM t')).toBe(false)
  expect(done('SELECT * FROM t;')).toBe(true)
  expect(done("SELECT * FROM t WHERE k = 'a;")).toBe(false)
  expect(done("SELECT * FROM t WHERE k = 'a;b';")).toBe(true)
  expect(done("SELECT * FROM t WHERE k = 'it''s';")).toBe(true)
  expect(done('SELECT * FROM t -- ;')).toBe(false)
  expect(done('CREATE FUNCTION f(x int) RETURNS NULL ON NULL INPUT RETURNS int LANGUAGE java AS $$ return x;')).toBe(false)
  expect(done('CREATE FUNCTION f(x int) RETURNS NULL ON NULL INPUT RETURNS int LANGUAGE java AS $$ return x; $$;')).toBe(true)
  expect(done('BEGIN BATCH\n INSERT INTO a (k) VALUES (1);')).toBe(false)
  expect(done('BEGIN BATCH\n INSERT INTO a (k) VALUES (1);\nAPPLY BATCH;')).toBe(true)
  expect(done('\\dt')).toBe(true)
  expect(cqlStatementComplete('SELECT 1', 'mysql')).toBeUndefined()
})

test('meta-commands translate to CQL', () => {
  expect(translateMetaSql('\\l', 'cassandra')?.sql).toBe('DESCRIBE KEYSPACES')
  expect(translateMetaSql('\\dt', 'cassandra')?.sql).toBe('DESCRIBE TABLES')
  expect(translateMetaSql('\\d shop.orders', 'cassandra')?.sql).toBe('DESCRIBE TABLE shop.orders')
  expect(translateMetaSql('\\d Shop.Orders', 'cassandra')?.sql).toBe('DESCRIBE TABLE "Shop"."Orders"')
  expect(translateMetaSql('\\d a; DROP', 'cassandra')?.sql).toBe('DESCRIBE TABLE "aDROP"')
  expect(translateMetaSql('\\du', 'cassandra')?.sql).toBe('LIST ROLES')
  expect(translateMetaSql('\\di', 'cassandra')).toBeNull()
  expect(cqlMeta('dt', '', 'redis')).toBeUndefined()
})

// Cassandra 接入之后可以驱动(#275)
test('Cassandra is drivable', () => {
  for (const e of ['cassandra', 'Cassandra 5', 'ScyllaDB']) {
    expect(engineFamily(e), e).toBe('cassandra')
    expect(isDrivable(e), e).toBe(true)
  }
  expect(ENGINES.some((e) => e.id === 'cassandra')).toBe(true)
  expect(engineDefaultPort('cassandra')).toBe(9042)
})
