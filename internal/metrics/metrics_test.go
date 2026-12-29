package metrics

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"sync"
	"testing"
	"time"
)

// within checks a reported bucket upper bound against the exact value: never
// below it (beyond float noise) and at most one 4% bucket above.
func within(t *testing.T, label string, got, exact float64) {
	t.Helper()
	if got < exact*0.999 || got > exact*growth*1.001 {
		t.Errorf("%s = %.4f, exact %.4f (ratio %.4f)", label, got, exact, got/exact)
	}
}

func exactQuantile(sortedUs []float64, q float64) float64 {
	i := int(math.Ceil(q*float64(len(sortedUs)))) - 1
	if i < 0 {
		i = 0
	}
	return sortedUs[i] / 1e3
}

func TestQuantileUniform(t *testing.T) {
	var h Histogram
	for us := 1; us <= 100000; us++ {
		h.Observe(time.Duration(us) * time.Microsecond)
	}
	s := h.Snapshot()
	if s.N != 100000 {
		t.Fatalf("N = %d", s.N)
	}
	for _, q := range []float64{.5, .9, .99, .999} {
		within(t, fmt.Sprintf("p%g", q*100), s.Quantile(q), q*100) // q-th of 1..100000 µs, in ms
	}
	if m := s.MeanMs(); math.Abs(m-50.0005) > 1e-9 {
		t.Errorf("mean %.6f ms, want 50.0005", m)
	}
}

func TestQuantileLogNormal(t *testing.T) {
	var h Histogram
	r := rand.New(rand.NewSource(1))
	us := make([]float64, 200000)
	for i := range us {
		v := math.Exp(r.NormFloat64()*1.5 + 7) // median ~1.1 ms, long tail
		us[i] = math.Floor(v*1e3) / 1e3        // nanosecond resolution, like Observe
		h.Observe(time.Duration(us[i] * 1e3))
	}
	sort.Float64s(us)
	s := h.Snapshot()
	for _, q := range []float64{.5, .9, .99, .999} {
		within(t, fmt.Sprintf("p%g", q*100), s.Quantile(q), exactQuantile(us, q))
	}
	within(t, "max", s.Summary().MaxMs, us[len(us)-1]/1e3)
}

func TestQuantileEdges(t *testing.T) {
	var empty HistSnap
	if empty.Quantile(.99) != 0 || empty.MeanMs() != 0 || empty.Summary() != (Summary{}) {
		t.Error("empty snapshot not all zero")
	}
	var h Histogram
	h.Observe(0)
	h.Observe(500 * time.Nanosecond)
	h.Observe(-time.Second) // clock step: must not panic or index out of range
	if s := h.Snapshot(); s.B[0] != 3 || s.Quantile(1) != 0.001 {
		t.Errorf("sub-µs observations: bucket0=%d p100=%v", s.B[0], s.Quantile(1))
	}
	var big Histogram
	big.Observe(24 * time.Hour) // clamps into the last bucket
	if s := big.Snapshot(); s.B[511] != 1 || s.Quantile(.5) != bucketUpper(511)/1e3 {
		t.Errorf("overflow not clamped: %v", s.Quantile(.5))
	}
	// Exactly one observation: every quantile is its bucket.
	var one Histogram
	one.Observe(3 * time.Millisecond)
	s := one.Snapshot()
	for _, q := range []float64{0.01, .5, 1} {
		within(t, "single", s.Quantile(q), 3)
	}
}

