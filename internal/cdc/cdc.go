// Package cdc consumes the primary's logical replication stream (pgoutput)
// and turns committed changes into per-table generation bumps. Cache keys
// embed the generation of every table a query reads, so a bump makes every
// older entry for that table unreachable. It also maintains the catalog of
// tables that are safe to cache and the publication that feeds the stream.
package cdc

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pglogrepl"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"github.com/meet-bhagdev/valkey-pg/internal/metrics"
)

type PGConfig struct {
	Host     string
	Port     int
	User     string
	Password string
	Database string
	TLS      *tls.Config // nil = plaintext (local testing only)
}

func (c PGConfig) pgconnConfig(replication bool) (*pgconn.Config, error) {
	cfg, err := pgconn.ParseConfig(fmt.Sprintf("host=%s port=%d dbname=%s sslmode=disable connect_timeout=10", c.Host, c.Port, c.Database))
	if err != nil {
		return nil, err
	}
	cfg.User, cfg.Password, cfg.TLSConfig, cfg.Fallbacks = c.User, c.Password, c.TLS, nil
	cfg.RuntimeParams["application_name"] = "valkey-pg-cdc"
	if replication {
		cfg.RuntimeParams["replication"] = "database"
	}
	cfg.DialFunc = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 5 * time.Second}).DialContext
	return cfg, nil
}

// Connect opens a regular (non-replication) connection.
func (c PGConfig) Connect(ctx context.Context) (*pgx.Conn, error) {
	pc, err := c.pgconnConfig(false)
	if err != nil {
		return nil, err
	}
	cc, err := pgx.ParseConfig("")
	if err != nil {
		return nil, err
	}
	cc.Config = *pc
	return pgx.ConnectConfig(ctx, cc)
}

// ---------------- shared state read by the proxy ----------------

type tableInfo struct {
	cacheable  bool
	reason     string
	readyAtLSN uint64 // newly published tables become cacheable once CDC passes this LSN
}

type State struct {
	epoch      atomic.Uint64
	ready      atomic.Bool
	applied    atomic.Uint64
	tables     sync.Map // relname -> *tableGen
	catalog    atomic.Pointer[map[string]tableInfo]
	lastCommit atomic.Int64
	lastRecv   atomic.Int64 // unix nanos of the last message from the primary's walsender
	blocker    atomic.Pointer[string]
	catVersion atomic.Uint64
	refresh    chan struct{}
	ddlTrigger atomic.Bool // the valkey_pg_ddl event trigger is installed and fires

	// MaxStaleness > 0 coalesces invalidations: a table's generation bumps at
	// most once per window, so frequently-written tables stay cacheable with
	// results at most MaxStaleness (+ replication lag) old. 0 = invalidate on
	// every commit. A session's own writes are always visible regardless.
	MaxStaleness time.Duration

	Lag metrics.Histogram // commit on primary -> invalidation applied here
	C   metrics.Counters
}

type tableGen struct {
	gen         atomic.Uint64
	pendingFrom atomic.Uint64 // end LSN of the first change not yet reflected in gen; 0 = none
	mu          sync.Mutex
	lastBump    time.Time
	due         time.Time
}

func NewState() *State {
	s := &State{refresh: make(chan struct{}, 1)}
	empty := map[string]tableInfo{}
	s.catalog.Store(&empty)
	return s
}

func (s *State) table(name string) *tableGen {
	v, ok := s.tables.Load(name)
	if !ok {
		v, _ = s.tables.LoadOrStore(name, &tableGen{})
	}
	return v.(*tableGen)
}

