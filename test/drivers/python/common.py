"""Shared transcript code for the Python driver programs (see go/main.go for the
reference). A driver supplies a session with query/exec/errline/stream; run()
executes the standard operations and prints a deterministic transcript."""
import datetime
import decimal
import hashlib
import json
import os
import re
import sys
import time
import traceback
import uuid

ENV = {k: os.environ.get("T_" + k, "") for k in ("HOST", "PORT", "SSL", "USER", "PASS", "DB", "LABEL", "MODE")}
LABEL = ENV["LABEL"] or ENV["MODE"]
UTC = datetime.timezone.utc


class Result:
    def __init__(self, cols, vals, tag, raw=None):
        self.cols, self.vals, self.tag, self.raw = cols, vals, tag, raw
        self.rows = [[fv(v) for v in r] for r in vals]


def fv(v):
    if v is None:
        return "NULL"
    if isinstance(v, (bytes, bytearray, memoryview)):
        return "bytes:" + bytes(v).hex()
    if isinstance(v, str):
        return "str:" + json.dumps(v, ensure_ascii=False)
    if isinstance(v, bool):
        return "bool:" + str(v)
    if isinstance(v, float):
        return "float:" + repr(v)
    if isinstance(v, (list, tuple)):
        return "%s:[%s]" % (type(v).__name__, ", ".join(fv(x) for x in v))
    if isinstance(v, dict):
        return "dict:" + json.dumps(v, sort_keys=True, ensure_ascii=False, default=repr)
    if isinstance(v, (datetime.datetime, datetime.time)):
        return "%s:%s@%r" % (type(v).__name__, v.isoformat(), v.tzinfo)
    return "%s:%r" % (type(v).__name__, v)


class Out:
    def __init__(self):
        self.lines = []

    def op(self, name):
        self.lines.append("## " + name)

    def line(self, s):
        self.lines.append(s)

    def dump(self):
        sys.stdout.write("".join(l + "\n" for l in self.lines))
        sys.stdout.flush()

    def fatal(self, where, e):
        self.dump()
        print("FATAL %s: %s" % (where, "".join(traceback.format_exception_only(type(e), e)).strip()))
        sys.exit(1)

    def result(self, sess, fn):
        try:
            r = fn()
        except Exception as e:
            self.line(sess.errline(e))
            return
        self.line("cols: " + " | ".join(r.cols))
        for row in r.rows:
            self.line("row: " + " | ".join(row))
        self.line("rows=%d tag=%s" % (len(r.rows), json.dumps(r.tag)))
        if r.raw is not None:
            self.line("raw_sha=" + hashlib.sha256(r.raw).hexdigest())

    def digest(self, sess, fn):
        try:
            r = fn()
        except Exception as e:
            self.line(sess.errline(e))
            return
        h = hashlib.sha256()
        for row in r.rows:
            h.update(("|".join(row) + "\n").encode())
        self.line("cols: " + " | ".join(r.cols))
        if r.rows:
            self.line("first: " + " | ".join(r.rows[0]))
            self.line("last: " + " | ".join(r.rows[-1]))
        self.line("rows=%d tag=%s sha=%s" % (len(r.rows), json.dumps(r.tag), h.hexdigest()))
        if r.raw is not None:
            self.line("raw_sha=" + hashlib.sha256(r.raw).hexdigest())


def raw_concat(values):
    """Length-prefixed concatenation of raw wire values (None = NULL)."""
    out = bytearray()
    for v in values:
        if v is None:
            out += b"\xff\xff\xff\xff"
        else:
            out += len(v).to_bytes(4, "big") + bytes(v)
    return bytes(out)


def pyformat(sql):
    """$1, $2 ... -> %s for psycopg (parameters are always used in order)."""
    return re.sub(r"\$\d+", "%s", sql)


ALL = "SELECT * FROM drv.types"

