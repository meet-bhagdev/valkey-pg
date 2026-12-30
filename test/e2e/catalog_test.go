package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
)

func published(t *testing.T, a *pgx.Conn, pub, table string) bool {
	t.Helper()
	return scalar(t, a, "SELECT (count(*) > 0)::text FROM pg_publication_tables WHERE pubname = $1 AND tablename = $2", pub, table) == "true"
}

// tryUpdate runs an UPDATE directly on Postgres and returns the error text, or "".
func tryUpdate(a *pgx.Conn, sql string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.Exec(ctx, sql); err != nil {
		return errCode(err)
	}
	return ""
}

// waitUpdatable polls an UPDATE on the primary until it succeeds.
func waitUpdatable(t *testing.T, a *pgx.Conn, sql string, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	last := ""
	for time.Since(start) < within {
		if last = tryUpdate(a, sql); last == "" {
			return time.Since(start)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%q still failing after %s: %s", sql, within, last)
	return 0
}

// Scenario 8: never publish a table without a replica identity; unpublish one
// that loses its primary key.
func TestPublicationSafety(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s8_nopk, s8_pk, s8_late_nopk`},
		`CREATE TABLE s8_nopk (id int, v int)`,
		`INSERT INTO s8_nopk VALUES (1, 1)`,
		`CREATE TABLE s8_pk (id int PRIMARY KEY, v int)`,
		`INSERT INTO s8_pk VALUES (1, 1)`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s8_pk")
	a := admin(t)
	if published(t, a, e.Pub, "s8_nopk") {
		t.Errorf("table without a primary key was published")
	}
	if !published(t, a, e.Pub, "s8_pk") {
		t.Errorf("table with a primary key was not published")
	}
	if err := tryUpdate(a, "UPDATE s8_nopk SET v = v + 1"); err != "" {
		t.Errorf("UPDATE on table without PK failed: %s", err)
	}
	if ok, why := e.St.TableCacheable("s8_nopk"); ok || why != "no_primary_key" {
		t.Errorf("s8_nopk cacheable=%v reason=%q", ok, why)
	}

	// A no-PK table created while the proxy runs.
	mustExec(t, a, "CREATE TABLE s8_late_nopk (id int, v int)")
	mustExec(t, a, "INSERT INTO s8_late_nopk VALUES (1, 1)")
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		if published(t, a, e.Pub, "s8_late_nopk") {
			t.Fatalf("late table without a primary key was published")
		}
		if err := tryUpdate(a, "UPDATE s8_late_nopk SET v = v + 1"); err != "" {
			t.Fatalf("UPDATE on late table without PK failed: %s", err)
		}
		time.Sleep(200 * time.Millisecond)
	}

	// A published table loses its primary key.
	mustExec(t, a, "ALTER TABLE s8_pk DROP CONSTRAINT s8_pk_pkey")
	// The event trigger unpublishes the table in the DDL's own transaction,
	// so the very next UPDATE must work, not only after the catalog loop.
	t.Run("unpublished_in_ddl_transaction", func(t *testing.T) {
		needDDLTrigger(t, e.St)
		if err := tryUpdate(a, "UPDATE s8_pk SET v = v + 1"); err != "" {
			t.Errorf("UPDATE right after DROP CONSTRAINT failed (%s): the event trigger did not unpublish the table in the same transaction", err)
		}
	})
	took := waitUpdatable(t, a, "UPDATE s8_pk SET v = v + 1", 15*time.Second)
	t.Logf("UPDATE works again %s after the primary key was dropped", took.Round(time.Millisecond))
	if err := tryUpdate(a, "DELETE FROM s8_pk WHERE id = 99"); err != "" {
		t.Errorf("DELETE after unpublish: %s", err)
	}
	waitFor(t, 5*time.Second, "s8_pk leaves the publication", func() bool { return !published(t, a, e.Pub, "s8_pk") })
}

// A DEFERRABLE primary key cannot be a replica identity, but the catalog
// check only looks at indisprimary, so the table is published.
func TestRegression_DeferrablePrimaryKeyPublished(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s8_def`},
		`CREATE TABLE s8_def (id int PRIMARY KEY DEFERRABLE INITIALLY IMMEDIATE, v int)`,
		`INSERT INTO s8_def VALUES (1, 1)`)
	e := startProxy(t, opts{})
	a := admin(t)
	time.Sleep(500 * time.Millisecond)
	if published(t, a, e.Pub, "s8_def") {
		t.Errorf("table with a DEFERRABLE primary key (no replica identity) was published")
	}
	if err := tryUpdate(a, "UPDATE s8_def SET v = v + 1"); err != "" {
		t.Errorf("UPDATE directly on Postgres fails while the proxy runs: %s", err)
	}
}