// onCommit records that table changed in a transaction ending at endLSN.
func (s *State) onCommit(name string, endLSN uint64, now time.Time) {
	t := s.table(name)
	if s.MaxStaleness <= 0 {
		t.gen.Add(1)
		s.C.Inc("gen_bumps")
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.pendingFrom.Load() != 0 {
		s.C.Inc("bumps_coalesced")
		return
	}
	if now.Sub(t.lastBump) >= s.MaxStaleness {
		t.gen.Add(1)
		t.lastBump = now
		s.C.Inc("gen_bumps")
		return
	}
	t.pendingFrom.Store(endLSN)
	t.due = t.lastBump.Add(s.MaxStaleness)
	s.C.Inc("bumps_deferred")
}

// flushDue applies deferred bumps whose window has elapsed.
func (s *State) flushDue(now time.Time) {
	s.tables.Range(func(_, v any) bool {
		t := v.(*tableGen)
		if t.pendingFrom.Load() == 0 {
			return true
		}
		t.mu.Lock()
		if t.pendingFrom.Load() != 0 && !now.Before(t.due) {
			t.gen.Add(1)
			t.lastBump = now
			t.pendingFrom.Store(0)
			s.C.Inc("gen_bumps")
		}
		t.mu.Unlock()
		return true
	})
}

// Settled is the WAL position up to which table's cached results reflect
// every committed change. Read-your-writes compares a session's write LSN to it.
func (s *State) Settled(name string) uint64 {
	applied := s.Applied() // read before pendingFrom (see SettledAll)
	if v, ok := s.tables.Load(name); ok {
		if pf := v.(*tableGen).pendingFrom.Load(); pf != 0 && pf-1 < applied {
			return pf - 1
		}
	}
	return applied
}

// SettledAll is Settled across every table.
func (s *State) SettledAll() uint64 {
	min := s.Applied()
	s.tables.Range(func(_, v any) bool {
		if pf := v.(*tableGen).pendingFrom.Load(); pf != 0 && pf-1 < min {
			min = pf - 1
		}
		return true
	})
	return min
}

// Ready reports whether cached results may be served. Besides a connected
// stream, the stream must have spoken recently: a silent connection would let
// results drift past the staleness window without any bump.
func (s *State) Ready() bool {
	if !s.ready.Load() {
		return false
	}
	last := s.lastRecv.Load()
	return last == 0 || time.Since(time.Unix(0, last)) < s.MaxStaleness+3*time.Second
}

// Blocker names the setup problem that keeps the change stream down (see
// Classify), or "" when it is streaming or the last failure looked transient.
func (s *State) Blocker() string {
	if b := s.blocker.Load(); b != nil {
		return *b
	}
	return ""
}

func (s *State) setBlocker(b string) { s.blocker.Store(&b) }

func (s *State) Epoch() uint64   { return s.epoch.Load() }
func (s *State) Applied() uint64 { return s.applied.Load() }

// DDLTrigger reports whether the valkey_pg_ddl event trigger is active. Without
// it, schema changes are found by polling the catalog (CatalogEveryDegraded).
func (s *State) DDLTrigger() bool { return s.ddlTrigger.Load() }
func (s *State) LastCommit() time.Time {
	if n := s.lastCommit.Load(); n > 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

func (s *State) Gen(table string) uint64 {
	if v, ok := s.tables.Load(table); ok {
		return v.(*tableGen).gen.Load()
	}
	return 0
}

// TableCacheable reports whether reads of relname may be cached right now.
func (s *State) TableCacheable(relname string) (bool, string) {
	ti, ok := (*s.catalog.Load())[relname]
	if !ok {
		select {
		case s.refresh <- struct{}{}:
		default:
		}
		return false, "unknown_table"
	}
	if !ti.cacheable {
		return false, ti.reason
	}
	if ti.readyAtLSN > s.Applied() {
		return false, "publication_pending"
	}
	return true, ""
}

func (s *State) CatalogSize() (total, cacheable int) {
	for _, ti := range *s.catalog.Load() {
		total++
		if ti.cacheable {
			cacheable++
		}
	}
	return
}

// ---------------- runner ----------------

type Runner struct {
	Cfg     PGConfig
	Pub     string // publication name
	St      *State
	Log     *slog.Logger
	Exclude map[string]bool // relnames never cached
	// Credentials, if set, is called before every (re)connect so a rotated
	// database secret is picked up.
	Credentials func(ctx context.Context) (user, password string, err error)
	// SkipDDLTrigger never tries to install the event trigger. One a superuser
	// installed (valkey-pg install-ddl-trigger) is still used.
	SkipDDLTrigger bool

	fingerprints map[string]string // schema.table -> definition, polled only without the trigger
}

// The catalog is re-read this often. Without the DDL event trigger it is also
// how schema changes and lost replica identities are found, so it runs faster.
const (
	CatalogEvery         = 10 * time.Second
	CatalogEveryDegraded = time.Second
)

func (r *Runner) Run(ctx context.Context) {
	backoff := time.Second
	for ctx.Err() == nil {
		start := time.Now()
		err := r.runOnce(ctx)
		r.St.ready.Store(false)
		if ctx.Err() != nil {
			return
		}
		r.St.C.Inc("cdc_restarts")
		if b := Classify(err); b != "" {
			r.St.setBlocker(b)
			r.Log.Error("cdc stream can't start; cache bypassed until the primary is fixed", "err", err, "blocker", b)
		} else {
			r.St.setBlocker("")
			r.Log.Error("cdc stream stopped; cache bypassed until it reconnects", "err", err)
		}
		if time.Since(start) > time.Minute {
			backoff = time.Second
		}
		time.Sleep(backoff)
		if backoff < 10*time.Second {
			backoff *= 2
		}
	}
}

func randomEpoch() uint64 {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return binary.LittleEndian.Uint64(b[:])
}

func (r *Runner) runOnce(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if r.Credentials != nil {
		u, p, err := r.Credentials(ctx)
		if err != nil {
			return fmt.Errorf("credentials: %w", err)
		}
		r.Cfg.User, r.Cfg.Password = u, p
	}

	meta, err := r.Cfg.Connect(ctx)
	if err != nil {
		return fmt.Errorf("meta connect: %w", err)
	}
	var loops sync.WaitGroup
	defer meta.Close(context.Background()) // runs last: after cancel and loops.Wait below
	defer loops.Wait()
	defer cancel()
	if err := r.checkPrimary(ctx, meta); err != nil {
		return err
	}
	if err := checkServer(ctx, meta); err != nil {
		return err
	}
	// Never queue behind (or block) the customer's DDL for long.
	if _, err := meta.Exec(ctx, `SET lock_timeout = '2s'`); err != nil {
		return err
	}
	if err := r.ensurePublication(ctx, meta); err != nil {
		return err
	}
	r.ensureDDLTrigger(ctx, meta)
	if err := r.refreshCatalog(ctx, meta, true); err != nil {
		return err
	}

	pc, err := r.Cfg.pgconnConfig(true)
	if err != nil {
		return err
	}
	conn, err := pgconn.ConnectConfig(ctx, pc)
	if err != nil {
		return privilegeError(BlockerReplication, fmt.Errorf("replication connect: %w", err))
	}
	defer conn.Close(context.Background())

	// Temporary slot: dropped by the server when this connection ends, so a
	// dead or partitioned proxy can never make the primary retain WAL.
	slot := fmt.Sprintf("valkey_pg_%x", randomEpoch()&0xffffffffffff)
	res, err := pglogrepl.CreateReplicationSlot(ctx, conn, slot, "pgoutput",
		pglogrepl.CreateReplicationSlotOptions{Temporary: true, Mode: pglogrepl.LogicalReplication, SnapshotAction: "NOEXPORT_SNAPSHOT"})
	if err != nil {
		return fmt.Errorf("create slot: %w", err)
	}
	startLSN, err := pglogrepl.ParseLSN(res.ConsistentPoint)
	if err != nil {
		return err
	}
	err = pglogrepl.StartReplication(ctx, conn, slot, startLSN, pglogrepl.StartReplicationOptions{
		PluginArgs: []string{"proto_version '1'", fmt.Sprintf("publication_names '%s'", strings.ReplaceAll(r.Pub, "'", "''")), "messages 'true'"},
	})
	if err != nil {
		return fmt.Errorf("start replication: %w", err)
	}

	// New epoch: nothing cached before this slot existed is ever read again.
	r.St.applied.Store(uint64(startLSN))
	r.St.tables.Range(func(_, v any) bool { v.(*tableGen).pendingFrom.Store(0); return true })
	epoch := randomEpoch()
	r.St.epoch.Store(epoch)
	r.St.setBlocker("")
	r.St.ready.Store(true)
	r.Log.Info("cdc streaming", "slot", slot, "start_lsn", startLSN.String(), "publication", r.Pub,
		"epoch", fmt.Sprintf("%016x", epoch), "ddl_trigger", r.St.DDLTrigger())

	loops.Add(1)
	go func() { defer loops.Done(); r.catalogLoop(ctx, meta) }()
	if r.St.MaxStaleness > 0 {
		go func() {
			tick := time.NewTicker(5 * time.Millisecond)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case now := <-tick.C:
					r.St.flushDue(now)
				}
			}
		}()
	}

	var (
		rel        = map[uint32]string{}
		txTables   = map[string]bool{}
		txDDL      bool
		inTxn      bool
		lastStatus time.Time
	)
	lastRecv := time.Now()
	r.St.lastRecv.Store(lastRecv.UnixNano())
	sendStatus := func() error {
		lastStatus = time.Now()
		// ReplyRequested makes the server answer with a keepalive, so a
		// half-open connection is detected within seconds, not TCP timeouts.
		return pglogrepl.SendStandbyStatusUpdate(ctx, conn, pglogrepl.StandbyStatusUpdate{WALWritePosition: pglogrepl.LSN(r.St.Applied()), ReplyRequested: true})
	}

	for {
		if time.Since(lastStatus) > time.Second {
			if err := sendStatus(); err != nil {
				return fmt.Errorf("status update: %w", err)
			}
		}
		rctx, rcancel := context.WithDeadline(ctx, time.Now().Add(time.Second))
		raw, err := conn.ReceiveMessage(rctx)
		rcancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if pgconn.Timeout(err) {
				// Generous: an overloaded primary can be slow to answer, and a
				// reconnect empties the cache (more load). TCP keepalives on the
				// socket catch dead peers independently.
				if time.Since(lastRecv) > 30*time.Second {
					return errors.New("change stream silent for 30s; treating connection as dead")
				}
				continue
			}
			return fmt.Errorf("receive: %w", err)
		}
		lastRecv = time.Now()
		r.St.lastRecv.Store(lastRecv.UnixNano())
		switch m := raw.(type) {
		case *pgproto3.ErrorResponse:
			return fmt.Errorf("server error: %s", m.Message)
		case *pgproto3.CopyData:
			switch m.Data[0] {
			case pglogrepl.PrimaryKeepaliveMessageByteID:
				pkm, err := pglogrepl.ParsePrimaryKeepaliveMessage(m.Data[1:])
				if err != nil {
					return err
				}
				if !inTxn && uint64(pkm.ServerWALEnd) > r.St.Applied() {
					r.St.applied.Store(uint64(pkm.ServerWALEnd))
				}
				if pkm.ReplyRequested {
					if err := sendStatus(); err != nil {
						return err
					}
				}
			case pglogrepl.XLogDataByteID:
				xld, err := pglogrepl.ParseXLogData(m.Data[1:])
				if err != nil {
					return err
				}
				lm, err := pglogrepl.Parse(xld.WALData)
				if err != nil {
					return fmt.Errorf("decode: %w", err)
				}
				switch v := lm.(type) {
				case *pglogrepl.RelationMessage:
					rel[v.RelationID] = v.RelationName
				case *pglogrepl.BeginMessage:
					inTxn = true
				case *pglogrepl.InsertMessage:
					txTables[rel[v.RelationID]] = true
				case *pglogrepl.UpdateMessage:
					txTables[rel[v.RelationID]] = true
				case *pglogrepl.DeleteMessage:
					txTables[rel[v.RelationID]] = true
				case *pglogrepl.TruncateMessage:
					for _, id := range v.RelationIDs {
						txTables[rel[id]] = true
					}
				case *pglogrepl.LogicalDecodingMessage:
					if v.Prefix == "valkey_pg_ddl" {
						if v.Transactional {
							txDDL = true
						} else {
							r.onDDL()
						}
					}
				case *pglogrepl.CommitMessage:
					now := time.Now()
					for t := range txTables {
						r.St.onCommit(t, uint64(v.TransactionEndLSN), now)
					}
					if txDDL {
						r.onDDL()
					}
					r.St.C.Inc("commits")
					r.St.C.Add("changed_tables", int64(len(txTables)))
					r.St.applied.Store(uint64(v.TransactionEndLSN))
					r.St.lastCommit.Store(v.CommitTime.UnixNano())
					r.St.Lag.Observe(time.Since(v.CommitTime))
					clear(txTables)
					txDDL, inTxn = false, false
				}
			}
		}
	}
}

