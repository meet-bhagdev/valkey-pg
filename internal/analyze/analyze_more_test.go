package analyze

import (
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
)

// The contract: a statement is either cacheable with exactly the tables it
// reads, or not cacheable. "Cacheable with the wrong tables" serves stale
// data, so every row below pins one or the other.
type selCase struct {
	sql    string
	tables []string // nil = must not be cacheable
	reason string   // optional: expected reason when not cacheable
}

func ok(sql string, tables ...string) selCase { return selCase{sql: sql, tables: tables} }
func no(sql, reason string) selCase           { return selCase{sql: sql, reason: reason} }

func checkSelects(t *testing.T, cases []selCase) {
	t.Helper()
	for _, c := range cases {
		a := analyze(c.sql)
		switch {
		case c.tables != nil:
			if !a.Cacheable || !reflect.DeepEqual(a.Tables, c.tables) {
				t.Errorf("%s\n\tgot cacheable=%v tables=%v reason=%q; want cacheable tables=%v", c.sql, a.Cacheable, a.Tables, a.Reason, c.tables)
			}
		case a.Cacheable:
			t.Errorf("%s\n\tWRONGLY CACHEABLE with tables=%v", c.sql, a.Tables)
		case c.reason != "" && a.Reason != c.reason:
			t.Errorf("%s\n\treason %q want %q", c.sql, a.Reason, c.reason)
		}
	}
}

func TestIdentifiers(t *testing.T) {
	checkSelects(t, []selCase{
		// Case: unquoted folds, quoted is exact. Both must match pg_class.relname.
		ok(`SELECT * FROM Orders`, "orders"),
		ok(`SELECT * FROM ORDERS o`, "orders"),
		ok(`SELECT * FROM "orders"`, "orders"),
		ok(`SELECT * FROM "Orders"`, "Orders"),
		ok(`SELECT * FROM "Orders" a JOIN orders b ON a.id = b.id`, "Orders", "orders"),
		ok(`SELECT * FROM "Order Items"`, "Order Items"),
		// Schema-qualified: generations are per relname, so every schema's
		// "orders" maps to the same key component (over-invalidation, safe).
		ok(`SELECT * FROM shop.orders`, "orders"),
		ok(`SELECT * FROM "Shop"."Orders"`, "Orders"),
		ok(`SELECT * FROM shop.orders a JOIN public.orders b USING (id)`, "orders"),
		no(`SELECT * FROM pg_catalog.pg_class`, "system_catalog"),
		no(`SELECT * FROM pg_class JOIN orders ON true`, "system_catalog"),
		no(`SELECT * FROM information_schema.tables`, "system_catalog"),
		no(`SELECT * FROM orders WHERE id IN (SELECT oid::int FROM pg_catalog.pg_namespace)`, "system_catalog"),
	})
}

func TestCTEs(t *testing.T) {
	checkSelects(t, []selCase{
		ok(`WITH t AS (SELECT * FROM orders) SELECT * FROM t JOIN customers c ON c.id = t.customer_id`, "customers", "orders"),
		ok(`WITH a AS (SELECT * FROM orders), b AS (SELECT * FROM a) SELECT * FROM b`, "orders"),
		// A CTE that shadows a table name, used only where it is in scope.
		ok(`WITH orders AS (SELECT * FROM customers) SELECT * FROM orders`, "customers"),
		// Schema-qualified names bypass CTEs.
		ok(`WITH orders AS (SELECT 1 AS id) SELECT * FROM shop.orders JOIN orders o USING (id)`, "orders"),
		// Quoted CTE names are case-sensitive.
		ok(`WITH "Orders" AS (SELECT * FROM customers) SELECT * FROM orders, "Orders"`, "customers", "orders"),
		// Recursive self-reference is the CTE, not a table.
		ok(`WITH RECURSIVE r(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM r WHERE n < 5) SELECT * FROM r JOIN orders ON orders.id = r.n`, "orders"),
		ok(`WITH RECURSIVE orders AS (SELECT id, 0 AS d FROM customers UNION ALL SELECT id, d + 1 FROM orders WHERE d < 3) SELECT * FROM orders`, "customers"),
		ok(`WITH t AS MATERIALIZED (SELECT * FROM orders) SELECT count(*) FROM t`, "orders"),
		no(`WITH x AS (SELECT * FROM orders FOR UPDATE) SELECT * FROM x`, "locking_clause"),
		no(`WITH x AS (SELECT now() AS t) SELECT * FROM orders, x`, "volatile_function"),
	})
}

