// Package e2e runs the proxy in-process against a local Postgres and Valkey
// and checks that every answer it gives matches the primary.
//
// Environment (see AGENTS.md): Postgres 18 on 127.0.0.1:55432 with
// wal_level=logical, database valkey_pg_e2e, user pgadmin (password in
// /tmp/valkey-pg-local/pass); Valkey on 127.0.0.1:56379 (password in
// /tmp/valkey-pg-local/vpass). The suite skips itself when those files are missing
// or with -short.
//
//	go test -race -count=1 -timeout 30m ./test/e2e/
//
// VALKEY_PG_E2E_DIFF_DURATION shortens the differential test (default 2m per mode).
package e2e

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/meet-bhagdev/valkey-pg/internal/cache"
	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
	"github.com/meet-bhagdev/valkey-pg/internal/proxy"
)

// The defaults are the local setup in AGENTS.md. The VALKEY_PG_E2E_* variables
// point the suite at any other Postgres (Aurora, self-managed, other clouds),
// with TLS when VALKEY_PG_E2E_TLS=verify-full.
var (
	pgHost    = envOr("VALKEY_PG_E2E_HOST", "127.0.0.1")
	pgPort    = envInt("VALKEY_PG_E2E_PORT", 55432)
	dbName    = envOr("VALKEY_PG_E2E_DB", "valkey_pg_e2e")
	dbUser    = envOr("VALKEY_PG_E2E_USER", "pgadmin")
	vkAddr    = envOr("VALKEY_PG_E2E_VALKEY", "127.0.0.1:56379")
	passFile  = envOr("VALKEY_PG_E2E_PASS_FILE", "/tmp/valkey-pg-local/pass")
	vpassFile = envOr("VALKEY_PG_E2E_VPASS_FILE", "/tmp/valkey-pg-local/vpass")
	pgTLS     *tls.Config // nil: plaintext to Postgres (the local default)
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func envInt(k string, d int) int {
	if n, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return n
	}
	return d
}

// upstreamTLS reads VALKEY_PG_E2E_TLS (disable | verify-full) and
// VALKEY_PG_E2E_CA (PEM bundle; the system roots when unset).
func upstreamTLS() (*tls.Config, error) {
	switch m := os.Getenv("VALKEY_PG_E2E_TLS"); m {
	case "", "disable":
		return nil, nil
	case "verify-full":
		cfg := &tls.Config{ServerName: pgHost, MinVersion: tls.VersionTLS12}
		if ca := os.Getenv("VALKEY_PG_E2E_CA"); ca != "" {
			pem, err := os.ReadFile(ca)
			if err != nil {
				return nil, err
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, fmt.Errorf("no certificates in %s", ca)
			}
			cfg.RootCAs = pool
		}
		return cfg, nil
	default:
		return nil, fmt.Errorf("VALKEY_PG_E2E_TLS=%q: want disable or verify-full", m)
	}
}

var (
	pgPass string
	vkPass string
	runID  = strconv.FormatInt(time.Now().Unix()%1000000, 36)
	pubSeq atomic.Int64
)

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("e2e: skipped in -short mode")
		os.Exit(0)
	}
	p, err1 := os.ReadFile(passFile)
	v, err2 := os.ReadFile(vpassFile)
	if err1 != nil || err2 != nil {
		fmt.Printf("e2e: %s or %s missing; skipping\n", passFile, vpassFile)
		os.Exit(0)
	}
	var err error
	if pgTLS, err = upstreamTLS(); err != nil {
		fmt.Println("e2e:", err)
		os.Exit(1)
	}
	pgPass, vkPass = strings.TrimSpace(string(p)), strings.TrimSpace(string(v))
	// Every test uses fixed table names in valkey_pg_e2e, so two runs at once (for
	// example `go test ./...` elsewhere) would clobber each other. Hold a
	// session advisory lock for the whole run.
	unlock, ok := suiteLock()
	if !ok {
		fmt.Println("e2e: another run of this suite holds the valkey_pg_e2e lock; skipping (set VALKEY_PG_E2E_LOCK_WAIT to wait longer)")
		os.Exit(0)
	}
	code := m.Run()
	unlock()
	os.Exit(code)
}