func (r *Runner) onDDL() {
	// Tables may have been dropped and recreated (not yet published): serve
	// nothing from cache until the catalog is rebuilt.
	r.St.catVersion.Add(1)
	empty := map[string]tableInfo{}
	r.St.catalog.Store(&empty)
	r.St.epoch.Store(randomEpoch())
	r.St.C.Inc("ddl_flushes")
	select {
	case r.St.refresh <- struct{}{}:
	default:
	}
}

// ErrReadOnlyUpstream means the change stream reached a standby. Run retries.
var ErrReadOnlyUpstream = errors.New("upstream is read-only (a standby, an Aurora reader, or the old primary during a failover); the change stream needs the primary")

// checkPrimary fails fast when the upstream is a standby. After a failover, a
// writer endpoint (an Aurora cluster endpoint, a DNS name in front of a
// Patroni or Multi-AZ primary) can resolve to the old primary, now read-only,
// for a few seconds. Without this check the attempt fails later with a
// misleading error (CREATE PUBLICATION, pg_hba, a missing DDL trigger).
func (r *Runner) checkPrimary(ctx context.Context, c *pgx.Conn) error {
	var standby bool
	if err := c.QueryRow(ctx, `SELECT pg_is_in_recovery()`).Scan(&standby); err != nil {
		return fmt.Errorf("check primary: %w", err)
	}
	if standby {
		r.St.C.Inc("cdc_upstream_read_only")
		return ErrReadOnlyUpstream
	}
	return nil
}

