"""Driver-matrix program for psycopg 3.

T_MODE: psycopg3               defaults (prepare_threshold=5, text results)
        psycopg3-prepare0      prepare_threshold=0: named server-side statement on first use
        psycopg3-binary        every cursor uses binary results
        psycopg3-client_cursor ClientCursor: client-side binding
Op 17 uses a named server-side cursor (DECLARE + FETCH FORWARD 1000) in a transaction.
Op 21 (COPY TO STDOUT, default mode only) runs last: COPY switches the proxy session to
raw passthrough.
"""
import psycopg
from psycopg.types.numeric import Int4

import common
from common import ENV, Out, Result, plain, pyformat, raw_concat, stream_digest

MODE = ENV["MODE"]


class Session:
    def __init__(self):
        kw = dict(host=ENV["HOST"], port=ENV["PORT"], user=ENV["USER"], password=ENV["PASS"],
                  dbname=ENV["DB"], sslmode=ENV["SSL"], autocommit=True)
        if MODE == "psycopg3-prepare0":
            kw["prepare_threshold"] = 0
        if MODE == "psycopg3-client_cursor":
            kw["cursor_factory"] = psycopg.ClientCursor
        self.binary = MODE == "psycopg3-binary"
        self.c = psycopg.connect(**kw)

    def param(self, v):
        v = plain(v)
        if isinstance(v, list) and v and all(type(x) is int for x in v):
            return [Int4(x) for x in v]  # psycopg picks int2[] for small ints; the column is int4[]
        return v

    def cursor(self):
        return self.c.cursor(binary=True) if self.binary else self.c.cursor()

    def query(self, sql, params=None):
        with self.cursor() as cur:
            cur.execute(pyformat(sql) if params else sql, params or None)
            if cur.description is None:
                return Result([], [], cur.statusmessage)
            res = cur.pgresult
            try:
                vals = [list(r) for r in cur.fetchall()]
            except psycopg.DataError as e:
                # Python can't represent some values (year 10000 in Asia/Tokyo):
                # keep the raw wire values so the comparison still covers them.
                vals = [["undecodable(%s)" % e] + [res.get_value(r, c) for c in range(res.nfields)] for r in range(res.ntuples)]
            cols = ["%s:oid=%d:tbl=%d:att=%d:size=%d:mod=%d:fmt=%d" % (
                res.fname(i).decode(), res.ftype(i), res.ftable(i), res.ftablecol(i), res.fsize(i), res.fmod(i), res.fformat(i))
                for i in range(res.nfields)]
            raw = raw_concat(res.get_value(r, c) for r in range(res.ntuples) for c in range(res.nfields))
            return Result(cols, vals, cur.statusmessage, raw)

    def exec(self, sql, params=None):
        with self.cursor() as cur:
            cur.execute(pyformat(sql) if params else sql, params or None)
            return cur.statusmessage

    def stream(self, sql, n):
        def batches():
            with self.c.transaction():
                with self.c.cursor(name="c", binary=self.binary) as cur:
                    cur.itersize = n
                    cur.execute(sql)
                    while True:
                        rows = cur.fetchmany(n)
                        if not rows:
                            break
                        yield rows
        return stream_digest(batches())

    def errline(self, e):
        if isinstance(e, psycopg.Error) and e.sqlstate:
            d = e.diag
            return "ERR sev=%s code=%s msg=%r detail=%r hint=%r pos=%s" % (
                d.severity, e.sqlstate, d.message_primary, d.message_detail, d.message_hint, d.statement_position)
        return "ERR other: %s: %s" % (type(e).__name__, e)


def main():
    o = Out()
    try:
        s = Session()
    except Exception as e:
        o.fatal("connect", e)
    try:
        common.run(s, o)
        if MODE != "psycopg3":
            o.dump()
            return
        o.op("21 copy_to_stdout")
        with s.c.cursor() as cur:
            with cur.copy("COPY (SELECT * FROM drv.types ORDER BY id) TO STDOUT") as cp:
                data = b"".join(bytes(chunk) for chunk in cp)
            o.line("copy bytes=%d tag=%s" % (len(data), cur.statusmessage))
            for l in data.decode().splitlines():
                o.line("copy: " + l)
        o.result(s, lambda: s.query("SELECT id FROM drv.types WHERE id = $1", [3]))
    except Exception as e:
        o.fatal("run", e)
    o.dump()
    s.c.close()


if __name__ == "__main__":
    main()
