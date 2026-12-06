import { test, expect } from '@playwright/test'

import { parseConnectionImport, IMPORT_TEMPLATE } from '../../src/lib/connectionImport'

const HEADER = 'name,engine,env,host,policy,database,username,password'

test('parses a well-formed sheet into creatable rows', () => {
  const { rows, errors } = parseConnectionImport(
    [HEADER,
     'orders-primary,mysql,prod,10.20.3.12:3306,strict,orders,app_ro,s3cret',
     'analytics,postgres,dev,10.20.3.13:5432,audit-only,analytics,ro,pw',
    ].join('\n'))

  expect(errors).toEqual([])
  expect(rows).toHaveLength(2)
  expect(rows[0]).toMatchObject({
    name: 'orders-primary', engine: 'mysql', env: 'prod',
    host: '10.20.3.12:3306', database: 'orders',
    username: 'app_ro', password: 's3cret',
  })
})

// Columns are addressed BY NAME, not by position: a sheet exported from
// elsewhere will not have them in our order, and silently mapping host into env
// would create instances pointing at nonsense.
test('column order does not matter', () => {
  const { rows, errors } = parseConnectionImport(
    ['env,name,host,engine',
     'dev,probe,127.0.0.1:3306,mysql',
    ].join('\n'))
  expect(errors).toEqual([])
  expect(rows[0]).toMatchObject({ name: 'probe', env: 'dev', host: '127.0.0.1:3306', engine: 'mysql' })
})

// env decides which capability levels and dictionary rules apply. An unknown one
// is not a label — the backend refuses it, and a row that would be rejected must
// be caught here rather than after half the sheet has been created.
test('an unknown environment is rejected with its line number', () => {
  const { rows, errors } = parseConnectionImport(
    [HEADER,
     'good,mysql,prod,h:3306,strict,d,u,p',
     'bad,mysql,uat,h:3306,strict,d,u,p',
    ].join('\n'))
  expect(rows).toHaveLength(1)
  expect(errors).toHaveLength(1)
  expect(errors[0].line).toBe(3) // header is line 1
  expect(errors[0].message).toContain('uat')
})

// Environments are rows an administrator creates, so the accepted set is passed
// in from the live list. Hardcoding it meant a sheet targeting a newly created
// cluster was rejected here even though the server would have accepted it.
test('the accepted environments come from the caller', () => {
  const sheet = [HEADER, 'hk,mysql,prod-hk,h:3306,strict,d,u,p'].join('\n')

  // Not a built-in: refused when the caller offers only the built-ins…
  expect(parseConnectionImport(sheet).errors).toHaveLength(1)
  // …and accepted once the environment exists.
  const withHk = parseConnectionImport(sheet, ['prod', 'prod-hk', 'dev'])
  expect(withHk.errors).toEqual([])
  expect(withHk.rows[0]).toMatchObject({ name: 'hk', env: 'prod-hk' })

  // A built-in that is NOT in the supplied list is refused — the list is the
  // authority, not an addition to a permanent baseline.
  expect(parseConnectionImport([HEADER, 'x,mysql,staging,h:3306,strict,d,u,p'].join('\n'),
    ['prod', 'prod-hk']).errors).toHaveLength(1)
})

// A failed fetch leaves the list empty. Validating against nothing would reject
// every row of a perfectly good sheet, so an empty list means "not loaded" and
// falls back to the built-ins; the server still has the final say.
test('an empty environment list falls back to the built-ins', () => {
  const { rows, errors } = parseConnectionImport(
    [HEADER, 'x,mysql,prod,h:3306,strict,d,u,p'].join('\n'), [])
  expect(errors).toEqual([])
  expect(rows).toHaveLength(1)
})

// 网关策略从不参与判定,已去掉(issue #123)。旧表格里还带着 policy 列的照常导入,那一列忽略。
test('the policy column of older sheets is ignored', () => {
  const { rows, errors } = parseConnectionImport([HEADER, 'x,mysql,dev,h:3306,wide-open,d,u,p'].join('\n'))
  expect(errors).toEqual([])
  expect(rows).toHaveLength(1)
  expect(rows[0]).not.toHaveProperty('policy')
  expect(rows[0]).toMatchObject({ host: 'h:3306', database: 'd', username: 'u', password: 'p' })
  expect(IMPORT_TEMPLATE).not.toContain('policy')
})

test('the required columns must be present', () => {
  const { rows, errors } = parseConnectionImport(['name,engine', 'x,mysql'].join('\n'))
  expect(rows).toEqual([])
  expect(errors).toHaveLength(1)
  expect(errors[0].message).toMatch(/env|host/)
})

test('rows missing a required value are reported, not silently created', () => {
  const { rows, errors } = parseConnectionImport(
    [HEADER,
     ',mysql,dev,h:3306,strict,d,u,p',      // no name
     'x,mysql,dev,,strict,d,u,p',           // no host
    ].join('\n'))
  expect(rows).toEqual([])
  expect(errors).toHaveLength(2)
})

// Quoted fields are normal in exported sheets; a password may legitimately
// contain a comma.
test('quoted fields keep their commas', () => {
  const { rows, errors } = parseConnectionImport(
    [HEADER, 'x,mysql,dev,h:3306,strict,d,u,"pa,ss""word"'].join('\n'))
  expect(errors).toEqual([])
  expect(rows[0].password).toBe('pa,ss"word')
})