func (r *Runner) ensurePublication(ctx context.Context, c *pgx.Conn) error {
	var exists bool
	if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_publication WHERE pubname = $1)`, r.Pub).Scan(&exists); err != nil {
		return fmt.Errorf("check publication: %w", err)
	}
	if exists {
		return nil
	}
	_, err := c.Exec(ctx, fmt.Sprintf(`CREATE PUBLICATION %s WITH (publish = 'insert, update, delete, truncate', publish_via_partition_root = true)`, pgx.Identifier{r.Pub}.Sanitize()))
	if err != nil {
		return privilegeError(BlockerCreate, fmt.Errorf("create publication (needs CREATE on the database): %w", err))
	}
	r.Log.Info("created publication", "name", r.Pub)
	return nil
}

// InstallDDLTrigger installs the event trigger that makes DDL on the primary
// emit a logical message, so the cache flushes. It needs a role that can
// create event triggers (superuser, or rds_superuser on RDS). It runs in one
// transaction, so a role that can't leaves nothing behind. SECURITY DEFINER
// and swallow-all-errors: the trigger must never make a customer's DDL fail.
func InstallDDLTrigger(ctx context.Context, c *pgx.Conn) error {
	return pgx.BeginFunc(ctx, c, func(tx pgx.Tx) error {
		// Every valkey-pg replica of this database installs the same trigger,
		// and after a failover they all reconnect at once. Concurrent CREATE
		// OR REPLACE FUNCTION fails with "tuple concurrently updated", so
		// take turns.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('valkey_pg_ddl_trigger'))`); err != nil {
			return err
		}
		for _, s := range ddlTriggerSQL {
			if _, err := tx.Exec(ctx, s); err != nil {
				return err
			}
		}
		return nil
	})
}

