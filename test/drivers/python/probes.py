"""Proxy-semantics probes (psycopg 3). Unlike the per-driver programs, these
target proxy behavior that every driver shares: time-dependent literals,
COPY and LISTEN passthrough, cross-session invalidation, search_path keying,
cancel. Output is booleans and values only, so direct and proxied runs must
match exactly. Env as in go/main.go.
"""
import os
import sys
import threading
import time

import psycopg
from psycopg import errors, sql

E = {k: os.environ.get("T_" + k, "") for k in ("HOST", "PORT", "SSL", "USER", "PASS", "DB", "LABEL")}
DSN = "host=%(HOST)s port=%(PORT)s user=%(USER)s password=%(PASS)s dbname=%(DB)s sslmode=%(SSL)s" % E
LABEL = E["LABEL"] or "probes"
out = []


def op(name):
    out.append("## " + name)


def line(s):
    out.append(s)


def connect():
    return psycopg.connect(DSN, autocommit=True)


def err(e):
    d = e.diag
    return "ERR code=%s msg=%r" % (d.sqlstate, d.message_primary)


def probe(fn):
    op(fn.__name__)
    try:
        fn()
    except Exception as e:  # one broken probe must not hide the others
        line("EXC %s: %s" % (type(e).__name__, str(e).splitlines()[0] if str(e) else ""))


def p01_implicit_now_literal_simple():
    # 'now' coerced to timestamptz without an explicit cast: no TypeCast node.
    with connect() as c:
        q = "SELECT 'now' - c_tstz AS age FROM drv.types WHERE id = 1"
        a = c.execute(q).fetchone()[0]
        time.sleep(1.1)
        b = c.execute(q).fetchone()[0]
        line("advanced=%s" % (b > a))


def p02_implicit_now_literal_extended():
    with connect() as c:
        q = "SELECT c_tstz < 'now' AS past, 'now' - c_tstz AS age FROM drv.types WHERE id = %s"
        a = c.execute(q, [1]).fetchone()[1]
        time.sleep(1.1)
        b = c.execute(q, [1]).fetchone()[1]
        line("advanced=%s" % (b > a))


def p03_binary_now_param():
    # A text parameter sent in binary format; the server still evaluates 'now'.
    with connect() as c:
        q = "SELECT id, %b::text::timestamptz FROM drv.types WHERE id = 1"
        vals = []
        for _ in range(3):
            vals.append(c.execute(q, ["now"]).fetchone()[1])
            time.sleep(0.05)
        line("distinct=%s" % (len(set(vals)) == 3))


def copy_rows(c):
    with c.cursor() as cur:
        with cur.copy("COPY (SELECT id, c_text FROM drv.types ORDER BY id) TO STDOUT") as cp:
            return b"".join(bytes(x) for x in cp)


def p04_copy_after_extended_hit():
    with connect() as c:
        for _ in range(2):  # the second one is answered from cache
            c.execute("SELECT id FROM drv.types WHERE id = %s", [1]).fetchall()
        data = copy_rows(c)
        line("copy_bytes=%d lines=%d" % (len(data), data.count(b"\n")))
        line("after=%r" % c.execute("SELECT id FROM drv.types WHERE id = %s", [2]).fetchall())


def p05_copy_after_simple_hit():
    with connect() as c:
        for _ in range(2):
            c.execute("SELECT id FROM drv.types WHERE id = 1").fetchall()
        data = copy_rows(c)
        line("copy_bytes=%d lines=%d" % (len(data), data.count(b"\n")))
        line("after=%r" % c.execute("SELECT id FROM drv.types WHERE id = 2").fetchall())