func TestSubqueries(t *testing.T) {
	checkSelects(t, []selCase{
		ok(`SELECT (SELECT max(id) FROM customers) AS m, * FROM orders`, "customers", "orders"),
		ok(`SELECT * FROM orders WHERE customer_id IN (SELECT id FROM customers WHERE id IN (SELECT customer_id FROM vip))`, "customers", "orders", "vip"),
		ok(`SELECT customer_id FROM orders GROUP BY 1 HAVING count(*) > (SELECT avg(n) FROM stats)`, "orders", "stats"),
		ok(`SELECT * FROM orders o WHERE EXISTS (SELECT 1 FROM order_items i WHERE i.order_id = o.id)`, "order_items", "orders"),
		ok(`SELECT * FROM orders ORDER BY (SELECT count(*) FROM customers) LIMIT (SELECT count(*) FROM vip)`, "customers", "orders", "vip"),
		ok(`SELECT * FROM orders WHERE id = ANY (ARRAY(SELECT order_id FROM order_items))`, "order_items", "orders"),
		no(`SELECT * FROM orders WHERE id > (SELECT max(id) FROM orders WHERE created_at < now())`, "volatile_function"),
		no(`SELECT customer_id FROM orders GROUP BY 1 HAVING max(created_at) > (SELECT clock_timestamp())`, "volatile_function"),
		no(`SELECT (SELECT random()) FROM orders`, "volatile_function"),
	})
}

func TestLateralSetOpsValues(t *testing.T) {
	checkSelects(t, []selCase{
		ok(`SELECT * FROM customers c, LATERAL (SELECT * FROM orders o WHERE o.customer_id = c.id ORDER BY id DESC LIMIT 3) x`, "customers", "orders"),
		ok(`SELECT * FROM customers c CROSS JOIN LATERAL generate_series(1, c.n) g`, "customers"),
		ok(`SELECT * FROM orders o LEFT JOIN LATERAL unnest(o.tags) t ON true`, "orders"),
		no(`SELECT * FROM customers c CROSS JOIN LATERAL my_srf(c.id) s`, "function:my_srf"),
		ok(`SELECT id FROM orders UNION SELECT id FROM customers`, "customers", "orders"),
		ok(`SELECT id FROM orders INTERSECT SELECT order_id FROM order_items EXCEPT SELECT id FROM refunds`, "order_items", "orders", "refunds"),
		ok(`(SELECT id FROM orders ORDER BY id LIMIT 5) UNION ALL (SELECT id FROM customers LIMIT 5)`, "customers", "orders"),
		no(`SELECT id FROM orders UNION SELECT (random() * 10)::int`, "volatile_function"),
		no(`VALUES (1), (2)`, "no_tables"),
		no(`SELECT * FROM (VALUES (1, 'a')) v(id, name)`, "no_tables"),
		ok(`SELECT * FROM orders o JOIN (VALUES (1), (2)) v(id) USING (id)`, "orders"),
		ok(`TABLE orders`, "orders"),
		ok(`SELECT * FROM ONLY orders`, "orders"),
	})
}

