package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/meet-bhagdev/valkey-pg/internal/analyze"
	"github.com/meet-bhagdev/valkey-pg/internal/bench"
	"github.com/meet-bhagdev/valkey-pg/internal/metrics"
)

// ---------- connections ----------

type endpoint struct {
	addr string // host:port
	tls  *tls.Config
	alts []endpoint // more replicas behind the same side (--replica a,b,c), used round robin
}

type creds struct{ user, pass, db string }

func connector(ep endpoint, cr creds, app string) bench.Connector {
	return func(ctx context.Context) (*pgx.Conn, error) {
		host, ps, _ := net.SplitHostPort(ep.addr)
		port, _ := strconv.Atoi(ps)
		cfg, err := pgx.ParseConfig(fmt.Sprintf("host=%s port=%d dbname=%s sslmode=disable connect_timeout=10", host, port, cr.db))
		if err != nil {
			return nil, err
		}
		cfg.User, cfg.Password, cfg.TLSConfig, cfg.Fallbacks = cr.user, cr.pass, ep.tls, nil
		cfg.RuntimeParams["application_name"] = app
		return pgx.ConnectConfig(ctx, cfg)
	}
}

// spread connects each new connection to the next of ep and its alts, so a
// side's readers (and their reconnects) divide evenly across the replicas.
func spread(ep endpoint, cr creds, app string) bench.Connector {
	if len(ep.alts) == 0 {
		return connector(ep, cr, app)
	}
	all := []bench.Connector{connector(endpoint{addr: ep.addr, tls: ep.tls}, cr, app)}
	for _, a := range ep.alts {
		all = append(all, connector(a, cr, app))
	}
	var n atomic.Uint64
	return func(ctx context.Context) (*pgx.Conn, error) {
		return all[(n.Add(1)-1)%uint64(len(all))](ctx)
	}
}

type benchConn struct {
	f       dbFlags
	replica *string
	valkey  *string
}

func (b benchConn) resolve(ctx context.Context) (primary, replica, valkey endpoint, cr creds, err error) {
	cfg, err := b.f.config(ctx)
	if err != nil {
		return
	}
	cr = creds{cfg.User, cfg.Password, cfg.Database}
	primary = endpoint{addr: *b.f.upstream, tls: cfg.TLS}
	for i, addr := range splitNonEmpty(*b.replica) {
		h, _, e := net.SplitHostPort(addr)
		if e != nil {
			err = fmt.Errorf("--replica %q: %w", addr, e)
			return
		}
		t, e := upstreamTLSConfig(*b.f.tlsMode, h, *b.f.ca)
		if e != nil {
			err = e
			return
		}
		if i == 0 {
			replica = endpoint{addr: addr, tls: t}
		} else {
			replica.alts = append(replica.alts, endpoint{addr: addr, tls: t})
		}
	}
	if *b.valkey != "" {
		// The proxy presents a self-signed certificate: encrypted, not pinned
		// (sslmode=require). Supply a real cert to valkey-pg serve for verify-full.
		valkey = endpoint{addr: *b.valkey, tls: &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}}
	}
	return
}

func addBenchConn(fs *flag.FlagSet) benchConn {
	return benchConn{
		f:       addDBFlags(fs),
		replica: fs.String("replica", "", "A: RDS read replica host:port, or several comma-separated to spread side A's readers across them"),
		valkey:  fs.String("valkey-replica", "", "B: Valkey replica (valkey-pg) host:port"),
	}
}

// ---------- valkey-pg load ----------

func cmdLoad(args []string) error {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	bc := addBenchConn(fs)
	schema := fs.String("schema", "all", "shop | pgbench | all")
	shopScale := fs.Float64("shop-scale", 1, "1 = 1M customers, 5M orders, 15M order items")
	pgbScale := fs.Int("pgbench-scale", 100, "pgbench scale (100 = 10M accounts)")
	_ = fs.Parse(args)
	ctx := context.Background()
	p, _, _, cr, err := bc.resolve(ctx)
	if err != nil {
		return err
	}
	conn := connector(p, cr, "valkey-pg-load")
	logf := func(f string, a ...any) {
		fmt.Printf("%s  "+f+"\n", append([]any{time.Now().Format("15:04:05")}, a...)...)
	}
	start := time.Now()
	if *schema == "shop" || *schema == "all" {
		if err := bench.LoadShop(ctx, conn, *shopScale, logf); err != nil {
			return err
		}
	}
	if *schema == "pgbench" || *schema == "all" {
		if err := bench.LoadPgbench(ctx, conn, *pgbScale, logf); err != nil {
			return err
		}
	}
	logf("loaded in %s", time.Since(start).Round(time.Second))
	return nil
}

// ---------- valkey-pg fit ----------