// REPLICA IDENTITY USING INDEX keeps relreplident = 'i' after the index is
// dropped, which Postgres treats as NOTHING. The proxy never unpublishes it.
func TestRegression_ReplicaIdentityIndexDropped(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s8_ri`},
		`CREATE TABLE s8_ri (id int PRIMARY KEY, u int NOT NULL, v int)`,
		`CREATE UNIQUE INDEX s8_ri_u ON s8_ri (u)`,
		`ALTER TABLE s8_ri REPLICA IDENTITY USING INDEX s8_ri_u`,
		`INSERT INTO s8_ri VALUES (1, 1, 1)`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s8_ri")
	a := admin(t)
	if !published(t, a, e.Pub, "s8_ri") {
		t.Fatalf("test setup: s8_ri not published")
	}
	if err := tryUpdate(a, "UPDATE s8_ri SET v = v + 1"); err != "" {
		t.Fatalf("test setup: %s", err)
	}
	mustExec(t, a, "DROP INDEX s8_ri_u")
	start := time.Now()
	last := ""
	for time.Since(start) < 15*time.Second {
		if last = tryUpdate(a, "UPDATE s8_ri SET v = v + 1"); last == "" {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Errorf("UPDATE directly on Postgres still fails 15s after the replica identity index was dropped: %s (still published: %v)",
		last, published(t, a, e.Pub, "s8_ri"))
}

// Scenario 9, statement-caching pgx modes: pgx itself holds a description
// from before the DDL, so compare proxy and direct connections in lockstep;
// they must converge to the same answer within about 2s.
func TestDDLChangesShapeCachedStatements(t *testing.T) {
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeCacheStatement, pgx.QueryExecModeCacheDescribe, pgx.QueryExecModeDescribeExec} {
		t.Run(modeName(mode), func(t *testing.T) {
			setupSQL(t, []string{`DROP TABLE IF EXISTS s9c`},
				`CREATE TABLE s9c (id int PRIMARY KEY, name text NOT NULL)`,
				`INSERT INTO s9c VALUES (1, 'one'), (2, 'two')`)
			e := startProxy(t, opts{})
			e.waitCacheable(t, "s9c")
			a := admin(t)
			pc := e.connect(t, mode)
			dc := direct(t, mode)
			sql := "SELECT * FROM s9c WHERE id > $1 ORDER BY id"
			e.untilHit(t, pc, sql, 0)
			q(t, dc, sql, 0)
			mustExec(t, a, "ALTER TABLE s9c ADD COLUMN extra int DEFAULT 7")
			start := time.Now()
			var got, want result
			for time.Since(start) < 2*time.Second {
				got, want = q(t, pc, sql, 0), q(t, dc, sql, 0)
				if got.Err == "" && want.Err == "" && got.equal(want) && len(got.Cols) == 3 {
					t.Logf("converged after %s", time.Since(start).Round(time.Millisecond))
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Errorf("after ADD COLUMN: proxy %v, direct %v", got, want)
		})
	}
}

// Scenario 9: ALTER TABLE ADD COLUMN made directly on Postgres changes the
// shape of SELECT * through the proxy within about 2s.
func TestDDLChangesShape(t *testing.T) {
	for _, mode := range []pgx.QueryExecMode{pgx.QueryExecModeSimpleProtocol, pgx.QueryExecModeExec} {
		t.Run(modeName(mode), func(t *testing.T) {
			setupSQL(t, []string{`DROP TABLE IF EXISTS s9`},
				`CREATE TABLE s9 (id int PRIMARY KEY, name text NOT NULL)`,
				`INSERT INTO s9 VALUES (1, 'one'), (2, 'two')`)
			e := startProxy(t, opts{})
			e.waitCacheable(t, "s9")
			a := admin(t)
			pc := e.connect(t, mode)
			dc := direct(t, mode)
			sql := "SELECT * FROM s9 ORDER BY id"
			if got := e.untilHit(t, pc, sql); len(got.Cols) != 2 {
				t.Fatalf("before DDL: %v", got)
			}
			mustExec(t, a, "ALTER TABLE s9 ADD COLUMN extra int DEFAULT 7")
			start := time.Now()
			for {
				got := q(t, pc, sql)
				if got.Err == "" && len(got.Cols) == 3 {
					if want := q(t, dc, sql); !got.equal(want) {
						t.Fatalf("after DDL: got %v want %v", got, want)
					}
					t.Logf("new shape after %s", time.Since(start).Round(time.Millisecond))
					break
				}
				if time.Since(start) > 2*time.Second {
					t.Fatalf("SELECT * still returns the old shape %s after ADD COLUMN: %v", time.Since(start), got)
				}
				time.Sleep(10 * time.Millisecond)
			}
			// And it caches again under the new shape.
			got := e.untilHit(t, pc, sql)
			if want := q(t, dc, sql); !got.equal(want) {
				t.Fatalf("hit after DDL: got %v want %v", got, want)
			}
		})
	}
}

// Scenario 10: killing the walsender. No stale results while the stream is
// down, bypass:cdc_not_ready is counted, and hits resume after reconnect.
func TestChangeStreamFailure(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s10`},
		`CREATE TABLE s10 (id int PRIMARY KEY, v int NOT NULL)`,
		`INSERT INTO s10 VALUES (1, 0)`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s10")
	a := admin(t)
	pc := e.connect(t, pgx.QueryExecModeCacheStatement)
	sql := "SELECT v::text FROM s10 WHERE id = $1"
	for round := 1; round <= 2; round++ {
		e.untilHit(t, pc, sql, 1)
		slot := e.Logs.lastSlot()
		pid := scalar(t, a, "SELECT active_pid::text FROM pg_replication_slots WHERE slot_name = $1", slot)
		if pid == "NULL" {
			t.Fatalf("no walsender for slot %q", slot)
		}
		if got := scalar(t, a, "SELECT application_name FROM pg_stat_activity WHERE pid = $1::int", pid); got != "valkey-pg-cdc" {
			t.Fatalf("pid %s has application_name %q", pid, got)
		}
		bypass0 := e.Srv.C.Get("bypass:cdc_not_ready")
		mustExec(t, a, "SELECT pg_terminate_backend($1::int)", pid)
		mustExec(t, a, "UPDATE s10 SET v = $1 WHERE id = 1", round)
		waitFor(t, 3*time.Second, "proxy notices the dead stream", func() bool { return !e.St.Ready() })
		want := fmt.Sprintf("%q", fmt.Sprint(round))
		reads := 0
		for !e.St.Ready() {
			r := q(t, pc, sql, 1)
			reads++
			if r.Err != "" || r.Rows[0] != want {
				t.Fatalf("round %d: stale or failed read while the stream is down: %v want %s", round, r, want)
			}
			time.Sleep(20 * time.Millisecond)
			if reads > 1000 {
				t.Fatalf("stream did not reconnect")
			}
		}
		if got := e.Srv.C.Get("bypass:cdc_not_ready") - bypass0; got == 0 && reads > 1 {
			t.Errorf("round %d: %d reads while down but bypass:cdc_not_ready did not move", round, reads)
		}
		if newSlot := e.Logs.lastSlot(); newSlot == slot {
			t.Errorf("round %d: no new slot after reconnect", round)
		}
		r := e.untilHit(t, pc, sql, 1)
		if r.Rows[0] != want {
			t.Fatalf("round %d: after reconnect got %v want %s", round, r, want)
		}
		t.Logf("round %d: %d reads bypassed while down, hits resumed", round, reads)
	}
}

