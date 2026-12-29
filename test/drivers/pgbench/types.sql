-- pgbench assertion script: a cached result that differs from Postgres makes
-- the client fail (division by zero), so pgbench reports a failed run.
-- run.sh passes -D expect_h=<checksum computed directly on Postgres>.
\set id random(1, 6)
SELECT sum(('x' || substr(md5(t::text), 1, 7))::bit(28)::int) AS h FROM drv.types t \gset
\if :h != :expect_h
\set fail 1 / 0
\endif
SELECT count(*) AS n FROM drv.big WHERE id <= :id * 1000 \gset
\if :n != :id * 1000
\set fail 1 / 0
\endif
SELECT c_int4 AS v FROM drv.types WHERE id = 1 \gset
\if :v != 42
\set fail 1 / 0
\endif