func cmdFit(args []string) error {
	fs := flag.NewFlagSet("fit", flag.ExitOnError)
	f := addDBFlags(fs)
	top := fs.Int("top", 8, "statements to list")
	_ = fs.Parse(args)
	ctx := context.Background()
	cfg, err := f.config(ctx)
	if err != nil {
		return err
	}
	c, err := cfg.Connect(ctx)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	rows, err := c.Query(ctx, `SELECT query, calls, total_exec_time FROM pg_stat_statements WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database()) AND calls > 0`)
	if err != nil {
		return fmt.Errorf("pg_stat_statements: %w (is it in shared_preload_libraries and created with CREATE EXTENSION?)", err)
	}
	type st struct {
		q      string
		calls  int64
		ms     float64
		ok     bool
		reason string
	}
	var all []st
	hidden := 0
	an := analyze.New(10000)
	for rows.Next() {
		var s st
		if err := rows.Scan(&s.q, &s.calls, &s.ms); err != nil {
			return err
		}
		if s.q == "<insufficient privilege>" { // another role's statement
			hidden++
			continue
		}
		a := an.Analyze(s.q)
		if a.Kind != analyze.KindSelect {
			continue
		}
		s.ok, s.reason = a.Cacheable, a.Reason
		all = append(all, s)
	}
	rows.Close()
	// Tables without a primary key can't be published, so can't be cached.
	nopk := map[string]bool{}
	r2, err := c.Query(ctx, `SELECT c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'r' AND n.nspname NOT IN ('pg_catalog','information_schema') AND c.relreplident = 'd'
		AND NOT EXISTS (SELECT 1 FROM pg_index i WHERE i.indrelid = c.oid AND i.indisprimary)`)
	if err == nil {
		for r2.Next() {
			var n string
			_ = r2.Scan(&n)
			nopk[n] = true
		}
		r2.Close()
	}
	var total, cacheable float64
	for i := range all {
		if all[i].ok {
			for _, t := range an.Analyze(all[i].q).Tables {
				if nopk[t] {
					all[i].ok, all[i].reason = false, "no_primary_key:"+t
				}
			}
		}
		total += all[i].ms
		if all[i].ok {
			cacheable += all[i].ms
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ms > all[j].ms })
	fmt.Printf("\n  Read time on %s (%s): %.0f s across %d SELECT statements\n", *f.upstream, cfg.Database, total/1000, len(all))
	if hidden > 0 {
		fmt.Printf("  %d statements from other roles are hidden from %s: GRANT pg_read_all_stats TO %s to include them\n", hidden, cfg.User, cfg.User)
	}
	if total > 0 {
		fmt.Printf("  \033[1mCacheable: %.0f%%\033[0m of read time\n\n", 100*cacheable/total)
	}
	for i, s := range all {
		if i == *top {
			break
		}
		mark := "\033[32mcache\033[0m"
		if !s.ok {
			mark = "\033[33mpass \033[0m " + s.reason
		}
		q := strings.Join(strings.Fields(s.q), " ")
		if len(q) > 90 {
			q = q[:87] + "..."
		}
		fmt.Printf("  %5.1f%%  %s  %s\n", 100*s.ms/total, mark, q)
	}
	fmt.Println()
	return nil
}

// ---------- valkey-pg bench ----------

type sideResult struct {
	Name           string                     `json:"name"`
	Window         [2]time.Time               `json:"measured_window"`
	Ops            int64                      `json:"ops"`
	QPS            float64                    `json:"qps"`
	Errors         int64                      `json:"errors"`
	LastError      string                     `json:"last_error,omitempty"`
	Latency        metrics.Summary            `json:"latency"`
	PerQuery       map[string]metrics.Summary `json:"per_query"`
	Staleness      metrics.Summary            `json:"staleness"`
	StaleTO        int64                      `json:"staleness_timeouts"`
	StalePendingMs float64                    `json:"staleness_pending_at_end_ms,omitempty"`
	ProbeReads     int64                      `json:"probe_reads"`
	ProbeOld       int64                      `json:"probe_reads_old_value"`
	ProbeErrors    int64                      `json:"probe_errors,omitempty"`
	VerifyReads    int64                      `json:"verify_reads"`
	Checks         int64                      `json:"verify_checks"`
	Transient      int64                      `json:"verify_transient"`
	Persistent     int64                      `json:"verify_unresolved_live"`
	VerifyCut      int64                      `json:"verify_cut_at_end,omitempty"`
	Settled        bench.SettledResult        `json:"settled_verify"`
	Proxy          map[string]int64           `json:"proxy_counters,omitempty"`
	ProxyNote      string                     `json:"proxy_note,omitempty"`
	WriteOps       int64                      `json:"write_ops"`
	WriteErrors    int64                      `json:"write_errors"`
	WritesPS       float64                    `json:"writes_per_s"`
	Writes         metrics.Summary            `json:"writes"`
	WriteLastError string                     `json:"write_last_error,omitempty"`
	CPU            map[string]cpuStat         `json:"cpu,omitempty"`
	CPUWindow      *[2]time.Time              `json:"cpu_window,omitempty"`
	CPUNote        string                     `json:"cpu_note,omitempty"`
}

type runResult struct {
	Workload    string          `json:"workload"`
	Clients     int             `json:"clients"`
	ReadRate    float64         `json:"read_rate"`
	WriteRate   float64         `json:"write_rate"`
	Duration    string          `json:"duration"`
	Freshness   string          `json:"freshness"`
	Concurrent  bool            `json:"concurrent"`
	Settle      string          `json:"settle"`
	Started     time.Time       `json:"started"`
	Sides       []sideResult    `json:"sides"`
	Writes      metrics.Summary `json:"writes"` // every side's measured window
	WriteOps    int64           `json:"write_ops"`
	WriteErrors int64           `json:"write_errors"`
}