func TestExpressions(t *testing.T) {
	checkSelects(t, []selCase{
		// json operators are operators, not function calls.
		ok(`SELECT data->>'k', data #> '{a,b}', data @> '{"x":1}'::jsonb, data ? 'k' FROM events`, "events"),
		ok(`SELECT jsonb_build_object('id', id, 'n', jsonb_array_length(data->'items')) FROM events`, "events"),
		// Casts.
		ok(`SELECT id::text, CAST(total AS numeric(10,2)), '2024-01-01'::date, 'epoch'::timestamptz FROM orders`, "orders"),
		ok(`SELECT * FROM orders WHERE created_at > '2024-01-01 00:00:00+00'::timestamptz - interval '1 day'`, "orders"),
		no(`SELECT CAST(random() AS int) FROM orders`, "volatile_function"),
		no(`SELECT now()::date FROM orders`, "volatile_function"),
		no(`SELECT my_fn(id)::text FROM orders`, "function:my_fn"),
		no(`SELECT * FROM orders WHERE created_at > 'now'::timestamptz`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at > timestamptz 'now'`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at::date = CAST(' Today ' AS date)`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at < 'tomorrow'::text::date`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at > E'yesterday'::timestamp`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at > $$now$$::timestamptz`, "special_date_literal"),
		// Window functions.
		ok(`SELECT id, row_number() OVER (PARTITION BY customer_id ORDER BY created_at), sum(total) OVER w FROM orders WINDOW w AS (ORDER BY id)`, "orders"),
		ok(`SELECT id, lag(total, 1) OVER (ORDER BY id), ntile(4) OVER () FROM orders`, "orders"),
		no(`SELECT id, row_number() OVER (ORDER BY random()) FROM orders`, "volatile_function"),
		// ORDER BY.
		ok(`SELECT * FROM customers ORDER BY lower(name), length(email) DESC`, "customers"),
		no(`SELECT * FROM orders ORDER BY random() LIMIT 1`, "volatile_function"),
		no(`SELECT * FROM orders ORDER BY my_rank(id)`, "function:my_rank"),
		// Aggregates with FILTER / WITHIN GROUP / ORDER BY.
		ok(`SELECT count(*) FILTER (WHERE status = 'paid'), sum(total) FILTER (WHERE total > 10) FROM orders`, "orders"),
		ok(`SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY total), string_agg(status, ',' ORDER BY id) FROM orders`, "orders"),
		no(`SELECT count(*) FILTER (WHERE created_at > now() - interval '1 day') FROM orders`, "volatile_function"),
		no(`SELECT array_agg(id ORDER BY random()) FROM orders`, "volatile_function"),
		// Misc expression nodes.
		ok(`SELECT coalesce(a, b), nullif(a, 0), greatest(a, b), a IS DISTINCT FROM b, CASE WHEN a > 0 THEN 'x' END FROM t1`, "t1"),
		no(`SELECT greatest(created_at, now()) FROM orders`, "volatile_function"),
		no(`SELECT * FROM orders WHERE created_at > current_date`, "sql_value_function"),
		no(`SELECT current_user, * FROM orders`, "sql_value_function"),
		no(`SELECT localtimestamp(2) FROM orders`, "sql_value_function"),
		no(`SELECT * FROM orders WHERE tenant = current_setting('app.tenant')`, "volatile_function"),
		no(`SELECT * FROM orders TABLESAMPLE SYSTEM (10)`, "tablesample"),
		no(`SELECT public.lower(name) FROM customers`, "user_function"),
		ok(`SELECT pg_catalog.lower(name) FROM customers`, "customers"),
	})
}

func TestLockingAndSideEffectsInSubqueries(t *testing.T) {
	checkSelects(t, []selCase{
		no(`SELECT * FROM (SELECT * FROM orders FOR SHARE) s`, "locking_clause"),
		no(`SELECT * FROM orders WHERE id IN (SELECT id FROM customers FOR KEY SHARE)`, "locking_clause"),
		no(`SELECT * FROM orders o WHERE EXISTS (SELECT 1 FROM order_items FOR NO KEY UPDATE SKIP LOCKED)`, "locking_clause"),
		no(`SELECT * FROM orders WHERE id > (SELECT nextval('order_seq'))`, "volatile_function"),
		no(`SELECT * FROM orders o, LATERAL (SELECT pg_catalog.nextval('s') AS n) x`, "volatile_function"),
		no(`SELECT currval('s'), * FROM orders`, "volatile_function"),
		no(`SELECT * FROM orders WHERE pg_try_advisory_lock(id)`, "volatile_function"),
	})

	// set_config anywhere changes session state the cache key can't see.
	for _, sql := range []string{
		`SELECT * FROM orders WHERE id = (SELECT 1 FROM (SELECT set_config('search_path', 'other', false)) s)`,
		`SELECT * FROM orders o, LATERAL (SELECT pg_catalog.set_config('TimeZone', 'UTC', false)) z`,
		`SELECT * FROM orders WHERE EXISTS (SELECT set_config('a.b', 'c', false) FROM customers)`,
		`WITH s AS (SELECT set_config('search_path', 'x', false)) SELECT * FROM orders, s`,
		`SELECT set_config('search_path', 'x', false)`,
	} {
		a := analyze(sql)
		if a.Cacheable || !a.NoCacheSession || !a.WritesAll {
			t.Errorf("%s\n\tcacheable=%v noCacheSession=%v writesAll=%v", sql, a.Cacheable, a.NoCacheSession, a.WritesAll)
		}
	}
	// Unknown functions might write anything, or call set_config.
	for _, sql := range []string{`SELECT my_fn() FROM orders`, `SELECT * FROM orders WHERE id = (SELECT app.next_id())`} {
		if a := analyze(sql); a.Cacheable || !a.WritesAll || !a.NoCacheSession {
			t.Errorf("%s: cacheable=%v writesAll=%v noCacheSession=%v", sql, a.Cacheable, a.WritesAll, a.NoCacheSession)
		}
	}
}

func TestCommentsAndStatementCount(t *testing.T) {
	checkSelects(t, []selCase{
		ok(`/* FOR UPDATE; DELETE FROM x */ SELECT * FROM orders -- now()`, "orders"),
		ok("SELECT * FROM orders -- trailing; comment", "orders"),
		ok(`SELECT * FROM orders /* nested /* comment */ still */ WHERE id = 1`, "orders"),
		ok(`SELECT * FROM orders;`, "orders"),
		ok(`;SELECT * FROM orders;;`, "orders"), // empty statements are dropped by the parser
		ok(`SELECT ';' AS s, '--' AS c FROM orders`, "orders"),
		no(`SELECT * FROM orders; SELECT * FROM customers`, "multi_statement"),
		no(`SELECT 1 FROM orders; /* x */ SELECT 2 FROM orders`, "multi_statement"),
		no(`SELECT * FROM orders WHERE`, "parse_error"),
		no(``, "empty"),
		no(`-- only a comment`, "empty"),
	})
	if a := analyze(`SELECT * FROM orders WHERE`); !a.WritesAll {
		t.Error("parse error must count as WritesAll")
	}
	if a := analyze(`SELECT * FROM a; INSERT INTO b VALUES (1); SET search_path = x`); a.Cacheable || !a.WritesAll || !a.NoCacheSession || !reflect.DeepEqual(a.WriteTables, []string{"b"}) {
		t.Errorf("multi with write and SET: %+v", a)
	}
	if a := analyze(`SELECT 1; CREATE TEMP TABLE orders (id int)`); !a.NoCacheSession {
		t.Errorf("multi with temp table: %+v", a)
	}
	if a := analyze(`SELECT * FROM a; SELECT * FROM b`); a.WritesAll || a.NoCacheSession {
		t.Errorf("read-only multi statement marked as a write: %+v", a)
	}
}

func TestWrites(t *testing.T) {
	cases := []struct {
		sql    string
		kind   Kind
		writes []string
	}{
		{`INSERT INTO orders (id) VALUES (1)`, KindWrite, []string{"orders"}},
		{`INSERT INTO orders SELECT * FROM staging`, KindWrite, []string{"orders", "staging"}},
		{`UPDATE "Orders" SET x = 1`, KindWrite, []string{"Orders"}},
		{`DELETE FROM shop.orders USING customers c WHERE c.id = orders.customer_id`, KindWrite, []string{"customers", "orders"}},
		{`MERGE INTO orders o USING staging s ON o.id = s.id WHEN MATCHED THEN UPDATE SET total = s.total WHEN NOT MATCHED THEN INSERT VALUES (s.id)`, KindWrite, []string{"orders", "staging"}},
		{`TRUNCATE orders, customers`, KindWrite, []string{"customers", "orders"}},
		{`INSERT INTO orders VALUES (1) ON CONFLICT (id) DO UPDATE SET total = excluded.total`, KindWrite, []string{"orders"}},
		// Data-modifying CTEs.
		{`WITH d AS (DELETE FROM orders WHERE id = 1 RETURNING *) SELECT * FROM d`, KindWrite, []string{"orders"}},
		{`WITH u AS (UPDATE orders SET total = 0 RETURNING id) SELECT * FROM customers WHERE id IN (SELECT id FROM u)`, KindWrite, []string{"customers", "orders"}},
		{`WITH i AS (INSERT INTO audit VALUES (1) RETURNING *) SELECT count(*) FROM orders`, KindWrite, []string{"audit", "orders"}},
		{`WITH m AS (MERGE INTO orders o USING staging s ON o.id = s.id WHEN MATCHED THEN DELETE RETURNING o.id) SELECT * FROM m`, KindWrite, []string{"orders", "staging"}},
		{`WITH x AS (SELECT * FROM staging) INSERT INTO orders SELECT * FROM x`, KindWrite, []string{"orders", "staging"}},
		// COPY.
		{`COPY orders FROM STDIN`, KindWrite, []string{"orders"}},
		{`COPY shop.orders (id, total) FROM STDIN WITH (FORMAT csv, HEADER true)`, KindWrite, []string{"orders"}},
	}
	for _, c := range cases {
		a := analyze(c.sql)
		if a.Cacheable || a.Kind != c.kind || !reflect.DeepEqual(a.WriteTables, c.writes) {
			t.Errorf("%s\n\tkind=%v cacheable=%v writes=%v; want kind=%v writes=%v", c.sql, a.Kind, a.Cacheable, a.WriteTables, c.kind, c.writes)
		}
	}

	for _, sql := range []string{
		`SELECT * INTO newt FROM orders`,
		`CREATE TABLE newt AS SELECT * FROM orders`,
		`EXPLAIN ANALYZE SELECT * FROM orders`,
		`EXPLAIN (ANALYZE, BUFFERS) DELETE FROM orders`,
		`EXPLAIN (ANALYZE true, FORMAT json) UPDATE orders SET total = 0`,
		`ALTER TABLE orders ADD COLUMN y int`,
		`PREPARE p AS SELECT * FROM orders`,
		`EXECUTE p`,
		`DECLARE c CURSOR FOR SELECT * FROM orders`,
		`LOCK TABLE orders`,
	} {
		if a := analyze(sql); a.Cacheable || !a.WritesAll || a.Kind != KindOther {
			t.Errorf("%s: kind=%v cacheable=%v writesAll=%v", sql, a.Kind, a.Cacheable, a.WritesAll)
		}
	}
	for _, sql := range []string{
		`EXPLAIN SELECT * FROM orders`,
		`EXPLAIN (FORMAT json) DELETE FROM orders`, // plain EXPLAIN doesn't execute
		`COPY orders TO STDOUT`,
		`COPY (SELECT * FROM orders WHERE id < 10) TO STDOUT WITH (FORMAT binary)`,
		`SHOW search_path`,
		`NOTIFY ch, 'x'`,
	} {
		if a := analyze(sql); a.Cacheable || a.Kind != KindHarmless || a.WritesAll {
			t.Errorf("%s: kind=%v cacheable=%v writesAll=%v", sql, a.Kind, a.Cacheable, a.WritesAll)
		}
	}
}

func TestSetForms(t *testing.T) {
	cases := []struct {
		sql      string
		kind     Kind
		setVar   string
		hasValue bool
		resetAll bool
	}{
		// SET LOCAL lasts until the transaction ends, and the proxy never
		// serves inside a transaction, so it does not affect cache keys.
		{`SET LOCAL search_path = other`, KindHarmless, "", false, false},
		{`SET LOCAL TIME ZONE 'UTC'`, KindHarmless, "", false, false},
		{`SET SESSION search_path = app, public`, KindSet, "search_path", true, false},
		{`SET search_path TO DEFAULT`, KindSet, "search_path", false, false},
		{`RESET search_path`, KindSet, "search_path", false, false},
		{`RESET ALL`, KindSet, "", false, true},
		{`DISCARD ALL`, KindSet, "", false, true},
		{`SET TIME ZONE 'America/New_York'`, KindSet, "timezone", true, false},
		{`SET TIME ZONE INTERVAL '+05:30' HOUR TO MINUTE`, KindSet, "timezone", true, false},
		{`SET TIME ZONE LOCAL`, KindSet, "timezone", false, false},
		{`SET "TimeZone" TO 'UTC'`, KindSet, "timezone", true, false},
		{`SET ROLE reporting`, KindSet, "role", true, false},
		{`RESET ROLE`, KindSet, "role", false, false},
		{`SET SESSION AUTHORIZATION bob`, KindSet, "session_authorization", true, false},
		{`SET datestyle = 'ISO, DMY'`, KindSet, "datestyle", true, false},
		{`SET bytea_output = 'escape'`, KindSet, "bytea_output", true, false},
		{`SET client_encoding = 'LATIN1'`, KindSet, "client_encoding", true, false},
		{`SET row_security = off`, KindSet, "row_security", true, false},
		{`SET application_name = 'x'`, KindHarmless, "", false, false},
		{`SET statement_timeout = '5s'`, KindHarmless, "", false, false},
		{`SET enable_seqscan = off`, KindHarmless, "", false, false},
		{`SET TRANSACTION ISOLATION LEVEL SERIALIZABLE`, KindHarmless, "", false, false},
		{`SET SESSION CHARACTERISTICS AS TRANSACTION READ ONLY`, KindHarmless, "", false, false},
		{`DISCARD PLANS`, KindHarmless, "", false, false},
		// Re-applies the current value: the fingerprint must not change.
		{`SET extra_float_digits FROM CURRENT`, KindHarmless, "", false, false},
		{`SET search_path FROM CURRENT`, KindHarmless, "", false, false},
	}
	for _, c := range cases {
		a := analyze(c.sql)
		if a.Kind != c.kind || a.SetVar != c.setVar || (a.SetValue != "") != c.hasValue || a.ResetAll != c.resetAll || a.Cacheable {
			t.Errorf("%s\n\tkind=%v var=%q value=%q resetAll=%v", c.sql, a.Kind, a.SetVar, a.SetValue, a.ResetAll)
		}
	}
	// Different values must fingerprint differently; locations must not matter.
	x, y := analyze(`SET search_path = a`), analyze(`SET search_path = b`)
	if x.SetValue == y.SetValue {
		t.Error("different search_path values share a fingerprint")
	}
	if p, q := analyze(`SET search_path = a`), analyze(`SET    search_path   =   a`); p.SetValue != q.SetValue {
		t.Errorf("whitespace changed the fingerprint: %q vs %q", p.SetValue, q.SetValue)
	}
}

func TestOpaqueSessionStatements(t *testing.T) {
	for _, sql := range []string{
		`DO $$ BEGIN PERFORM 1; END $$`,
		`DO LANGUAGE plpgsql $$ BEGIN EXECUTE 'SET search_path = x'; END $$`,
		`CALL my_proc(1)`,
		`CALL app.refresh()`,
		`CREATE TEMP TABLE orders (id int)`,
		`CREATE TEMPORARY TABLE x AS SELECT * FROM orders`,
		`CREATE LOCAL TEMP TABLE x (id int)`,
		`CREATE TEMP VIEW orders AS SELECT 1 AS id`,
		`CREATE TEMP TABLE IF NOT EXISTS t (LIKE orders)`,
	} {
		a := analyze(sql)
		if a.Cacheable || !a.WritesAll || !a.NoCacheSession {
			t.Errorf("%s: cacheable=%v writesAll=%v noCacheSession=%v", sql, a.Cacheable, a.WritesAll, a.NoCacheSession)
		}
	}
	// A permanent table must not poison the session.
	if a := analyze(`CREATE TABLE t (id int)`); a.NoCacheSession {
		t.Error("CREATE TABLE marked the session uncacheable")
	}
}

func TestIsSpecialDateParam(t *testing.T) {
	for _, v := range []string{"now", "NOW", " today ", "Tomorrow", "yesterday"} {
		if !IsSpecialDateParam([]byte(v)) {
			t.Errorf("%q not detected", v)
		}
	}
	for _, v := range []string{"", "2024-01-01", "epoch", "infinity", "nowhere", "today-ish but long"} {
		if IsSpecialDateParam([]byte(v)) {
			t.Errorf("%q flagged", v)
		}
	}
}

func TestAnalyzerConcurrentCache(t *testing.T) {
	a := New(8) // tiny: forces resets while readers run
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 400; i++ {
				sql := fmt.Sprintf("SELECT * FROM t%d WHERE id = %d", i%20, g)
				r := a.Analyze(sql)
				if !r.Cacheable || len(r.Tables) != 1 || r.Tables[0] != fmt.Sprintf("t%d", i%20) {
					t.Errorf("%s: %+v", sql, r)
					return
				}
			}
		}(g)
	}
	wg.Wait()
	if a.Analyze("SELECT 1 FROM x") != a.Analyze("SELECT 1 FROM x") {
		t.Error("repeated SQL not served from the analysis cache")
	}
}

func TestCTEScoping(t *testing.T) {
	checkSelects(t, []selCase{
		// WITH RECURSIVE makes every item visible to every other, in any order.
		ok(`WITH RECURSIVE a AS (SELECT * FROM b), b AS (SELECT * FROM orders) SELECT * FROM a`, "orders"),
		// A WITH on one arm of a set operation is not visible to the other arm.
		ok(`(WITH x AS (SELECT * FROM customers) SELECT * FROM x) UNION ALL SELECT * FROM x`, "customers", "x"),
		// A WITH on the whole set operation is visible to both arms.
		ok(`WITH x AS (SELECT * FROM customers) SELECT id FROM x UNION SELECT id FROM x`, "customers"),
		// An inner WITH shadows the outer one only inside its own subquery.
		ok(`WITH t AS (SELECT * FROM orders) SELECT * FROM (WITH t AS (SELECT * FROM customers) SELECT * FROM t) s, t`, "customers", "orders"),
		// A nested WITH inside an item sees the earlier siblings...
		ok(`WITH a AS (SELECT * FROM orders), b AS (WITH c AS (SELECT * FROM a) SELECT * FROM c) SELECT * FROM b`, "orders"),
		// ...but not the later ones.
		ok(`WITH a AS (SELECT * FROM (WITH z AS (SELECT 1) SELECT * FROM b, z) s), b AS (SELECT * FROM orders) SELECT * FROM a`, "b", "orders"),
		// A non-recursive item can't see itself from a nested subquery either.
		ok(`WITH orders AS (SELECT * FROM customers WHERE id IN (SELECT customer_id FROM orders)) SELECT * FROM orders`, "customers", "orders"),
		// Subqueries of the main body see the WITH.
		ok(`WITH t AS (SELECT * FROM orders) SELECT * FROM customers c WHERE EXISTS (SELECT 1 FROM t WHERE t.customer_id = c.id)`, "customers", "orders"),
	})
	// A CTE never hides the target table of a write.
	for _, c := range []struct {
		sql    string
		writes []string
	}{
		{`WITH audit AS (SELECT * FROM staging) INSERT INTO audit SELECT * FROM audit`, []string{"audit", "staging"}},
		{`WITH x AS (SELECT 1 AS id) UPDATE x SET id = 2`, []string{"x"}},
		{`WITH RECURSIVE x AS (SELECT 1 AS id) DELETE FROM x`, []string{"x"}},
		{`WITH x AS (SELECT 1 AS id), d AS (DELETE FROM x RETURNING *) SELECT * FROM d`, []string{"x"}},
		{`WITH src AS (SELECT * FROM staging) MERGE INTO orders o USING src ON o.id = src.id WHEN MATCHED THEN DELETE`, []string{"orders", "staging"}},
	} {
		if a := analyze(c.sql); a.Kind != KindWrite || !reflect.DeepEqual(a.WriteTables, c.writes) {
			t.Errorf("%s\n\tkind=%v writes=%v want %v", c.sql, a.Kind, a.WriteTables, c.writes)
		}
	}
}

func TestTempRelations(t *testing.T) {
	for _, sql := range []string{
		`CREATE TEMP SEQUENCE orders`,
		`CREATE TYPE pg_temp.mood AS ENUM ('a')`,
		`CREATE VIEW v AS SELECT * FROM pg_temp.x`, // implicitly temporary
		`SELECT * INTO pg_temp.orders FROM orders`,
		`EXPLAIN (ANALYZE) CREATE TABLE pg_temp.x AS SELECT * FROM orders`,
		`INSERT INTO pg_temp.orders VALUES (1)`,
		`ALTER TABLE pg_temp.orders ADD COLUMN y int`,
		`SELECT * FROM pg_temp_3.orders`,
	} {
		if a := analyze(sql); a.Cacheable || !a.NoCacheSession {
			t.Errorf("%s\n\tcacheable=%v noCacheSession=%v", sql, a.Cacheable, a.NoCacheSession)
		}
	}
	checkSelects(t, []selCase{
		no(`SELECT * FROM pg_temp_3.orders`, "temp_relation"),
		no(`SELECT * FROM "pg_temp".orders`, "temp_relation"),
		no(`SELECT * FROM pg_toast.pg_toast_2619`, "system_catalog"),
		ok(`SELECT * FROM shop.temp_orders`, "temp_orders"),
	})
	// Permanent objects don't poison the session.
	for _, sql := range []string{
		`CREATE TABLE shop.orders2 (id int)`,
		`CREATE VIEW v AS SELECT * FROM orders`,
		`CREATE INDEX ON orders (lower(status))`,
		`INSERT INTO orders VALUES (1)`,
	} {
		if a := analyze(sql); a.NoCacheSession {
			t.Errorf("%s: marked the session uncacheable", sql)
		}
	}
}

func TestSpecialDateWords(t *testing.T) {
	checkSelects(t, []selCase{
		no(`SELECT * FROM orders WHERE created_at > '13:00 today'::timestamp`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at > 'TODAY,13:00'`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at < date 'tomorrow'`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at::date = ANY ('{today,tomorrow}'::date[])`, "special_date_literal"),
		no(`SELECT * FROM orders WHERE created_at::date = ANY (ARRAY['yesterday']::date[])`, "special_date_literal"),
		ok(`SELECT * FROM orders WHERE status IN ('nowhere', 'snow', 'known', 'epoch', 'today-ish')`, "orders"),
	})
	for _, v := range []string{"now", "13:00 today", "today,13:00", "{today}", "TOMORROW 9am", strings.Repeat(" ", 64) + "now"} {
		if !IsSpecialDateParam([]byte(v)) {
			t.Errorf("%q not detected", v)
		}
	}
	for _, v := range []string{"cat7", "Customer 42", "2025-01-01T00:00:00Z", "snowfall", "acknowledge"} {
		if IsSpecialDateParam([]byte(v)) {
			t.Errorf("%q flagged", v)
		}
	}
}

