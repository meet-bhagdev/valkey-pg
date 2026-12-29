package bench

import (
	"context"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func noArgs(*Rand) []any { return nil }

func TestTotalWeightConcurrent(t *testing.T) {
	// Many readers call Pick on a fresh workload at once. Run with -race:
	// the lazy total used to be an unsynchronized read-modify-write.
	for round := 0; round < 50; round++ {
		w := &Workload{Queries: []Query{{"a", "", 5, noArgs}, {"b", "", 7, noArgs}, {"c", "", 0, noArgs}, {"d", "", -3, noArgs}}}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < 32; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				r := NewRand(uint64(i))
				<-start
				for j := 0; j < 100; j++ {
					w.Pick(r)
				}
			}(i)
		}
		close(start)
		wg.Wait()
		if got := w.TotalWeight(); got != 12 {
			t.Fatalf("round %d: total weight %d, want 12 (positive weights only, counted once)", round, got)
		}
	}
}

func TestPickDistribution(t *testing.T) {
	w := &Workload{Queries: []Query{{"a", "", 1, noArgs}, {"zero", "", 0, noArgs}, {"b", "", 3, noArgs}, {"neg", "", -1, noArgs}}}
	r := NewRand(1)
	n := map[string]int{}
	const draws = 200000
	for i := 0; i < draws; i++ {
		n[w.Pick(r).Name]++
	}
	if n["zero"] != 0 || n["neg"] != 0 {
		t.Fatalf("non-positive weights picked: %v", n)
	}
	if f := float64(n["a"]) / draws; math.Abs(f-0.25) > 0.01 {
		t.Errorf("a picked %.3f of the time, want 0.25", f)
	}

	// No positive weight: every query equally likely rather than a panic.
	z := &Workload{Queries: []Query{{"x", "", 0, noArgs}, {"y", "", 0, noArgs}}}
	m := map[string]int{}
	for i := 0; i < 10000; i++ {
		m[z.Pick(r).Name]++
	}
	if m["x"] < 4500 || m["y"] < 4500 {
		t.Errorf("all-zero weights not uniform: %v", m)
	}
}

func TestReservoirKeepsUniformSample(t *testing.T) {
	// Fewer calls than K: keep every one, in order.
	r := NewReservoir(4, 1)
	for i := 0; i < 3; i++ {
		r.Add("q", []any{i})
	}
	if got := r.Calls("q"); len(got) != 3 || got[2].Args[0] != 2 || got[0].Query != "q" {
		t.Fatalf("under K: %v", got)
	}

	// More calls than K: exactly K kept, each call kept with probability K/n.
	const k, n, trials = 10, 100, 4000
	hits := make([]int, n)
	for tr := 0; tr < trials; tr++ {
		r := NewReservoir(k, uint64(tr))
		for i := 0; i < n; i++ {
			r.Add("q", []any{i})
			r.Add("other", []any{-i}) // templates are sampled independently
		}
		if r.Seen("q") != n || len(r.Calls("q")) != k || len(r.Calls("other")) != k {
			t.Fatalf("seen %d kept %d/%d", r.Seen("q"), len(r.Calls("q")), len(r.Calls("other")))
		}
		for _, c := range r.Calls("q") {
			hits[c.Args[0].(int)]++
		}
	}
	want := float64(trials) * k / n // 400, sd ~19
	for i, h := range hits {
		if math.Abs(float64(h)-want) > 6*math.Sqrt(want) {
			t.Errorf("call %d kept %d times in %d trials, want about %.0f", i, h, trials, want)
		}
	}
}

func TestSideSampleMergeAndCap(t *testing.T) {
	var s Side
	for reader := 0; reader < 3; reader++ {
		r := NewReservoir(2, uint64(reader))
		r.Add("q", []any{reader})
		r.Add("q", []any{reader + 100})
		s.addSample(r)
	}
	got := s.Sampled("q")
	if len(got) != 6 {
		t.Fatalf("merged %d calls, want 6", len(got))
	}
	got[0].Query = "mutated"
	if s.Sampled("q")[0].Query != "q" {
		t.Error("Sampled must return a copy")
	}

	big := NewReservoir(sampleMax+50, 1)
	for i := 0; i < sampleMax+50; i++ {
		big.Add("q", []any{i})
	}
	s.addSample(big)
	if n := len(s.Sampled("q")); n != sampleMax {
		t.Errorf("sample grew to %d, cap is %d", n, sampleMax)
	}
}

