package bench

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// localPG connects to the local test Postgres from AGENTS.md (database
// valkey_pg_unit), or skips when it isn't set up.
func localPG(t *testing.T, app string) Connector {
	t.Helper()
	p, err := os.ReadFile("/tmp/valkey-pg-local/pass")
	if err != nil {
		t.Skip("local Postgres not set up (/tmp/valkey-pg-local/pass missing)")
	}
	pass := strings.TrimSpace(string(p))
	conn := func(ctx context.Context) (*pgx.Conn, error) {
		cfg, err := pgx.ParseConfig("host=127.0.0.1 port=55432 dbname=valkey_pg_unit user=pgadmin sslmode=disable connect_timeout=5")
		if err != nil {
			return nil, err
		}
		cfg.Password = pass
		cfg.RuntimeParams["application_name"] = app
		return pgx.ConnectConfig(ctx, cfg)
	}
	c, err := conn(context.Background())
	if err != nil {
		t.Skipf("local Postgres unreachable: %v", err)
	}
	c.Close(context.Background())
	return conn
}

func backends(t *testing.T, admin *pgx.Conn, app string) int {
	t.Helper()
	var n int
	if err := admin.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE application_name = $1`, app).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func waitFor(t *testing.T, what string, d time.Duration, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestReadersSurviveOutage kills every reader's connection while dials fail,
// then lets dials succeed again. Readers must not panic, must count the
// outage as errors, must resume, and must close the connections they opened.
func TestReadersSurviveOutage(t *testing.T) {
	app := "valkey-pg-bench-reconnect-test"
	good := localPG(t, app)
	adminDial := localPG(t, app+"-admin")
	admin, err := adminDial(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close(context.Background())

	var down atomic.Bool
	s := &Side{Name: "test", Read: func(ctx context.Context) (*pgx.Conn, error) {
		if down.Load() {
			return nil, errors.New("simulated outage")
		}
		return good(ctx)
	}}
	w := &Workload{Queries: []Query{{"one", `SELECT $1::int`, 1, func(r *Rand) []any { return []any{r.IntN(5)} }}}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	const clients = 3
	go func() { done <- RunReaders(ctx, s, w, clients, 0, 1) }()

	waitFor(t, "first reads", 5*time.Second, func() bool { return s.Ops.Load() > 50 })
	down.Store(true)
	if _, err := admin.Exec(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE application_name = $1`, app); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "outage errors", 5*time.Second, func() bool { return s.Errors.Load() >= 2*clients })
	before := s.Ops.Load()
	time.Sleep(300 * time.Millisecond)
	if n := s.Ops.Load(); n != before {
		t.Fatalf("reads succeeded during the outage (%d -> %d)", before, n)
	}
	down.Store(false)
	waitFor(t, "reads after reconnect", 5*time.Second, func() bool { return s.Ops.Load() > before+50 })
	waitFor(t, "every reader reconnected", 5*time.Second, func() bool { return backends(t, admin, app) == clients })

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunReaders did not stop")
	}
	waitFor(t, "reconnected connections closed", 5*time.Second, func() bool { return backends(t, admin, app) == 0 })
	if n := len(s.Sampled("one")); n == 0 || n > clients*samplePerReader {
		t.Errorf("sample has %d calls, want 1..%d", n, clients*samplePerReader)
	}
	if s.OldestRead(time.Now()) != 0 {
		t.Error("stopped readers still report a read in flight")
	}
}
