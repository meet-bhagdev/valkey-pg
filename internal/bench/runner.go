package bench

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/meet-bhagdev/valkey-pg/internal/metrics"
)

// Connector opens a connection to one endpoint.
type Connector func(ctx context.Context) (*pgx.Conn, error)

// Side is one setup under test (A = RDS read replica, B = Valkey replica).
type Side struct {
	Name                  string
	Read                  Connector
	Lat                   metrics.Histogram // successful workload reads only
	PerQ                  sync.Map          // name -> *metrics.Histogram
	Ops                   atomic.Int64      // successful workload reads
	Errors                atomic.Int64      // failed workload reads and failed reconnects
	Stale                 metrics.Histogram // probe: write on primary -> visible here
	StaleTO               atomic.Int64      // probe timeouts (> 10s)
	Checks                atomic.Int64      // live checks with a final outcome
	Transient, Persistent atomic.Int64
	VerifyCut             atomic.Int64 // live mismatches still being re-checked when the window closed
	LastErr               atomic.Value

	// MaxLag bounds how far a paced reader may fall behind its schedule
	// (0 = unbounded, the benchmark's default). Past it the reader drops the
	// sends it missed, as a timed-out dashboard request would, and counts
	// them in Shed. An always-on demo needs it: otherwise a side that can't
	// keep up queues forever and its latency grows without limit.
	MaxLag time.Duration
	Shed   atomic.Int64

	// Reads the harness itself sends through the side. On B they are in the
	// proxy's hit and miss counters next to the workload's reads.
	ProbeReads  atomic.Int64 // successful probe polls
	ProbeOld    atomic.Int64 // probe polls that returned the value from before the write
	ProbeErrors atomic.Int64
	VerifyReads atomic.Int64

	sampleMu sync.Mutex
	sample   map[string][]Call
	flightMu sync.Mutex
	flights  []*atomic.Int64
	probeAt  atomic.Int64 // unix ns of the probe write still waiting to be seen, 0 if none
}

func (s *Side) perQ(name string) *metrics.Histogram {
	v, ok := s.PerQ.Load(name)
	if !ok {
		v, _ = s.PerQ.LoadOrStore(name, &metrics.Histogram{})
	}
	return v.(*metrics.Histogram)
}

func (s *Side) noteErr(err error) {
	s.Errors.Add(1)
	s.LastErr.Store(err.Error())
}

// newFlight registers one reader's in-flight slot: the unix ns its current
// read started, or 0 between reads.
func (s *Side) newFlight() *atomic.Int64 {
	f := new(atomic.Int64)
	s.flightMu.Lock()
	s.flights = append(s.flights, f)
	s.flightMu.Unlock()
	return f
}

// OldestRead is how long the oldest unfinished workload read has been
// running, 0 if none. A window with no completed reads has no latency
// quantiles, but its readers are waiting at least this long.
func (s *Side) OldestRead(now time.Time) time.Duration {
	s.flightMu.Lock()
	defer s.flightMu.Unlock()
	var oldest time.Duration
	for _, f := range s.flights {
		if v := f.Load(); v != 0 {
			oldest = max(oldest, now.Sub(time.Unix(0, v)))
		}
	}
	return oldest
}

// ProbePending is how long the current staleness probe has waited for its
// write to show up on this side, 0 if no probe is waiting.
func (s *Side) ProbePending(now time.Time) time.Duration {
	if v := s.probeAt.Load(); v != 0 {
		return now.Sub(time.Unix(0, v))
	}
	return 0
}

// ---------------- recorded sample of the run's reads ----------------

// Call is one read a reader issued: the query template and its arguments.
type Call struct {
	Query string
	Args  []any
}

// Reservoir keeps a uniform random sample of up to K calls per query
// template (Algorithm R). It is not safe for concurrent use. Each reader
// has its own, so recording takes no lock on the hot path, and its PRNG is
// separate so the workload's argument stream is unchanged.
type Reservoir struct {
	K    int
	seen map[string]int64
	keep map[string][]Call
	r    *rand.Rand
}

func NewReservoir(k int, seed uint64) *Reservoir {
	return &Reservoir{K: k, seen: map[string]int64{}, keep: map[string][]Call{}, r: rand.New(rand.NewPCG(seed, seed^0xda942042e4dd58b5))}
}

