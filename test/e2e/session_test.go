package e2e

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

const s4Cleanup = `DROP SCHEMA IF EXISTS s4a, s4b CASCADE`

func setupS4(t *testing.T) *env {
	setupSQL(t, []string{s4Cleanup},
		`CREATE SCHEMA s4a`, `CREATE SCHEMA s4b`,
		`CREATE TABLE s4a.s4t (id int PRIMARY KEY, name text NOT NULL)`,
		`CREATE TABLE s4b.s4t (id int PRIMARY KEY, name text NOT NULL)`,
		`INSERT INTO s4a.s4t VALUES (1, 'a1'), (2, 'a2')`,
		`INSERT INTO s4b.s4t VALUES (1, 'b1')`,
	)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s4t")
	return e
}

// expectRows checks the session sees exactly the given names from s4t, a few times.
func expectNames(t *testing.T, c *pgx.Conn, label string, want ...string) {
	t.Helper()
	for i := 0; i < 4; i++ {
		r := q(t, c, "SELECT name FROM s4t ORDER BY id")
		if r.Err != "" {
			t.Fatalf("%s: %s", label, r.Err)
		}
		got := []string{}
		for _, row := range r.Rows {
			got = append(got, row[1:len(row)-1])
		}
		if len(got) != len(want) {
			t.Fatalf("%s (try %d): got %v want %v", label, i, got, want)
		}
		for k := range got {
			if got[k] != want[k] {
				t.Fatalf("%s (try %d): got %v want %v", label, i, got, want)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Scenario 4a: search_path via SET and via startup options never leaks rows
// between schemas through the cache.
func TestSessionIsolationSearchPath(t *testing.T) {
	e := setupS4(t)
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeExec, pgx.QueryExecModeSimpleProtocol} {
		t.Run(modeName(mode), func(t *testing.T) {
			sa := e.connect(t, mode)
			mustExec(t, sa, "SET search_path = s4a")
			e.untilHit(t, sa, "SELECT name FROM s4t ORDER BY id")
			expectNames(t, sa, "SET s4a", "a1", "a2")

			sb := e.connect(t, mode)
			mustExec(t, sb, "SET search_path = s4b")
			expectNames(t, sb, "SET s4b", "b1")
			e.untilHit(t, sb, "SELECT name FROM s4t ORDER BY id")
			expectNames(t, sb, "SET s4b after hit", "b1")

			ob := connectCfg(t, e.config(t, mode, "options='-c search_path=s4b'"))
			expectNames(t, ob, "options s4b", "b1")
			e.untilHit(t, ob, "SELECT name FROM s4t ORDER BY id")
			expectNames(t, ob, "options s4b after hit", "b1")

			oa := connectCfg(t, e.config(t, mode, "options='-c search_path=s4a'"))
			expectNames(t, oa, "options s4a", "a1", "a2")

			// One session switching back and forth.
			sw := e.connect(t, mode)
			for i := 0; i < 3; i++ {
				mustExec(t, sw, "SET search_path = s4b")
				expectNames(t, sw, "switch to s4b", "b1")
				mustExec(t, sw, "SET search_path = s4a")
				expectNames(t, sw, "switch to s4a", "a1", "a2")
			}
			// RESET returns to the startup value, not to the other schema.
			mustExec(t, ob, "SET search_path = s4a")
			expectNames(t, ob, "options s4b then SET s4a", "a1", "a2")
			mustExec(t, ob, "RESET search_path")
			expectNames(t, ob, "options s4b then RESET", "b1")
			expectNames(t, sa, "SET s4a re-check", "a1", "a2")
		})
	}
}

// Scenario 4b: a SET inside a transaction that rolls back.
func TestSessionIsolationRolledBackSet(t *testing.T) {
	e := setupS4(t)
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		t.Run(modeName(mode), func(t *testing.T) {
			warm := e.connect(t, mode)
			mustExec(t, warm, "SET search_path = s4b")
			e.untilHit(t, warm, "SELECT name FROM s4t ORDER BY id")

			c := e.connect(t, mode)
			mustExec(t, c, "SET search_path = s4a")
			e.untilHit(t, c, "SELECT name FROM s4t ORDER BY id")
			mustExec(t, c, "BEGIN")
			mustExec(t, c, "SET search_path = s4b")
			expectNames(t, c, "inside tx after SET s4b", "b1")
			mustExec(t, c, "ROLLBACK")
			expectNames(t, c, "after ROLLBACK", "a1", "a2")

			// Same with a savepoint rollback.
			mustExec(t, c, "BEGIN")
			mustExec(t, c, "SAVEPOINT sp")
			mustExec(t, c, "SET search_path = s4b")
			mustExec(t, c, "ROLLBACK TO SAVEPOINT sp")
			mustExec(t, c, "COMMIT")
			expectNames(t, c, "after ROLLBACK TO SAVEPOINT", "a1", "a2")

			// SET in an implicit transaction that fails later in the same batch.
			d := e.connect(t, mode)
			mustExec(t, d, "SET search_path = s4a")
			e.untilHit(t, d, "SELECT name FROM s4t ORDER BY id")
			b := &pgx.Batch{}
			b.Queue("SET search_path = s4b")
			b.Queue("SELECT 1/0")
			if err := d.SendBatch(t.Context(), b).Close(); err == nil {
				t.Fatalf("expected division by zero")
			}
			expectNames(t, d, "after failed batch with SET", "a1", "a2")
			// And a SET in a transaction that commits.
			mustExec(t, d, "BEGIN")
			mustExec(t, d, "SET search_path = s4b")
			mustExec(t, d, "COMMIT")
			expectNames(t, d, "after committed SET s4b", "b1")
		})
	}
}

// Scenario 4c: a temp table that shadows a cached table name.
func TestSessionIsolationTempTable(t *testing.T) {
	e := setupS4(t)
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeSimpleProtocol} {
		t.Run(modeName(mode), func(t *testing.T) {
			other := e.connect(t, mode)
			mustExec(t, other, "SET search_path = s4a")
			e.untilHit(t, other, "SELECT name FROM s4t ORDER BY id")

			x := e.connect(t, mode)
			mustExec(t, x, "SET search_path = s4a")
			e.untilHit(t, x, "SELECT name FROM s4t ORDER BY id")
			mustExec(t, x, "CREATE TEMP TABLE s4t (id int PRIMARY KEY, name text)")
			mustExec(t, x, "INSERT INTO s4t VALUES (1, 'temp1')")
			deadline := time.Now().Add(3 * time.Second) // past the catalog refresh after the DDL flush
			for time.Now().Before(deadline) {
				expectNames(t, x, "temp session", "temp1")
				expectNames(t, other, "other session", "a1", "a2")
			}
			e.untilHit(t, other, "SELECT name FROM s4t ORDER BY id")
			expectNames(t, x, "temp session after other hit", "temp1")
		})
	}
}

// Temp-table shadowing through forms other than CREATE TEMP TABLE:
// SELECT ... INTO TEMP and CREATE TABLE pg_temp.x.
func TestSessionIsolationTempTableVariants(t *testing.T) {
	e := setupS4(t)
	variants := []struct{ name, ddl string }{
		{"select_into_temp", "SELECT 1 AS id, 'temp1'::text AS name INTO TEMP TABLE s4t"},
		{"create_table_pg_temp", "CREATE TABLE pg_temp.s4t AS SELECT 1 AS id, 'temp1'::text AS name"},
	}
	for _, v := range variants {
		t.Run(v.name, func(t *testing.T) {
			other := e.connect(t, pgx.QueryExecModeSimpleProtocol)
			mustExec(t, other, "SET search_path = s4a")
			x := e.connect(t, pgx.QueryExecModeSimpleProtocol)
			mustExec(t, x, "SET search_path = s4a")
			mustExec(t, x, v.ddl)
			expectNames(t, x, "temp session right after DDL", "temp1")
			deadline := time.Now().Add(4 * time.Second)
			for time.Now().Before(deadline) {
				expectNames(t, other, "other session", "a1", "a2")
				expectNames(t, x, "temp session", "temp1")
			}
		})
	}
}

// SET ... FROM CURRENT is recorded as a constant placeholder instead of the
// value. Postgres 18 reports search_path in ParameterStatus, which keeps the
// fingerprints apart; on older primaries only the SET history would.
func TestSessionIsolationSetFromCurrent(t *testing.T) {
	e := setupS4(t)
	p := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, p, "SET search_path = s4a")
	mustExec(t, p, "SET search_path FROM CURRENT")
	t.Logf("server reports search_path in ParameterStatus: %q", p.PgConn().ParameterStatus("search_path"))
	e.untilHit(t, p, "SELECT name FROM s4t ORDER BY id")
	expectNames(t, p, "s4a FROM CURRENT", "a1", "a2")

	qc := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, qc, "SET search_path = s4b")
	mustExec(t, qc, "SET search_path FROM CURRENT")
	expectNames(t, qc, "s4b FROM CURRENT", "b1")
}