func cmdBench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	bc := addBenchConn(fs)
	workload := fs.String("workload", "shop", "dashboard | shop | pgbench-select | pgbench-zipf | pgbench-agg")
	shopScale := fs.Float64("shop-scale", 1, "must match valkey-pg load")
	pgbScale := fs.Int("pgbench-scale", 100, "must match valkey-pg load")
	sides := fs.String("sides", "a,b", "which setups to run, in order: a = RDS replica, b = Valkey replica")
	concurrent := fs.Bool("concurrent", false, "run the sides at the same time (live demo) instead of one after another")
	clients := fs.Int("clients", 64, "reader connections per side")
	readRate := fs.Float64("read-rate", 0, "target reads/s per side (0 = as fast as possible)")
	writeRate := fs.Float64("write-rate", 50, "writes/s on the primary (identical for every side)")
	duration := fs.Duration("duration", 2*time.Minute, "measured duration per side")
	warmup := fs.Duration("warmup", 30*time.Second, "unmeasured warmup per side")
	probeEvery := fs.Duration("probe-every", 250*time.Millisecond, "staleness probe interval (0 = off)")
	verifyEvery := fs.Duration("verify-every", 100*time.Millisecond, "correctness check interval (0 = off)")
	settledPerQuery := fs.Int("settled-checks", 30, "settled correctness checks per query template after writes stop (0 = off)")
	settle := fs.Duration("settle", 3*time.Second, "how long a side may lag before a mismatch counts as persistent (>= max-staleness + replication lag)")
	freshness := fs.String("freshness", "", "label for the Valkey replica's freshness mode, for the report")
	statusURL := fs.String("status-url", "", "valkey-pg status endpoint (http://host:9187/status) to record hit rates")
	out := fs.String("out", "results", "results directory")
	cw := addCWFlags(fs)
	cwAlign := fs.Bool("cw-align", true, "with CloudWatch on, idle before each side so its measured window starts just before a minute boundary")
	live := fs.String("live", "", "serve live stats JSON on this address (used by valkey-pg dash)")
	publishS3 := fs.String("publish-s3", "", "with --live: write the public live feed (site/FEED.md) to s3://bucket/key every 2 s")
	feedWindow := fs.Duration("feed-window", 2*time.Second, "the Valkey replica's --max-staleness, as reported in the live feed")
	maxQueue := fs.Duration("max-queue", 0, "with --read-rate: drop sends a reader is more than this behind on, as a timed-out request (0 = queue without limit, the benchmark default)")
	trimAfter := fs.Duration("trim-new-orders", 0, "shop/dashboard: delete orders the writers inserted once older than this, so a long run doesn't grow the tables (0 = keep)")
	_ = fs.Parse(args)

	ctx := context.Background()
	primary, replica, valkey, cr, err := bc.resolve(ctx)
	if err != nil {
		return err
	}
	var w *bench.Workload
	switch {
	case *workload == "shop":
		w = bench.ShopWorkload(bench.ShopSize(*shopScale))
	case *workload == "dashboard":
		w = bench.DashboardWorkload(bench.ShopSize(*shopScale))
	case strings.HasPrefix(*workload, "pgbench-"):
		w, err = bench.PgbenchWorkload(strings.TrimPrefix(*workload, "pgbench-"), *pgbScale)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown workload %q", *workload)
	}
	pconn := connector(primary, cr, "valkey-pg-bench-writer")
	if *workload == "shop" || *workload == "dashboard" {
		if c, err := pconn(ctx); err == nil {
			var maxID int64
			if c.QueryRow(ctx, `SELECT coalesce(max(id), 0) FROM orders`).Scan(&maxID) == nil {
				bench.SeedOrderIDs(maxID)
			}
			c.Close(ctx)
		}
	}
	var all []*bench.Side
	for _, s := range splitNonEmpty(*sides) {
		switch s {
		case "a":
			if replica.addr == "" {
				return errors.New("side a needs --replica")
			}
			all = append(all, &bench.Side{Name: "A: RDS read replica", Read: spread(replica, cr, "valkey-pg-bench")})
		case "b":
			if valkey.addr == "" {
				return errors.New("side b needs --valkey-replica")
			}
			all = append(all, &bench.Side{Name: "B: Valkey replica", Read: connector(valkey, cr, "valkey-pg-bench")})
		default:
			return fmt.Errorf("unknown side %q", s)
		}
	}
	for _, sd := range all {
		sd.MaxLag = *maxQueue
	}
	res := runResult{Workload: w.Name, Clients: *clients, ReadRate: *readRate, WriteRate: *writeRate, Duration: duration.String(),
		Freshness: *freshness, Concurrent: *concurrent, Settle: settle.String(), Started: time.Now()}
	var runs [][2]time.Time // per side: first traffic to last settled read, for the CloudWatch overlap check
	var allWrites metrics.HistSnap
	ws := &bench.WriteStats{}
	lv := &liveState{sides: all, ws: ws, statusURL: *statusURL, workload: w.Name, replicas: 1 + len(replica.alts)}
	lv.lagUS.Store(-1)
	if *live != "" {
		go lv.serve(*live)
		if replica.addr != "" {
			go lv.watchReplicaLag(pconn)
		}
	}
	if *publishS3 != "" {
		if *live == "" {
			return errors.New("--publish-s3 needs --live (use valkey-pg dash)")
		}
		pub, err := newPublisher(ctx, *bc.f.region, *publishS3, *readRate, *feedWindow)
		if err != nil {
			return fmt.Errorf("publish: %w", err)
		}
		go pub.run(lv, 2*time.Second)
	}
	if *trimAfter > 0 {
		if *workload != "shop" && *workload != "dashboard" {
			return errors.New("--trim-new-orders applies to the shop and dashboard workloads")
		}
		go trimNewOrders(pconn, bench.ShopSize(*shopScale).Orders, *trimAfter)
	}

	runSides := func(group []*bench.Side) error {
		if cw.enabled() && *cwAlign {
			if d := bench.AlignDelay(time.Now(), *warmup, 2*time.Second); d > 0 {
				fmt.Printf("%s  idle %s so the measured window holds whole CloudWatch minutes\n", time.Now().Format("15:04:05"), d.Round(time.Second))
				time.Sleep(d)
			}
		}
		runStart := time.Now()
		fmt.Printf("%s  %s: warmup %s\n", runStart.Format("15:04:05"), names(group), *warmup)
		wctx, wcancel := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { defer wg.Done(); _ = bench.RunWriters(wctx, pconn, w, *writeRate, ws, 42) }()
		errc := make(chan error, 8)
		readCtx, readCancel := context.WithCancel(ctx)
		for _, s := range group {
			s := s
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := bench.RunReaders(readCtx, s, w, *clients, *readRate, 7); err != nil {
					errc <- err
				}
			}()
		}
		select {
		case err := <-errc:
			readCancel()
			wcancel()
			wg.Wait()
			return err
		case <-time.After(*warmup):
		}
		// The measured window: every counter is read at its start and end,
		// together with the clock, so reads/s divides matching numbers.
		proxyBefore := fetchCounters(*statusURL)
		mstart := time.Now()
		before := map[*bench.Side]benchSnap{}
		for _, s := range group {
			before[s] = snap(s)
		}
		wsBefore := snapWrites(ws)
		mctx, mcancel := context.WithTimeout(ctx, *duration)
		if *probeEvery > 0 {
			wg.Add(1)
			go func() { defer wg.Done(); _ = bench.RunProbe(mctx, pconn, group, *probeEvery) }()
		}
		if *verifyEvery > 0 {
			for i, s := range group {
				s := s
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					_ = bench.RunVerify(mctx, pconn, s, w, *verifyEvery, *settle, uint64(1000+i))
				}(i)
			}
		}
		ticker := time.NewTicker(10 * time.Second)
	loop:
		for {
			select {
			case <-mctx.Done():
				break loop
			case err := <-errc:
				mcancel()
				readCancel()
				wcancel()
				wg.Wait()
				return err
			case <-ticker.C:
				for _, s := range group {
					d := snap(s).sub(before[s])
					fmt.Printf("%s  %-22s %7.0f reads/s  p50 %7.2f ms  p99 %8.2f ms  errors %d\n", time.Now().Format("15:04:05"), s.Name,
						float64(d.ops)/time.Since(mstart).Seconds(), d.lat.Quantile(.5), d.lat.Quantile(.99), d.errs)
				}
			}
		}
		ticker.Stop()
		// End of the window, before anything stops or settles.
		mend := time.Now()
		after := map[*bench.Side]benchSnap{}
		pending := map[*bench.Side]time.Duration{}
		for _, s := range group {
			after[s] = snap(s)
			pending[s] = s.ProbePending(mend)
		}
		wsAfter := snapWrites(ws)
		proxyAfter := fetchCounters(*statusURL)
		elapsed := mend.Sub(mstart)
		mcancel()
		readCancel()
		wcancel()
		wg.Wait()
		settled := map[*bench.Side]bench.SettledResult{}
		if *settledPerQuery > 0 {
			fmt.Printf("%s  writes stopped; settled correctness check in %s\n", time.Now().Format("15:04:05"), *settle)
			time.Sleep(*settle)
			for _, s := range group {
				sr, err := bench.RunSettledVerify(ctx, pconn, s, w, *settledPerQuery, 99, hitCounter(s, *statusURL))
				if err != nil {
					fmt.Println("settled verify:", err)
				}
				settled[s] = sr
			}
		}
		runEnd := time.Now()
		wd := wsAfter.sub(wsBefore)
		allWrites = addSnap(allWrites, wd.lat)
		res.WriteOps += wd.ops
		res.WriteErrors += wd.errs
		for _, s := range group {
			d := after[s].sub(before[s])
			// Probe and live-check counters only run inside the window; read
			// them after their goroutines stopped so a cut-off re-check counts.
			p := snap(s).sub(before[s])
			sr := sideResult{Name: s.Name, Window: [2]time.Time{mstart, mend}, Ops: d.ops, QPS: float64(d.ops) / elapsed.Seconds(), Errors: d.errs,
				Latency: d.lat.Summary(), PerQuery: map[string]metrics.Summary{}, Staleness: p.stale.Summary(), StaleTO: p.staleTO,
				ProbeReads: p.probeReads, ProbeOld: p.probeOld, ProbeErrors: p.probeErrs, VerifyReads: p.verifyReads,
				Checks: p.checks, Transient: p.transient, Persistent: p.persistent, VerifyCut: p.cut, Settled: settled[s],
				WriteOps: wd.ops, WriteErrors: wd.errs, WritesPS: float64(wd.ops) / elapsed.Seconds(), Writes: wd.lat.Summary()}
			if pd := pending[s]; pd > 0 && float64(pd.Milliseconds()) > sr.Staleness.MaxMs {
				sr.StalePendingMs = float64(pd.Microseconds()) / 1e3
			}
			if e, ok := s.LastErr.Load().(string); ok {
				sr.LastError = e
			}
			if e, ok := ws.LastErr.Load().(string); ok && wd.errs > 0 {
				sr.WriteLastError = e
			}
			for k, h := range d.perQ {
				sr.PerQuery[k] = h.Summary()
			}
			if isValkeySide(s) && *statusURL != "" {
				if proxyBefore == nil || proxyAfter == nil {
					sr.ProxyNote = "not measured (status endpoint unreadable at window start or end)"
				} else {
					sr.Proxy = map[string]int64{}
					for k, v := range proxyAfter {
						if dv := v - proxyBefore[k]; dv != 0 {
							sr.Proxy[k] = dv
						}
					}
				}
			}
			runs = append(runs, [2]time.Time{runStart, runEnd})
			res.Sides = append(res.Sides, sr)
		}
		return nil
	}

	if *concurrent {
		if err := runSides(all); err != nil {
			return err
		}
	} else {
		for _, s := range all {
			if err := runSides([]*bench.Side{s}); err != nil {
				return err
			}
		}
	}
	res.Writes = allWrites.Summary()
	if cw.enabled() {
		collectCPU(ctx, cw, &res, runs)
	}
	return writeResults(*out, res)
}