func TestQuotedFunctionNames(t *testing.T) {
	checkSelects(t, []selCase{
		// Quoting a lower-case name changes nothing.
		ok(`SELECT "lower"(name) FROM customers`, "customers"),
		ok(`SELECT "pg_catalog"."count"(*) FROM orders`, "orders"),
		no(`SELECT pg_catalog."Lower"(name) FROM customers`, "function:Lower"),
		no(`SELECT "NOW"() FROM orders`, "function:NOW"),
	})
	if a := analyze(`SELECT "Set_Config"('a.b', 'c', false) FROM orders`); a.Cacheable || !a.NoCacheSession {
		t.Errorf("quoted unknown function: %+v", a)
	}
}

func TestSessionEffectsOutsideSelect(t *testing.T) {
	for _, sql := range []string{
		`DELETE FROM orders WHERE id IN (SELECT 1 FROM (SELECT set_config('role', 'x', false)) s)`,
		`UPDATE orders SET note = 'x' RETURNING pg_catalog.set_config('bytea_output', 'hex', false)`,
		`MERGE INTO orders o USING staging s ON o.id = s.id WHEN MATCHED THEN UPDATE SET note = set_config('role', 'x', false)`,
		`WITH d AS (DELETE FROM orders RETURNING set_config('role', 'x', false)) SELECT * FROM d`,
		`SELECT set_config('role', 'x', false) INTO newt`,
		`UPDATE orders SET total = app.reprice(id)`,
		`INSERT INTO audit VALUES (my_fn())`,
		`COPY (SELECT set_config('role', 'x', false)) TO STDOUT`,
		`COPY orders FROM STDIN WHERE my_filter(id)`,
		`EXPLAIN ANALYZE SELECT set_config('role', 'x', false)`,
		`EXPLAIN ANALYZE EXECUTE p`,
		`CREATE TABLE x AS SELECT set_config('search_path', 'evil', false)`,
		`DECLARE c CURSOR FOR SELECT my_fn()`,
	} {
		if a := analyze(sql); a.Cacheable || !a.NoCacheSession {
			t.Errorf("%s\n\tcacheable=%v noCacheSession=%v", sql, a.Cacheable, a.NoCacheSession)
		}
	}
	// Ordinary statements must not poison the session.
	for _, sql := range []string{
		`UPDATE orders SET status = 'x', updated_at = now() WHERE id = 1`,
		`INSERT INTO orders (id, created_at) VALUES (nextval('s'), clock_timestamp())`,
		`EXPLAIN ANALYZE SELECT * FROM orders`,
		`EXPLAIN SELECT set_config('role', 'x', false)`, // plain EXPLAIN doesn't execute
		`COPY (SELECT * FROM orders) TO STDOUT`,
	} {
		if a := analyze(sql); a.NoCacheSession {
			t.Errorf("%s: marked the session uncacheable", sql)
		}
	}
	// COPY (query) TO runs the query.
	if a := analyze(`COPY (DELETE FROM orders RETURNING *) TO STDOUT`); a.Kind != KindWrite || !reflect.DeepEqual(a.WriteTables, []string{"orders"}) {
		t.Errorf("copy of a write: %+v", a)
	}
	if a := analyze(`COPY (SELECT my_fn()) TO STDOUT`); !a.WritesAll || a.Kind == KindHarmless {
		t.Errorf("copy calling an unknown function: %+v", a)
	}
}