func TestSubAndSummary(t *testing.T) {
	var h Histogram
	for i := 0; i < 1000; i++ {
		h.Observe(time.Millisecond)
	}
	a := h.Snapshot()
	for i := 0; i < 1000; i++ {
		h.Observe(10 * time.Millisecond)
	}
	h.Observe(200 * time.Millisecond)
	b := h.Snapshot()

	d := b.Sub(a)
	if d.N != 1001 || d.SumUs != 1000*10000+200000 {
		t.Fatalf("interval N=%d sum=%d", d.N, d.SumUs)
	}
	var total int64
	for _, c := range d.B {
		if c < 0 {
			t.Fatal("negative bucket after Sub")
		}
		total += c
	}
	if total != d.N {
		t.Errorf("bucket total %d != N %d", total, d.N)
	}
	within(t, "interval p50", d.Quantile(.5), 10)
	within(t, "interval p99", d.Quantile(.99), 10)
	if zero := b.Sub(b); zero.N != 0 || zero.Quantile(.5) != 0 {
		t.Error("self-Sub not empty")
	}

	sum := d.Summary()
	if sum.N != 1001 || math.Abs(sum.MeanMs-(1000*10+200)/1001.0) > 1e-9 {
		t.Errorf("summary N/mean: %+v", sum)
	}
	within(t, "summary p50", sum.P50Ms, 10)
	within(t, "summary p90", sum.P90Ms, 10)
	within(t, "summary p999", sum.P999Ms, 10) // ceil(.999*1001) = 1000th sample
	within(t, "interval p100", d.Quantile(1), 200)
	within(t, "summary max", sum.MaxMs, 200)
	if !(sum.P50Ms <= sum.P90Ms && sum.P90Ms <= sum.P99Ms && sum.P99Ms <= sum.P999Ms && sum.P999Ms <= sum.MaxMs) {
		t.Errorf("summary not monotonic: %+v", sum)
	}
}

func TestHistogramConcurrent(t *testing.T) {
	var h Histogram
	var wg sync.WaitGroup
	stop := make(chan struct{})
	go func() { // snapshot while writers run (exercised by -race)
		for {
			select {
			case <-stop:
				return
			default:
				_ = h.Snapshot().Summary()
			}
		}
	}()
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20000; i++ {
				h.Observe(time.Duration(1+g) * time.Millisecond)
			}
		}(g)
	}
	wg.Wait()
	close(stop)
	s := h.Snapshot()
	var total int64
	for _, c := range s.B {
		total += c
	}
	if s.N != 160000 || total != s.N {
		t.Errorf("N=%d buckets=%d, want 160000", s.N, total)
	}
	within(t, "p100", s.Quantile(1), 8)
}

func TestCountersConcurrent(t *testing.T) {
	var c Counters
	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 10000; i++ {
				c.Inc("shared")
				c.Add(fmt.Sprintf("own:%d", g), 2)
				c.Add("net", -1)
				if i%1000 == 0 {
					_ = c.Snapshot()
				}
			}
		}(g)
	}
	wg.Wait()
	if v := c.Get("shared"); v != 160000 {
		t.Errorf("shared = %d", v)
	}
	if v := c.Get("net"); v != -160000 {
		t.Errorf("net = %d", v)
	}
	if v := c.Get("never"); v != 0 {
		t.Errorf("unknown counter = %d", v)
	}
	snap := c.Snapshot()
	if len(snap) != 18 {
		t.Errorf("snapshot has %d counters, want 18", len(snap))
	}
	for g := 0; g < 16; g++ {
		if snap[fmt.Sprintf("own:%d", g)] != 20000 {
			t.Errorf("own:%d = %d", g, snap[fmt.Sprintf("own:%d", g)])
		}
	}
}

func TestTopN(t *testing.T) {
	m := map[string]int64{"bypass:a": 5, "bypass:b": 50, "bypass:c": 1, "hits": 1000, "bypas": 7, "bypass:": 3}
	got := TopN(m, "bypass:", 2)
	if len(got) != 2 || got[0][0] != "b" || got[0][1] != int64(50) || got[1][0] != "a" {
		t.Errorf("TopN = %v", got)
	}
	if all := TopN(m, "bypass:", 10); len(all) != 4 {
		t.Errorf("TopN all = %v", all)
	}
	if none := TopN(m, "nope:", 3); len(none) != 0 {
		t.Errorf("TopN none = %v", none)
	}
}