func (s *Reservoir) Add(query string, args []any) {
	n := s.seen[query] + 1
	s.seen[query] = n
	kept := s.keep[query]
	if len(kept) < s.K {
		s.keep[query] = append(kept, Call{query, args})
		return
	}
	if j := s.r.Int64N(n); j < int64(s.K) {
		kept[j] = Call{query, args}
	}
}

// Seen is how many calls of the template were offered.
func (s *Reservoir) Seen(query string) int64 { return s.seen[query] }

// Calls is the kept sample for the template.
func (s *Reservoir) Calls(query string) []Call { return s.keep[query] }

const (
	samplePerReader = 16   // per template, per reader connection
	sampleMax       = 4096 // per template, per side
)

func (s *Side) addSample(r *Reservoir) {
	s.sampleMu.Lock()
	defer s.sampleMu.Unlock()
	if s.sample == nil {
		s.sample = map[string][]Call{}
	}
	for q, calls := range r.keep {
		if room := sampleMax - len(s.sample[q]); room > 0 {
			s.sample[q] = append(s.sample[q], calls[:min(room, len(calls))]...)
		}
	}
}

// Sampled returns a copy of the recorded calls for one template.
func (s *Side) Sampled(query string) []Call {
	s.sampleMu.Lock()
	defer s.sampleMu.Unlock()
	return append([]Call(nil), s.sample[query]...)
}

// pickSample returns up to n calls with distinct arguments, in random order.
func pickSample(pool []Call, n int, r *Rand) []Call {
	pool = append([]Call(nil), pool...)
	r.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	seen := map[string]bool{}
	var out []Call
	for _, c := range pool {
		if len(out) == n {
			break
		}
		k := fmt.Sprintf("%#v", c.Args)
		if !seen[k] {
			seen[k] = true
			out = append(out, c)
		}
	}
	return out
}

// ---------------- connections and pacing ----------------

// liveConn keeps one connection usable. After a failure that closed it, get
// dials again, once a second until ctx ends, and reports each failed dial to
// onErr. get returns nil only when ctx is done, so callers must check.
type liveConn struct {
	dial  Connector
	c     *pgx.Conn
	onErr func(error)
}

func (l *liveConn) get(ctx context.Context) *pgx.Conn {
	for l.c == nil || l.c.IsClosed() {
		if ctx.Err() != nil {
			return nil
		}
		if l.c != nil {
			_ = l.c.Close(context.Background())
			l.c = nil
		}
		c, err := l.dial(ctx)
		if err == nil {
			l.c = c
			break
		}
		if ctx.Err() != nil {
			return nil
		}
		if l.onErr != nil {
			l.onErr(err)
		}
		if !sleepCtx(ctx, time.Second) {
			return nil
		}
	}
	return l.c
}