func TestPickSampleDistinct(t *testing.T) {
	var pool []Call
	for i := 0; i < 20; i++ {
		pool = append(pool, Call{"q", []any{int64(i % 5)}}) // 5 distinct argument sets
	}
	got := pickSample(pool, 3, NewRand(1))
	if len(got) != 3 {
		t.Fatalf("got %d, want 3", len(got))
	}
	seen := map[string]bool{}
	for _, c := range got {
		k := fmt.Sprint(c.Args...)
		if seen[k] {
			t.Errorf("duplicate args %v", c.Args)
		}
		seen[k] = true
	}
	if all := pickSample(pool, 100, NewRand(2)); len(all) != 5 {
		t.Errorf("asked for more than exist: got %d, want the 5 distinct", len(all))
	}
	if pool[0].Args[0] != int64(0) || pool[1].Args[0] != int64(1) {
		t.Error("pickSample reordered the caller's pool")
	}
	// No args at all (tier_counts): one distinct call.
	if n := len(pickSample([]Call{{"t", nil}, {"t", nil}}, 5, NewRand(3))); n != 1 {
		t.Errorf("nil args: %d distinct, want 1", n)
	}
	if n := len(pickSample(nil, 5, NewRand(3))); n != 0 {
		t.Errorf("empty pool gave %d", n)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestWholeMinutes(t *testing.T) {
	cases := []struct {
		from, to   string
		start, end string
		ok         bool
	}{
		{"2026-12-23T21:00:20Z", "2026-12-23T21:01:50Z", "2026-12-23T21:01:00Z", "2026-12-23T21:01:00Z", false}, // 90 s, no whole minute
		{"2026-12-23T21:00:40Z", "2026-12-23T21:02:10Z", "2026-12-23T21:01:00Z", "2026-12-23T21:02:00Z", true},  // 90 s, one
		{"2026-12-23T21:00:00Z", "2026-12-23T21:01:00Z", "2026-12-23T21:00:00Z", "2026-12-23T21:01:00Z", true},  // exactly one, both ends on boundaries
		{"2026-12-23T21:00:00.001Z", "2026-12-23T21:01:00Z", "2026-12-23T21:01:00Z", "2026-12-23T21:01:00Z", false},
		{"2026-12-23T21:00:59Z", "2026-12-23T21:03:01Z", "2026-12-23T21:01:00Z", "2026-12-23T21:03:00Z", true}, // two
		{"2026-12-23T21:00:30Z", "2026-12-23T21:00:45Z", "2026-12-23T21:01:00Z", "2026-12-23T21:00:00Z", false},
	}
	for _, c := range cases {
		s, e, ok := WholeMinutes(mustTime(t, c.from), mustTime(t, c.to))
		if ok != c.ok || !s.Equal(mustTime(t, c.start)) || !e.Equal(mustTime(t, c.end)) {
			t.Errorf("WholeMinutes(%s, %s) = %s, %s, %v; want %s, %s, %v", c.from, c.to, s.Format(time.TimeOnly), e.Format(time.TimeOnly), ok, c.start, c.end, c.ok)
		}
	}
	// Property: the result is minute-aligned, inside the window, and maximal.
	r := rand.New(rand.NewPCG(7, 7))
	base := mustTime(t, "2026-12-23T21:00:00Z")
	for i := 0; i < 20000; i++ {
		from := base.Add(time.Duration(r.Int64N(int64(10 * time.Minute))))
		to := from.Add(time.Duration(r.Int64N(int64(5 * time.Minute))))
		s, e, ok := WholeMinutes(from, to)
		if s.Truncate(time.Minute) != s || e.Truncate(time.Minute) != e {
			t.Fatalf("not aligned: %v %v", s, e)
		}
		if s.Before(from) || e.After(to) || !s.Add(-time.Minute).Before(from) || !e.Add(time.Minute).After(to) {
			t.Fatalf("[%v, %v) not the whole minutes inside [%v, %v]", s, e, from, to)
		}
		if ok != (e.Sub(s) >= time.Minute) {
			t.Fatalf("ok=%v for %v", ok, e.Sub(s))
		}
	}
}

func TestSequentialWindowsShareNoMinute(t *testing.T) {
	// Side A is measured, then settles and runs its settled check, then side
	// B warms up and is measured. Whatever the timing, a CloudWatch minute
	// used for one side never covers the other side's traffic.
	r := rand.New(rand.NewPCG(3, 3))
	base := mustTime(t, "2026-12-23T21:00:00Z")
	for i := 0; i < 20000; i++ {
		aStart := base.Add(time.Duration(r.Int64N(int64(time.Minute))))
		aEnd := aStart.Add(time.Duration(30+r.Int64N(150)) * time.Second)
		bRun := aEnd.Add(time.Duration(r.Int64N(int64(20 * time.Second)))) // B's warmup traffic starts
		bStart := bRun.Add(time.Duration(r.Int64N(int64(30 * time.Second))))
		bEnd := bStart.Add(time.Duration(30+r.Int64N(150)) * time.Second)
		as, ae, aok := WholeMinutes(aStart, aEnd)
		bs, be, bok := WholeMinutes(bStart, bEnd)
		if aok && ae.After(bRun) {
			t.Fatalf("A's minutes [%v, %v) reach B's traffic at %v", as, ae, bRun)
		}
		if aok && bok && bs.Before(ae) {
			t.Fatalf("A [%v, %v) and B [%v, %v) share a minute", as, ae, bs, be)
		}
		if bok && bs.Before(aEnd) {
			t.Fatalf("B's minutes start at %v, before A's traffic ended at %v", bs, aEnd)
		}
	}
}

func TestAlignDelay(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 5))
	base := mustTime(t, "2026-12-23T21:00:00Z")
	for i := 0; i < 20000; i++ {
		now := base.Add(time.Duration(r.Int64N(int64(time.Hour))))
		warm := time.Duration(r.Int64N(int64(2 * time.Minute)))
		d := AlignDelay(now, warm, 2*time.Second)
		if d < 0 || d >= time.Minute {
			t.Fatalf("delay %v out of [0, 1m)", d)
		}
		mstart := now.Add(d + warm)
		if b := mstart.Add(2 * time.Second); b.Truncate(time.Minute) != b {
			t.Fatalf("measured start %v is not 2 s before a minute boundary", mstart)
		}
		// A 90 s window that starts up to 1.5 s late (snapshots, status
		// fetch) still holds one whole minute.
		late := mstart.Add(time.Duration(r.Int64N(int64(1500 * time.Millisecond))))
		if s, e, ok := WholeMinutes(late, late.Add(90*time.Second)); !ok || e.Sub(s) != time.Minute {
			t.Fatalf("aligned 90 s window from %v holds %v", late, e.Sub(s))
		}
	}
}