def p06_cross_session_invalidation():
    # A caches a row; B updates it; once the change stream has the commit, A must see it.
    with connect() as a, connect() as b:
        q = "SELECT v FROM drv.rw WHERE k = %s"
        a.execute(q, [LABEL]).fetchone()
        v0 = a.execute(q, [LABEL]).fetchone()[0]
        v1 = b.execute("UPDATE drv.rw SET v = v + 1 WHERE k = %s RETURNING v", [LABEL]).fetchone()[0]
        time.sleep(0.5)  # local change-stream lag is single-digit ms
        seen = a.execute(q, [LABEL]).fetchone()[0]
        line("b_wrote_plus_1=%s a_sees_b=%s" % (v1 == v0 + 1, seen == v1))


def p07_multi_statement_simple():
    with connect() as c:
        cur = c.execute("SELECT id FROM drv.types WHERE id = 1; SELECT id, c_text FROM drv.types WHERE id = 4")
        sets = [cur.fetchall()]
        while cur.nextset():
            sets.append(cur.fetchall())
        line("sets=%r" % sets)


def p08_sql_prepare_execute():
    with connect() as c:
        c.execute("PREPARE p8(int) AS SELECT id, c_text FROM drv.types WHERE id = $1")
        for _ in range(2):
            line("exec=%r" % c.execute("EXECUTE p8(4)").fetchall())
        c.execute("DEALLOCATE p8")


def p09_listen_passthrough():
    with connect() as c:
        c.execute("LISTEN valkey_pg_probe")
        for _ in range(2):
            line("select=%r" % c.execute("SELECT id FROM drv.types WHERE id = %s", [6]).fetchall())
        c.execute("NOTIFY valkey_pg_probe, 'hello'")
        got = [n.payload for n in c.notifies(timeout=2, stop_after=1)]
        line("notifies=%r" % got)


def p10_cancel():
    with connect() as c:
        cancel_err = []

        def cancel():
            try:
                c.cancel_safe()  # libpq 17+ cancel API: TLS to the server, like the session
            except Exception as e:
                cancel_err.append(str(e).splitlines()[0])

        t = threading.Timer(0.3, cancel)
        t.start()
        try:
            c.execute("SELECT pg_sleep(5) FROM drv.types WHERE id = 1")
            line("not canceled")
        except errors.QueryCanceled as e:
            line(err(e))
        t.join()
        line("cancel_error=%r" % cancel_err)
        line("after=%r" % c.execute("SELECT id FROM drv.types WHERE id = %s", [1]).fetchall())


def p11_statement_timeout():
    with connect() as c:
        c.execute("SET statement_timeout = '100ms'")
        try:
            c.execute("SELECT pg_sleep(1)")
            line("no timeout")
        except errors.QueryCanceled as e:
            line(err(e))
        c.execute("RESET statement_timeout")


def p12_search_path_keying():
    # Same SQL text resolves to different tables under different search_paths.
    with connect() as c:
        c.execute("SET search_path = drv, public")
        for _ in range(2):
            line("drv=%r" % c.execute("SELECT id FROM types WHERE id = 1").fetchall())
        c.execute("RESET search_path")
        try:
            line("public=%r" % c.execute("SELECT id FROM types WHERE id = 1").fetchall())
        except errors.UndefinedTable as e:
            line(err(e))


def p13_pipeline_mode():
    with connect() as c:
        with c.pipeline():
            curs = [c.execute("SELECT id, c_int4 FROM drv.types WHERE id = %s", [i]) for i in (1, 2, 4)]
        line("pipeline=%r" % [cu.fetchall() for cu in curs])
        line("after=%r" % c.execute("SELECT id FROM drv.types WHERE id = %s", [5]).fetchall())


def main():
    for fn in (p01_implicit_now_literal_simple, p02_implicit_now_literal_extended, p03_binary_now_param,
               p04_copy_after_extended_hit, p05_copy_after_simple_hit, p06_cross_session_invalidation,
               p07_multi_statement_simple, p08_sql_prepare_execute, p09_listen_passthrough, p10_cancel,
               p11_statement_timeout, p12_search_path_keying, p13_pipeline_mode):
        probe(fn)
    sys.stdout.write("".join(l + "\n" for l in out))


main()