func (l *liveConn) close() {
	if l.c != nil {
		_ = l.c.Close(context.Background())
		l.c = nil
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// paceStart decides how a paced reader treats its next scheduled send. On
// schedule it sleeps until then and measures from the actual send, so the
// harness's timer slack doesn't count as the side's latency. Behind schedule
// it sends at once and measures from the scheduled time, so time queued
// behind earlier slow reads counts (coordinated omission).
func paceStart(scheduled, now time.Time) (sleep time.Duration, behind bool) {
	if d := scheduled.Sub(now); d > 0 {
		return d, false
	}
	return 0, true
}

// shedLag drops the sends a reader missed once it is more than maxLag behind
// its schedule: it returns the new schedule (now) and how many sends it shed.
func shedLag(scheduled, now time.Time, interval, maxLag time.Duration) (time.Time, int64) {
	lag := now.Sub(scheduled)
	if maxLag <= 0 || interval <= 0 || lag <= maxLag {
		return scheduled, 0
	}
	return now, int64(lag / interval)
}

// paceInterval is each reader's send interval for a side-wide rate, 0 for
// closed loop. Reader i starts i/clients of an interval late, so paced
// readers don't all send in the same instant.
func paceInterval(clients int, rate float64) time.Duration {
	if rate <= 0 || clients <= 0 {
		return 0
	}
	return time.Duration(float64(time.Second) * float64(clients) / rate)
}

func pacePhase(interval time.Duration, i, clients int) time.Duration {
	if clients <= 0 {
		return 0
	}
	return time.Duration(float64(interval) * float64(i) / float64(clients))
}

// ---------------- workload readers ----------------

// RunReaders runs `clients` closed-loop readers (or paced, if rate > 0).
// Latency and Ops cover successful reads only. Failed reads and failed
// reconnects count in Errors.
func RunReaders(ctx context.Context, s *Side, w *Workload, clients int, rate float64, seed uint64) error {
	var wg sync.WaitGroup
	errc := make(chan error, clients)
	interval := paceInterval(clients, rate)
	for i := 0; i < clients; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			first, err := s.Read(ctx)
			if err != nil {
				errc <- fmt.Errorf("%s connect: %w", s.Name, err)
				return
			}
			lc := &liveConn{dial: s.Read, c: first, onErr: s.noteErr}
			defer lc.close()
			res := NewReservoir(samplePerReader, seed^uint64(i+1)*0x2545f4914f6cdd1d)
			defer s.addSample(res)
			flight := s.newFlight()
			defer flight.Store(0)
			r := NewRand(seed + uint64(i)*7919)
			next := time.Now().Add(pacePhase(interval, i, clients)) // schedule starts once connected
			for ctx.Err() == nil {
				behind := false
				if interval > 0 {
					next = next.Add(interval)
					var d time.Duration
					if d, behind = paceStart(next, time.Now()); d > 0 && !sleepCtx(ctx, d) {
						return
					}
					if behind {
						var shed int64
						if next, shed = shedLag(next, time.Now(), interval, s.MaxLag); shed > 0 {
							s.Shed.Add(shed)
							behind = false // the reader is back on schedule, sending now
						}
					}
				}
				c := lc.get(ctx)
				if c == nil {
					return
				}
				q := w.Pick(r)
				args := q.Args(r)
				res.Add(q.Name, args)
				start := time.Now()
				if behind {
					start = next
				}
				flight.Store(start.UnixNano())
				rows, err := c.Query(ctx, q.SQL, args...)
				if err == nil {
					for rows.Next() {
					}
					rows.Close()
					err = rows.Err()
				}
				d := time.Since(start)
				flight.Store(0)
				if err != nil {
					if ctx.Err() != nil {
						return
					}
					s.noteErr(err)
					continue
				}
				s.Lat.Observe(d)
				s.perQ(q.Name).Observe(d)
				s.Ops.Add(1)
			}
		}(i)
	}
	wg.Wait()
	close(errc)
	for err := range errc {
		return err
	}
	return nil
}

// WriteStats counts the write stream on the primary.
type WriteStats struct {
	Ops, Errors atomic.Int64
	Lat         metrics.Histogram
	LastErr     atomic.Value
}

// RunWriters applies a fixed write rate to the primary (the same in A and B).
// A writer whose connection fails dials again, and each failed dial counts
// as a write error, so a missing write stream shows up in the scorecard.
func RunWriters(ctx context.Context, primary Connector, w *Workload, rate float64, ws *WriteStats, seed uint64) error {
	if rate <= 0 || w.Write == nil {
		return nil
	}
	conns := int(math.Max(1, math.Min(32, rate/100)))
	onErr := func(err error) {
		ws.Errors.Add(1)
		ws.LastErr.Store(err.Error())
	}
	var wg sync.WaitGroup
	for i := 0; i < conns; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			lc := &liveConn{dial: primary, onErr: onErr}
			defer lc.close()
			r := NewRand(seed ^ uint64(i+1)*104729)
			interval := time.Duration(float64(time.Second) * float64(conns) / rate)
			next := time.Now()
			for ctx.Err() == nil {
				next = next.Add(interval)
				if d := time.Until(next); d > 0 && !sleepCtx(ctx, d) {
					return
				}
				c := lc.get(ctx)
				if c == nil {
					return
				}
				start := time.Now()
				if err := w.Write(ctx, c, r); err != nil {
					if ctx.Err() != nil {
						return
					}
					onErr(err)
					continue
				}
				ws.Lat.Observe(time.Since(start))
				ws.Ops.Add(1)
			}
		}(i)
	}
	wg.Wait()
	return nil
}

