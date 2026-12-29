package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/meet-bhagdev/valkey-pg/internal/bench"
	"github.com/meet-bhagdev/valkey-pg/internal/metrics"
)

//go:embed dash.html
var dashHTML []byte

type liveSide struct {
	Name     string  `json:"name"`
	QPS      float64 `json:"qps"`
	P50      float64 `json:"p50_ms"`
	P99      float64 `json:"p99_ms"`
	Stalled  bool    `json:"stalled,omitempty"` // no read completed in the trailing 5 s; P50/P99 are the oldest read's age, a lower bound
	StaleP99 float64 `json:"stale_p99_ms"`
	StaleTO  int64   `json:"stale_timeouts"` // probes that never saw the write within 10 s (trailing 10 s)
	Errors   int64   `json:"errors"`
}

type livePoint struct {
	T        int64      `json:"t"`
	Sides    []liveSide `json:"sides"`
	HitRate  *float64   `json:"hit_rate,omitempty"` // workload reads only: probe polls removed, counted as hits (a lower bound)
	WritesPS float64    `json:"writes_ps"`
	// PrimaryPS is the queries/s the Valkey replica forwarded to the primary:
	// misses that ran (coalesced waiters excluded) plus bypassed statements.
	PrimaryPS *float64 `json:"primary_reads_ps,omitempty"`
	// ReplicaLagMS is the worst replay lag across side A's RDS replicas, as
	// the primary reports it. Unlike the probe it has no 10 s ceiling.
	ReplicaLagMS *float64 `json:"replica_lag_ms,omitempty"`
}

type liveState struct {
	sides     []*bench.Side
	ws        *bench.WriteStats
	statusURL string
	workload  string
	replicas  int          // RDS read replicas behind side A
	lagUS     atomic.Int64 // worst replay lag in µs, -1 when unknown
	mu        sync.Mutex
	points    []livePoint
}

// watchReplicaLag samples the physical replicas' replay lag on the primary
// every second. It counts only physical replication slots, so the change
// stream's logical walsender doesn't count as a replica.
func (l *liveState) watchReplicaLag(conn bench.Connector) {
	var c *pgx.Conn
	t := time.NewTicker(time.Second)
	for range t.C {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		if c == nil || c.IsClosed() {
			var err error
			if c, err = conn(ctx); err != nil {
				c = nil
				l.lagUS.Store(-1)
				cancel()
				continue
			}
		}
		var n int
		var lag *float64
		err := c.QueryRow(ctx, `SELECT count(*), max(extract(epoch FROM r.replay_lag) * 1e6)::float8
			FROM pg_stat_replication r JOIN pg_replication_slots s ON s.active_pid = r.pid
			WHERE s.slot_type = 'physical'`).Scan(&n, &lag)
		cancel()
		switch {
		case err != nil:
			_ = c.Close(context.Background())
			c = nil
			l.lagUS.Store(-1)
		case n < l.replicas:
			l.lagUS.Store(-1) // a replica isn't streaming: its lag is unknown, not small
		case lag == nil:
			l.lagUS.Store(0) // replay_lag is NULL once a standby has caught up with no new WAL
		default:
			l.lagUS.Store(int64(*lag))
		}
	}
}