func isValkeySide(s *bench.Side) bool { return strings.HasPrefix(s.Name, "B") }

// hitCounter lets the settled check confirm cache hits on the Valkey side.
func hitCounter(s *bench.Side, url string) bench.HitCounter {
	if !isValkeySide(s) || url == "" {
		return nil
	}
	return func() (int64, int64, bool) {
		c := fetchCounters(url)
		if c == nil {
			return 0, 0, false
		}
		h := bench.ProxyHits(c)
		return h.Hits, h.Misses + h.Bypass, true
	}
}

// collectCPU reads CloudWatch CPU for the whole minutes inside each side's
// measured window. Warmup, settle and the settled check fall outside it, and
// a window that would overlap another side's traffic (sequential runs) is
// dropped rather than mixed.
func collectCPU(ctx context.Context, cw cwFlags, res *runResult, runs [][2]time.Time) {
	type win struct {
		from, to time.Time
		ok       bool
	}
	wins := make([]win, len(res.Sides))
	var last time.Time
	for i, s := range res.Sides {
		f, t, ok := bench.WholeMinutes(s.Window[0], s.Window[1])
		if !ok {
			res.Sides[i].CPUNote = "not measured (window < 1 whole minute)"
			continue
		}
		for j := range res.Sides {
			if j != i && !res.Concurrent && runs[j][0].Before(t) && f.Before(runs[j][1]) {
				res.Sides[i].CPUNote = "not measured (window overlaps " + res.Sides[j].Name + ")"
				ok = false
			}
		}
		wins[i] = win{f, t, ok}
		if ok && t.After(last) {
			last = t
		}
	}
	if last.IsZero() {
		return
	}
	// CloudWatch publishes a minute's datapoint a minute or two after it ends.
	if d := time.Until(last.Add(100 * time.Second)); d > 0 {
		fmt.Printf("%s  collecting CloudWatch CPU in %s\n", time.Now().Format("15:04:05"), d.Round(time.Second))
		time.Sleep(d)
	}
	for i := range res.Sides {
		if !wins[i].ok {
			continue
		}
		cpu := cw.collect(ctx, res.Sides[i].Name, wins[i].from, wins[i].to)
		if partialCPU(cpu, wins[i].from, wins[i].to) {
			time.Sleep(60 * time.Second) // one retry for late datapoints
			cpu = cw.collect(ctx, res.Sides[i].Name, wins[i].from, wins[i].to)
		}
		res.Sides[i].CPU = cpu
		res.Sides[i].CPUWindow = &[2]time.Time{wins[i].from, wins[i].to}
	}
}

