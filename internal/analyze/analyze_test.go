package analyze

import (
	"reflect"
	"testing"
)

func TestAnalyze(t *testing.T) {
	cases := []struct {
		sql       string
		kind      Kind
		cacheable bool
		tables    []string
		reason    string
	}{
		{"SELECT * FROM orders WHERE id = $1", KindSelect, true, []string{"orders"}, ""},
		{"SELECT c.name, sum(o.total) FROM orders o JOIN customers c ON c.id = o.customer_id GROUP BY 1", KindSelect, true, []string{"customers", "orders"}, ""},
		{"WITH t AS (SELECT * FROM orders) SELECT count(*) FROM t", KindSelect, true, []string{"orders"}, ""},
		{"SELECT * FROM orders WHERE id IN (SELECT order_id FROM order_items WHERE qty > 2)", KindSelect, true, []string{"order_items", "orders"}, ""},
		{"SELECT now(), * FROM orders", KindSelect, false, []string{"orders"}, "volatile_function"},
		{"SELECT * FROM orders WHERE created_at > current_date", KindSelect, false, []string{"orders"}, "sql_value_function"},
		{"SELECT * FROM orders WHERE created_at > 'now'::timestamptz", KindSelect, false, []string{"orders"}, "special_date_literal"},
		{"SELECT * FROM orders FOR UPDATE", KindSelect, false, []string{"orders"}, "locking_clause"},
		{"SELECT my_fn(id) FROM orders", KindSelect, false, []string{"orders"}, "function:my_fn"},
		{"SELECT * FROM pg_stat_activity", KindSelect, false, []string{"pg_stat_activity"}, "system_catalog"},
		{"SELECT 1", KindSelect, false, nil, "no_tables"},
		{"SELECT date_trunc('day', created_at), count(*) FROM orders GROUP BY 1", KindSelect, true, []string{"orders"}, ""},
		{"SELECT extract(year FROM created_at) FROM orders", KindSelect, true, []string{"orders"}, ""},
		{"SELECT coalesce(a, b), greatest(a,b), CASE WHEN a > 1 THEN 1 END FROM t1", KindSelect, true, []string{"t1"}, ""},
		{"SELECT set_config('search_path', 'x', false) FROM t1", KindSelect, false, []string{"t1"}, "set_config"},
	}
	for _, c := range cases {
		a := analyze(c.sql)
		if a.Kind != c.kind || a.Cacheable != c.cacheable || a.Reason != c.reason {
			t.Errorf("%q: got kind=%v cacheable=%v reason=%q", c.sql, a.Kind, a.Cacheable, a.Reason)
		}
		if len(c.tables) > 0 || len(a.Tables) > 0 {
			if !reflect.DeepEqual(a.Tables, c.tables) {
				t.Errorf("%q: tables %v want %v", c.sql, a.Tables, c.tables)
			}
		}
	}
}

func TestEffects(t *testing.T) {
	if a := analyze("UPDATE orders SET status='x' WHERE id IN (SELECT id FROM o2)"); a.Kind != KindWrite || !reflect.DeepEqual(a.WriteTables, []string{"o2", "orders"}) {
		t.Errorf("update: %+v", a)
	}
	if a := analyze("WITH d AS (DELETE FROM orders RETURNING *) SELECT * FROM d"); a.Kind != KindWrite {
		t.Errorf("dml cte: %+v", a)
	}
	if a := analyze("SELECT * INTO newt FROM orders"); a.Kind != KindOther || !a.WritesAll {
		t.Errorf("select into: %+v", a)
	}
	if a := analyze("SET TIME ZONE 'UTC'"); a.Kind != KindSet || a.SetVar != "timezone" || a.SetValue == "" {
		t.Errorf("set tz: %+v", a)
	}
	if a := analyze("SET application_name = 'x'"); a.Kind != KindHarmless {
		t.Errorf("set app: %+v", a)
	}
	if a := analyze("SET search_path TO app, public"); a.Kind != KindSet || a.SetVar != "search_path" {
		t.Errorf("set sp: %+v", a)
	}
	if a := analyze("RESET ALL"); !a.ResetAll {
		t.Errorf("reset all: %+v", a)
	}
	if a := analyze("DISCARD ALL"); !a.ResetAll {
		t.Errorf("discard all: %+v", a)
	}
	if a := analyze("ALTER TABLE orders ADD COLUMN x int"); a.Kind != KindOther || !a.WritesAll {
		t.Errorf("ddl: %+v", a)
	}
	if a := analyze("BEGIN"); a.Kind != KindTxn {
		t.Errorf("begin: %+v", a)
	}
	if a := analyze("LISTEN foo"); a.Kind != KindListen {
		t.Errorf("listen: %+v", a)
	}
	if a := analyze("INSERT INTO a VALUES (1); SELECT * FROM b"); a.Cacheable || !reflect.DeepEqual(a.WriteTables, []string{"a"}) {
		t.Errorf("multi: %+v", a)
	}
	if a := analyze("EXPLAIN ANALYZE DELETE FROM orders"); !a.WritesAll {
		t.Errorf("explain analyze: %+v", a)
	}
}