func TestPacing(t *testing.T) {
	now := mustTime(t, "2026-12-23T21:00:00Z")
	if d, behind := paceStart(now.Add(3*time.Millisecond), now); d != 3*time.Millisecond || behind {
		t.Errorf("on schedule: sleep %v behind %v", d, behind)
	}
	if d, behind := paceStart(now.Add(-time.Second), now); d != 0 || !behind {
		t.Errorf("behind schedule: sleep %v behind %v", d, behind)
	}
	if d, behind := paceStart(now, now); d != 0 || !behind {
		t.Errorf("exactly due: sleep %v behind %v", d, behind)
	}

	if paceInterval(64, 0) != 0 {
		t.Error("rate 0 must be closed loop")
	}
	iv := paceInterval(64, 40) // 64 readers sharing 40 reads/s
	if iv != 1600*time.Millisecond {
		t.Errorf("interval %v, want 1.6s", iv)
	}
	// Phases spread the readers over one interval instead of one instant.
	seen := map[time.Duration]bool{}
	for i := 0; i < 64; i++ {
		p := pacePhase(iv, i, 64)
		if p < 0 || p >= iv || seen[p] {
			t.Fatalf("phase %d = %v", i, p)
		}
		seen[p] = true
	}
}

func TestProbeBackoff(t *testing.T) {
	if probeBackoff(0) != 200*time.Microsecond || probeBackoff(10*time.Millisecond) != 200*time.Microsecond {
		t.Error("short waits must poll every 0.2 ms")
	}
	if probeBackoff(2*time.Second) != 20*time.Millisecond {
		t.Error("a 2 s wait polls at 1% of the wait")
	}
	// Polls for a probe that waits 2 s, ignoring read latency.
	n := 0
	for w := time.Duration(0); w < 2*time.Second; w += probeBackoff(w) {
		n++
	}
	if n > 600 {
		t.Errorf("%d polls for a 2 s wait", n)
	}
}

