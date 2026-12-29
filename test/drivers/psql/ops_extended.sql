-- psql (libpq 18), extended query protocol via \bind, \parse and \bind_named:
-- the standard operations. BEGIN/COMMIT/SET/DECLARE stay simple queries, as psql sends them.
-- run.sh passes -v label=<mode>; large results are hashed through a file in $OUT.
\set VERBOSITY verbose
\pset null NULL
\pset format unaligned
\getenv outdir OUT
\set bigfile :outdir '/' :label '.big.tmp'

\echo '## 01 select_all_types_no_params'
SELECT * FROM drv.types ORDER BY id \bind \g

\echo '## 02 param_by_id'
SELECT * FROM drv.types WHERE id = $1 \bind 1 \g
SELECT * FROM drv.types WHERE id = $1 \bind 2 \g
SELECT * FROM drv.types WHERE id = $1 \bind 3 \g
SELECT * FROM drv.types WHERE id = $1 \bind 4 \g
SELECT * FROM drv.types WHERE id = $1 \bind 5 \g
SELECT * FROM drv.types WHERE id = $1 \bind 6 \g

\echo '## 03 param_each_type'
SELECT id, c_int2 FROM drv.types WHERE c_int2 = $1 \bind -32768 \g
SELECT id, c_int4 FROM drv.types WHERE c_int4 = $1 \bind 42 \g
SELECT id, c_int8 FROM drv.types WHERE c_int8 = $1 \bind 9223372036854775807 \g
SELECT id, c_numeric FROM drv.types WHERE c_numeric = $1 \bind 1234.5 \g
SELECT id, c_float4 FROM drv.types WHERE c_float4 = $1 \bind -0.25 \g
SELECT id, c_float8 FROM drv.types WHERE c_float8 = $1 \bind 3.141592653589793 \g
SELECT id, c_text FROM drv.types WHERE c_text = $1 \bind '🚀 emoji 🎉 漢字テスト 한국어 العربية é' \g
SELECT id, c_varchar FROM drv.types WHERE c_varchar = $1 \bind 'quote''s' \g
SELECT id, c_char FROM drv.types WHERE c_char = $1 \bind ab \g
SELECT id, c_bool FROM drv.types WHERE c_bool = $1 ORDER BY id \bind false \g
SELECT id, c_date FROM drv.types WHERE c_date = $1 \bind 2024-02-29 \g
SELECT id, c_ts FROM drv.types WHERE c_ts = $1 \bind '2000-02-29 23:59:59.999999' \g
SELECT id, c_tstz FROM drv.types WHERE c_tstz = $1 \bind '2024-02-29 20:00:00+00' \g
SELECT id, c_interval FROM drv.types WHERE c_interval = $1::interval \bind '1 day 02:03:04' \g
SELECT id, c_uuid FROM drv.types WHERE c_uuid = $1::uuid \bind a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11 \g
SELECT id, c_json FROM drv.types WHERE c_json->>'k' = $1 \bind v \g
SELECT id, c_jsonb FROM drv.types WHERE c_jsonb @> $1::jsonb ORDER BY id \bind '{"a": 2}' \g
SELECT id, c_bytea FROM drv.types WHERE c_bytea = $1 \bind '\\xdeadbeef' \g
SELECT id, c_int_arr FROM drv.types WHERE c_int_arr = $1 \bind '{1,2,3}' \g
SELECT id, c_text_arr FROM drv.types WHERE c_text_arr = $1 \bind '{"with space","with,comma","with\\"quote"}' \g
SELECT id, c_inet FROM drv.types WHERE c_inet = $1::inet \bind 2001:db8::1/64 \g
SELECT id, c_text FROM drv.types WHERE c_text IS NOT DISTINCT FROM NULL::text \bind \g
SELECT id FROM drv.types WHERE id BETWEEN $1 AND $2 AND c_text <> $3 ORDER BY id \bind 2 5 x \g

\echo '## 04 same_statement_x8 (named s04)'
SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = $1 \parse s04
\bind_named s04 4 \g
\bind_named s04 4 \g
\bind_named s04 4 \g
\bind_named s04 4 \g
\bind_named s04 4 \g
\bind_named s04 4 \g
\bind_named s04 4 \g
\bind_named s04 4 \g

\echo '## 05 explicit_transaction'
BEGIN;
SELECT * FROM drv.types WHERE id = $1 \bind 1 \g
SELECT count(*) FROM drv.big \bind \g
COMMIT;