# (sql, params) for op 03. Values match go/main.go; drivers may convert them
# with sess.param() (asyncpg needs native types where Go passed strings).
PARAM_CASES = [
    ("SELECT id, c_int2 FROM drv.types WHERE c_int2 = $1", [-32768]),
    ("SELECT id, c_int4 FROM drv.types WHERE c_int4 = $1", [42]),
    ("SELECT id, c_int8 FROM drv.types WHERE c_int8 = $1", [9223372036854775807]),
    ("SELECT id, c_numeric FROM drv.types WHERE c_numeric = $1", ["numeric:1234.5"]),
    ("SELECT id, c_float4 FROM drv.types WHERE c_float4 = $1", [-0.25]),
    ("SELECT id, c_float8 FROM drv.types WHERE c_float8 = $1", [3.141592653589793]),
    ("SELECT id, c_text FROM drv.types WHERE c_text = $1", ["🚀 emoji 🎉 漢字テスト 한국어 العربية é"]),
    ("SELECT id, c_varchar FROM drv.types WHERE c_varchar = $1", ["quote's"]),
    ("SELECT id, c_char FROM drv.types WHERE c_char = $1", ["ab"]),
    ("SELECT id, c_bool FROM drv.types WHERE c_bool = $1 ORDER BY id", [False]),
    ("SELECT id, c_date FROM drv.types WHERE c_date = $1", [datetime.date(2024, 2, 29)]),
    ("SELECT id, c_ts FROM drv.types WHERE c_ts = $1", [datetime.datetime(2000, 2, 29, 23, 59, 59, 999999)]),
    ("SELECT id, c_tstz FROM drv.types WHERE c_tstz = $1", [datetime.datetime(2024, 2, 29, 20, 0, 0, tzinfo=UTC)]),
    ("SELECT id, c_interval FROM drv.types WHERE c_interval = $1::interval", ["interval:1 day 02:03:04"]),
    ("SELECT id, c_uuid FROM drv.types WHERE c_uuid = $1::uuid", ["uuid:a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11"]),
    ("SELECT id, c_json FROM drv.types WHERE c_json->>'k' = $1", ["v"]),
    ("SELECT id, c_jsonb FROM drv.types WHERE c_jsonb @> $1::jsonb ORDER BY id", ['{"a": 2}']),
    ("SELECT id, c_bytea FROM drv.types WHERE c_bytea = $1", [b"\xde\xad\xbe\xef"]),
    ("SELECT id, c_int_arr FROM drv.types WHERE c_int_arr = $1", ["int4[]:1,2,3"]),
    ("SELECT id, c_text_arr FROM drv.types WHERE c_text_arr = $1", [["with space", "with,comma", 'with"quote']]),
    ("SELECT id, c_inet FROM drv.types WHERE c_inet = $1::inet", ["inet:2001:db8::1/64"]),
    ("SELECT id, c_text FROM drv.types WHERE c_text IS NOT DISTINCT FROM $1", [None]),
    ("SELECT id FROM drv.types WHERE id BETWEEN $1 AND $2 AND c_text <> $3 ORDER BY id", [2, 5, "x"]),
]


def scalar(r):
    if len(r.vals) != 1:
        raise RuntimeError("expected one row, got %d" % len(r.vals))
    return r.vals[0][-1]


def try_scalar(sess, sql, params=()):
    try:
        return scalar(sess.query(sql, params)), None
    except Exception as e:
        return None, sess.errline(e)


def b(x):
    return "true" if x else "false"