func suiteLock() (func(), bool) {
	wait := 2 * time.Minute
	if d, err := time.ParseDuration(os.Getenv("VALKEY_PG_E2E_LOCK_WAIT")); err == nil {
		wait = d
	}
	c, err := pgx.ConnectConfig(context.Background(), directConfig(nil, pgx.QueryExecModeSimpleProtocol))
	if err != nil {
		fmt.Println("e2e: cannot connect to Postgres:", err)
		os.Exit(1)
	}
	deadline := time.Now().Add(wait)
	for {
		var got bool
		if err := c.QueryRow(context.Background(), "SELECT pg_try_advisory_lock(hashtext('valkey_pg_e2e_suite'))").Scan(&got); err != nil {
			fmt.Println("e2e: advisory lock:", err)
			os.Exit(1)
		}
		if got {
			return func() { _ = c.Close(context.Background()) }, true
		}
		if time.Now().After(deadline) {
			_ = c.Close(context.Background())
			return nil, false
		}
		time.Sleep(2 * time.Second)
	}
}

var allModes = []pgx.QueryExecMode{
	pgx.QueryExecModeCacheStatement,
	pgx.QueryExecModeCacheDescribe,
	pgx.QueryExecModeDescribeExec,
	pgx.QueryExecModeExec,
	pgx.QueryExecModeSimpleProtocol,
}

func modeName(m pgx.QueryExecMode) string { return strings.ReplaceAll(m.String(), " ", "_") }

// ---------------- log capture ----------------

type logSink struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	slots []string
}

func (l *logSink) Enabled(context.Context, slog.Level) bool { return true }
func (l *logSink) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logSink) WithGroup(string) slog.Handler            { return l }
func (l *logSink) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	fmt.Fprintf(&l.buf, "%s %s %q", r.Time.Format("15:04:05.000"), r.Level, r.Message)
	r.Attrs(func(a slog.Attr) bool {
		fmt.Fprintf(&l.buf, " %s=%v", a.Key, a.Value)
		if r.Message == "cdc streaming" && a.Key == "slot" {
			l.slots = append(l.slots, a.Value.String())
		}
		return true
	})
	l.buf.WriteByte('\n')
	return nil
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (l *logSink) lastSlot() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.slots) == 0 {
		return ""
	}
	return l.slots[len(l.slots)-1]
}

// ---------------- proxy environment ----------------

type opts struct {
	maxStale     time.Duration
	cdcPort      int  // route the change stream through another port (fault injection)
	noDDLTrigger bool // never install the DDL event trigger (degraded mode)
}

type env struct {
	St    *cdc.State
	Srv   *proxy.Server
	Cache *cache.Cache
	Port  int
	Pub   string
	Logs  *logSink
}

func pgCfg() cdc.PGConfig {
	return cdc.PGConfig{Host: pgHost, Port: pgPort, User: dbUser, Password: pgPass, Database: dbName, TLS: pgTLS}
}

func startProxy(t *testing.T, o opts) *env {
	t.Helper()
	st := cdc.NewState()
	st.MaxStaleness = o.maxStale
	sink := &logSink{}
	log := slog.New(sink)
	pub := fmt.Sprintf("valkey_pg_e2e_%s_%d", runID, pubSeq.Add(1))
	cfg := pgCfg()
	if o.cdcPort != 0 { // a local TCP relay in front of Postgres; TLS still verifies pgHost
		cfg.Host, cfg.Port = "127.0.0.1", o.cdcPort
	}
	runner := &cdc.Runner{Cfg: cfg, Pub: pub, St: st, Log: log, SkipDDLTrigger: o.noDDLTrigger}
	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan struct{})
	go func() { defer close(runDone); runner.Run(ctx) }()

	c, err := cache.New(cache.Config{Addr: vkAddr, Password: vkPass, TTL: 5 * time.Minute, MaxValue: 1 << 20})
	if err != nil {
		cancel()
		t.Fatalf("valkey: %v", err)
	}
	tlsCfg, err := proxy.SelfSignedTLS("127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	srv := proxy.NewServer(proxy.Config{
		Upstream: fmt.Sprintf("%s:%d", pgHost, pgPort), UpstreamTLS: pgTLS, ClientTLS: tlsCfg, RequireClientTLS: true, Database: dbName,
	}, st, c, log)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	serveDone := make(chan struct{})
	go func() { defer close(serveDone); _ = srv.Serve(ctx, ln) }()

	e := &env{St: st, Srv: srv, Cache: c, Port: ln.Addr().(*net.TCPAddr).Port, Pub: pub, Logs: sink}
	t.Cleanup(func() {
		cancel()
		stopStart := time.Now()
		select {
		case <-runDone:
		case <-time.After(45 * time.Second):
			t.Errorf("cdc runner did not stop within 45s")
		}
		if d := time.Since(stopStart); d > 5*time.Second {
			t.Logf("cdc runner took %s to stop after cancel (see TestRegression_RunnerSpinsAfterCancel)", d.Round(time.Millisecond))
		}
		<-serveDone
		c.Close()
		tctx, tcancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer tcancel()
		if err := cdc.Teardown(tctx, pgCfg(), pub); err != nil {
			t.Logf("teardown %s: %v", pub, err)
		}
		if t.Failed() {
			t.Logf("proxy counters: %v", srv.C.Snapshot())
			t.Logf("cdc counters: %v", st.C.Snapshot())
			t.Logf("proxy log:\n%s", sink.String())
		}
	})
	waitFor(t, 30*time.Second, "cdc ready", st.Ready)
	return e
}