func partialCPU(cpu map[string]cpuStat, from, to time.Time) bool {
	want := int(to.Sub(from) / time.Minute)
	if len(cpu) == 0 {
		return true
	}
	for _, v := range cpu {
		if v.Minutes < want {
			return true
		}
	}
	return false
}

type benchSnap struct {
	ops, errs                          int64
	lat                                metrics.HistSnap
	perQ                               map[string]metrics.HistSnap
	stale                              metrics.HistSnap
	staleTO                            int64
	probeReads, probeOld, probeErrs    int64
	verifyReads                        int64
	checks, transient, persistent, cut int64
}

func snap(s *bench.Side) benchSnap {
	b := benchSnap{ops: s.Ops.Load(), errs: s.Errors.Load(), lat: s.Lat.Snapshot(), perQ: map[string]metrics.HistSnap{},
		stale: s.Stale.Snapshot(), staleTO: s.StaleTO.Load(),
		probeReads: s.ProbeReads.Load(), probeOld: s.ProbeOld.Load(), probeErrs: s.ProbeErrors.Load(), verifyReads: s.VerifyReads.Load(),
		checks: s.Checks.Load(), transient: s.Transient.Load(), persistent: s.Persistent.Load(), cut: s.VerifyCut.Load()}
	s.PerQ.Range(func(k, v any) bool { b.perQ[k.(string)] = v.(*metrics.Histogram).Snapshot(); return true })
	return b
}