func TestProxyHits(t *testing.T) {
	c := map[string]int64{"hits": 700, "misses": 200, "bypass:volatile": 60, "bypass:in_tx": 40, "coalesced": 50, "fills": 190, "l1_hits": 300}
	h := ProxyHits(c)
	if h.Total != 1000 || h.Bypass != 100 || h.Coalesced != 50 || h.Reasons["volatile"] != 60 {
		t.Fatalf("%+v: coalesced is part of misses and must not add to the total", h)
	}
	if r, ok := h.Rate(); !ok || r != 0.7 {
		t.Errorf("rate %v", r)
	}
	// 400 of the reads were probe polls: assume all hit, so the workload
	// rate is (700-400)/(1000-400).
	if r, ok := h.WorkloadRate(400); !ok || math.Abs(r-0.5) > 1e-12 {
		t.Errorf("workload rate %v, want 0.5", r)
	}
	if r, ok := h.WorkloadRate(0); !ok || r != 0.7 {
		t.Errorf("no probe: %v", r)
	}
	if r, ok := (HitStats{Hits: 5, Total: 10}).WorkloadRate(8); !ok || r != 0 {
		t.Errorf("more probe reads than hits must clamp at 0, got %v", r)
	}
	if _, ok := (HitStats{}).Rate(); ok {
		t.Error("no reads: rate must be unavailable, not 0")
	}
	if _, ok := h.WorkloadRate(1000); ok {
		t.Error("only probe reads: workload rate must be unavailable")
	}
}

func TestLiveConnFailedDialNeverReturnsNilWhileRunning(t *testing.T) {
	// A failed redial used to leave the reader holding a nil *pgx.Conn. get
	// keeps retrying and returns nil only once ctx is done.
	var dials, errs atomic.Int64
	lc := &liveConn{
		dial:  func(context.Context) (*pgx.Conn, error) { dials.Add(1); return nil, errors.New("refused") },
		onErr: func(error) { errs.Add(1) },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	t0 := time.Now()
	if c := lc.get(ctx); c != nil {
		t.Fatal("got a connection from a dialer that always fails")
	}
	if el := time.Since(t0); el < 1400*time.Millisecond {
		t.Errorf("gave up after %v, before ctx ended", el)
	}
	if dials.Load() != 2 || errs.Load() != 2 {
		t.Errorf("dials %d errors %d, want 2 each (one a second)", dials.Load(), errs.Load())
	}
	lc.close() // nothing to close: must not panic
}

func TestOldestReadAndProbePending(t *testing.T) {
	var s Side
	now := time.Now()
	if s.OldestRead(now) != 0 || s.ProbePending(now) != 0 {
		t.Fatal("idle side reports work in flight")
	}
	a, b := s.newFlight(), s.newFlight()
	a.Store(now.Add(-3 * time.Second).UnixNano())
	b.Store(now.Add(-time.Second).UnixNano())
	if got := s.OldestRead(now); got != 3*time.Second {
		t.Errorf("oldest %v, want 3s", got)
	}
	a.Store(0)
	if got := s.OldestRead(now); got != time.Second {
		t.Errorf("oldest %v, want 1s", got)
	}
	s.probeAt.Store(now.Add(-1500 * time.Millisecond).UnixNano())
	if got := s.ProbePending(now); got != 1500*time.Millisecond {
		t.Errorf("pending %v", got)
	}
}

func TestShedLag(t *testing.T) {
	t0 := time.Unix(1000, 0)
	iv := 200 * time.Millisecond
	// Within the limit, or with no limit: keep the schedule, measure the queueing.
	if n, s := shedLag(t0, t0.Add(9*time.Second), iv, 10*time.Second); !n.Equal(t0) || s != 0 {
		t.Errorf("within limit: %v %d", n, s)
	}
	if n, s := shedLag(t0, t0.Add(time.Hour), iv, 0); !n.Equal(t0) || s != 0 {
		t.Errorf("unbounded: %v %d", n, s)
	}
	// Past the limit: restart from now and count the missed sends.
	now := t0.Add(12 * time.Second)
	if n, s := shedLag(t0, now, iv, 10*time.Second); !n.Equal(now) || s != 60 {
		t.Errorf("past limit: %v %d, want %v 60", n, s, now)
	}
}
