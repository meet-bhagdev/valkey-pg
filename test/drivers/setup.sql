-- Driver-matrix fixture. Run directly against Postgres (not the proxy), before
-- the proxy starts, in database valkey_pg_drivers only.
\set ON_ERROR_STOP on
DROP SCHEMA IF EXISTS drv CASCADE;
CREATE SCHEMA drv;

CREATE TABLE drv.types (
  id          int4 PRIMARY KEY,
  c_int2      int2,
  c_int4      int4,
  c_int8      int8,
  c_numeric   numeric(24,6),
  c_float4    float4,
  c_float8    float8,
  c_text      text,
  c_varchar   varchar(64),
  c_char      char(8),
  c_bool      bool,
  c_date      date,
  c_ts        timestamp,
  c_tstz      timestamptz,
  c_interval  interval,
  c_uuid      uuid,
  c_json      json,
  c_jsonb     jsonb,
  c_bytea     bytea,
  c_int_arr   int4[],
  c_text_arr  text[],
  c_inet      inet
);

INSERT INTO drv.types VALUES
 (1, 1, 42, 4200000000, 1234.5, 1.5, 3.141592653589793, 'hello', 'world', 'ab', true,
  '2026-12-23', '2026-12-23 10:11:12.123456', '2026-12-23 10:11:12.123456+00', '1 day 02:03:04',
  'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11', '{"k": "v", "n": 1}', '{"a": 1, "b": [1, 2, 3]}',
  '\xdeadbeef', '{1,2,3}', '{a,b,c}', '10.0.0.1'),
 (2, -32768, -2147483648, 9223372036854775807, -99999999999999.999999, -0.25, 1e-300, 'extremes', 'x', 'abcdefgh', false,
  '1999-01-08', '2000-02-29 23:59:59.999999', '1970-01-01 00:00:00+00', '-1 year -2 mons +3 days -04:05:06.789',
  '00000000-0000-0000-0000-000000000000', '[1, "two", null, 3.5]', '{"a": 2, "nested": {"x": [true, false, null]}}',
  '\x00ff00ff7f80', '{-1,0,2147483647}', '{"with space","with,comma","with\"quote"}', '2001:db8::1/64'),
 (3, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL,
  NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL),
 (4, 7, 7, 7, 0.000001, 'NaN', 'Infinity', '🚀 emoji 🎉 漢字テスト 한국어 العربية é', 'Ünïcödé ✓', 'ñ', true,
  '2024-02-29', '2024-02-29 12:00:00', '2024-02-29 12:00:00-08', '00:00:00.000001',
  'f47ac10b-58cc-4372-a567-0e02b2c3d479', '{"emoji": "🚀", "cjk": "漢字"}', '{"a": 1, "emoji": "🎉", "cjk": "テスト"}',
  convert_to('漢字🚀', 'UTF8'), '{NULL,5}', '{NULL,"🚀","漢字"}', '192.168.1.0/24'),
 (5, 0, 0, 0, 0, 0, '-Infinity', '', '', '', false,
  '0001-01-01', '0001-01-01 00:00:00', '9999-12-31 23:59:59+00', '0',
  'ffffffff-ffff-ffff-ffff-ffffffffffff', '{}', '[]',
  '\x', '{}', '{}', '::1'),
 (6, 32767, 2147483647, -9223372036854775808, 99999999999999.999999, 3.4028235e38, -1.7976931348623157e308, E'line1\nline2\ttab \\ backslash', 'quote''s', 'z', true,
  '2038-01-19', '2038-01-19 03:14:07', '2038-01-19 03:14:07+00', '1000 years',
  '123e4567-e89b-12d3-a456-426614174000', '{"big": 12345678901234567890}', '{"f": 1.25e10, "s": "x\"y"}',
  '\x5c00', '{{1,2},{3,4}}', '{"\\\\","NULL"}', '0.0.0.0/0');

CREATE TABLE drv.big (
  id    int4 PRIMARY KEY,
  n     numeric(12,2),
  label text
);
INSERT INTO drv.big SELECT g, (g * 1.25)::numeric(12,2), 'row-' || lpad(g::text, 5, '0') FROM generate_series(1, 10000) g;

-- Read-your-writes counters, one row per driver/mode label (run.sh adds them).
CREATE TABLE drv.rw (
  k text PRIMARY KEY,
  v int8 NOT NULL DEFAULT 0
);

ANALYZE drv.types, drv.big, drv.rw;
