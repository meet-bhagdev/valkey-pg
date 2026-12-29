package e2e

import (
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Scenario 1: hits and misses through every pgx QueryExecMode, with results
// identical to the primary's.
func TestHitsAndMissesAllModes(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s1_items`},
		`CREATE TABLE s1_items (id int PRIMARY KEY, name text NOT NULL, price numeric(10,2), qty int,
			tags text[], note text, created timestamptz NOT NULL DEFAULT '2024-01-01 00:00:00+00')`,
		`INSERT INTO s1_items (id, name, price, qty, tags, note)
		 SELECT g, 'item-' || g, (g * 1.25)::numeric(10,2), g % 7, ARRAY['t' || (g % 3), 'x'],
		        CASE WHEN g % 4 = 0 THEN NULL ELSE 'note ' || g END
		 FROM generate_series(1, 200) g`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s1_items")

	queries := []struct {
		sql  string
		args []any
	}{
		{"SELECT id, name, price FROM s1_items WHERE id = $1", []any{7}},
		{"SELECT count(*), sum(price), avg(qty) FROM s1_items WHERE qty > $1", []any{3}},
		{"SELECT id, note FROM s1_items WHERE note IS NULL ORDER BY id LIMIT 5", nil},
		{"SELECT * FROM s1_items WHERE id = ANY($1) ORDER BY id", []any{[]int32{1, 2, 3}}},
		{"SELECT name, tags FROM s1_items WHERE name LIKE $1 ORDER BY id", []any{"item-1%"}},
		{"SELECT id FROM s1_items WHERE id < 0", nil},
		{"SELECT created, price FROM s1_items WHERE note = $1", []any{nil}},
		{"SELECT qty, count(*), string_agg(name, ',' ORDER BY id) FROM s1_items GROUP BY qty ORDER BY qty", nil},
	}
	for _, mode := range allModes {
		t.Run(modeName(mode), func(t *testing.T) {
			pc := e.connect(t, mode)
			dc := direct(t, mode)
			for _, qq := range queries {
				want := q(t, dc, qq.sql, qq.args...)
				if want.Err != "" {
					t.Fatalf("direct %q: %s", qq.sql, want.Err)
				}
				m0 := e.misses()
				first := q(t, pc, qq.sql, qq.args...)
				if !first.equal(want) {
					t.Errorf("%q first run: got %v want %v", qq.sql, first, want)
				}
				if e.misses() == m0 {
					t.Logf("%q: first run was not counted as a miss (already cached by another mode?)", qq.sql)
				}
				hit := e.untilHit(t, pc, qq.sql, qq.args...)
				if !hit.equal(want) {
					t.Errorf("%q cache hit: got %v want %v", qq.sql, hit, want)
				}
				for i := 0; i < 3; i++ {
					if again := q(t, pc, qq.sql, qq.args...); !again.equal(want) {
						t.Errorf("%q repeat %d: got %v want %v", qq.sql, i, again, want)
					}
				}
			}
		})
	}
	if e.hits() == 0 || e.misses() == 0 {
		t.Errorf("expected both hits and misses, counters=%v", e.Srv.C.Snapshot())
	}
}

// Scenario 2: a write made directly on Postgres becomes visible through the proxy
// within 1s (strict) or window + 1s (MaxStaleness = 2s).
func TestInvalidationFromDirectWrite(t *testing.T) {
	cases := []struct {
		name   string
		window time.Duration
		bound  time.Duration
	}{
		{"strict", 0, time.Second},
		{"window_2s", 2 * time.Second, 3 * time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupSQL(t, []string{`DROP TABLE IF EXISTS s2_kv`},
				`CREATE TABLE s2_kv (id int PRIMARY KEY, v text NOT NULL)`,
				`INSERT INTO s2_kv VALUES (1, 'v0'), (2, 'other')`)
			e := startProxy(t, opts{maxStale: tc.window})
			e.waitCacheable(t, "s2_kv")
			a := admin(t)
			for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
				pc := e.connect(t, mode)
				for round := 1; round <= 3; round++ {
					sql := "SELECT v FROM s2_kv WHERE id = $1"
					cur := scalar(t, a, sql, 1)
					if got := e.untilHit(t, pc, sql, 1); got.Rows[0] != fmt.Sprintf("%q", cur) {
						t.Fatalf("warm read: got %v want %q", got, cur)
					}
					next := fmt.Sprintf("v-%s-%d", modeName(mode), round)
					mustExec(t, a, "UPDATE s2_kv SET v = $1 WHERE id = 1", next)
					start := time.Now()
					var seen time.Duration = -1
					for time.Since(start) < tc.bound+2*time.Second {
						r := q(t, pc, sql, 1)
						if r.Err == "" && len(r.Rows) == 1 && r.Rows[0] == fmt.Sprintf("%q", next) {
							seen = time.Since(start)
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
					switch {
					case seen < 0:
						t.Errorf("%s round %d: new value never visible within %s", modeName(mode), round, tc.bound+2*time.Second)
					case seen > tc.bound:
						t.Errorf("%s round %d: new value visible after %s, bound %s", modeName(mode), round, seen, tc.bound)
					default:
						t.Logf("%s round %d: visible after %s", modeName(mode), round, seen.Round(time.Millisecond))
					}
				}
			}
		})
	}
}

// Scenario 3: read-your-writes, including writes the SQL text doesn't name.
func TestReadYourWrites(t *testing.T) {
	setupSQL(t, []string{
		`DROP VIEW IF EXISTS s3_view`,
		`DROP TABLE IF EXISTS s3_t, s3_src, s3_counter, s3_child, s3_parent, s3_base CASCADE`,
		`DROP FUNCTION IF EXISTS s3_bump()`,
	},
		`CREATE TABLE s3_t (id int PRIMARY KEY, v int NOT NULL)`,
		`INSERT INTO s3_t VALUES (1, 0)`,
		`CREATE TABLE s3_src (id int PRIMARY KEY, v int)`,
		`CREATE TABLE s3_counter (id int PRIMARY KEY, n int NOT NULL)`,
		`INSERT INTO s3_counter VALUES (1, 0)`,
		`CREATE FUNCTION s3_bump() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN UPDATE s3_counter SET n = n + 1 WHERE id = 1; RETURN NEW; END $$`,
		`CREATE TRIGGER s3_src_ins AFTER INSERT ON s3_src FOR EACH ROW EXECUTE FUNCTION s3_bump()`,
		`CREATE TABLE s3_parent (id int PRIMARY KEY)`,
		`CREATE TABLE s3_child (id int PRIMARY KEY, parent_id int NOT NULL REFERENCES s3_parent(id) ON DELETE CASCADE)`,
		`INSERT INTO s3_parent SELECT g FROM generate_series(1, 100) g`,
		`INSERT INTO s3_child SELECT g, (g % 100) + 1 FROM generate_series(1, 1000) g`,
		`CREATE TABLE s3_base (id int PRIMARY KEY, v int NOT NULL, visible bool NOT NULL DEFAULT true)`,
		`INSERT INTO s3_base VALUES (1, 0)`,
		`CREATE VIEW s3_view AS SELECT id, v FROM s3_base WHERE visible`,
	)
	e := startProxy(t, opts{maxStale: 2 * time.Second})
	e.waitCacheable(t, "s3_t", "s3_counter", "s3_child", "s3_base")
	a := admin(t)

	type rywCase struct {
		name  string
		prime string // direct no-op write so the session's own write lands inside the window
		read  func(i int) (string, []any)
		write func(i int) (string, []any)
		want  func(i int) string // expected first column after the write
	}
	cases := []rywCase{
		{
			name:  "direct_update",
			prime: "UPDATE s3_t SET v = v WHERE id = 1",
			read:  func(int) (string, []any) { return "SELECT v FROM s3_t WHERE id = $1", []any{1} },
			write: func(int) (string, []any) { return "UPDATE s3_t SET v = v + 1 WHERE id = $1", []any{1} },
		},
		{
			name:  "trigger_on_other_table",
			prime: "UPDATE s3_counter SET n = n WHERE id = 1",
			read:  func(int) (string, []any) { return "SELECT n FROM s3_counter WHERE id = $1", []any{1} },
			write: func(i int) (string, []any) { return "INSERT INTO s3_src VALUES ($1, 0)", []any{i} },
		},
		{
			name:  "on_delete_cascade",
			prime: "UPDATE s3_child SET parent_id = parent_id WHERE id = 1",
			read: func(i int) (string, []any) {
				return "SELECT count(*) FROM s3_child WHERE parent_id = $1", []any{i}
			},
			write: func(i int) (string, []any) { return "DELETE FROM s3_parent WHERE id = $1", []any{i} },
			want:  func(int) string { return "0" },
		},
		{
			name:  "updatable_view",
			prime: "UPDATE s3_base SET v = v WHERE id = 1",
			read:  func(int) (string, []any) { return "SELECT v FROM s3_base WHERE id = $1", []any{1} },
			write: func(i int) (string, []any) { return "UPDATE s3_view SET v = v + 1 WHERE id = $1", []any{1} },
		},
	}
	n := 0
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		for _, tc := range cases {
			n++
			i := n
			t.Run(modeName(mode)+"/"+tc.name, func(t *testing.T) {
				pc := e.connect(t, mode)
				other := e.connect(t, mode)
				dc := direct(t, mode)
				mustExec(t, a, tc.prime)
				time.Sleep(100 * time.Millisecond) // let the prime's bump land so the next one is deferred
				rsql, rargs := tc.read(i)
				before := e.untilHit(t, pc, rsql, rargs...)
				e.untilHit(t, other, rsql, rargs...)
				wsql, wargs := tc.write(i)
				if _, err := pc.Exec(t.Context(), wsql, wargs...); err != nil {
					t.Fatalf("write through proxy: %v", err)
				}
				want := q(t, dc, rsql, rargs...)
				if want.equal(before) {
					t.Fatalf("test setup: write did not change %q (still %v)", rsql, want)
				}
				if tc.want != nil {
					if got := scalar(t, a, "SELECT ("+rsql+")::text", rargs...); got != tc.want(i) {
						t.Fatalf("test setup: direct read %s, expected %s", got, tc.want(i))
					}
				}
				for k := 0; k < 5; k++ {
					if got := q(t, pc, rsql, rargs...); !got.equal(want) {
						t.Errorf("read %d right after own write: got %v want %v", k, got, want)
					}
					time.Sleep(10 * time.Millisecond)
				}
				// The other session may legitimately lag by the window; just record it.
				if got := q(t, other, rsql, rargs...); !got.equal(want) {
					t.Logf("other session still sees the pre-write value inside the window (allowed): %v", got)
				}
			})
		}
	}
}