// RunProbe measures staleness: commit a new value on the primary, then poll
// the side until it is visible. Each side has its own probe row and loop, so a
// slow side never slows the probe of another. Uses a cacheable query on purpose.
func RunProbe(ctx context.Context, primary Connector, sides []*Side, every time.Duration) error {
	var wg sync.WaitGroup
	for i, s := range sides {
		wg.Add(1)
		go func(id int, s *Side) {
			defer wg.Done()
			_ = probeSide(ctx, primary, s, id, every)
		}(i+1, s)
	}
	wg.Wait()
	return nil
}

func probeSide(ctx context.Context, primary Connector, s *Side, id int, every time.Duration) error {
	pl := &liveConn{dial: primary}
	defer pl.close()
	rl := &liveConn{dial: s.Read, onErr: func(error) { s.ProbeErrors.Add(1) }}
	defer rl.close()
	pc := pl.get(ctx)
	if pc == nil {
		return ctx.Err()
	}
	var v int64
	if err := pc.QueryRow(ctx, `INSERT INTO valkey_pg_probe (id, v, ts) VALUES ($1, 0, now())
		ON CONFLICT (id) DO UPDATE SET ts = now() RETURNING v`, id).Scan(&v); err != nil {
		return fmt.Errorf("probe table missing (run valkey-pg load): %w", err)
	}
	tick := time.NewTicker(every)
	defer tick.Stop()
	defer s.probeAt.Store(0)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		if pc = pl.get(ctx); pc == nil {
			return nil
		}
		v++
		if _, err := pc.Exec(ctx, `UPDATE valkey_pg_probe SET v = $1, ts = clock_timestamp() WHERE id = $2`, v, id); err != nil {
			continue
		}
		committed := time.Now()
		s.probeAt.Store(committed.UnixNano())
		for ctx.Err() == nil {
			rc := rl.get(ctx)
			if rc == nil {
				break
			}
			var got int64
			if err := rc.QueryRow(ctx, `SELECT v FROM valkey_pg_probe WHERE id = $1`, id).Scan(&got); err == nil {
				s.ProbeReads.Add(1)
				if got >= v {
					s.Stale.Observe(time.Since(committed))
					break
				}
				s.ProbeOld.Add(1)
			} else if ctx.Err() == nil {
				s.ProbeErrors.Add(1)
			}
			waited := time.Since(committed)
			if waited > 10*time.Second {
				s.StaleTO.Add(1)
				break
			}
			time.Sleep(probeBackoff(waited))
		}
		s.probeAt.Store(0)
	}
}

// probeBackoff is the pause between probe polls: 0.2 ms, or 1% of the wait
// so far once that is longer. Detection is then at most 1% late, finer than
// the histogram's 4% buckets, and a 2 s staleness window costs about 500
// polls per probe instead of several thousand. Those polls are harness load
// on the side and, on B, hits in the proxy's counters.
func probeBackoff(waited time.Duration) time.Duration {
	return max(200*time.Microsecond, waited/100)
}

// RunVerify compares a side's answers with the primary's. A mismatch is
// re-checked after `settle` (the side's freshness bound): if the side then
// agrees with a fresh primary read it was transient staleness, otherwise it
// is a persistent (correctness) error. A mismatch still being re-checked
// when ctx ends counts in VerifyCut, not as a check.
func RunVerify(ctx context.Context, primary Connector, s *Side, w *Workload, every, settle time.Duration, seed uint64) error {
	pl := &liveConn{dial: primary}
	defer pl.close()
	sl := &liveConn{dial: s.Read}
	defer sl.close()
	r := NewRand(seed)
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		pc, sc := pl.get(ctx), sl.get(ctx)
		if pc == nil || sc == nil {
			return nil
		}
		q := w.Pick(r)
		args := q.Args(r)
		s.VerifyReads.Add(1)
		same, err := compare(ctx, sc, pc, q.SQL, args)
		if err != nil {
			continue
		}
		if same {
			s.Checks.Add(1)
			continue
		}
		bad := true
		for attempt := 0; attempt < 3 && bad; attempt++ {
			if !sleepCtx(ctx, settle) {
				s.VerifyCut.Add(1)
				return nil
			}
			pc, sc := pl.get(ctx), sl.get(ctx)
			if pc == nil || sc == nil {
				s.VerifyCut.Add(1)
				return nil
			}
			// Concurrent writes can change the answer again; agreement on any
			// re-check proves the side caught up.
			s.VerifyReads.Add(1)
			if same, err := compare(ctx, sc, pc, q.SQL, args); err == nil && same {
				bad = false
			}
		}
		s.Checks.Add(1)
		if bad {
			// Under continuous writes a bounded-staleness side may never line
			// up with a fresh primary read on a hot table; the settled check
			// decides correctness.
			s.Persistent.Add(1)
		} else {
			s.Transient.Add(1)
		}
	}
}