func (b benchSnap) sub(o benchSnap) benchSnap {
	r := benchSnap{ops: b.ops - o.ops, errs: b.errs - o.errs, lat: b.lat.Sub(o.lat), perQ: map[string]metrics.HistSnap{},
		stale: b.stale.Sub(o.stale), staleTO: b.staleTO - o.staleTO,
		probeReads: b.probeReads - o.probeReads, probeOld: b.probeOld - o.probeOld, probeErrs: b.probeErrs - o.probeErrs,
		verifyReads: b.verifyReads - o.verifyReads, checks: b.checks - o.checks, transient: b.transient - o.transient,
		persistent: b.persistent - o.persistent, cut: b.cut - o.cut}
	for k, v := range b.perQ {
		r.perQ[k] = v.Sub(o.perQ[k])
	}
	return r
}

type writeSnap struct {
	ops, errs int64
	lat       metrics.HistSnap
}

func snapWrites(ws *bench.WriteStats) writeSnap {
	return writeSnap{ops: ws.Ops.Load(), errs: ws.Errors.Load(), lat: ws.Lat.Snapshot()}
}

func (a writeSnap) sub(b writeSnap) writeSnap {
	return writeSnap{ops: a.ops - b.ops, errs: a.errs - b.errs, lat: a.lat.Sub(b.lat)}
}

func addSnap(a, b metrics.HistSnap) metrics.HistSnap {
	for i := range a.B {
		a.B[i] += b.B[i]
	}
	a.N += b.N
	a.SumUs += b.SumUs
	return a
}

func names(g []*bench.Side) string {
	var n []string
	for _, s := range g {
		n = append(n, s.Name)
	}
	return strings.Join(n, " + ")
}

func fetchCounters(url string) map[string]int64 {
	if url == "" {
		return nil
	}
	cl := http.Client{Timeout: 2 * time.Second}
	resp, err := cl.Get(url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	var d struct {
		Counters map[string]int64 `json:"counters"`
		L1Hits   int64            `json:"l1_hits"`
	}
	if json.NewDecoder(resp.Body).Decode(&d) != nil {
		return nil
	}
	if d.Counters == nil {
		d.Counters = map[string]int64{}
	}
	if d.L1Hits > 0 {
		d.Counters["l1_hits"] = d.L1Hits
	}
	return d.Counters
}

func writeResults(dir string, r runResult) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	stamp := r.Started.Format("20060102-150405")
	base := filepath.Join(dir, stamp+"-"+r.Workload)
	b, _ := json.MarshalIndent(r, "", "  ")
	if err := os.WriteFile(base+".json", b, 0o644); err != nil {
		return err
	}
	md := scorecard(r)
	if err := os.WriteFile(base+".md", []byte(md), 0o644); err != nil {
		return err
	}
	fmt.Println()
	fmt.Println(md)
	fmt.Printf("results: %s.{json,md}\n", base)
	return nil
}

// ms formats a latency figure, or "-" when no read produced one: a side
// with no successful reads must not show 0.00 ms.
func ms(s metrics.Summary, v float64) string {
	if s.N == 0 {
		return "-"
	}
	return fmt.Sprintf("%.2f", v)
}