// ---------------- regressions for fixed bugs ----------------
// Each comment describes the bug as it was found.

// CTE names are collected for the whole statement and then every unqualified
// reference with that name is dropped, ignoring scope. A real table that is
// shadowed only in another scope disappears from Tables, so writes to it
// never invalidate the cached result. Verified on Postgres 18: the inner
// "orders" in a non-recursive CTE and the forward reference "b" both read the
// real tables.
func TestRegression_CTEScopeDropsRealTable(t *testing.T) {
	checkSelects(t, []selCase{
		// CTE defined in a subquery; the outer "orders" is the real table.
		ok(`SELECT * FROM (WITH orders AS (SELECT * FROM customers) SELECT * FROM orders) a JOIN orders o ON true`, "customers", "orders"),
		// Non-recursive CTE body referencing its own name reads the table.
		ok(`WITH orders AS (SELECT * FROM orders WHERE id < 10) SELECT * FROM orders JOIN customers c ON true`, "customers", "orders"),
		// A sibling defined later is not visible to an earlier CTE.
		ok(`WITH a AS (SELECT * FROM b), b AS (SELECT * FROM orders) SELECT * FROM a`, "b", "orders"),
		// CTE in an EXISTS subquery shadows nothing outside it.
		ok(`SELECT * FROM customers WHERE id IN (SELECT customer_id FROM orders) AND EXISTS (WITH orders AS (SELECT 1) SELECT 1 FROM orders)`, "customers", "orders"),
	})
}