func compare(ctx context.Context, a, b *pgx.Conn, sql string, args []any) (bool, error) {
	ra, err := canonical(ctx, a, sql, args)
	if err != nil {
		return false, err
	}
	rb, err := canonical(ctx, b, sql, args)
	if err != nil {
		return false, err
	}
	return ra == rb, nil
}

// canonical renders a result as sorted text rows so plan-dependent row order
// for ties doesn't count as a difference.
func canonical(ctx context.Context, c *pgx.Conn, sql string, args []any) (string, error) {
	rows, err := c.Query(ctx, sql, args...)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		vals, err := rows.Values()
		if err != nil {
			return "", err
		}
		out = append(out, fmt.Sprint(vals...))
	}
	if rows.Err() != nil {
		return "", rows.Err()
	}
	sort.Strings(out)
	return strings.Join(out, "\n"), nil
}

var ErrNoSides = errors.New("no sides")

// SettledResult is the authoritative correctness check: writes are stopped,
// the side has had time to catch up, and every answer must equal the
// primary's exactly.
type SettledResult struct {
	Checks     int      `json:"checks"`
	Mismatches int      `json:"mismatches"`
	Examples   []string `json:"examples,omitempty"`
	Sampled    int      `json:"replayed_from_run"` // checks that replayed (query, args) the readers sent
	HitChecks  int      `json:"hit_checks"`        // checks where the proxy's counters could be read
	Hits       int      `json:"confirmed_hits"`    // checks with a read the counters confirm was a cache hit
	Errors     int      `json:"errors,omitempty"`
}

// HitCounter returns the proxy's cumulative hits and every other read
// outcome (misses and bypasses). ok is false when they can't be read.
type HitCounter func() (hits, other int64, ok bool)

// settledReads bounds the reads per check: one, plus re-reads that give the
// proxy's asynchronous cache fill time to land.
const settledReads = 4

// RunSettledVerify compares the side with the primary after writes stop.
// Half of each template's checks replay (query, args) pairs the readers
// actually sent, the rest use fresh random arguments. Every read the side
// answers must equal the primary's. With hc, a check re-reads until the
// proxy's counters confirm a hit, so the cache's answer is the one compared.
// hc assumes nothing else reads through the proxy during the check.
func RunSettledVerify(ctx context.Context, primary Connector, s *Side, w *Workload, perQuery int, seed uint64, hc HitCounter) (SettledResult, error) {
	var res SettledResult
	pc, err := primary(ctx)
	if err != nil {
		return res, err
	}
	defer pc.Close(context.Background())
	sc, err := s.Read(ctx)
	if err != nil {
		return res, err
	}
	defer func() { sc.Close(context.Background()) }()
	r := NewRand(seed)
	for _, q := range w.Queries {
		replay := pickSample(s.Sampled(q.Name), (perQuery+1)/2, r)
		for i := 0; i < perQuery; i++ {
			args, replayed := []any(nil), i < len(replay)
			if replayed {
				args = replay[i].Args
			} else {
				args = q.Args(r)
			}
			if sc.IsClosed() {
				nc, err := s.Read(ctx)
				if err != nil {
					return res, err
				}
				sc = nc
			}
			want, err := canonical(ctx, pc, q.SQL, args)
			if err != nil {
				res.Errors++
				continue
			}
			o := settledCheck(ctx, sc, q.SQL, args, want, hc)
			if o.reads == 0 {
				res.Errors++
				continue
			}
			res.Checks++
			if replayed {
				res.Sampled++
			}
			if o.counted {
				res.HitChecks++
			}
			if o.hit {
				res.Hits++
			}
			if o.mismatch {
				res.Mismatches++
				if len(res.Examples) < 5 {
					tag := ""
					if replayed {
						tag = " (replayed from run)"
					}
					res.Examples = append(res.Examples, fmt.Sprintf("%s %v%s", q.Name, args, tag))
				}
			}
		}
	}
	return res, nil
}