var ddlTriggerSQL = []string{
	`CREATE SCHEMA IF NOT EXISTS valkey_pg`,
	`CREATE OR REPLACE FUNCTION valkey_pg.ddl_notify() RETURNS event_trigger LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog AS $$
	 DECLARE r record;
	 BEGIN
	   -- In the same transaction as the DDL: a table that just lost its
	   -- replica identity leaves every valkey-pg publication, so its UPDATE and
	   -- DELETE keep working.
	   BEGIN
	     FOR r IN SELECT p.pubname, n.nspname, c.relname
	              FROM pg_publication_rel pr JOIN pg_publication p ON p.oid = pr.prpubid
	              JOIN pg_class c ON c.oid = pr.prrelid JOIN pg_namespace n ON n.oid = c.relnamespace
	              WHERE p.pubname LIKE 'valkey\_pg\_%' AND NOT (CASE c.relreplident
	         WHEN 'f' THEN true
	         WHEN 'd' THEN EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary AND i.indimmediate)
	         WHEN 'i' THEN EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisreplident)
	         ELSE false END)
	     LOOP
	       EXECUTE format('ALTER PUBLICATION %I DROP TABLE %I.%I', r.pubname, r.nspname, r.relname);
	     END LOOP;
	   EXCEPTION WHEN OTHERS THEN NULL;
	   END;
	   BEGIN
	     PERFORM pg_logical_emit_message(true, 'valkey_pg_ddl', tg_tag);
	   EXCEPTION WHEN OTHERS THEN NULL;
	   END;
	 END $$`,
	`DO $$ BEGIN
	   IF NOT EXISTS (SELECT 1 FROM pg_event_trigger WHERE evtname = 'valkey_pg_ddl') THEN
	     CREATE EVENT TRIGGER valkey_pg_ddl ON ddl_command_end EXECUTE FUNCTION valkey_pg.ddl_notify();
	   END IF;
	 END $$`,
	`ALTER EVENT TRIGGER valkey_pg_ddl ENABLE ALWAYS`,
}