test('blank lines and a trailing newline are ignored', () => {
  const { rows, errors } = parseConnectionImport(
    [HEADER, 'a,mysql,dev,h:3306,strict,d,u,p', '', '   ', ''].join('\n'))
  expect(errors).toEqual([])
  expect(rows).toHaveLength(1)
})

test('empty input yields nothing rather than an error storm', () => {
  expect(parseConnectionImport('')).toEqual({ rows: [], errors: [] })
  expect(parseConnectionImport('   \n  ')).toEqual({ rows: [], errors: [] })
})

// The template offered in the UI must itself import cleanly — otherwise the
// first thing a user tries fails.
test('the bundled template parses without errors', () => {
  const { rows, errors } = parseConnectionImport(IMPORT_TEMPLATE)
  expect(errors).toEqual([])
  expect(rows.length).toBeGreaterThan(0)
})

// A row has to remember which line it came from: when creation fails server-side
// (a duplicate name, an unreachable host), the report has to point at the line in
// the user's sheet. Without it the failure can only name the instance, which is
// exactly the field a typo may have mangled.
test('each parsed row remembers its source line', () => {
  const { rows } = parseConnectionImport(
    [HEADER,
     'a,mysql,dev,h:3306,strict,d,u,p',
     '',
     'b,mysql,dev,h:3306,strict,d,u,p',
    ].join('\n'))
  expect(rows.map((r) => r.line)).toEqual([2, 4])
})

// A sheet saved by Excel as "CSV UTF-8" — the option someone has to pick for
// Chinese to survive at all — begins with a byte order mark, glued to the first
// column name. `name` would then read as `\ufeffname` and the importer would
// reject a file that plainly has the column.
//
// It does not, and the reason is worth pinning: splitCsvLine trims every field,
// and JS trim() counts U+FEFF as whitespace, so the mark is absorbed. That is
// incidental — a future rewrite that splits without trimming, or trims with an
// explicit character class, would break this with no other symptom. Hence the
// test, which guards the behaviour rather than the mechanism. The downloaded
// template now carries the mark deliberately (ConnectionsView), so this is the
// normal round trip and not an edge case.
test('a sheet saved by Excel as UTF-8 CSV still imports', () => {
  const BOM = '\ufeff'
  const csv = [
    'name,engine,env,host',
    '订单主库,mysql,prod,10.20.3.12:3306',
  ].join('\n')

  const withMark = parseConnectionImport(BOM + csv)
  expect(withMark.errors).toEqual([])
  expect(withMark.rows).toHaveLength(1)
  expect(withMark.rows[0].name).toBe('订单主库')

  // …and identically without one, so a sheet from any other tool reads the same.
  expect(parseConnectionImport(csv).rows).toEqual(withMark.rows)
})

// 引擎参数用参数键做列名,凭据用 secret 列(ADR 0026)。四种形状都能导入。
test('engine parameters and the secret import from their own columns', () => {
  const bq = '"{""type"":""service_account"",""project_id"":""acme""}"'
  const { rows, errors } = parseConnectionImport(
    ['name,engine,env,host,database,username,password,account,warehouse,role,project,region,accesskeyid,httpPath,secret',
     'sf,snowflake,dev,,ANALYTICS,GW_RO,pw,acme-xy123,COMPUTE_WH,READER,,,,,',
     `bq,bigquery,dev,,events,,,,,,acme,,,,${bq}`,
     'ddb,dynamodb,dev,,,,,,,,,ap-southeast-1,AKIAEXAMPLE,,wJalrEXAMPLE',
     'dbx,databricks,dev,dbc-1.cloud.databricks.com,main,,,,,,,,,/sql/1.0/warehouses/abc,dapi123',
    ].join('\n'))
  expect(errors).toEqual([])
  expect(rows.map((r) => [r.name, r.options, r.secret])).toEqual([
    ['sf', { account: 'acme-xy123', warehouse: 'COMPUTE_WH', role: 'READER' }, ''],
    ['bq', { project: 'acme' }, '{"type":"service_account","project_id":"acme"}'],
    ['ddb', { region: 'ap-southeast-1', accessKeyId: 'AKIAEXAMPLE' }, 'wJalrEXAMPLE'],
    ['dbx', { httpPath: '/sql/1.0/warehouses/abc' }, 'dapi123'],
  ])
})

test('a row missing what its engine requires is reported with the missing columns', () => {
  const { rows, errors } = parseConnectionImport(
    ['name,engine,env,host,project,secret',
     'bq,bigquery,dev,,,',
     'm,mysql,dev,,,',
    ].join('\n'))
  expect(rows).toEqual([])
  expect(errors.map((e) => e.line)).toEqual([2, 3])
  expect(errors[0].message).toMatch(/project/)
  expect(errors[0].message).toMatch(/secret/)
  expect(errors[1].message).toMatch(/host/)
})

// 填了这个引擎用不到的列:不能悄悄丢掉,导进去的就不是表里写的那台。
test('a value in a column the engine does not use is reported', () => {
  const { rows, errors } = parseConnectionImport(
    ['name,engine,env,host,region,project,secret',
     'm,mysql,dev,h:3306,ap-southeast-1,,',
     'b,bigquery,dev,10.0.0.1,,acme,{}',
    ].join('\n'))
  expect(rows).toEqual([])
  expect(errors).toHaveLength(2)
  expect(errors[0].message).toMatch(/region/)
  expect(errors[1].message).toMatch(/host/)
})