// RESET ALL does not reset ROLE in Postgres (GUC_NO_RESET_ALL), so the role
// must stay in the session fingerprint; otherwise a role without privileges
// is served rows cached for a role that has them.
func TestSessionIsolationResetAllKeepsRole(t *testing.T) {
	needMembership(t, "pg_read_all_data", "pg_monitor")
	e := setupS4(t)
	sql := "SELECT name FROM s4a.s4t ORDER BY id"
	reader := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, reader, "SET ROLE pg_read_all_data")
	mustExec(t, reader, "RESET ALL")
	if got := scalar(t, reader, "SELECT current_user::text"); got != "pg_read_all_data" {
		t.Fatalf("test setup: RESET ALL changed role to %s", got)
	}
	e.untilHit(t, reader, sql)

	dc := direct(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, dc, "SET ROLE pg_monitor")
	mustExec(t, dc, "RESET ALL")
	want := q(t, dc, sql)
	if want.Err == "" {
		t.Fatalf("test setup: pg_monitor can read s4a.s4t directly: %v", want)
	}

	mon := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, mon, "SET ROLE pg_monitor")
	mustExec(t, mon, "RESET ALL")
	if got := q(t, mon, sql); !got.equal(want) {
		t.Errorf("pg_monitor after RESET ALL through the proxy: got %v, direct Postgres says %v", got, want)
	}
}

// SET x FROM CURRENT must not collapse sessions with different effective
// values onto one fingerprint. search_path is also reported by Postgres 18;
// extra_float_digits is not, so only the SET history keeps them apart.
func TestSessionIsolationSetFromCurrentUnreported(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s4f`},
		`CREATE TABLE s4f (id int PRIMARY KEY, f float8 NOT NULL)`,
		`INSERT INTO s4f VALUES (1, 0.1::float8 + 0.2::float8)`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s4f")
	sql := "SELECT f FROM s4f WHERE id = 1"
	p := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, p, "SET extra_float_digits = 0")
	mustExec(t, p, "SET extra_float_digits FROM CURRENT")
	e.untilHit(t, p, sql)

	dc := direct(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, dc, "SET extra_float_digits = 3")
	want := q(t, dc, sql)
	qc := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	mustExec(t, qc, "SET extra_float_digits = 3")
	mustExec(t, qc, "SET extra_float_digits FROM CURRENT")
	if got := q(t, qc, sql); !got.equal(want) {
		t.Errorf("extra_float_digits=3 session got %v, Postgres returns %v (served the extra_float_digits=0 entry)", got, want)
	}
}