// ddlTriggerActiveSQL is true when valkey_pg_ddl exists, calls our function,
// fires in every session_replication_role, and event triggers are not turned
// off server-wide (event_triggers, PostgreSQL 17 and later).
const ddlTriggerActiveSQL = `SELECT EXISTS (
	  SELECT 1 FROM pg_event_trigger e JOIN pg_proc p ON p.oid = e.evtfoid JOIN pg_namespace n ON n.oid = p.pronamespace
	  WHERE e.evtname = 'valkey_pg_ddl' AND e.evtevent = 'ddl_command_end' AND e.evtenabled = 'A'
	    AND n.nspname = 'valkey_pg' AND p.proname = 'ddl_notify')
	AND coalesce(current_setting('event_triggers', true), 'on') = 'on'`

// ensureDDLTrigger installs the trigger if the role can, then records whether
// one is active. A role that can't create event triggers (a non-superuser on
// self-managed Postgres) still benefits from one a superuser installed.
func (r *Runner) ensureDDLTrigger(ctx context.Context, c *pgx.Conn) {
	var installErr error
	if !r.SkipDDLTrigger {
		installErr = InstallDDLTrigger(ctx, c)
	}
	var active bool
	if err := c.QueryRow(ctx, ddlTriggerActiveSQL).Scan(&active); err != nil {
		r.Log.Warn("cannot check the DDL event trigger", "err", err)
	}
	r.setDDLTrigger(active, installErr, true)
}

// setDDLTrigger records the trigger's state. Losing it while streaming flushes
// the cache, because DDL since it was dropped may have gone unseen.
func (r *Runner) setDDLTrigger(active bool, installErr error, connecting bool) {
	was := r.St.ddlTrigger.Swap(active)
	switch {
	case active && (connecting || !was):
		r.Log.Info("DDL event trigger active", "trigger", "valkey_pg_ddl")
	case !active && (connecting || was):
		r.St.C.Inc("ddl_trigger_missing")
		args := []any{"poll_every", CatalogEveryDegraded.String(),
			"fix", "a superuser runs valkey-pg install-ddl-trigger once on this database"}
		if installErr != nil {
			args = append(args, "install_err", installErr.Error())
		}
		r.Log.Warn("DDL event trigger missing: degraded mode. Schema changes and tables that lose their replica identity are found by polling the catalog, so for up to one poll cached results can have the old shape and UPDATE/DELETE on such a table fail", args...)
		if was && !connecting {
			r.onDDL()
		}
	}
}

func (r *Runner) catalogLoop(ctx context.Context, meta *pgx.Conn) {
	var last time.Time
	for {
		every := CatalogEvery
		if !r.St.ddlTrigger.Load() {
			every = CatalogEveryDegraded
		}
		t := time.NewTimer(every)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		case <-r.St.refresh:
			t.Stop()
			if d := time.Since(last); d < time.Second { // unknown tables (e.g. temp) must not hammer the primary
				time.Sleep(time.Second - d)
			}
		}
		last = time.Now()
		if err := r.refreshCatalog(ctx, meta, false); err != nil && ctx.Err() == nil {
			r.Log.Warn("catalog refresh failed", "err", err)
		}
	}
}

type relRow struct {
	name, schema, kind, persistence, replident      string
	rls, hasPK, isPartition, published, hasChildren bool
	fingerprint                                     *string
}