func (l *liveState) sample() {
	type prev struct {
		ops, errs int64
		lat       []metrics.HistSnap // trailing 5 s for p50/p99
		stale     []metrics.HistSnap
		staleTO   []int64
	}
	ps := make([]prev, len(l.sides))
	for i, s := range l.sides {
		ps[i] = prev{ops: s.Ops.Load(), errs: s.Errors.Load(), lat: []metrics.HistSnap{s.Lat.Snapshot()}}
	}
	vk := -1 // the side whose reads go through the proxy
	for i, s := range l.sides {
		if isValkeySide(s) {
			vk = i
		}
	}
	probeReads := func() int64 {
		if vk < 0 {
			return 0
		}
		return l.sides[vk].ProbeReads.Load()
	}
	wops := l.ws.Ops.Load()
	// Hit-rate baseline: only a successful fetch sets it, so a status
	// endpoint that was down at start doesn't report the proxy's lifetime
	// counters as one second's worth.
	var lastHit bench.HitStats
	var lastProbe int64
	haveHit := false
	if c := fetchCounters(l.statusURL); c != nil {
		lastHit, lastProbe, haveHit = bench.ProxyHits(c), probeReads(), true
	}
	last := time.Now()
	t := time.NewTicker(time.Second)
	for range t.C {
		now := time.Now()
		// Ticks can be late (the status fetch blocks up to 2 s), so rates
		// divide by the real interval.
		dt := now.Sub(last).Seconds()
		last = now
		p := livePoint{T: now.UnixMilli()}
		for i, s := range l.sides {
			ops, errs, lat := s.Ops.Load(), s.Errors.Load(), s.Lat.Snapshot()
			st := s.Stale.Snapshot()
			ps[i].stale = append(ps[i].stale, st)
			if len(ps[i].stale) > 10 {
				ps[i].stale = ps[i].stale[1:]
			}
			ps[i].lat = append(ps[i].lat, lat)
			if len(ps[i].lat) > 6 {
				ps[i].lat = ps[i].lat[1:]
			}
			d := lat.Sub(ps[i].lat[0])
			ls := liveSide{Name: s.Name, QPS: float64(ops-ps[i].ops) / dt, P50: d.Quantile(.5), P99: d.Quantile(.99), Errors: errs - ps[i].errs}
			if d.N == 0 {
				// Nothing completed in the trailing window: 0 ms would read as
				// fast. The oldest read still running is a floor on latency.
				if age := s.OldestRead(now); age > 0 {
					ls.P50, ls.P99, ls.Stalled = float64(age.Microseconds())/1e3, float64(age.Microseconds())/1e3, true
				}
			}
			ps[i].staleTO = append(ps[i].staleTO, s.StaleTO.Load())
			if len(ps[i].staleTO) > 10 {
				ps[i].staleTO = ps[i].staleTO[1:]
			}
			ls.StaleTO = ps[i].staleTO[len(ps[i].staleTO)-1] - ps[i].staleTO[0]
			if w := st.Sub(ps[i].stale[0]); w.N > 0 {
				ls.StaleP99 = w.Quantile(.99)
			}
			// A probe still waiting is at least that stale right now.
			if pend := float64(s.ProbePending(now).Microseconds()) / 1e3; pend > ls.StaleP99 {
				ls.StaleP99 = pend
			}
			if ls.StaleTO > 0 {
				ls.StaleP99 = max(ls.StaleP99, 10000) // at least the probe timeout
			}
			p.Sides = append(p.Sides, ls)
			ps[i].ops, ps[i].errs = ops, errs
		}
		if us := l.lagUS.Load(); us >= 0 {
			v := float64(us) / 1e3
			p.ReplicaLagMS = &v
		}
		w := l.ws.Ops.Load()
		p.WritesPS = float64(w-wops) / dt
		wops = w
		if c := fetchCounters(l.statusURL); c != nil {
			h, pr := bench.ProxyHits(c), probeReads()
			if haveHit {
				d := bench.HitStats{Hits: h.Hits - lastHit.Hits, Misses: h.Misses - lastHit.Misses, Bypass: h.Bypass - lastHit.Bypass}
				d.Total = d.Hits + d.Misses + d.Bypass
				// Negative deltas mean the proxy restarted: rebase, report nothing.
				if d.Hits >= 0 && d.Misses >= 0 && d.Bypass >= 0 {
					if r, ok := d.WorkloadRate(pr - lastProbe); ok {
						r *= 100
						p.HitRate = &r
					}
					if fwd := d.Misses - (h.Coalesced - lastHit.Coalesced) + d.Bypass; fwd >= 0 && dt > 0 {
						v := float64(fwd) / dt
						p.PrimaryPS = &v
					}
				}
			}
			lastHit, lastProbe, haveHit = h, pr, true
		}
		l.mu.Lock()
		l.points = append(l.points, p)
		if len(l.points) > 900 {
			l.points = l.points[len(l.points)-900:]
		}
		l.mu.Unlock()
	}
}

func (l *liveState) serve(addr string) {
	go l.sample()
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self' 'unsafe-inline'")
		_, _ = w.Write(dashHTML)
	})
	mux.HandleFunc("/api/series", func(w http.ResponseWriter, r *http.Request) {
		l.mu.Lock()
		names := []string{}
		for _, s := range l.sides {
			names = append(names, s.Name)
		}
		b, _ := json.Marshal(map[string]any{"workload": l.workload, "names": names, "points": l.points})
		l.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(b)
	})
	hs := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	fmt.Printf("live dashboard on http://%s\n", addr)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		fmt.Println("dashboard:", err)
	}
}

// valkey-pg dash: the benchmark in live mode, both sides at once, with the dashboard.
func cmdDash(args []string) error {
	addr := "127.0.0.1:8080" // loopback; reach it with an SSM port forward
	for i := 0; i < len(args); i++ {
		if (args[i] == "--addr" || args[i] == "-addr") && i+1 < len(args) {
			addr = args[i+1]
		}
	}
	pass := []string{"--concurrent", "--live", addr, "--duration", "1h", "--warmup", "0s"}
	return cmdBench(append(pass, filterFlag(args, "addr")...))
}

func filterFlag(args []string, name string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--"+name || a == "-"+name {
			i++
			continue
		}
		if len(a) > len(name)+3 && (a[:len(name)+3] == "--"+name+"=") {
			continue
		}
		out = append(out, a)
	}
	return out
}