func (e *env) waitCacheable(t *testing.T, tables ...string) {
	t.Helper()
	for _, name := range tables {
		waitFor(t, 20*time.Second, "table "+name+" cacheable", func() bool {
			ok, _ := e.St.TableCacheable(name)
			return ok
		})
	}
}

// needDDLTrigger skips a test that needs the valkey_pg_ddl event trigger when
// this role could not install one and nobody else did.
func needDDLTrigger(t *testing.T, st *cdc.State) {
	t.Helper()
	if !st.DDLTrigger() {
		t.Skipf("no valkey_pg_ddl event trigger in %s: role %s cannot create event triggers (superuser, or rds_superuser on RDS) and none is installed; TestNoDDLTriggerDegradesSafely covers this mode", dbName, dbUser)
	}
}

// needMembership skips a test that runs SET ROLE to roles dbUser can't assume.
func needMembership(t *testing.T, roles ...string) {
	t.Helper()
	a := admin(t)
	for _, r := range roles {
		if scalar(t, a, "SELECT pg_has_role(current_user, $1, 'MEMBER')::text", r) != "true" {
			t.Skipf("role %s is not a member of %s, so it cannot SET ROLE %s (a superuser can)", dbUser, r, r)
		}
	}
}

func (e *env) hits() int64   { return e.Srv.C.Get("hits") }
func (e *env) misses() int64 { return e.Srv.C.Get("misses") }

func (e *env) config(t testing.TB, mode pgx.QueryExecMode, extra string) *pgx.ConnConfig {
	t.Helper()
	c, err := pgx.ParseConfig(fmt.Sprintf("host=127.0.0.1 port=%d user=%s dbname=%s sslmode=require connect_timeout=10 %s", e.Port, dbUser, dbName, extra))
	if err != nil {
		t.Fatal(err)
	}
	c.Password = pgPass
	c.DefaultQueryExecMode = mode
	return c
}

func (e *env) connect(t testing.TB, mode pgx.QueryExecMode) *pgx.Conn {
	t.Helper()
	return connectCfg(t, e.config(t, mode, ""))
}

func directConfig(t testing.TB, mode pgx.QueryExecMode) *pgx.ConnConfig {
	c, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=%d user=%s dbname=%s sslmode=disable connect_timeout=10", pgHost, pgPort, dbUser, dbName))
	if err != nil {
		panic(err)
	}
	c.Password = pgPass
	c.TLSConfig, c.Fallbacks = pgTLS, nil
	c.DefaultQueryExecMode = mode
	return c
}

func direct(t testing.TB, mode pgx.QueryExecMode) *pgx.Conn {
	t.Helper()
	return connectCfg(t, directConfig(t, mode))
}

func admin(t testing.TB) *pgx.Conn { return direct(t, pgx.QueryExecModeCacheStatement) }

func connectCfg(t testing.TB, cfg *pgx.ConnConfig) *pgx.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect %s:%d: %v", cfg.Host, cfg.Port, err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = c.Close(ctx)
	})
	return c
}