func (r *Runner) refreshCatalog(ctx context.Context, c *pgx.Conn, initial bool) error {
	version := r.St.catVersion.Load()
	if !initial {
		var active bool
		if err := c.QueryRow(ctx, ddlTriggerActiveSQL).Scan(&active); err != nil {
			return err
		}
		r.setDDLTrigger(active, nil, false)
	}
	poll := !r.St.ddlTrigger.Load()
	// Without the trigger, a hash of each relation's definition (columns,
	// types, privileges, identity) stands in for the DDL message.
	rows, err := c.Query(ctx, `
		SELECT c.relname, n.nspname, c.relkind::text, c.relpersistence::text, c.relreplident::text,
		       c.relrowsecurity,
		       CASE c.relreplident
		         WHEN 'f' THEN true
		         WHEN 'd' THEN EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary AND i.indimmediate)
		         WHEN 'i' THEN EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisreplident)
		         ELSE false END,
		       c.relispartition,
		       EXISTS (SELECT 1 FROM pg_publication_rel pr JOIN pg_publication p ON p.oid = pr.prpubid
		               WHERE p.pubname = $1 AND pr.prrelid = c.oid),
		       c.relhassubclass,
		       CASE WHEN $2::bool THEN md5(concat_ws(' ', c.oid::text, c.relkind::text, c.relacl::text,
		         (SELECT string_agg(concat_ws(':', a.attnum::text, a.attname::text, a.atttypid::text, a.atttypmod::text,
		                                      a.attcollation::text, a.attacl::text), ',' ORDER BY a.attnum)
		          FROM pg_attribute a WHERE a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped))) END
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname NOT IN ('pg_catalog', 'information_schema', 'valkey_pg')
		  AND n.nspname NOT LIKE 'pg\_%'
		  AND c.relkind IN ('r', 'p', 'v', 'm', 'f')`, r.Pub, poll)
	if err != nil {
		return err
	}
	var list []relRow
	for rows.Next() {
		var x relRow
		if err := rows.Scan(&x.name, &x.schema, &x.kind, &x.persistence, &x.replident, &x.rls, &x.hasPK, &x.isPartition, &x.published, &x.hasChildren, &x.fingerprint); err != nil {
			rows.Close()
			return err
		}
		list = append(list, x)
	}
	rows.Close()
	if rows.Err() != nil {
		return rows.Err()
	}
	r.checkFingerprints(list, poll, initial)

	old := *r.St.catalog.Load()
	next := map[string]tableInfo{}
	var toPublish []relRow
	verdict := func(x relRow) (bool, string) {
		switch {
		case r.Exclude[x.name]:
			return false, "excluded"
		case x.kind == "v" || x.kind == "m":
			return false, "view"
		case x.kind == "f":
			return false, "foreign_table"
		case x.isPartition:
			return false, "partition"
		case x.kind == "p":
			// TRUNCATE of a single partition is not streamed for the root.
			return false, "partitioned_table"
		case x.hasChildren:
			// A read of an inheritance parent includes child rows, whose
			// changes arrive under the children's names.
			return false, "inheritance_parent"
		case x.persistence != "p":
			return false, "unlogged_or_temp"
		case x.rls:
			return false, "row_level_security"
		case !x.hasPK: // no usable replica identity (none, deferrable PK, dropped identity index)
			// Publishing a table without a replica identity would make its
			// UPDATE/DELETE fail on the primary. Never do that.
			return false, "no_primary_key"
		}
		return true, ""
	}
	var toUnpublish []relRow
	for _, x := range list {
		ok, why := verdict(x)
		if ok && !x.published {
			toPublish = append(toPublish, x)
		}
		if x.published && !x.hasPK {
			toUnpublish = append(toUnpublish, x)
		}
		prev, seen := next[x.name]
		if seen && !prev.cacheable {
			continue // same relname in several schemas: any unsafe one wins
		}
		next[x.name] = tableInfo{cacheable: ok, reason: why}
	}

	for _, x := range toUnpublish {
		// A published table without a replica identity makes UPDATE/DELETE
		// fail on the primary. Remove it immediately.
		q := fmt.Sprintf(`ALTER PUBLICATION %s DROP TABLE %s`, pgx.Identifier{r.Pub}.Sanitize(), pgx.Identifier{x.schema, x.name}.Sanitize())
		if _, err := c.Exec(ctx, q); err != nil {
			r.Log.Error("table lost its primary key but could not be removed from the publication; its UPDATE/DELETE will fail until it is", "table", x.schema+"."+x.name, "err", err)
		} else {
			r.Log.Warn("unpublished table that lost its replica identity", "table", x.schema+"."+x.name)
		}
		r.St.C.Inc("tables_unpublished")
	}
	if len(toPublish) > 0 {
		var flushLSN uint64
		for _, x := range toPublish {
			q := fmt.Sprintf(`ALTER PUBLICATION %s ADD TABLE ONLY %s`, pgx.Identifier{r.Pub}.Sanitize(), pgx.Identifier{x.schema, x.name}.Sanitize())
			if _, err := c.Exec(ctx, q); err != nil {
				r.Log.Warn("cannot add table to publication; it will not be cached", "table", x.schema+"."+x.name, "err", err)
				next[x.name] = tableInfo{cacheable: false, reason: "publish_failed"}
				continue
			}
			r.Log.Info("published table", "table", x.schema+"."+x.name)
		}
		if !initial {
			var s string
			if err := c.QueryRow(ctx, `SELECT pg_current_wal_flush_lsn()::text`).Scan(&s); err == nil {
				if l, err := pglogrepl.ParseLSN(s); err == nil {
					flushLSN = uint64(l)
				}
			}
			for _, x := range toPublish {
				if ti := next[x.name]; ti.cacheable {
					ti.readyAtLSN = flushLSN
					next[x.name] = ti
					// Anything cached for this name before it was published
					// must never be served.
					r.St.table(x.name).gen.Add(1)
				}
			}
		}
	}
	// Keep pending readiness from the previous catalog.
	for name, ti := range next {
		if p, ok := old[name]; ok && p.readyAtLSN > ti.readyAtLSN {
			ti.readyAtLSN = p.readyAtLSN
			next[name] = ti
		}
	}
	if r.St.catVersion.Load() != version {
		// A DDL arrived while we read pg_class: this snapshot may predate it.
		select {
		case r.St.refresh <- struct{}{}:
		default:
		}
		return nil
	}
	r.St.catalog.Store(&next)
	return nil
}

