package e2e

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgconn/ctxwatch"
)

func statCalls(t *testing.T, a *pgx.Conn, like string) int64 {
	t.Helper()
	s := scalar(t, a, `SELECT coalesce(sum(calls), 0)::text FROM pg_stat_statements s JOIN pg_database d ON d.oid = s.dbid
		WHERE d.datname = current_database() AND s.query LIKE $1 AND s.query NOT LIKE '%pg_stat_statements%'`, like)
	n, _ := strconv.ParseInt(s, 10, 64)
	return n
}

// needPgStatStatements creates the extension the coalescing count reads, or
// skips when it is missing and this role may not create it.
func needPgStatStatements(t *testing.T) {
	t.Helper()
	a := admin(t)
	if scalar(t, a, "SELECT count(*)::text FROM pg_extension WHERE extname = 'pg_stat_statements'") == "1" {
		return
	}
	if _, err := a.Exec(context.Background(), "CREATE EXTENSION pg_stat_statements"); err != nil {
		if strings.HasPrefix(errCode(err), "42501") {
			t.Skipf("pg_stat_statements is not installed in %s and role %s may not create it (a superuser runs CREATE EXTENSION pg_stat_statements once): %v", dbName, dbUser, err)
		}
		t.Fatal(err)
	}
}

// Scenario 11: 50 concurrent identical misses on a ~200ms query run on
// Postgres about once, and every session gets the right answer.
func TestCoalescing(t *testing.T) {
	needPgStatStatements(t)
	setupSQL(t, []string{`DROP TABLE IF EXISTS s11_cj`},
		`CREATE TABLE s11_cj (id int PRIMARY KEY, x int NOT NULL)`,
		`INSERT INTO s11_cj SELECT g, g % 97 FROM generate_series(1, 2000) g`,
		`ANALYZE s11_cj`)
	a := admin(t)
	mustExec(t, a, "SET max_parallel_workers_per_gather = 0")
	// Calibrate the cross join to roughly 200ms on this machine.
	n := 2000
	sqlFor := func(n, salt int) string {
		return "SELECT count(*), sum(a.x * b.x) FROM s11_cj a CROSS JOIN s11_cj b WHERE a.id <= " + strconv.Itoa(n) +
			" AND b.id <= " + strconv.Itoa(n) + " AND (a.x + b.x) % 7 = " + strconv.Itoa(salt)
	}
	for i := 0; i < 4; i++ {
		start := time.Now()
		_ = scalar(t, a, "SELECT count(*)::text FROM ("+sqlFor(n, 3)+") s")
		d := time.Since(start)
		if d > 150*time.Millisecond && d < 350*time.Millisecond {
			break
		}
		f := float64(200*time.Millisecond) / float64(d)
		if f > 4 {
			f = 4
		}
		n = int(float64(n) * sqrtF(f))
		if n > 2000 {
			n = 2000
		}
	}

	e := startProxy(t, opts{})
	e.waitCacheable(t, "s11_cj")
	cases := []struct {
		mode pgx.QueryExecMode
		salt int
	}{{pgx.QueryExecModeCacheStatement, 3}, {pgx.QueryExecModeExec, 4}, {pgx.QueryExecModeSimpleProtocol, 5}}
	for _, tc := range cases {
		t.Run(modeName(tc.mode), func(t *testing.T) {
			sql := sqlFor(n, tc.salt)
			dcfg := directConfig(t, tc.mode)
			dcfg.RuntimeParams["max_parallel_workers_per_gather"] = "0"
			dc := connectCfg(t, dcfg)
			start := time.Now()
			want := q(t, dc, sql)
			t.Logf("query takes %s directly (n=%d)", time.Since(start).Round(time.Millisecond), n)
			// pg_stat_statements normalizes constants, so every salt and mode
			// shares one entry; measure the delta around each burst.
			like := "%FROM s11_cj a CROSS JOIN s11_cj b%"
			const sessions = 50
			conns := make([]*pgx.Conn, sessions)
			for i := range conns {
				cfg := e.config(t, tc.mode, "")
				cfg.RuntimeParams["max_parallel_workers_per_gather"] = "0"
				conns[i] = connectCfg(t, cfg)
				if tc.mode == pgx.QueryExecModeCacheStatement {
					if _, err := conns[i].Prepare(t.Context(), sql, sql); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := statCalls(t, a, like)
			h0, c0, m0 := e.hits(), e.Srv.C.Get("coalesced"), e.misses()
			var wg sync.WaitGroup
			gate := make(chan struct{})
			results := make([]result, sessions)
			for i := range conns {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					<-gate
					ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
					defer cancel()
					results[i] = runQuery(ctx, conns[i], sql)
				}(i)
			}
			close(gate)
			wg.Wait()
			bad := 0
			for i, r := range results {
				if !r.equal(want) {
					bad++
					if bad < 3 {
						t.Errorf("session %d: got %v want %v", i, r, want)
					}
				}
			}
			time.Sleep(200 * time.Millisecond)
			runs := statCalls(t, a, like) - before
			t.Logf("primary executions=%d hits=+%d coalesced=+%d misses=+%d", runs, e.hits()-h0, e.Srv.C.Get("coalesced")-c0, e.misses()-m0)
			if bad > 0 {
				t.Errorf("%d/%d sessions got wrong results", bad, sessions)
			}
			if runs > 3 {
				t.Errorf("50 identical concurrent misses ran %d times on Postgres, want about 1", runs)
			}
		})
	}
}

func sqrtF(f float64) float64 {
	x := f
	for i := 0; i < 20; i++ {
		x = (x + f/x) / 2
	}
	return x
}

// Scenario 12: auth and TLS, and cancel.
func TestAuthAndTLS(t *testing.T) {
	setupSQL(t, nil)
	e := startProxy(t, opts{})
	t.Run("wrong_password", func(t *testing.T) {
		cfg := e.config(t, pgx.QueryExecModeCacheStatement, "")
		cfg.Password = "definitely-wrong-" + runID
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err == nil {
			c.Close(ctx)
			t.Fatalf("wrong password accepted")
		}
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "28P01" {
			t.Errorf("wrong password: got %v, want SQLSTATE 28P01", err)
		}
	})
	t.Run("no_tls", func(t *testing.T) {
		cfg, err := pgx.ParseConfig("host=127.0.0.1 port=" + strconv.Itoa(e.Port) + " user=" + dbUser + " dbname=" + dbName + " sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		cfg.Password = pgPass
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c, err := pgx.ConnectConfig(ctx, cfg)
		if err == nil {
			c.Close(ctx)
			t.Fatalf("plaintext client accepted")
		}
		if !strings.Contains(err.Error(), "SSL") {
			t.Errorf("plaintext client: %v", err)
		}
	})
	t.Run("no_tls_never_sees_password_prompt", func(t *testing.T) {
		// Plaintext startup must be rejected before any auth request.
		cfg, _ := pgx.ParseConfig("host=127.0.0.1 port=" + strconv.Itoa(e.Port) + " user=" + dbUser + " dbname=" + dbName + " sslmode=disable")
		cfg.Password = ""
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := pgx.ConnectConfig(ctx, cfg)
		if err == nil || strings.Contains(err.Error(), "password") && !strings.Contains(err.Error(), "SSL") {
			t.Errorf("plaintext client got past TLS check: %v", err)
		}
	})
	t.Run("cancel", func(t *testing.T) {
		a := admin(t)
		cfg := e.config(t, pgx.QueryExecModeCacheStatement, "application_name=valkey_pg_e2e_cancel_"+runID)
		cfg.BuildContextWatcherHandler = func(pc *pgconn.PgConn) ctxwatch.Handler {
			return &pgconn.CancelRequestContextWatcherHandler{Conn: pc, DeadlineDelay: 5 * time.Second}
		}
		c := connectCfg(t, cfg)
		for _, sql := range []string{"SELECT pg_sleep(30)", "SELECT pg_sleep(30), count(*) FROM generate_series(1, 10)"} {
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			start := time.Now()
			_, err := c.Exec(ctx, sql)
			cancel()
			took := time.Since(start)
			if err == nil {
				t.Fatalf("%q: no error after cancel", sql)
			}
			if took > 3*time.Second {
				t.Errorf("%q: cancel took %s", sql, took)
			}
			var pe *pgconn.PgError
			if errors.As(err, &pe) && pe.Code != "57014" {
				t.Errorf("%q: got %v, want 57014 query_canceled", sql, err)
			}
			waitFor(t, 3*time.Second, "cancelled backend to stop running pg_sleep", func() bool {
				return scalar(t, a, `SELECT count(*)::text FROM pg_stat_activity WHERE application_name = $1 AND state = 'active' AND query LIKE '%pg_sleep(30)%'`,
					"valkey_pg_e2e_cancel_"+runID) == "0"
			})
			t.Logf("%q: returned in %s: %v", sql, took.Round(time.Millisecond), err)
			if !c.IsClosed() {
				if got := q(t, c, "SELECT 1"); got.Err != "" {
					t.Errorf("session unusable after cancel: %s", got.Err)
				}
			} else {
				c = connectCfg(t, cfg)
			}
		}
	})
}
