-- psql (libpq 18), simple query protocol: the standard operations.
-- run.sh passes -v label=<mode>; large results are hashed through a file in $OUT.
\set VERBOSITY verbose
\pset null NULL
\pset format unaligned
\getenv outdir OUT
\set bigfile :outdir '/' :label '.big.tmp'

\echo '## 01 select_all_types_no_params'
SELECT * FROM drv.types ORDER BY id;

\echo '## 02 param_by_id (inlined: simple protocol)'
SELECT * FROM drv.types WHERE id = 1;
SELECT * FROM drv.types WHERE id = 2;
SELECT * FROM drv.types WHERE id = 3;
SELECT * FROM drv.types WHERE id = 4;
SELECT * FROM drv.types WHERE id = 5;
SELECT * FROM drv.types WHERE id = 6;

\echo '## 03 param_each_type (inlined)'
SELECT id, c_int2 FROM drv.types WHERE c_int2 = -32768;
SELECT id, c_int4 FROM drv.types WHERE c_int4 = 42;
SELECT id, c_int8 FROM drv.types WHERE c_int8 = 9223372036854775807;
SELECT id, c_numeric FROM drv.types WHERE c_numeric = 1234.5;
SELECT id, c_float4 FROM drv.types WHERE c_float4 = -0.25;
SELECT id, c_float8 FROM drv.types WHERE c_float8 = 3.141592653589793;
SELECT id, c_text FROM drv.types WHERE c_text = '🚀 emoji 🎉 漢字テスト 한국어 العربية é';
SELECT id, c_varchar FROM drv.types WHERE c_varchar = 'quote''s';
SELECT id, c_char FROM drv.types WHERE c_char = 'ab';
SELECT id, c_bool FROM drv.types WHERE c_bool = false ORDER BY id;
SELECT id, c_date FROM drv.types WHERE c_date = '2024-02-29';
SELECT id, c_ts FROM drv.types WHERE c_ts = '2000-02-29 23:59:59.999999';
SELECT id, c_tstz FROM drv.types WHERE c_tstz = '2024-02-29 20:00:00+00';
SELECT id, c_interval FROM drv.types WHERE c_interval = '1 day 02:03:04'::interval;
SELECT id, c_uuid FROM drv.types WHERE c_uuid = 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid;
SELECT id, c_json FROM drv.types WHERE c_json->>'k' = 'v';
SELECT id, c_jsonb FROM drv.types WHERE c_jsonb @> '{"a": 2}'::jsonb ORDER BY id;
SELECT id, c_bytea FROM drv.types WHERE c_bytea = '\xdeadbeef';
SELECT id, c_int_arr FROM drv.types WHERE c_int_arr = '{1,2,3}';
SELECT id, c_text_arr FROM drv.types WHERE c_text_arr = '{"with space","with,comma","with\"quote"}';
SELECT id, c_inet FROM drv.types WHERE c_inet = '2001:db8::1/64'::inet;
SELECT id, c_text FROM drv.types WHERE c_text IS NOT DISTINCT FROM NULL;
SELECT id FROM drv.types WHERE id BETWEEN 2 AND 5 AND c_text <> 'x' ORDER BY id;

\echo '## 04 same_statement_x8'
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = 4;

\echo '## 05 explicit_transaction'
BEGIN;
SELECT * FROM drv.types WHERE id = 1;
SELECT count(*) FROM drv.big;
COMMIT;

\echo '## 06 read_your_writes'
SELECT v AS r0a FROM drv.rw WHERE k = :'label' \gset
SELECT v AS r0b FROM drv.rw WHERE k = :'label' \gset
UPDATE drv.rw SET v = v + 1 WHERE k = :'label' RETURNING v AS u \gset
SELECT v AS r1 FROM drv.rw WHERE k = :'label' \gset
SELECT :r0a = :r0b AS r0a_eq_r0b, :u - :r0a AS update_minus_r0a, :r1 = :u AS r1_eq_update;