// checkFingerprints flushes the cache when any relation's definition changed
// since the last poll, which is what the DDL message does with the trigger.
func (r *Runner) checkFingerprints(list []relRow, poll, initial bool) {
	if !poll {
		r.fingerprints = nil
		return
	}
	next := make(map[string]string, len(list))
	for _, x := range list {
		if x.fingerprint != nil {
			next[x.schema+"."+x.name] = *x.fingerprint
		}
	}
	prev := r.fingerprints
	r.fingerprints = next
	if prev == nil || initial {
		return // a new epoch or a fresh baseline: nothing cached under it yet
	}
	changed := len(prev) != len(next)
	for k, v := range next {
		if changed {
			break
		}
		changed = prev[k] != v
	}
	if changed {
		r.St.C.Inc("ddl_polled")
		r.onDDL()
	}
}

// Teardown removes everything valkey-pg created on the primary.
func Teardown(ctx context.Context, cfg PGConfig, pub string) error {
	c, err := cfg.Connect(ctx)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	var errs []string
	if _, err := c.Exec(ctx, fmt.Sprintf(`DROP PUBLICATION IF EXISTS %s`, pgx.Identifier{pub}.Sanitize())); err != nil {
		errs = append(errs, err.Error())
	}
	// The event trigger and schema are shared by every valkey-pg replica of this
	// database: drop them only when no other valkey-pg publication remains.
	var others int
	if err := c.QueryRow(ctx, `SELECT count(*) FROM pg_publication WHERE pubname LIKE 'valkey\_pg\_%'`).Scan(&others); err != nil {
		errs = append(errs, err.Error())
	} else if others == 0 {
		// A trigger a superuser installed for a non-superuser proxy role
		// (valkey-pg install-ddl-trigger) is not this role's to drop.
		var foreign bool
		if err := c.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_event_trigger
		      WHERE evtname = 'valkey_pg_ddl' AND NOT pg_has_role(current_user, evtowner, 'MEMBER'))
		  OR EXISTS (SELECT 1 FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		      WHERE n.nspname = 'valkey_pg' AND p.proname = 'ddl_notify' AND NOT pg_has_role(current_user, p.proowner, 'MEMBER'))`).Scan(&foreign); err != nil {
			errs = append(errs, err.Error())
		} else if !foreign {
			if err := RemoveDDLTrigger(ctx, c); err != nil {
				errs = append(errs, err.Error())
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("teardown: %s", strings.Join(errs, "; "))
	}
	return nil
}

// RemoveDDLTrigger drops the event trigger, its function and the valkey_pg
// schema if it is empty.
func RemoveDDLTrigger(ctx context.Context, c *pgx.Conn) error {
	for _, s := range []string{`DROP EVENT TRIGGER IF EXISTS valkey_pg_ddl`, `DROP FUNCTION IF EXISTS valkey_pg.ddl_notify()`} {
		if _, err := c.Exec(ctx, s); err != nil {
			return err
		}
	}
	// RESTRICT: if the customer keeps their own objects in a schema named
	// valkey_pg, it stays. Only an empty schema is removed.
	_, _ = c.Exec(ctx, `DROP SCHEMA IF EXISTS valkey_pg RESTRICT`)
	return nil
}