// Quoted function names are case-sensitive in Postgres, but funcName lowers
// them, so a user function "Lower" or "Round" is treated as the builtin.
func TestRegression_QuotedFunctionNameFolded(t *testing.T) {
	checkSelects(t, []selCase{
		no(`SELECT "Lower"(name) FROM customers`, ""),
		no(`SELECT "COUNT"(*) FROM orders`, ""),
		no(`SELECT "PG_CATALOG".lower(name) FROM customers`, ""),
	})
}

// An uncast string literal compared to a date/time column is converted at
// parse time, so 'today' and 'now' become the current date/time (Postgres
// 18: Filter: (d = '2026-12-23'::date)). Postgres also accepts compound
// forms such as 'today 13:00' and 'yesterday 10:00'. None of these are
// caught, so results stay cached until a write or the 10 min TTL.
func TestRegression_SpecialDateLiteralForms(t *testing.T) {
	checkSelects(t, []selCase{
		no(`SELECT count(*) FROM orders WHERE created_at::date = 'today'`, ""),
		no(`SELECT * FROM orders WHERE created_at > 'now'`, ""),
		no(`SELECT * FROM orders WHERE created_at >= 'yesterday' AND created_at < 'today'`, ""),
		no(`SELECT * FROM orders WHERE created_at > 'today 13:00'::timestamp`, ""),
	})
	for _, v := range []string{"today 13:00", "yesterday 10:00"} {
		if !IsSpecialDateParam([]byte(v)) {
			t.Errorf("bind parameter %q not flagged as time dependent", v)
		}
	}
}