// The change stream goes silent without the TCP connection closing (a network
// stall). The proxy must stop serving cached results within MaxStaleness + 3s
// (State.Ready), long before its 30s reconnect timeout.
func TestSilentChangeStreamBounded(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s10s`},
		`CREATE TABLE s10s (id int PRIMARY KEY, v int NOT NULL)`,
		`INSERT INTO s10s VALUES (1, 0)`)
	st := newStaller(t, fmt.Sprintf("%s:%d", pgHost, pgPort))
	e := startProxy(t, opts{cdcPort: st.port()})
	e.waitCacheable(t, "s10s")
	a := admin(t)
	pc := e.connect(t, pgx.QueryExecModeCacheStatement)
	sql := "SELECT v::text FROM s10s WHERE id = $1"
	e.untilHit(t, pc, sql, 1)
	st.freeze(true)
	defer st.freeze(false)
	time.Sleep(200 * time.Millisecond)
	mustExec(t, a, "UPDATE s10s SET v = 1 WHERE id = 1")
	start := time.Now()
	stale := 0
	for time.Since(start) < 8*time.Second {
		r := q(t, pc, sql, 1)
		if r.Err == "" && r.Rows[0] == `"1"` {
			if time.Since(start) > 3500*time.Millisecond {
				t.Errorf("fresh value only after %s", time.Since(start))
			}
			t.Logf("fresh after %s (%d stale reads), bypass:cdc_not_ready=%d", time.Since(start).Round(time.Millisecond), stale,
				e.Srv.C.Get("bypass:cdc_not_ready"))
			return
		}
		stale++
		time.Sleep(50 * time.Millisecond)
	}
	t.Errorf("strict mode served the pre-write value for %s (%d reads) while the change stream was stalled; ready=%v",
		time.Since(start).Round(time.Millisecond), stale, e.St.Ready())
}

// Cancelling the runner's context while the stream is busy: the next
// ReceiveMessage returns pgconn's "context already done" error, which
// pgconn.Timeout reports as a timeout, so runOnce loops on it (busy, no
// reads) until its 30s silence check instead of returning.
func TestRegression_RunnerSpinsAfterCancel(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s10c`},
		`CREATE TABLE s10c (id int PRIMARY KEY, v int NOT NULL)`,
		`INSERT INTO s10c SELECT g, 0 FROM generate_series(1, 50) g`)
	worst := time.Duration(0)
	for trial := 0; trial < 8 && worst < 3*time.Second; trial++ {
		st := cdc.NewState()
		pub := fmt.Sprintf("valkey_pg_e2e_%s_%d", runID, pubSeq.Add(1))
		r := &cdc.Runner{Cfg: pgCfg(), Pub: pub, St: st, Log: slog.New(&logSink{})}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); r.Run(ctx) }()
		waitFor(t, 20*time.Second, "cdc ready", st.Ready)
		// Keep the stream busy with many small commits.
		stopW := make(chan struct{})
		var wg sync.WaitGroup
		for w := 0; w < 4; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				c, err := pgx.ConnectConfig(context.Background(), directConfig(t, pgx.QueryExecModeSimpleProtocol))
				if err != nil {
					return
				}
				defer c.Close(context.Background())
				for i := 0; ; i++ {
					select {
					case <-stopW:
						return
					default:
					}
					_, _ = c.Exec(context.Background(), fmt.Sprintf("UPDATE s10c SET v = v + 1 WHERE id = %d", (i*4+w)%50+1))
				}
			}(w)
		}
		waitFor(t, 10*time.Second, "commits streaming", func() bool { return st.C.Get("commits") > 200 })
		start := time.Now()
		cancel()
		select {
		case <-done:
		case <-time.After(40 * time.Second):
		}
		took := time.Since(start)
		close(stopW)
		wg.Wait()
		<-done
		if err := cdc.Teardown(context.Background(), pgCfg(), pub); err != nil {
			t.Logf("teardown: %v", err)
		}
		t.Logf("trial %d: Run returned %s after cancel", trial, took.Round(time.Millisecond))
		if took > worst {
			worst = took
		}
	}
	if worst > 3*time.Second {
		t.Errorf("Runner.Run took up to %s to return after its context was cancelled while the stream was busy", worst.Round(time.Millisecond))
	}
}

