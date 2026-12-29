// Driver-matrix program for postgres.js. Runs the standard operations (see
// ../go/main.go) on one connection (max: 1) and prints a canonical transcript.
// Every query is sent the way a tagged template would be: extended protocol,
// named prepared statement unless prepare is off.
//
// Env: T_HOST T_PORT T_SSL(disable|require) T_USER T_PASS T_DB T_LABEL T_MODE
// T_MODE: postgresjs (prepare: true) | postgresjs-noprepare (prepare: false)
'use strict'
const crypto = require('crypto')
const { pathToFileURL } = require('url')

const mode = process.env.T_MODE
const label = process.env.T_LABEL || mode
if (mode !== 'postgresjs' && mode !== 'postgresjs-noprepare') { console.log('FATAL unknown T_MODE ' + mode); process.exit(1) }
const prepare = mode === 'postgresjs'

const lines = []
const op = n => lines.push('## ' + n)
const line = s => lines.push(s)
const sleep = ms => new Promise(r => setTimeout(r, ms))
const sha = rows => crypto.createHash('sha256').update(rows.map(r => r.join('|') + '\n').join('')).digest('hex')

function stable(v) {
  if (Array.isArray(v)) return '[' + v.map(stable).join(',') + ']'
  if (v && typeof v === 'object') return '{' + Object.keys(v).sort().map(k => JSON.stringify(k) + ':' + stable(v[k])).join(',') + '}'
  return JSON.stringify(v)
}

function fv(v) {
  if (v === null || v === undefined) return 'NULL'
  if (Buffer.isBuffer(v)) return 'buf:' + v.toString('hex')
  if (v instanceof Date) return 'date:' + (isNaN(v) ? 'invalid' : v.toISOString())
  if (Array.isArray(v)) return 'arr:[' + v.map(fv).join(',') + ']'
  switch (typeof v) {
    case 'string': return 'str:' + JSON.stringify(v)
    case 'number': return 'num:' + String(v)
    case 'bigint': return 'bigint:' + String(v)
    case 'boolean': return 'bool:' + v
    case 'object': return (v.constructor ? v.constructor.name : 'obj') + ':' + stable(v)
    default: return typeof v + ':' + String(v)
  }
}

const errLine = e => e.code && /^[0-9A-Z]{5}$/.test(e.code)
  ? `ERR code=${e.code} sev=${e.severity} msg=${JSON.stringify(e.message)} detail=${JSON.stringify(e.detail)} hint=${JSON.stringify(e.hint)} pos=${e.position} routine=${e.routine}`
  : `ERR other: ${e.code || ''} ${e.message}`

async function query(s, text, args = []) {
  const r = await s.unsafe(text, args, { prepare, simple: false }).values()
  return {
    cols: (r.columns || []).map(c => `${c.name}:type=${c.type}:tbl=${c.table}:att=${c.number}`),
    rows: Array.from(r, row => row.map(fv)),
    tag: `${r.command} ${r.count}`,
  }
}

async function result(p) {
  try {
    const r = await p
    line('cols: ' + r.cols.join(' | '))
    for (const row of r.rows) line('row: ' + row.join(' | '))
    line(`rows=${r.rows.length} tag=${JSON.stringify(r.tag)}`)
  } catch (e) { line(errLine(e)) }
}

async function digest(p) {
  try {
    const r = await p
    line('cols: ' + r.cols.join(' | '))
    if (r.rows.length) { line('first: ' + r.rows[0].join(' | ')); line('last: ' + r.rows[r.rows.length - 1].join(' | ')) }
    line(`rows=${r.rows.length} tag=${JSON.stringify(r.tag)} sha=${sha(r.rows)}`)
  } catch (e) { line(errLine(e)) }
}

async function scalar(p) {
  const r = await p
  if (r.rows.length !== 1) throw new Error('expected one row, got ' + r.rows.length)
  const row = r.rows[0]
  return row[row.length - 1]
}
const toInt = s => BigInt(JSON.parse(s.slice(s.indexOf(':') + 1)))

