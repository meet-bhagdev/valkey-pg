// Package metrics holds lock-free counters and a small log-bucket latency
// histogram, enough for p50/p99 on the status endpoint and the dashboard.
package metrics

import (
	"math"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Counters is a set of named atomic counters.
type Counters struct{ m sync.Map }

func (c *Counters) Add(name string, d int64) {
	v, ok := c.m.Load(name)
	if !ok {
		v, _ = c.m.LoadOrStore(name, new(atomic.Int64))
	}
	v.(*atomic.Int64).Add(d)
}

func (c *Counters) Inc(name string) { c.Add(name, 1) }

func (c *Counters) Get(name string) int64 {
	if v, ok := c.m.Load(name); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

func (c *Counters) Snapshot() map[string]int64 {
	out := map[string]int64{}
	c.m.Range(func(k, v any) bool {
		out[k.(string)] = v.(*atomic.Int64).Load()
		return true
	})
	return out
}

// Histogram records durations in ~4% wide log buckets from 1µs to ~100s.
type Histogram struct {
	buckets [512]atomic.Int64
	count   atomic.Int64
	sumUs   atomic.Int64
}

const growth = 1.04

var logGrowth = math.Log(growth)

func bucketOf(us float64) int {
	if us < 1 {
		return 0
	}
	b := int(math.Log(us)/logGrowth) + 1
	if b >= 512 {
		b = 511
	}
	return b
}

func bucketUpper(b int) float64 { return math.Pow(growth, float64(b)) }

func (h *Histogram) Observe(d time.Duration) {
	us := float64(d.Nanoseconds()) / 1e3
	h.buckets[bucketOf(us)].Add(1)
	h.count.Add(1)
	h.sumUs.Add(int64(us))
}

// Snapshot returns a copy so callers can diff two snapshots (interval stats).
func (h *Histogram) Snapshot() HistSnap {
	var s HistSnap
	for i := range h.buckets {
		s.B[i] = h.buckets[i].Load()
	}
	s.N = h.count.Load()
	s.SumUs = h.sumUs.Load()
	return s
}

type HistSnap struct {
	B     [512]int64
	N     int64
	SumUs int64
}

func (s HistSnap) Sub(o HistSnap) HistSnap {
	var r HistSnap
	for i := range s.B {
		r.B[i] = s.B[i] - o.B[i]
	}
	r.N, r.SumUs = s.N-o.N, s.SumUs-o.SumUs
	return r
}

// Quantile returns the q-quantile in milliseconds (bucket upper bound).
func (s HistSnap) Quantile(q float64) float64 {
	if s.N == 0 {
		return 0
	}
	target := int64(math.Ceil(q * float64(s.N)))
	var acc int64
	for i, c := range s.B {
		acc += c
		if acc >= target {
			return bucketUpper(i) / 1e3
		}
	}
	return bucketUpper(511) / 1e3
}

func (s HistSnap) MeanMs() float64 {
	if s.N == 0 {
		return 0
	}
	return float64(s.SumUs) / float64(s.N) / 1e3
}

// Summary is a JSON-friendly digest.
type Summary struct {
	N      int64   `json:"n"`
	MeanMs float64 `json:"mean_ms"`
	P50Ms  float64 `json:"p50_ms"`
	P90Ms  float64 `json:"p90_ms"`
	P99Ms  float64 `json:"p99_ms"`
	P999Ms float64 `json:"p999_ms"`
	MaxMs  float64 `json:"max_ms"`
}

func (s HistSnap) Summary() Summary {
	out := Summary{N: s.N, MeanMs: s.MeanMs(), P50Ms: s.Quantile(.5), P90Ms: s.Quantile(.9), P99Ms: s.Quantile(.99), P999Ms: s.Quantile(.999)}
	for i := len(s.B) - 1; i >= 0; i-- {
		if s.B[i] > 0 {
			out.MaxMs = bucketUpper(i) / 1e3
			break
		}
	}
	return out
}

// TopN returns the n largest counters with the given prefix, sorted desc.
func TopN(m map[string]int64, prefix string, n int) [][2]any {
	var out [][2]any
	for k, v := range m {
		if len(k) >= len(prefix) && k[:len(prefix)] == prefix {
			out = append(out, [2]any{k[len(prefix):], v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][1].(int64) > out[j][1].(int64) })
	if len(out) > n {
		out = out[:n]
	}
	return out
}
