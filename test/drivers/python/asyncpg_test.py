"""Driver-matrix program for asyncpg (named prepared statements from its
statement cache, binary parameters and results).

T_MODE: asyncpg. Op 17 uses conn.cursor() inside a transaction (portal fetches
of 1000 rows). asyncpg binary-encodes parameters, so a text 'now' can't be
bound to a timestamptz parameter: op 09 casts through text instead.
"""
import asyncio
import ssl

import asyncpg

import common
from common import ENV, Out, Result, native, stream_digest

LOOP = asyncio.new_event_loop()


def wait(coro):
    return LOOP.run_until_complete(coro)


class Session:
    now_param_sql = "SELECT id, $1::text::timestamptz FROM drv.types WHERE id = 1"

    def __init__(self):
        tls = False
        if ENV["SSL"] == "require":
            tls = ssl.create_default_context()
            tls.check_hostname = False
            tls.verify_mode = ssl.CERT_NONE
        self.c = wait(asyncpg.connect(host=ENV["HOST"], port=int(ENV["PORT"]), user=ENV["USER"],
                                      password=ENV["PASS"], database=ENV["DB"], ssl=tls))

    def param(self, v):
        return native(v)

    def query(self, sql, params=None):
        async def go():
            # _prepare(use_cache=True) is the statement conn.fetch() would use;
            # it also exposes column metadata and the command tag.
            st = await self.c._prepare(sql, use_cache=True)
            recs = await st.fetch(*(params or []))
            cols = ["%s:oid=%d:type=%s" % (a.name, a.type.oid, a.type.name) for a in st.get_attributes()]
            return Result(cols, [list(r.values()) for r in recs], st.get_statusmsg())
        return wait(go())

    def exec(self, sql, params=None):
        return wait(self.c.execute(sql, *(params or [])))

    def stream(self, sql, n):
        async def go():
            out = []
            async with self.c.transaction():
                cur = await self.c.cursor(sql)
                while True:
                    rows = await cur.fetch(n)
                    if not rows:
                        break
                    out.append([list(r.values()) for r in rows])
            return out
        return stream_digest(wait(go()))

    def errline(self, e):
        if isinstance(e, asyncpg.PostgresError):
            return "ERR sev=%s code=%s msg=%r detail=%r hint=%r pos=%s" % (
                e.severity, e.sqlstate, e.message, e.detail, e.hint, e.position)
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
    wait(s.c.close())


if __name__ == "__main__":
    main()