func mustExec(t testing.TB, c *pgx.Conn, sql string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := c.Exec(ctx, sql, args...); err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// setupSQL runs setup statements now and the cleanup statements when the test ends.
func setupSQL(t *testing.T, cleanup []string, stmts ...string) {
	t.Helper()
	a := admin(t)
	for _, s := range cleanup {
		mustExec(t, a, s)
	}
	for _, s := range stmts {
		mustExec(t, a, s)
	}
	t.Cleanup(func() {
		c, err := pgx.ConnectConfig(context.Background(), directConfig(t, pgx.QueryExecModeSimpleProtocol))
		if err != nil {
			t.Logf("cleanup connect: %v", err)
			return
		}
		defer c.Close(context.Background())
		for _, s := range cleanup {
			if _, err := c.Exec(context.Background(), s); err != nil {
				t.Logf("cleanup %q: %v", s, err)
			}
		}
	})
}

func waitFor(t testing.TB, d time.Duration, what string, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---------------- results ----------------

// result is a canonical form of one statement's outcome: column metadata,
// raw wire values per row, the command tag, or the SQLSTATE of an error.
type result struct {
	Cols []string
	Rows []string
	Tag  string
	Err  string
}

func (r result) sorted() result {
	out := r
	out.Rows = append([]string(nil), r.Rows...)
	sort.Strings(out.Rows)
	return out
}

func (r result) equal(o result) bool {
	if r.Err != "" || o.Err != "" {
		return r.Err == o.Err
	}
	if r.Tag != o.Tag || len(r.Cols) != len(o.Cols) || len(r.Rows) != len(o.Rows) {
		return false
	}
	for i := range r.Cols {
		if r.Cols[i] != o.Cols[i] {
			return false
		}
	}
	for i := range r.Rows {
		if r.Rows[i] != o.Rows[i] {
			return false
		}
	}
	return true
}

func (r result) String() string {
	if r.Err != "" {
		return "ERROR " + r.Err
	}
	rows := r.Rows
	more := ""
	if len(rows) > 4 {
		rows, more = rows[:4], fmt.Sprintf(" ...(+%d)", len(r.Rows)-4)
	}
	return fmt.Sprintf("cols=%v tag=%q rows=%v%s", r.Cols, r.Tag, rows, more)
}

func errCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code + " " + pe.Message
	}
	return "client: " + err.Error()
}

func encodeRow(vals [][]byte) string {
	var b strings.Builder
	for i, v := range vals {
		if i > 0 {
			b.WriteByte('|')
		}
		if v == nil {
			b.WriteString("NULL")
		} else {
			b.WriteString(strconv.Quote(string(v)))
		}
	}
	return b.String()
}

func runQuery(ctx context.Context, c *pgx.Conn, sql string, args ...any) result {
	rows, err := c.Query(ctx, sql, args...)
	if err != nil {
		return result{Err: errCode(err)}
	}
	var r result
	for _, fd := range rows.FieldDescriptions() {
		r.Cols = append(r.Cols, fmt.Sprintf("%s:%d:%d", fd.Name, fd.DataTypeOID, fd.Format))
	}
	for rows.Next() {
		r.Rows = append(r.Rows, encodeRow(rows.RawValues()))
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return result{Err: errCode(err)}
	}
	r.Tag = rows.CommandTag().String()
	return r
}

func q(t testing.TB, c *pgx.Conn, sql string, args ...any) result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return runQuery(ctx, c, sql, args...)
}