async function run(sql) {
  const allTypes = 'SELECT * FROM drv.types'
  const q = (text, args) => query(sql, text, args)

  op('01 select_all_types_no_params')
  await result(q(allTypes + ' ORDER BY id'))

  op('02 param_by_id')
  for (let id = 1; id <= 6; id++) await result(q(allTypes + ' WHERE id = $1', [id]))

  op('03 param_each_type')
  const cases = [
    ['SELECT id, c_int2 FROM drv.types WHERE c_int2 = $1', [-32768]],
    ['SELECT id, c_int4 FROM drv.types WHERE c_int4 = $1', [42]],
    ['SELECT id, c_int8 FROM drv.types WHERE c_int8 = $1', ['9223372036854775807']],
    ['SELECT id, c_numeric FROM drv.types WHERE c_numeric = $1', ['1234.5']],
    ['SELECT id, c_float4 FROM drv.types WHERE c_float4 = $1', [-0.25]],
    ['SELECT id, c_float8 FROM drv.types WHERE c_float8 = $1', [3.141592653589793]],
    ['SELECT id, c_text FROM drv.types WHERE c_text = $1', ['🚀 emoji 🎉 漢字テスト 한국어 العربية é']],
    ['SELECT id, c_varchar FROM drv.types WHERE c_varchar = $1', ["quote's"]],
    ['SELECT id, c_char FROM drv.types WHERE c_char = $1', ['ab']],
    ['SELECT id, c_bool FROM drv.types WHERE c_bool = $1 ORDER BY id', [false]],
    ['SELECT id, c_date FROM drv.types WHERE c_date = $1', ['2024-02-29']],
    ['SELECT id, c_ts FROM drv.types WHERE c_ts = $1', ['2000-02-29 23:59:59.999999']],
    ['SELECT id, c_tstz FROM drv.types WHERE c_tstz = $1', [new Date('2024-02-29T20:00:00Z')]],
    ['SELECT id, c_interval FROM drv.types WHERE c_interval = $1::interval', ['1 day 02:03:04']],
    ['SELECT id, c_uuid FROM drv.types WHERE c_uuid = $1::uuid', ['a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11']],
    ["SELECT id, c_json FROM drv.types WHERE c_json->>'k' = $1", ['v']],
    ['SELECT id, c_jsonb FROM drv.types WHERE c_jsonb @> $1::jsonb ORDER BY id', ['{"a": 2}']],
    ['SELECT id, c_bytea FROM drv.types WHERE c_bytea = $1', [Buffer.from([0xde, 0xad, 0xbe, 0xef])]],
    ['SELECT id, c_int_arr FROM drv.types WHERE c_int_arr = $1', [[1, 2, 3]]],
    ['SELECT id, c_text_arr FROM drv.types WHERE c_text_arr = $1', [['with space', 'with,comma', 'with"quote']]],
    ['SELECT id, c_inet FROM drv.types WHERE c_inet = $1::inet', ['2001:db8::1/64']],
    ['SELECT id, c_text FROM drv.types WHERE c_text IS NOT DISTINCT FROM $1', [null]],
    ['SELECT id FROM drv.types WHERE id BETWEEN $1 AND $2 AND c_text <> $3 ORDER BY id', [2, 5, 'x']],
  ]
  for (const [t, a] of cases) await result(q(t, a))

  op('04 same_statement_x8')
  for (let i = 0; i < 8; i++) await result(q('SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = $1', [4]))

  op('05 explicit_transaction')
  await sql.begin(async tx => {
    await result(query(tx, allTypes + ' WHERE id = $1', [1]))
    await result(query(tx, 'SELECT count(*) FROM drv.big'))
  })
  line('commit ok')

  op('06 read_your_writes')
  const rq = 'SELECT v FROM drv.rw WHERE k = $1'
  const r0a = await scalar(q(rq, [label]))
  const r0b = await scalar(q(rq, [label]))
  const u = await scalar(q('UPDATE drv.rw SET v = v + 1 WHERE k = $1 RETURNING v', [label]))
  const r1 = await scalar(q(rq, [label]))
  line(`r0a==r0b ${r0a === r0b}; update-r0a=${toInt(u) - toInt(r0a)}; r1==update ${r1 === u}`)

  op('07 read_your_writes_txn')
  await sql.begin(tx => query(tx, 'UPDATE drv.rw SET v = v + 10 WHERE k = $1', [label]))
  const r2 = await scalar(q(rq, [label]))
  line(`after txn: r2-r1=${toInt(r2) - toInt(r1)}`)

  op('08 now_bypass')
  const n1 = await scalar(q('SELECT id, now() FROM drv.types WHERE id = 1'))
  await sleep(20)
  const n2 = await scalar(q('SELECT id, now() FROM drv.types WHERE id = 1'))
  line(`distinct=${n1 !== n2}`)

  op('09 now_param_bypass')
  try { // postgres.js v3 serializes a timestamptz parameter through Date, so 'now' throws there
    const p1 = await scalar(q('SELECT id, $1::timestamptz FROM drv.types WHERE id = 1', ['now']))
    await sleep(20)
    const p2 = await scalar(q('SELECT id, $1::timestamptz FROM drv.types WHERE id = 1', ['now']))
    line(`distinct=${p1 !== p2}`)
  } catch (e) { line(errLine(e)) }

  op('10 empty_result')
  await result(q(allTypes + ' WHERE id = $1', [-1]))
  await result(q('SELECT id, c_text FROM drv.types WHERE id < 0'))

  op('11 multi_row_10k')
  await digest(q('SELECT * FROM drv.big ORDER BY id'))

  op('12 over_cache_limit')
  await digest(q('SELECT id, repeat(label, 12) AS l FROM drv.big ORDER BY id'))

  op('13 error_missing_table')
  await result(q('SELECT * FROM drv.no_such_table'))

  op('14 error_runtime_div_zero')
  await result(q('SELECT id / 0 FROM drv.types WHERE id = 1'))

  op('15 usable_after_error')
  await result(q('SELECT id FROM drv.types WHERE id = $1', [1]))

  op('16 error_in_transaction')
  try {
    await sql.begin(async tx => {
      await result(query(tx, 'SELECT * FROM drv.no_such_table'))
      await result(query(tx, 'SELECT 1'))
      throw new Error('roll back')
    })
  } catch (e) { line('rollback: ' + e.message) }
  await result(q('SELECT id FROM drv.types WHERE id = $1', [2]))

  op('17 cursor_stream')
  try {
    const rows = []
    let batches = 0
    await sql.unsafe('SELECT id, n, label FROM drv.big ORDER BY id', [], { prepare, simple: false }).values().cursor(1000, batch => {
      batches++
      for (const r of batch) rows.push(r.map(fv))
    })
    line(`rows=${rows.length} batches=${batches} sha=${sha(rows)}`)
  } catch (e) { line(errLine(e)) }

  op('18 aggregates')
  await result(q(`SELECT c_bool, count(*), sum(c_int8), sum(c_numeric), avg(c_float8), max(c_tstz),
		string_agg(c_text, ',' ORDER BY id), array_agg(id ORDER BY id) FROM drv.types GROUP BY c_bool ORDER BY c_bool`))

  op('19 json_ops')
  await result(q(`SELECT id, c_jsonb -> 'a', c_json ->> 'k', c_jsonb @> '{"a": 1}', jsonb_typeof(c_jsonb) FROM drv.types ORDER BY id`))

  op('20 session_settings')
  await sql.unsafe("SET TimeZone = 'Asia/Tokyo'")
  await result(q('SELECT id, c_tstz, c_tstz::text FROM drv.types ORDER BY id'))
  await sql.unsafe("SET bytea_output = 'escape'")
  await result(q('SELECT id, c_bytea, c_bytea::text FROM drv.types ORDER BY id'))
  await sql.unsafe('RESET bytea_output')
  await sql.unsafe('RESET TimeZone')
  await result(q('SELECT id, c_tstz, c_tstz::text, c_bytea::text FROM drv.types ORDER BY id'))
}

async function main() {
  // postgres.js v4 is ESM-only; NODE_PATH still resolves it for require.resolve.
  const postgres = (await import(pathToFileURL(require.resolve('postgres')).href)).default
  const sql = postgres({
    host: process.env.T_HOST, port: Number(process.env.T_PORT), user: process.env.T_USER,
    password: process.env.T_PASS, database: process.env.T_DB,
    ssl: process.env.T_SSL === 'disable' ? false : { rejectUnauthorized: false },
    max: 1, prepare, onnotice: n => line('notice: ' + n.message),
  })
  try {
    await run(sql)
    await sql.end()
    process.stdout.write(lines.join('\n') + '\n')
  } catch (e) {
    process.stdout.write(lines.join('\n') + '\n')
    console.log('FATAL ' + (e.stack || e))
    process.exit(1)
  }
}
main()