def run(sess, o):
    q = sess.query
    p = sess.param

    o.op("01 select_all_types_no_params")
    o.result(sess, lambda: q(ALL + " ORDER BY id"))

    o.op("02 param_by_id")
    for i in range(1, 7):
        o.result(sess, lambda: q(ALL + " WHERE id = $1", [i]))

    o.op("03 param_each_type")
    for sql, params in PARAM_CASES:
        o.result(sess, lambda: q(sql, [p(v) for v in params]))

    o.op("04 same_statement_x8")
    for _ in range(8):
        o.result(sess, lambda: q("SELECT id, c_text, c_numeric, c_tstz, c_jsonb FROM drv.types WHERE id = $1", [4]))

    o.op("05 explicit_transaction")
    try:
        sess.exec("BEGIN")
    except Exception as e:
        o.fatal("begin", e)
    o.result(sess, lambda: q(ALL + " WHERE id = $1", [1]))
    o.result(sess, lambda: q("SELECT count(*) FROM drv.big"))
    try:
        o.line("commit: ok %s" % sess.exec("COMMIT"))
    except Exception as e:
        o.line("commit: " + sess.errline(e))

    o.op("06 read_your_writes")
    rq = "SELECT v FROM drv.rw WHERE k = $1"
    try:
        r0a = scalar(q(rq, [LABEL]))
        r0b = scalar(q(rq, [LABEL]))
        u = scalar(q("UPDATE drv.rw SET v = v + 1 WHERE k = $1 RETURNING v", [LABEL]))
        r1 = scalar(q(rq, [LABEL]))
    except Exception as e:
        o.fatal("ryw", e)
    o.line("r0a==r0b %s; update-r0a=%d; r1==update %s" % (b(r0a == r0b), u - r0a, b(r1 == u)))

    o.op("07 read_your_writes_txn")
    sess.exec("BEGIN")
    sess.exec("UPDATE drv.rw SET v = v + 10 WHERE k = $1", [LABEL])
    sess.exec("COMMIT")
    r2, err = try_scalar(sess, rq, [LABEL])
    o.line("after txn: r2-r1=%s" % (r2 - r1 if err is None else err))

    o.op("08 now_bypass")
    n1, e1 = try_scalar(sess, "SELECT id, now() FROM drv.types WHERE id = 1")
    time.sleep(0.02)
    n2, e2 = try_scalar(sess, "SELECT id, now() FROM drv.types WHERE id = 1")
    o.line(e1 or e2 or "distinct=%s" % b(n1 != n2))

    o.op("09 now_param_bypass")
    sql9 = getattr(sess, "now_param_sql", "SELECT id, $1::timestamptz FROM drv.types WHERE id = 1")
    if sql9 != "SELECT id, $1::timestamptz FROM drv.types WHERE id = 1":
        o.line("sql: " + sql9)
    p1, e1 = try_scalar(sess, sql9, ["now"])
    time.sleep(0.02)
    p2, e2 = try_scalar(sess, sql9, ["now"])
    o.line(e1 or e2 or "distinct=%s" % b(p1 != p2))

    o.op("10 empty_result")
    o.result(sess, lambda: q(ALL + " WHERE id = $1", [-1]))
    o.result(sess, lambda: q("SELECT id, c_text FROM drv.types WHERE id < 0"))

    o.op("11 multi_row_10k")
    o.digest(sess, lambda: q("SELECT * FROM drv.big ORDER BY id"))

    o.op("12 over_cache_limit")
    o.digest(sess, lambda: q("SELECT id, repeat(label, 12) AS l FROM drv.big ORDER BY id"))

    o.op("13 error_missing_table")
    o.result(sess, lambda: q("SELECT * FROM drv.no_such_table"))

    o.op("14 error_runtime_div_zero")
    o.result(sess, lambda: q("SELECT id / 0 FROM drv.types WHERE id = 1"))

    o.op("15 usable_after_error")
    o.result(sess, lambda: q("SELECT id FROM drv.types WHERE id = $1", [1]))

    o.op("16 error_in_transaction")
    sess.exec("BEGIN")
    o.result(sess, lambda: q("SELECT * FROM drv.no_such_table"))
    o.result(sess, lambda: q("SELECT 1"))
    try:
        sess.exec("ROLLBACK")
        o.line("rollback ok")
    except Exception as e:
        o.line("rollback " + sess.errline(e))
    o.result(sess, lambda: q("SELECT id FROM drv.types WHERE id = $1", [2]))

    o.op("17 cursor_stream")
    try:
        o.line(sess.stream("SELECT id, n, label FROM drv.big ORDER BY id", 1000))
    except Exception as e:
        o.line(sess.errline(e))

    o.op("18 aggregates")
    o.result(sess, lambda: q("""SELECT c_bool, count(*), sum(c_int8), sum(c_numeric), avg(c_float8), max(c_tstz),
		string_agg(c_text, ',' ORDER BY id), array_agg(id ORDER BY id) FROM drv.types GROUP BY c_bool ORDER BY c_bool"""))

    o.op("19 json_ops")
    o.result(sess, lambda: q("""SELECT id, c_jsonb -> 'a', c_json ->> 'k', c_jsonb @> '{"a": 1}', jsonb_typeof(c_jsonb) FROM drv.types ORDER BY id"""))

    o.op("20 session_settings")
    sess.exec("SET TimeZone = 'Asia/Tokyo'")
    o.result(sess, lambda: q("SELECT id, c_tstz, c_tstz::text FROM drv.types ORDER BY id"))
    sess.exec("SET bytea_output = 'escape'")
    o.result(sess, lambda: q("SELECT id, c_bytea, c_bytea::text FROM drv.types ORDER BY id"))
    sess.exec("RESET bytea_output")
    sess.exec("RESET TimeZone")
    o.result(sess, lambda: q("SELECT id, c_tstz, c_tstz::text, c_bytea::text FROM drv.types ORDER BY id"))


def stream_digest(batches_iter):
    h = hashlib.sha256()
    total = batches = 0
    for rows in batches_iter:
        batches += 1
        total += len(rows)
        for r in rows:
            h.update(("|".join(fv(v) for v in r) + "\n").encode())
    return "rows=%d batches=%d sha=%s" % (total, batches, h.hexdigest())


def plain(v):
    """Turn a PARAM_CASES value with a type prefix into the Go-equivalent plain string."""
    if isinstance(v, str) and re.match(r"^(numeric|interval|uuid|inet|int4\[\]):", v):
        kind, s = v.split(":", 1)
        if kind == "int4[]":
            return [int(x) for x in s.split(",")]
        return s
    return v


def native(v):
    """Typed Python values for drivers that binary-encode parameters."""
    if isinstance(v, str) and re.match(r"^(numeric|interval|uuid|inet|int4\[\]):", v):
        kind, s = v.split(":", 1)
        if kind == "numeric":
            return decimal.Decimal(s)
        if kind == "interval":
            return datetime.timedelta(days=1, hours=2, minutes=3, seconds=4)
        if kind == "uuid":
            return uuid.UUID(s)
        if kind == "inet":
            import ipaddress
            return ipaddress.ip_interface(s)
        return [int(x) for x in s.split(",")]
    return v