func scorecard(r runResult) string {
	var b strings.Builder
	mode := "one side after another"
	if r.Concurrent {
		mode = "sides at the same time"
	}
	fmt.Fprintf(&b, "## %s: %d clients/side, reads %s, writes %.0f/s on primary, %s measured, %s\n\n", r.Workload, r.Clients, rateStr(r.ReadRate), r.WriteRate, r.Duration, mode)
	if r.Freshness != "" {
		fmt.Fprintf(&b, "Valkey replica freshness: %s\n\n", r.Freshness)
	}
	fmt.Fprintf(&b, "| | reads/s | p50 ms | p99 ms | p99.9 ms | errors | staleness p50 / p99 / max ms | correct when settled | settled checks confirmed as cache hits | live checks: equal / caught up / still differing |\n|---|---:|---:|---:|---:|---:|---|---|---|---|\n")
	for _, s := range r.Sides {
		settled := "-"
		if s.Settled.Checks > 0 {
			settled = fmt.Sprintf("%d/%d", s.Settled.Checks-s.Settled.Mismatches, s.Settled.Checks)
		}
		if s.Settled.Errors > 0 {
			settled += fmt.Sprintf(" + %d errors", s.Settled.Errors)
		}
		hits := "n/a"
		switch {
		case s.Settled.HitChecks > 0:
			hits = fmt.Sprintf("%d/%d", s.Settled.Hits, s.Settled.Checks)
			if n := s.Settled.Checks - s.Settled.HitChecks; n > 0 {
				hits += fmt.Sprintf(" (%d unreadable)", n)
			}
		case strings.HasPrefix(s.Name, "B") && s.Settled.Checks > 0:
			hits = "not measured (no --status-url)"
		}
		stale := fmt.Sprintf("%.1f / %.1f / %.1f", s.Staleness.P50Ms, s.Staleness.P99Ms, s.Staleness.MaxMs)
		if s.Staleness.N == 0 {
			stale = "-"
		}
		if s.StaleTO > 0 {
			stale += fmt.Sprintf(" + %d probes > 10 s", s.StaleTO)
		}
		if s.StalePendingMs > 0 {
			stale += fmt.Sprintf(" + 1 probe unseen after %.0f ms at end", s.StalePendingMs)
		}
		if s.ProbeErrors > 0 {
			stale += fmt.Sprintf(" + %d probe read errors", s.ProbeErrors)
		}
		if s.Staleness.N == 0 && s.StaleTO == 0 && s.StalePendingMs == 0 {
			stale = "not measured"
		}
		checks := fmt.Sprintf("%d / %d / %d", s.Checks-s.Transient-s.Persistent, s.Transient, s.Persistent)
		if s.VerifyCut > 0 {
			checks += fmt.Sprintf(" + %d cut off at end", s.VerifyCut)
		}
		fmt.Fprintf(&b, "| %s | %.0f | %s | %s | %s | %d | %s | %s | %s | %s |\n", s.Name, s.QPS, ms(s.Latency, s.Latency.P50Ms), ms(s.Latency, s.Latency.P99Ms), ms(s.Latency, s.Latency.P999Ms), s.Errors,
			stale, settled, hits, checks)
	}
	for _, s := range r.Sides {
		if s.Settled.Mismatches > 0 {
			fmt.Fprintf(&b, "\n**%s: %d settled mismatches** e.g. %s\n", s.Name, s.Settled.Mismatches, strings.Join(s.Settled.Examples, "; "))
		}
		if s.Errors > 0 && s.LastError != "" {
			fmt.Fprintf(&b, "\n%s: last read error: %s\n", s.Name, s.LastError)
		}
	}
	var qs []string
	for _, s := range r.Sides {
		for q := range s.PerQuery {
			if !contains(qs, q) {
				qs = append(qs, q)
			}
		}
	}
	sort.Strings(qs)
	if len(qs) > 1 {
		fmt.Fprintf(&b, "\nPer query, p50 / p99 ms:\n\n| query |")
		for _, s := range r.Sides {
			fmt.Fprintf(&b, " %s |", s.Name)
		}
		fmt.Fprintf(&b, "\n|---|")
		for range r.Sides {
			fmt.Fprintf(&b, "---:|")
		}
		fmt.Fprintln(&b)
		for _, q := range qs {
			fmt.Fprintf(&b, "| %s |", q)
			for _, s := range r.Sides {
				x := s.PerQuery[q]
				if x.N == 0 {
					fmt.Fprintf(&b, " - |")
					continue
				}
				fmt.Fprintf(&b, " %.2f / %.2f |", x.P50Ms, x.P99Ms)
			}
			fmt.Fprintln(&b)
		}
	}
	for _, s := range r.Sides {
		if s.ProxyNote != "" {
			fmt.Fprintf(&b, "\nValkey replica hit rate: %s\n", s.ProxyNote)
		}
		if s.Proxy == nil {
			continue
		}
		h := bench.ProxyHits(s.Proxy)
		rate, ok := h.Rate()
		if !ok {
			continue
		}
		var reasons []string
		for k, v := range h.Reasons {
			reasons = append(reasons, fmt.Sprintf("%s=%d", k, v))
		}
		sort.Strings(reasons)
		tot := float64(h.Total)
		why := ""
		if len(reasons) > 0 {
			why = " (" + strings.Join(reasons, ", ") + ")"
		}
		fmt.Fprintf(&b, "\nValkey replica: hit %.1f%%, miss %.1f%%, bypass %.1f%%%s of %d reads through the proxy", 100*rate, 100*float64(h.Misses)/tot, 100*float64(h.Bypass)/tot, why, h.Total)
		if h.Coalesced > 0 {
			fmt.Fprintf(&b, ", coalesced %d (counted in misses)", h.Coalesced)
		}
		if l1 := s.Proxy["l1_hits"]; l1 > 0 {
			fmt.Fprintf(&b, ". The in-process tier served %d of the hits", l1)
		}
		fmt.Fprintln(&b)
		if s.ProbeReads > 0 {
			if wr, ok := h.WorkloadRate(s.ProbeReads); ok {
				fmt.Fprintf(&b, "\nThose reads include %d staleness probe polls, %d of which returned the value from before the write. Without them the hit rate is at least %.1f%%.\n", s.ProbeReads, s.ProbeOld, 100*wr)
			}
		}
	}
	if r.Concurrent && len(r.Sides) > 0 {
		s := r.Sides[0]
		fmt.Fprintf(&b, "\nWrites on primary during %s: %d ok (%.1f/s), %d errors, p50 %s ms, p99 %s ms\n", namesOf(r.Sides), s.WriteOps, s.WritesPS, s.WriteErrors, ms(s.Writes, s.Writes.P50Ms), ms(s.Writes, s.Writes.P99Ms))
	} else {
		for _, s := range r.Sides {
			fmt.Fprintf(&b, "\nWrites on primary during %s: %d ok (%.1f/s), %d errors, p50 %s ms, p99 %s ms\n", s.Name, s.WriteOps, s.WritesPS, s.WriteErrors, ms(s.Writes, s.Writes.P50Ms), ms(s.Writes, s.Writes.P99Ms))
		}
	}
	for _, s := range r.Sides {
		if s.WriteLastError != "" {
			fmt.Fprintf(&b, "\nLast write error during %s: %s\n", s.Name, s.WriteLastError)
		}
	}
	for _, s := range r.Sides {
		switch {
		case s.CPUNote != "":
			fmt.Fprintf(&b, "\nCPU during %s: %s\n", s.Name, s.CPUNote)
		case s.CPUWindow != nil && len(s.CPU) == 0:
			fmt.Fprintf(&b, "\nCPU during %s: not measured (no CloudWatch datapoints)\n", s.Name)
		case s.CPUWindow != nil:
			want := int(s.CPUWindow[1].Sub(s.CPUWindow[0]) / time.Minute)
			var parts []string
			for k, v := range s.CPU {
				p := fmt.Sprintf("%s avg %.0f%% max %.0f%%", k, v.Avg, v.Max)
				if v.Minutes < want {
					p += fmt.Sprintf(" (%d of %d minutes)", v.Minutes, want)
				}
				parts = append(parts, p)
			}
			sort.Strings(parts)
			fmt.Fprintf(&b, "\nCPU during %s, %d whole minutes %s to %s UTC: %s\n", s.Name, want,
				s.CPUWindow[0].UTC().Format("15:04"), s.CPUWindow[1].UTC().Format("15:04"), strings.Join(parts, "; "))
		}
	}
	fmt.Fprintf(&b, "\n%s", scorecardNotes(r))
	return b.String()
}