// DDL from a session with session_replication_role = replica (pg_restore
// --disable-triggers, AWS DMS and other replication tools set it) does not
// fire the valkey_pg_ddl event trigger, which is created with the default ENABLE
// (origin only). The cache never learns about the change.
func TestRegression_DDLUnderReplicaRoleNotSeen(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s9r`},
		`CREATE TABLE s9r (id int PRIMARY KEY, name text NOT NULL)`,
		`INSERT INTO s9r VALUES (1, 'one')`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s9r")
	pc := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	dc := direct(t, pgx.QueryExecModeSimpleProtocol)
	sql := "SELECT * FROM s9r ORDER BY id"
	e.untilHit(t, pc, sql)
	tool := direct(t, pgx.QueryExecModeSimpleProtocol)
	if _, err := tool.Exec(context.Background(), "SET session_replication_role = replica"); err != nil {
		if strings.HasPrefix(errCode(err), "42501") {
			t.Skipf("role %s may not SET session_replication_role (superuser, or GRANT SET ON PARAMETER from PostgreSQL 15): %v", dbUser, err)
		}
		t.Fatal(err)
	}
	mustExec(t, tool, "ALTER TABLE s9r ADD COLUMN extra int DEFAULT 7")
	time.Sleep(3 * time.Second)
	want := q(t, dc, sql)
	if got := q(t, pc, sql); !got.equal(want) {
		t.Errorf("3s after ADD COLUMN under session_replication_role=replica: proxy %v, direct %v", got, want)
	}
}

// runOnce closes the meta connection in a defer while the catalogLoop
// goroutine it started may still be using it (or has used it with no
// happens-before edge back to runOnce): defers run conn.Close, meta.Close,
// then cancel, and nothing waits for catalogLoop to exit. Detected under -race
// once catalogLoop has refreshed at least once.
func TestRegression_CatalogLoopRacesMetaClose(t *testing.T) {
	setupSQL(t, nil)
	for trial := 0; trial < 3; trial++ {
		st := cdc.NewState()
		pub := fmt.Sprintf("valkey_pg_e2e_%s_%d", runID, pubSeq.Add(1))
		r := &cdc.Runner{Cfg: pgCfg(), Pub: pub, St: st, Log: slog.New(&logSink{})}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); r.Run(ctx) }()
		waitFor(t, 20*time.Second, "cdc ready", st.Ready)
		for i := 0; i < 3; i++ {
			st.TableCacheable(fmt.Sprintf("s10r_unknown_%d", i)) // unknown table: refresh on the meta connection
			time.Sleep(1100 * time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(45 * time.Second):
			t.Fatalf("runner did not stop")
		}
		if err := cdc.Teardown(context.Background(), pgCfg(), pub); err != nil {
			t.Logf("teardown: %v", err)
		}
	}
}

// Teardown of one replica keeps the event trigger that another replica of the
// same database still relies on. (Regression: after the rename the "other
// publications" check matched 'valkey-pg\_%', which never matches, so the
// first teardown always dropped the shared trigger.)
func TestRegression_TeardownKeepsSharedTrigger(t *testing.T) {
	a := admin(t)
	start := func(pub string) {
		st := cdc.NewState()
		r := &cdc.Runner{Cfg: pgCfg(), Pub: pub, St: st, Log: slog.New(&logSink{})}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); r.Run(ctx) }()
		waitFor(t, 20*time.Second, "cdc ready for "+pub, st.Ready)
		cancel()
		<-done
	}
	pubA := fmt.Sprintf("valkey_pg_e2e_%s_%d", runID, pubSeq.Add(1))
	pubB := fmt.Sprintf("valkey_pg_e2e_%s_%d", runID, pubSeq.Add(1))
	start(pubA)
	start(pubB)
	t.Cleanup(func() {
		_ = cdc.Teardown(context.Background(), pgCfg(), pubB)
		_ = cdc.Teardown(context.Background(), pgCfg(), pubA) // already gone unless the test skips or fails early
	})
	if n := scalar(t, a, `SELECT count(*)::text FROM pg_event_trigger WHERE evtname = 'valkey_pg_ddl'`); n != "1" {
		t.Skipf("no valkey_pg_ddl event trigger in %s: role %s cannot create event triggers (superuser, or rds_superuser on RDS)", dbName, dbUser)
	}
	if err := cdc.Teardown(context.Background(), pgCfg(), pubA); err != nil {
		t.Fatalf("teardown %s: %v", pubA, err)
	}
	var n int
	if err := a.QueryRow(context.Background(), `SELECT count(*) FROM pg_event_trigger WHERE evtname = 'valkey_pg_ddl'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("tearing down %s dropped the shared event trigger while %s still exists", pubA, pubB)
	}
}

