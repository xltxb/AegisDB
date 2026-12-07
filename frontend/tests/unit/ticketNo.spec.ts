import { test, expect } from '@playwright/test'

import { parseTicket } from '../../src/lib/ticketNo'

// Cmd+K 单号直达(.scratch/layout):只认三种前缀,其余当普通搜索词。
test('认 INC / AP / REL,大小写与连字符不敏感', () => {
  expect(parseTicket('INC-12')).toEqual({ kind: 'inc', no: '12' })
  expect(parseTicket(' inc12 ')).toEqual({ kind: 'inc', no: '12' })
  expect(parseTicket('ap-000123')).toEqual({ kind: 'ap', no: 'AP-000123' })
  expect(parseTicket('AP123')).toEqual({ kind: 'ap', no: 'AP-123' })
  expect(parseTicket('rel-0008')).toEqual({ kind: 'rel', no: '8' })
})

test('不是单号的不误判', () => {
  for (const q of ['', 'incidents', 'INC-', 'REL-abc', 'apple', 'order-db', 'AP-12 x']) expect(parseTicket(q)).toBeNull()
})
