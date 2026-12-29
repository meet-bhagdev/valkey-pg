"""Driver-matrix program for psycopg2 (client-side interpolation, simple query protocol).

T_MODE: psycopg2. Op 17 uses a named cursor (DECLARE + FETCH 1000); psycopg2
refuses named cursors in autocommit mode, so autocommit is off for that op only.
"""
import psycopg2
import psycopg2.extensions

import common
from common import ENV, Out, Result, plain, pyformat, stream_digest


class Session:
    def __init__(self):
        self.c = psycopg2.connect(host=ENV["HOST"], port=ENV["PORT"], user=ENV["USER"], password=ENV["PASS"],
                                  dbname=ENV["DB"], sslmode=ENV["SSL"])
        self.c.autocommit = True

    def param(self, v):
        v = plain(v)
        return psycopg2.Binary(v) if isinstance(v, bytes) else v

    def query(self, sql, params=None):
        with self.c.cursor() as cur:
            cur.execute(pyformat(sql) if params else sql, params or None)
            if cur.description is None:
                return Result([], [], cur.statusmessage)
            cols = ["%s:oid=%d:tbl=%s:att=%s:size=%s:prec=%s:scale=%s" % (
                d.name, d.type_code, d.table_oid, d.table_column, d.internal_size, d.precision, d.scale)
                for d in cur.description]
            return Result(cols, [list(r) for r in cur.fetchall()], cur.statusmessage)

    def exec(self, sql, params=None):
        with self.c.cursor() as cur:
            cur.execute(pyformat(sql) if params else sql, params or None)
            return cur.statusmessage

    def stream(self, sql, n):
        def batches():
            self.c.autocommit = False
            try:
                with self.c.cursor(name="c") as cur:
                    cur.itersize = n
                    cur.execute(sql)
                    while True:
                        rows = cur.fetchmany(n)
                        if not rows:
                            break
                        yield rows
                self.c.commit()
            finally:
                self.c.autocommit = True
        return stream_digest(batches())

    def errline(self, e):
        if isinstance(e, psycopg2.Error) and e.pgcode:
            d = e.diag
            return "ERR sev=%s code=%s msg=%r detail=%r hint=%r pos=%s" % (
                d.severity, e.pgcode, d.message_primary, d.message_detail, d.message_hint, d.statement_position)
        return "ERR other: %s: %s" % (type(e).__name__, e)


def main():
    o = Out()
    try:
        s = Session()
    except Exception as e:
        o.fatal("connect", e)
    try:
        common.run(s, o)
    except Exception as e:
        o.fatal("run", e)
    o.dump()
    s.c.close()


if __name__ == "__main__":
    main()