\echo '## 06 read_your_writes'
SELECT v AS r0a FROM drv.rw WHERE k = $1 \bind :label \gset
SELECT v AS r0b FROM drv.rw WHERE k = $1 \bind :label \gset
UPDATE drv.rw SET v = v + 1 WHERE k = $1 RETURNING v AS u \bind :label \gset
SELECT v AS r1 FROM drv.rw WHERE k = $1 \bind :label \gset
SELECT :r0a = :r0b AS r0a_eq_r0b, :u - :r0a AS update_minus_r0a, :r1 = :u AS r1_eq_update \bind \g

\echo '## 07 read_your_writes_txn'
BEGIN;
UPDATE drv.rw SET v = v + 10 WHERE k = $1 \bind :label \g
COMMIT;
SELECT v AS r2 FROM drv.rw WHERE k = $1 \bind :label \gset
SELECT :r2 - :r1 AS r2_minus_r1 \bind \g

\echo '## 08 now_bypass'
SELECT now() AS n1 FROM drv.types WHERE id = 1 \bind \gset
SELECT pg_sleep(0.02) \bind \gset
SELECT now() AS n2 FROM drv.types WHERE id = 1 \bind \gset
SELECT :'n1' <> :'n2' AS distinct \bind \g

\echo '## 09 now_param_bypass'
SELECT $1::timestamptz AS p1 FROM drv.types WHERE id = 1 \bind now \gset
SELECT pg_sleep(0.02) \bind \gset
SELECT $1::timestamptz AS p2 FROM drv.types WHERE id = 1 \bind now \gset
SELECT :'p1' <> :'p2' AS distinct \bind \g

\echo '## 10 empty_result'
SELECT * FROM drv.types WHERE id = $1 \bind -1 \g
SELECT id, c_text FROM drv.types WHERE id < 0 \bind \g

\echo '## 11 multi_row_10k'
\o :bigfile
SELECT * FROM drv.big ORDER BY id \bind \g
\o
\set h `shasum -a 256 < "$OUT/$T_LABEL.big.tmp" | cut -c1-64; wc -l < "$OUT/$T_LABEL.big.tmp" | tr -d ' '`
\echo :h

\echo '## 12 over_cache_limit'
\o :bigfile
SELECT id, repeat(label, 12) AS l FROM drv.big ORDER BY id \bind \g
\o
\set h `shasum -a 256 < "$OUT/$T_LABEL.big.tmp" | cut -c1-64; wc -l < "$OUT/$T_LABEL.big.tmp" | tr -d ' '`
\echo :h

\echo '## 13 error_missing_table'
SELECT * FROM drv.no_such_table \bind \g

\echo '## 14 error_runtime_div_zero'
SELECT id / 0 FROM drv.types WHERE id = 1 \bind \g

\echo '## 15 usable_after_error'
SELECT id FROM drv.types WHERE id = 1 \bind \g

\echo '## 16 error_in_transaction'
BEGIN;
SELECT * FROM drv.no_such_table \bind \g
SELECT 1 \bind \g
ROLLBACK;
SELECT id FROM drv.types WHERE id = 2 \bind \g

\echo '## 17 cursor_stream (DECLARE/FETCH 1000)'
BEGIN;
DECLARE c NO SCROLL CURSOR FOR SELECT id, n, label FROM drv.big ORDER BY id;
\o :bigfile
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
FETCH 1000 FROM c \bind \g
\o
CLOSE c;
COMMIT;
\set h `shasum -a 256 < "$OUT/$T_LABEL.big.tmp" | cut -c1-64; wc -l < "$OUT/$T_LABEL.big.tmp" | tr -d ' '`
\echo :h

\echo '## 18 aggregates'
SELECT c_bool, count(*), sum(c_int8), sum(c_numeric), avg(c_float8), max(c_tstz),
       string_agg(c_text, ',' ORDER BY id), array_agg(id ORDER BY id)
FROM drv.types GROUP BY c_bool ORDER BY c_bool \bind \g

\echo '## 19 json_ops'
SELECT id, c_jsonb -> 'a', c_json ->> 'k', c_jsonb @> '{"a": 1}', jsonb_typeof(c_jsonb) FROM drv.types ORDER BY id \bind \g

\echo '## 20 session_settings'
SET TimeZone = 'Asia/Tokyo';
SELECT id, c_tstz, c_tstz::text FROM drv.types ORDER BY id \bind \g
SET bytea_output = 'escape';
SELECT id, c_bytea, c_bytea::text FROM drv.types ORDER BY id \bind \g
RESET bytea_output;
RESET TimeZone;
SELECT id, c_tstz, c_tstz::text, c_bytea::text FROM drv.types ORDER BY id \bind \g