// Without the DDL event trigger (a role that can't create one, for example a
// non-superuser on self-managed Postgres) the proxy says so in its log and
// status, and still finds schema changes and lost replica identities by
// polling the catalog: within about a second, not after the TTL.
func TestNoDDLTriggerDegradesSafely(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s9n, s9n_moved`},
		`CREATE TABLE s9n (id int PRIMARY KEY, name text NOT NULL)`,
		`INSERT INTO s9n VALUES (1, 'one'), (2, 'two')`)
	e := startProxy(t, opts{noDDLTrigger: true})
	if e.St.DDLTrigger() {
		t.Skipf("a valkey_pg_ddl event trigger is already installed in %s, so the degraded mode can't be observed", dbName)
	}
	if !strings.Contains(e.Logs.String(), "DDL event trigger missing") || e.St.C.Get("ddl_trigger_missing") == 0 {
		t.Errorf("degraded mode not reported: ddl_trigger_missing=%d, log:\n%s", e.St.C.Get("ddl_trigger_missing"), e.Logs.String())
	}
	e.waitCacheable(t, "s9n")
	a := admin(t)
	pc := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	dc := direct(t, pgx.QueryExecModeSimpleProtocol)
	bound := cdc.CatalogEveryDegraded + 1500*time.Millisecond
	converge := func(what, sql string, ok func(result) bool) {
		t.Helper()
		start := time.Now()
		for {
			got := q(t, pc, sql)
			if ok(got) {
				if want := q(t, dc, sql); !got.equal(want) {
					t.Fatalf("%s: proxy %v, direct %v", what, got, want)
				}
				t.Logf("%s: seen through the proxy after %s", what, time.Since(start).Round(time.Millisecond))
				return
			}
			if time.Since(start) > bound {
				t.Fatalf("%s: proxy still serves %v after %s", what, got, bound)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	sql := "SELECT * FROM s9n ORDER BY id"
	e.untilHit(t, pc, sql)
	mustExec(t, a, "ALTER TABLE s9n ADD COLUMN extra int DEFAULT 7")
	converge("ADD COLUMN", sql, func(r result) bool { return r.Err == "" && len(r.Cols) == 3 })

	e.untilHit(t, pc, sql)
	mustExec(t, a, "ALTER TABLE s9n RENAME COLUMN name TO label")
	converge("RENAME COLUMN", sql, func(r result) bool { return r.Err == "" && strings.Contains(strings.Join(r.Cols, " "), "label") })

	// A cached SELECT of a table that was renamed away must fail like it does on Postgres.
	e.untilHit(t, pc, sql)
	mustExec(t, a, "ALTER TABLE s9n RENAME TO s9n_moved")
	converge("RENAME TABLE", sql, func(r result) bool { return r.Err != "" })
	mustExec(t, a, "ALTER TABLE s9n_moved RENAME TO s9n")

	// Losing the primary key: UPDATE fails until the poll unpublishes the table.
	e.waitCacheable(t, "s9n")
	waitFor(t, 5*time.Second, "s9n published", func() bool { return published(t, a, e.Pub, "s9n") })
	mustExec(t, a, "ALTER TABLE s9n DROP CONSTRAINT s9n_pkey")
	took := waitUpdatable(t, a, "UPDATE s9n SET extra = extra + 1", 15*time.Second)
	t.Logf("UPDATE works again %s after the primary key was dropped", took.Round(time.Millisecond))
	if took > bound {
		t.Errorf("UPDATE on the primary failed for %s after DROP CONSTRAINT, want at most %s (one catalog poll)", took.Round(time.Millisecond), bound)
	}
	if ok, why := e.St.TableCacheable("s9n"); ok || why != "no_primary_key" {
		t.Errorf("s9n cacheable=%v reason=%q after losing its primary key", ok, why)
	}
}