func namesOf(ss []sideResult) string {
	var n []string
	for _, s := range ss {
		n = append(n, s.Name)
	}
	return strings.Join(n, " + ")
}

// scorecardNotes states how each figure was measured, so a reader can
// tell what it does and doesn't include.
func scorecardNotes(r runResult) string {
	notes := []string{
		"reads/s and latency count successful reads in the measured window only. Failed reads and failed reconnects are in errors and not in latency.",
		"Latency and staleness figures are log-histogram bucket upper bounds, at most 4% above the exact value. max is the upper bound of the highest bucket.",
	}
	if r.ReadRate > 0 {
		notes = append(notes, "At a fixed rate, a read that is behind schedule is timed from its scheduled start, so time queued behind earlier slow reads counts (coordinated omission). A read on schedule is timed from its send.")
	} else {
		notes = append(notes, "Closed loop: each read is timed from its send. A slower side is offered fewer reads, so compare reads/s as well as latency.")
	}
	notes = append(notes,
		"Staleness runs from the probe's commit returning on the primary to the first poll on the side that returns the new value. Polls repeat every 0.2 ms, or 1% of the wait so far if longer, so each figure includes up to one read's latency plus 1%.",
		"Live checks compare one read on the side with a fresh primary read while writes continue. Caught up means the side agreed within 3 re-checks "+r.Settle+" apart.",
		"Settled checks run after writes stop and "+r.Settle+" pass. Every read the side answers must equal the primary's. Half of each template's checks replay arguments the readers sent. On B each check re-reads up to 4 times until the proxy's hit counter confirms a cache hit, assuming no other client uses the proxy then.",
		"Hit rate is hits / (hits + misses + bypass) from the proxy's counters over the measured window. Coalesced reads are misses that waited for another session's identical query.",
	)
	if r.Concurrent {
		notes = append(notes, "Both sides ran at the same time against one primary, so primary CPU and write latency cover both.")
	}
	notes = append(notes, "CPU uses CloudWatch 1-minute datapoints that lie entirely inside the measured window, so warmup and the settled check are excluded.")
	var b strings.Builder
	b.WriteString("Notes\n\n")
	for _, n := range notes {
		fmt.Fprintf(&b, "- %s\n", n)
	}
	return b.String()
}

func rateStr(r float64) string {
	if r <= 0 {
		return "max (closed loop)"
	}
	return fmt.Sprintf("%.0f/s", r)
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

var _ = io.Discard