// Temporary relations shadow cached tables for the creating session. CREATE
// TEMP TABLE sets NoCacheSession, but these equivalent forms don't. After the
// read-your-writes window (milliseconds) the session reads the real table's
// cached rows, and its misses fill the shared key with temp-table rows, so
// other sessions get them too. Verified on Postgres 18 for SELECT INTO TEMP
// and CREATE TABLE pg_temp.
func TestRegression_TempTableFormsMissNoCacheSession(t *testing.T) {
	for _, sql := range []string{
		`SELECT * INTO TEMP orders FROM orders WHERE false`,
		`SELECT * INTO TEMPORARY TABLE customers FROM customers LIMIT 0`,
		`CREATE TABLE pg_temp.orders (id int)`,
		`CREATE TABLE pg_temp.orders AS SELECT * FROM orders WHERE false`,
		`CREATE VIEW pg_temp.orders AS SELECT 1 AS id`,
		`EXPLAIN ANALYZE CREATE TEMP TABLE orders AS SELECT * FROM orders WHERE false`,
		`SELECT 1; SELECT * INTO TEMP orders FROM orders WHERE false`,
	} {
		if a := analyze(sql); !a.NoCacheSession {
			t.Errorf("%s\n\tcreates a temporary relation but NoCacheSession=false", sql)
		}
	}
	// An explicit pg_temp reference is the session's temp table, never the
	// shared one with the same relname.
	checkSelects(t, []selCase{
		no(`SELECT * FROM pg_temp.orders`, ""),
		no(`SELECT * FROM customers c JOIN "pg_temp".orders o ON o.customer_id = c.id`, ""),
	})
}