type settledOutcome struct {
	reads        int
	mismatch     bool
	counted, hit bool
}

func settledCheck(ctx context.Context, sc *pgx.Conn, sql string, args []any, want string, hc HitCounter) (o settledOutcome) {
	for attempt := 0; attempt < settledReads; attempt++ {
		if attempt > 0 {
			time.Sleep(time.Duration(attempt) * 25 * time.Millisecond)
		}
		var h0, x0 int64
		ok0 := false
		if hc != nil {
			h0, x0, ok0 = hc()
		}
		got, err := canonical(ctx, sc, sql, args)
		if err != nil {
			if sc.IsClosed() {
				return o
			}
			continue
		}
		o.reads++
		if got != want {
			o.mismatch = true
		}
		if hc == nil {
			if o.reads >= 2 {
				return o // no counters: the second read is the likely cache hit
			}
			continue
		}
		if h1, x1, ok1 := hc(); ok0 && ok1 {
			o.counted = true
			if h1 > h0 && x1 == x0 {
				o.hit = true
				return o
			}
		}
	}
	return o
}

// ---------------- measurement windows ----------------

// WholeMinutes returns the CloudWatch minutes that lie entirely inside
// [from, to]: from rounded up to the minute and to rounded down. Every
// 1-minute datapoint stamped in [start, end) covers measured traffic only.
// ok is false when no whole minute fits.
func WholeMinutes(from, to time.Time) (start, end time.Time, ok bool) {
	start = from.Truncate(time.Minute)
	if start.Before(from) {
		start = start.Add(time.Minute)
	}
	end = to.Truncate(time.Minute)
	return start, end, !end.Before(start.Add(time.Minute))
}

// AlignDelay is how long to wait before a warmup so that the measured
// window starts `lead` before a minute boundary. A window of length L then
// holds floor((L - lead) / 1m) whole CloudWatch minutes instead of losing up
// to one to where it happens to start. The wait sends no traffic.
func AlignDelay(now time.Time, warmup, lead time.Duration) time.Duration {
	target := now.Add(warmup + lead)
	b := target.Truncate(time.Minute)
	if b.Before(target) {
		b = b.Add(time.Minute)
	}
	return b.Sub(target)
}

// ---------------- proxy hit rate ----------------

// HitStats are the proxy's read outcomes over a window. Total is
// hits + misses + bypass. Coalesced reads are misses that waited for another
// session's identical query, so they are already in Misses.
type HitStats struct {
	Hits, Misses, Bypass, Coalesced, Total int64
	Reasons                                map[string]int64
}

// ProxyHits reads HitStats from a window's counter deltas.
func ProxyHits(c map[string]int64) HitStats {
	h := HitStats{Hits: c["hits"], Misses: c["misses"], Coalesced: c["coalesced"], Reasons: map[string]int64{}}
	for k, v := range c {
		if r, ok := strings.CutPrefix(k, "bypass:"); ok {
			h.Bypass += v
			h.Reasons[r] += v
		}
	}
	h.Total = h.Hits + h.Misses + h.Bypass
	return h
}

// Rate is hits / (hits + misses + bypass), ok false with no reads.
func (h HitStats) Rate() (float64, bool) {
	if h.Total <= 0 {
		return 0, false
	}
	return float64(h.Hits) / float64(h.Total), true
}

// WorkloadRate is a lower bound on the hit rate of the reads other than the
// harness's probe polls, which are almost all hits under a staleness window.
// It removes the probe reads from the total and assumes every one was a hit.
func (h HitStats) WorkloadRate(probeReads int64) (float64, bool) {
	tot := h.Total - probeReads
	if tot <= 0 {
		return 0, false
	}
	return float64(max(0, h.Hits-probeReads)) / float64(tot), true
}
