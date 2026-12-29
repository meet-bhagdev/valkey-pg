package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
	"github.com/meet-bhagdev/valkey-pg/internal/proxy"
)

// After a failover, a writer endpoint (an Aurora cluster endpoint, a DNS name
// in front of a Patroni primary) can resolve to the old primary, now a
// standby. These tests point valkey-pg at a real standby of the test database.
//
// VALKEY_PG_E2E_STANDBY_HOST (host or host:port) names that standby, for
// example an Aurora reader endpoint or an RDS read replica.

// standbyCfg returns the standby's connection settings, or skips the test.
func standbyCfg(t *testing.T) cdc.PGConfig {
	t.Helper()
	addr := os.Getenv("VALKEY_PG_E2E_STANDBY_HOST")
	if addr == "" {
		t.Skip("VALKEY_PG_E2E_STANDBY_HOST is not set, so there is no standby to point valkey-pg at")
	}
	cfg := pgCfg()
	cfg.Host = addr
	if h, p, err := net.SplitHostPort(addr); err == nil {
		cfg.Host = h
		if cfg.Port, err = strconv.Atoi(p); err != nil {
			t.Fatalf("VALKEY_PG_E2E_STANDBY_HOST=%q: %v", addr, err)
		}
	}
	if cfg.TLS != nil {
		cfg.TLS = cfg.TLS.Clone()
		cfg.TLS.ServerName = cfg.Host
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	sc, err := cfg.Connect(ctx)
	if err != nil {
		t.Fatalf("connect to standby %s: %v", addr, err)
	}
	defer sc.Close(ctx)
	var standby bool
	if err := sc.QueryRow(ctx, `SELECT pg_is_in_recovery()`).Scan(&standby); err != nil {
		t.Fatal(err)
	}
	if !standby {
		t.Skipf("%s answered pg_is_in_recovery() = false, so it is a primary right now (an Aurora reader endpoint resolves to the writer when the cluster has no reader)", addr)
	}
	return cfg
}

// The change stream must refuse a standby up front and keep retrying. It
// never becomes ready, never creates anything, and never reports a missing
// DDL trigger it simply could not install there.
func TestChangeStreamRefusesStandby(t *testing.T) {
	cfg := standbyCfg(t)
	st := cdc.NewState()
	sink := &logSink{}
	pub := fmt.Sprintf("valkey_pg_e2e_%s_%d", runID, pubSeq.Add(1))
	runner := &cdc.Runner{Cfg: cfg, Pub: pub, St: st, Log: slog.New(sink)}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); runner.Run(ctx) }()
	waitFor(t, 30*time.Second, "two refused attempts", func() bool { return st.C.Get("cdc_upstream_read_only") >= 2 })
	ready := st.Ready()
	cancel()
	<-done

	if ready {
		t.Error("change stream became ready on a standby")
	}
	if n := st.C.Get("ddl_trigger_missing"); n != 0 {
		t.Errorf("ddl_trigger_missing = %d on a standby, want 0 (the trigger was never attempted)", n)
	}
	if !strings.Contains(sink.String(), cdc.ErrReadOnlyUpstream.Error()) {
		t.Errorf("log does not name the read-only upstream:\n%s", sink.String())
	}
	if n := scalar(t, admin(t), `SELECT count(*)::text FROM pg_publication WHERE pubname = $1`, pub); n != "0" {
		t.Errorf("publication %s exists on the primary after a standby-only run", pub)
	}
}

// A client session whose upstream is a standby reads replayed data that can
// trail the change stream, so a fill could store old rows under a newer
// generation. Such a session must forward every read and never fill.
func TestSessionOnStandbyNeverCaches(t *testing.T) {
	scfg := standbyCfg(t)
	setupSQL(t, []string{`DROP TABLE IF EXISTS sb_t`},
		`CREATE TABLE sb_t (id int PRIMARY KEY, v int NOT NULL)`,
		`INSERT INTO sb_t VALUES (1, 10), (2, 20)`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "sb_t")

	// A second proxy that shares the change stream and Valkey but whose
	// sessions log in to the standby, as after a failover with stale DNS.
	tlsCfg, err := proxy.SelfSignedTLS("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	srv := proxy.NewServer(proxy.Config{
		Upstream: net.JoinHostPort(scfg.Host, strconv.Itoa(scfg.Port)), UpstreamTLS: scfg.TLS,
		ClientTLS: tlsCfg, RequireClientTLS: true, Database: dbName,
	}, e.St, e.Cache, slog.New(&logSink{}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan struct{})
	go func() { defer close(served); _ = srv.Serve(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-served })
	se := &env{St: e.St, Srv: srv, Cache: e.Cache, Port: ln.Addr().(*net.TCPAddr).Port}

	sql := `SELECT v FROM sb_t WHERE id = 1`
	sc, a := connectCfg(t, directConfigTo(t, scfg, pgx.QueryExecModeCacheStatement)), admin(t)
	waitFor(t, 30*time.Second, "row on the standby", func() bool { return q(t, sc, sql).equal(q(t, a, sql)) })
	for _, mode := range allModes {
		c, d := se.connect(t, mode), connectCfg(t, directConfigTo(t, scfg, mode))
		for i := 0; i < 3; i++ {
			if got, want := q(t, c, sql), q(t, d, sql); !got.equal(want) {
				t.Errorf("%s: got %v, want %v", modeName(mode), got, want)
			}
		}
	}
	if h := se.hits(); h != 0 {
		t.Errorf("a session on the standby was served %d cache hits", h)
	}
	if f := srv.C.Get("fills"); f != 0 {
		t.Errorf("a session on the standby filled the cache %d times", f)
	}
	if n, want := srv.C.Get("session_uncacheable_by:upstream_standby"), int64(len(allModes)); n != want {
		t.Errorf("session_uncacheable_by:upstream_standby = %d, want %d (one per session)", n, want)
	}
}

func directConfigTo(t testing.TB, cfg cdc.PGConfig, mode pgx.QueryExecMode) *pgx.ConnConfig {
	c := directConfig(t, mode)
	c.Host, c.Port, c.TLSConfig = cfg.Host, uint16(cfg.Port), cfg.TLS
	return c
}