// set_config() is detected in SELECT but ignored inside writes, so a setting
// can change without the proxy marking the session. Postgres reports some
// settings (TimeZone, DateStyle, and search_path from 18 on) through
// ParameterStatus, which the key already covers. bytea_output and role are
// never reported, and search_path isn't before 18 (RDS 13 to 17).
func TestRegression_SetConfigInWriteIgnored(t *testing.T) {
	for _, sql := range []string{
		`UPDATE orders SET note = set_config('bytea_output', 'escape', false) WHERE id = 1`,
		`INSERT INTO audit SELECT set_config('role', 'limited_reader', false)`,
		`WITH s AS (SELECT set_config('search_path', 'other', false)) INSERT INTO audit SELECT * FROM s`,
	} {
		if a := analyze(sql); !a.NoCacheSession {
			t.Errorf("%s\n\tNoCacheSession=false", sql)
		}
	}
}

func TestSetConfigHarmlessSettings(t *testing.T) {
	for _, q := range []string{
		"SELECT current_setting('jit') AS cur, set_config('jit', 'off', false) AS new",
		"SELECT set_config('statement_timeout', '5s', false)",
		"SELECT set_config('enable_seqscan', 'off', true)",
	} {
		if a := analyze(q); a.NoCacheSession || a.Cacheable {
			t.Errorf("%q: NoCacheSession=%v Cacheable=%v, want harmless and uncacheable", q, a.NoCacheSession, a.Cacheable)
		}
	}
	for _, q := range []string{
		"SELECT set_config('search_path', 'tenant_b', false)",
		"SELECT set_config($1, 'off', false)",
		"SELECT set_config('role', 'x', false)",
	} {
		if a := analyze(q); !a.NoCacheSession {
			t.Errorf("%q: NoCacheSession=false, want true", q)
		}
	}
}
