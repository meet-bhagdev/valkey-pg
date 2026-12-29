package e2e

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
)

const s5SQL = "SELECT id, name FROM s5 WHERE id = $1"

func setupS5(t *testing.T) *env {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s5`},
		`CREATE TABLE s5 (id int PRIMARY KEY, name text NOT NULL)`,
		`INSERT INTO s5 SELECT g, 'n' || g FROM generate_series(1, 20) g`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s5")
	return e
}

func bindS(stmt string, id int) *pgproto3.Bind {
	return &pgproto3.Bind{PreparedStatement: stmt, ParameterFormatCodes: []int16{0}, Parameters: [][]byte{[]byte(strconv.Itoa(id))}}
}

// warmS5 fills the cache for (s5SQL, id) as an unnamed-statement batch.
func warmS5(t *testing.T, e *env, r *rawConn, id int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h := e.hits()
		out := r.roundTrip(&pgproto3.Parse{Query: s5SQL, ParameterOIDs: []uint32{23}}, bindS("", id), &pgproto3.Execute{}, &pgproto3.Sync{})
		if err := firstErr(out); err != "" {
			t.Fatalf("warm: %s", err)
		}
		if e.hits() > h {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("warm never hit")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// parseS1FromCache sends Parse(S1)+Bind+Execute+Sync as one fully cached batch,
// so S1 exists only in the proxy's registry, and checks that is the case.
func parseS1FromCache(t *testing.T, e *env, r *rawConn, id int) {
	t.Helper()
	warmS5(t, e, r, id)
	h := e.hits()
	out := r.roundTrip(&pgproto3.Parse{Name: "s1", Query: s5SQL, ParameterOIDs: []uint32{23}}, bindS("s1", id), &pgproto3.Execute{}, &pgproto3.Sync{})
	if err := firstErr(out); err != "" {
		t.Fatalf("Parse(S1) batch: %s", err)
	}
	if e.hits() != h+1 {
		t.Fatalf("Parse(S1) batch was not served from cache (hits %d -> %d): %v", h, e.hits(), out)
	}
	if count(out, "DataRow") != 1 {
		t.Fatalf("Parse(S1) batch: %v", out)
	}
	// A fully served batch never reaches the primary, so s1 now exists only in
	// the proxy. (Checking pg_prepared_statements here would itself be a
	// simple Query, which materializes s1 first.)
}

func wantRow(t *testing.T, out []bmsg, id int) {
	t.Helper()
	if err := firstErr(out); err != "" {
		t.Fatalf("error: %s (all: %v)", err, out)
	}
	for _, m := range out {
		if m.kind == "DataRow" {
			if string(m.vals[0]) != strconv.Itoa(id) || string(m.vals[1]) != "n"+strconv.Itoa(id) {
				t.Fatalf("wrong row %v, want id %d", m, id)
			}
			return
		}
	}
	t.Fatalf("no DataRow in %v", out)
}

// Scenario 5: a statement that exists only in the proxy (parsed in a fully
// cached batch) must work when Postgres needs it.
func TestStatementsOnlyInCache(t *testing.T) {
	e := setupS5(t)
	t.Run("sql_execute", func(t *testing.T) {
		r := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
		parseS1FromCache(t, e, r, 5)
		wantRow(t, r.roundTrip(&pgproto3.Query{String: "EXECUTE s1(5)"}), 5)
		// And still usable through the extended protocol afterwards (miss).
		wantRow(t, r.roundTrip(bindS("s1", 11), &pgproto3.Execute{}, &pgproto3.Sync{}), 11)
	})
	t.Run("sql_deallocate", func(t *testing.T) {
		r := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
		parseS1FromCache(t, e, r, 5)
		out := r.roundTrip(&pgproto3.Query{String: "DEALLOCATE s1"})
		if err := firstErr(out); err != "" {
			t.Fatalf("DEALLOCATE S1: %s", err)
		}
		// Re-preparing the name after DEALLOCATE must work, hit or miss.
		wantRow(t, r.roundTrip(&pgproto3.Parse{Name: "s1", Query: s5SQL, ParameterOIDs: []uint32{23}}, bindS("s1", 12), &pgproto3.Execute{}, &pgproto3.Sync{}), 12)
		wantRow(t, r.roundTrip(bindS("s1", 13), &pgproto3.Execute{}, &pgproto3.Sync{}), 13)
	})
	t.Run("bind_on_miss", func(t *testing.T) {
		r := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
		parseS1FromCache(t, e, r, 5)
		m := e.misses()
		wantRow(t, r.roundTrip(bindS("s1", 6), &pgproto3.Describe{ObjectType: 'P'}, &pgproto3.Execute{}, &pgproto3.Sync{}), 6)
		if e.misses() == m {
			t.Errorf("expected a miss")
		}
		wantRow(t, r.roundTrip(bindS("s1", 5), &pgproto3.Execute{}, &pgproto3.Sync{}), 5)
	})
}

// SQL that names a cache-only statement without starting with EXECUTE.
func TestStatementsOnlyInCacheSQLForms(t *testing.T) {
	e := setupS5(t)
	for _, sql := range []string{"/* app=web */ EXECUTE s1(5)", "EXPLAIN EXECUTE s1(5)", "SELECT 1; EXECUTE s1(5)"} {
		t.Run(sql, func(t *testing.T) {
			r := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
			parseS1FromCache(t, e, r, 5)
			if err := firstErr(r.roundTrip(&pgproto3.Query{String: sql})); err != "" {
				t.Errorf("%q: %s (Postgres accepts it on a direct connection)", sql, err)
			}
		})
	}
}

// Scenario 5, COPY case: COPY TO STDOUT switches the session to passthrough.
// Cache-only statements must be prepared on the primary before the COPY
// starts, never while the primary is streaming it.
func TestStatementsOnlyInCacheCopy(t *testing.T) {
	e := setupS5(t)
	t.Run("raw_named_S1", func(t *testing.T) {
		r := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
		parseS1FromCache(t, e, r, 5)
		r.send(&pgproto3.Query{String: "COPY (SELECT id, name FROM s5 ORDER BY id) TO STDOUT"})
		out, err := r.recv(5 * time.Second)
		if err != nil {
			t.Fatalf("COPY: %v after %v", err, out)
		}
		if count(out, "CopyData") != 20 || firstErr(out) != "" {
			t.Errorf("COPY TO STDOUT: got %d CopyData rows, want 20; messages %v", count(out, "CopyData"), kinds(out))
		}
		r.send(bindS("s1", 7), &pgproto3.Execute{}, &pgproto3.Sync{})
		out, err = r.recv(5 * time.Second)
		if err != nil {
			t.Fatalf("Bind(S1) after COPY: %v after %v", err, kinds(out))
		}
		wantRow(t, out, 7)
	})
	t.Run("pgx_exec_mode_copy_to", func(t *testing.T) {
		c := e.connect(t, pgx.QueryExecModeExec)
		e.untilHit(t, c, s5SQL, 3) // leaves the unnamed statement only in the proxy
		var buf bytes.Buffer
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tag, err := c.PgConn().CopyTo(ctx, &buf, "COPY (SELECT id, name FROM s5 ORDER BY id) TO STDOUT")
		if err != nil {
			t.Fatalf("CopyTo: %v", err)
		}
		if lines := strings.Count(buf.String(), "\n"); lines != 20 || tag.String() != "COPY 20" {
			t.Errorf("pgx CopyTo through the proxy returned %d lines and tag %q; want 20 lines and \"COPY 20\"", lines, tag.String())
		}
	})
}

// Scenario 6: a portal's RowDescription from one statement must never be
// stored with another statement's result.
func TestPortalDescriptionReuse(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s6a, s6b`},
		`CREATE TABLE s6a (id int PRIMARY KEY, name text NOT NULL)`,
		`CREATE TABLE s6b (id int PRIMARY KEY, price numeric(8,2) NOT NULL, flag bool NOT NULL, extra text)`,
		`INSERT INTO s6a VALUES (1, 'alpha')`,
		`INSERT INTO s6b VALUES (1, 9.99, true, 'x')`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s6a", "s6b")
	sql1 := "SELECT id, name FROM s6a WHERE id = $1"
	sql2 := "SELECT price, flag, extra FROM s6b WHERE id = $1"
	want1 := []string{"id", "name"}
	want2 := []string{"price", "flag", "extra"}
	same := func(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

	r1 := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
	out := r1.roundTrip(&pgproto3.Parse{Name: "s1", Query: sql1, ParameterOIDs: []uint32{23}},
		&pgproto3.Parse{Name: "S2", Query: sql2, ParameterOIDs: []uint32{23}}, &pgproto3.Sync{})
	if err := firstErr(out); err != "" {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		out := r1.roundTrip(bindS("s1", 1), &pgproto3.Describe{ObjectType: 'P'}, &pgproto3.Execute{},
			bindS("S2", 1), &pgproto3.Execute{}, &pgproto3.Sync{})
		if err := firstErr(out); err != "" {
			t.Fatal(err)
		}
		var rds [][]string
		var cols []int
		for _, m := range out {
			switch m.kind {
			case "RowDescription":
				rds = append(rds, m.fields)
			case "DataRow":
				cols = append(cols, len(m.vals))
			}
		}
		if len(rds) != 1 || !same(rds[0], want1) || len(cols) != 2 || cols[0] != 2 || cols[1] != 3 {
			t.Fatalf("batch %d: RowDescriptions %v, DataRow widths %v; messages %v", i, rds, cols, kinds(out))
		}
		time.Sleep(10 * time.Millisecond)
	}

	check := func(t *testing.T, r *rawConn, stmt string, msgs ...pgproto3.FrontendMessage) {
		for i := 0; i < 6; i++ {
			out := r.roundTrip(msgs...)
			if err := firstErr(out); err != "" {
				t.Fatal(err)
			}
			for _, m := range out {
				if m.kind == "RowDescription" && !same(m.fields, want2) {
					t.Fatalf("%s try %d: RowDescription %v, want %v", stmt, i, m.fields, want2)
				}
				if m.kind == "DataRow" && len(m.vals) != 3 {
					t.Fatalf("%s try %d: DataRow width %d", stmt, i, len(m.vals))
				}
			}
			if count(out, "RowDescription") != 1 {
				t.Fatalf("%s try %d: %v", stmt, i, kinds(out))
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Run("later_client_named", func(t *testing.T) {
		r2 := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
		out := r2.roundTrip(&pgproto3.Parse{Name: "S2x", Query: sql2, ParameterOIDs: []uint32{23}}, &pgproto3.Sync{})
		if err := firstErr(out); err != "" {
			t.Fatal(err)
		}
		check(t, r2, "S2x", bindS("S2x", 1), &pgproto3.Describe{ObjectType: 'P'}, &pgproto3.Execute{}, &pgproto3.Sync{})
	})
	t.Run("later_client_unnamed", func(t *testing.T) {
		r3 := newRaw(t, e.connect(t, pgx.QueryExecModeCacheStatement))
		check(t, r3, "unnamed", &pgproto3.Parse{Query: sql2, ParameterOIDs: []uint32{23}}, bindS("", 1),
			&pgproto3.Describe{ObjectType: 'P'}, &pgproto3.Execute{}, &pgproto3.Sync{})
	})
	t.Run("pgx_modes", func(t *testing.T) {
		for _, mode := range allModes {
			pc := e.connect(t, mode)
			dc := direct(t, mode)
			want := q(t, dc, sql2, 1)
			for i := 0; i < 4; i++ {
				if got := q(t, pc, sql2, 1); !got.equal(want) {
					t.Fatalf("%s: got %v want %v", modeName(mode), got, want)
				}
			}
		}
	})
}

// Scenario 7: a 5,000-query pipeline of ~1 KB results must not hang.
func TestLargePipeline(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s7`},
		`CREATE TABLE s7 (id int PRIMARY KEY, payload text NOT NULL)`,
		`INSERT INTO s7 SELECT g, repeat(md5(g::text), 30) FROM generate_series(1, 1000) g`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s7")
	payload := func(id int) string {
		h := md5.Sum([]byte(strconv.Itoa(id)))
		return strings.Repeat(hex.EncodeToString(h[:]), 30)
	}
	cacheable := "SELECT id, payload FROM s7 WHERE id = $1"
	volatile := "SELECT id, payload FROM s7 WHERE id = $1 AND clock_timestamp() IS NOT NULL"
	const n = 5000
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeCacheDescribe, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		t.Run(modeName(mode), func(t *testing.T) {
			c := e.connect(t, mode)
			rounds := []struct {
				name  string
				mixed bool
			}{{"mixed", true}, {"cacheable_fill", false}, {"cacheable_hit", false}, {"mixed_again", true}}
			for _, rd := range rounds {
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				b := &pgx.Batch{}
				ids := make([]int, n)
				for i := 0; i < n; i++ {
					ids[i] = (i*7)%1000 + 1
					if rd.mixed && i%3 == 0 {
						b.Queue(volatile, ids[i])
					} else {
						b.Queue(cacheable, ids[i])
					}
				}
				h0 := e.hits()
				start := time.Now()
				br := c.SendBatch(ctx, b)
				bad := 0
				for i := 0; i < n; i++ {
					var id int
					var p string
					if err := br.QueryRow().Scan(&id, &p); err != nil {
						cancel()
						t.Fatalf("%s: result %d: %v (after %s)", rd.name, i, err, time.Since(start))
					}
					if id != ids[i] || p != payload(ids[i]) {
						bad++
					}
				}
				if err := br.Close(); err != nil {
					t.Fatalf("%s: close: %v", rd.name, err)
				}
				cancel()
				if bad > 0 {
					t.Errorf("%s: %d wrong results", rd.name, bad)
				}
				t.Logf("%s: %d queries in %s, hits +%d, fills %d, dropped or failed fills %d", rd.name, n, time.Since(start).Round(time.Millisecond),
					e.hits()-h0, e.Srv.C.Get("fills"), e.Srv.C.Get("fill_errors"))
				time.Sleep(300 * time.Millisecond) // let async fills land
			}
		})
	}
}