// untilHit runs the query through the proxy until one execution is a cache hit.
func (e *env) untilHit(t testing.TB, c *pgx.Conn, sql string, args ...any) result {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h := e.hits()
		r := q(t, c, sql, args...)
		if r.Err != "" {
			t.Fatalf("query %q: %s", sql, r.Err)
		}
		if e.hits() > h {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatalf("query %q never became a cache hit; counters=%v", sql, e.Srv.C.Snapshot())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func scalar(t testing.TB, c *pgx.Conn, sql string, args ...any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var s *string
	if err := c.QueryRow(ctx, sql, args...).Scan(&s); err != nil {
		t.Fatalf("scalar %q: %v", sql, err)
	}
	if s == nil {
		return "NULL"
	}
	return *s
}

// ---------------- raw protocol ----------------

type bmsg struct {
	kind   string // pgproto3 type name without pointer, e.g. "DataRow"
	text   string // command tag, error code+message, copy data
	fields []string
	vals   [][]byte
}

func (m bmsg) String() string {
	switch m.kind {
	case "RowDescription":
		return fmt.Sprintf("T%v", m.fields)
	case "DataRow":
		return "D[" + encodeRow(m.vals) + "]"
	case "CommandComplete", "ErrorResponse", "CopyData":
		return m.kind + "(" + m.text + ")"
	}
	return m.kind
}

type rawConn struct {
	t  testing.TB
	pc *pgconn.PgConn
	fe *pgproto3.Frontend
}

func newRaw(t testing.TB, c *pgx.Conn) *rawConn {
	return &rawConn{t: t, pc: c.PgConn(), fe: c.PgConn().Frontend()}
}

func (r *rawConn) send(msgs ...pgproto3.FrontendMessage) {
	r.t.Helper()
	for _, m := range msgs {
		r.fe.Send(m)
	}
	if err := r.fe.Flush(); err != nil {
		r.t.Fatalf("raw flush: %v", err)
	}
}

// recv reads messages until ReadyForQuery (included) or the timeout.
func (r *rawConn) recv(timeout time.Duration) ([]bmsg, error) {
	_ = r.pc.Conn().SetReadDeadline(time.Now().Add(timeout))
	defer r.pc.Conn().SetReadDeadline(time.Time{})
	var out []bmsg
	for {
		m, err := r.fe.Receive()
		if err != nil {
			return out, err
		}
		b := bmsg{kind: strings.TrimPrefix(fmt.Sprintf("%T", m), "*pgproto3.")}
		switch v := m.(type) {
		case *pgproto3.RowDescription:
			for _, f := range v.Fields {
				b.fields = append(b.fields, string(f.Name))
			}
		case *pgproto3.DataRow:
			for _, x := range v.Values {
				if x == nil {
					b.vals = append(b.vals, nil)
				} else {
					b.vals = append(b.vals, append([]byte{}, x...))
				}
			}
		case *pgproto3.CommandComplete:
			b.text = string(v.CommandTag)
		case *pgproto3.ErrorResponse:
			b.text = v.Code + " " + v.Message
		case *pgproto3.CopyData:
			b.text = string(v.Data)
		}
		out = append(out, b)
		if b.kind == "ReadyForQuery" {
			return out, nil
		}
	}
}

func (r *rawConn) roundTrip(msgs ...pgproto3.FrontendMessage) []bmsg {
	r.t.Helper()
	r.send(msgs...)
	out, err := r.recv(10 * time.Second)
	if err != nil {
		r.t.Fatalf("raw recv after %v: %v", out, err)
	}
	return out
}

func kinds(ms []bmsg) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.kind)
	}
	return out
}

func firstErr(ms []bmsg) string {
	for _, m := range ms {
		if m.kind == "ErrorResponse" {
			return m.text
		}
	}
	return ""
}

func count(ms []bmsg, kind string) int {
	n := 0
	for _, m := range ms {
		if m.kind == kind {
			n++
		}
	}
	return n
}

// ---------------- TCP forwarder with a freeze switch ----------------

// staller forwards TCP to Postgres. freeze() stops moving bytes in both
// directions without closing anything, like a network stall.
type staller struct {
	ln     net.Listener
	mu     sync.Mutex
	frozen bool
	cond   *sync.Cond
	conns  []net.Conn
	closed bool
}

func newStaller(t *testing.T, target string) *staller {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &staller{ln: ln}
	s.cond = sync.NewCond(&s.mu)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", target)
			if err != nil {
				c.Close()
				continue
			}
			s.mu.Lock()
			s.conns = append(s.conns, c, u)
			s.mu.Unlock()
			go s.pipe(c, u)
			go s.pipe(u, c)
		}
	}()
	t.Cleanup(s.close)
	return s
}

func (s *staller) port() int { return s.ln.Addr().(*net.TCPAddr).Port }

func (s *staller) pipe(dst, src net.Conn) {
	buf := make([]byte, 32<<10)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			s.mu.Lock()
			for s.frozen && !s.closed {
				s.cond.Wait()
			}
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				_ = err
			}
			dst.Close()
			return
		}
	}
}

func (s *staller) freeze(on bool) {
	s.mu.Lock()
	s.frozen = on
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *staller) close() {
	s.mu.Lock()
	s.closed = true
	s.cond.Broadcast()
	conns := s.conns
	s.mu.Unlock()
	s.ln.Close()
	for _, c := range conns {
		c.Close()
	}
}