\echo '## 07 read_your_writes_txn'
BEGIN;
UPDATE drv.rw SET v = v + 10 WHERE k = :'label';
COMMIT;
SELECT v AS r2 FROM drv.rw WHERE k = :'label' \gset
SELECT :r2 - :r1 AS r2_minus_r1;

\echo '## 08 now_bypass'
SELECT now() AS n1 FROM drv.types WHERE id = 1 \gset
SELECT pg_sleep(0.02) \gset
SELECT now() AS n2 FROM drv.types WHERE id = 1 \gset
SELECT :'n1' <> :'n2' AS distinct;

\echo '## 09 now_literal_bypass'
SELECT 'now'::timestamptz AS p1 FROM drv.types WHERE id = 1 \gset
SELECT pg_sleep(0.02) \gset
SELECT 'now'::timestamptz AS p2 FROM drv.types WHERE id = 1 \gset
SELECT :'p1' <> :'p2' AS distinct;

\echo '## 10 empty_result'
SELECT * FROM drv.types WHERE id = -1;
SELECT id, c_text FROM drv.types WHERE id < 0;

\echo '## 11 multi_row_10k'
\o :bigfile
SELECT * FROM drv.big ORDER BY id;
\o
\set h `shasum -a 256 < "$OUT/$T_LABEL.big.tmp" | cut -c1-64; wc -l < "$OUT/$T_LABEL.big.tmp" | tr -d ' '`
\echo :h

\echo '## 12 over_cache_limit'
\o :bigfile
SELECT id, repeat(label, 12) AS l FROM drv.big ORDER BY id;
\o
\set h `shasum -a 256 < "$OUT/$T_LABEL.big.tmp" | cut -c1-64; wc -l < "$OUT/$T_LABEL.big.tmp" | tr -d ' '`
\echo :h

\echo '## 13 error_missing_table'
SELECT * FROM drv.no_such_table;

\echo '## 14 error_runtime_div_zero'
SELECT id / 0 FROM drv.types WHERE id = 1;

\echo '## 15 usable_after_error'
SELECT id FROM drv.types WHERE id = 1;

\echo '## 16 error_in_transaction'
BEGIN;
SELECT * FROM drv.no_such_table;
SELECT 1;
ROLLBACK;
SELECT id FROM drv.types WHERE id = 2;

\echo '## 17 cursor_stream (DECLARE/FETCH 1000)'
BEGIN;
DECLARE c NO SCROLL CURSOR FOR SELECT id, n, label FROM drv.big ORDER BY id;
\o :bigfile
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
FETCH 1000 FROM c;
\o
CLOSE c;
COMMIT;
\set h `shasum -a 256 < "$OUT/$T_LABEL.big.tmp" | cut -c1-64; wc -l < "$OUT/$T_LABEL.big.tmp" | tr -d ' '`
\echo :h

\echo '## 18 aggregates'
SELECT c_bool, count(*), sum(c_int8), sum(c_numeric), avg(c_float8), max(c_tstz),
       string_agg(c_text, ',' ORDER BY id), array_agg(id ORDER BY id)
FROM drv.types GROUP BY c_bool ORDER BY c_bool;

\echo '## 19 json_ops'
SELECT id, c_jsonb -> 'a', c_json ->> 'k', c_jsonb @> '{"a": 1}', jsonb_typeof(c_jsonb) FROM drv.types ORDER BY id;

\echo '## 20 session_settings'
SET TimeZone = 'Asia/Tokyo';
SELECT id, c_tstz, c_tstz::text FROM drv.types ORDER BY id;
SET bytea_output = 'escape';
SELECT id, c_bytea, c_bytea::text FROM drv.types ORDER BY id;
RESET bytea_output;
RESET TimeZone;
SELECT id, c_tstz, c_tstz::text, c_bytea::text FROM drv.types ORDER BY id;
