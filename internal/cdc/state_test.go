package cdc

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func ms(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }

func pending(s *State, table string) uint64 {
	if v, ok := s.tables.Load(table); ok {
		return v.(*tableGen).pendingFrom.Load()
	}
	return 0
}

// commit mimics the stream worker: onCommit for each table, then applied.
func commit(s *State, lsn uint64, now time.Time, tables ...string) {
	for _, t := range tables {
		s.onCommit(t, lsn, now)
	}
	s.applied.Store(lsn)
}

func TestStateNoWindow(t *testing.T) {
	s := NewState()
	if s.Gen("orders") != 0 || s.Settled("orders") != 0 || s.SettledAll() != 0 {
		t.Fatal("fresh state not zero")
	}
	for i := 1; i <= 5; i++ {
		commit(s, uint64(100*i), ms(i), "orders")
		if g := s.Gen("orders"); g != uint64(i) {
			t.Fatalf("commit %d: gen %d", i, g)
		}
		if s.Settled("orders") != uint64(100*i) || s.SettledAll() != uint64(100*i) {
			t.Fatalf("commit %d: settled %d all %d", i, s.Settled("orders"), s.SettledAll())
		}
	}
	commit(s, 600, ms(6), "orders", "customers")
	if s.Gen("orders") != 6 || s.Gen("customers") != 1 || s.Gen("other") != 0 {
		t.Errorf("gens %d %d %d", s.Gen("orders"), s.Gen("customers"), s.Gen("other"))
	}
	s.flushDue(ms(1e6))
	if s.Gen("orders") != 6 || pending(s, "orders") != 0 {
		t.Error("flushDue changed state with MaxStaleness = 0")
	}
	if c := s.C.Get("gen_bumps"); c != 7 {
		t.Errorf("gen_bumps %d", c)
	}
}

func TestStateWindowCoalescing(t *testing.T) {
	s := NewState()
	s.MaxStaleness = 100 * time.Millisecond

	// First commit ever: no previous bump, so it bumps immediately.
	commit(s, 100, ms(0), "orders")
	if s.Gen("orders") != 1 || pending(s, "orders") != 0 || s.Settled("orders") != 100 {
		t.Fatalf("first commit: gen %d pending %d settled %d", s.Gen("orders"), pending(s, "orders"), s.Settled("orders"))
	}

	// A burst inside the window defers; the first pending LSN is kept.
	commit(s, 200, ms(10), "orders")
	commit(s, 300, ms(20), "orders")
	commit(s, 400, ms(30), "orders")
	if s.Gen("orders") != 1 {
		t.Errorf("burst bumped gen to %d", s.Gen("orders"))
	}
	if pending(s, "orders") != 200 {
		t.Errorf("pendingFrom %d, want 200", pending(s, "orders"))
	}
	// Settled stays below the pending change until it flushes.
	if got := s.Settled("orders"); got != 199 {
		t.Errorf("Settled while pending = %d, want 199", got)
	}
	if got := s.SettledAll(); got != 199 {
		t.Errorf("SettledAll while pending = %d, want 199", got)
	}
	// Other tables are unaffected.
	if s.Settled("customers") != 400 {
		t.Errorf("Settled(other) = %d", s.Settled("customers"))
	}

	s.flushDue(ms(99))
	if s.Gen("orders") != 1 {
		t.Error("flushed before the window elapsed")
	}
	s.flushDue(ms(100))
	if s.Gen("orders") != 2 || pending(s, "orders") != 0 || s.Settled("orders") != 400 {
		t.Errorf("after flush: gen %d pending %d settled %d", s.Gen("orders"), pending(s, "orders"), s.Settled("orders"))
	}
	s.flushDue(ms(500))
	if s.Gen("orders") != 2 {
		t.Error("flushDue bumped with nothing pending")
	}

	// A commit right after a flush defers to flush time + window.
	commit(s, 500, ms(150), "orders")
	if s.Gen("orders") != 2 || pending(s, "orders") != 500 {
		t.Fatalf("post-flush commit: gen %d pending %d", s.Gen("orders"), pending(s, "orders"))
	}
	s.flushDue(ms(199))
	if s.Gen("orders") != 2 {
		t.Error("window measured from the commit, not from the last bump")
	}
	s.flushDue(ms(200))
	if s.Gen("orders") != 3 {
		t.Errorf("deferred bump missing: gen %d", s.Gen("orders"))
	}

	// First commit after a quiet period bumps immediately.
	commit(s, 600, ms(300), "orders")
	if s.Gen("orders") != 4 || pending(s, "orders") != 0 {
		t.Errorf("after quiet period: gen %d pending %d", s.Gen("orders"), pending(s, "orders"))
	}

	if s.C.Get("gen_bumps") != 4 || s.C.Get("bumps_deferred") != 2 || s.C.Get("bumps_coalesced") != 2 {
		t.Errorf("counters %v", s.C.Snapshot())
	}
}

func TestStateWindowBurstRate(t *testing.T) {
	const window = 100
	s := NewState()
	s.MaxStaleness = window * time.Millisecond
	var bumps []int
	last := s.Gen("hot")
	lsn := uint64(0)
	// A commit every 1 ms for 2 s, with the flusher ticking every 5 ms.
	for now := 0; now < 2000; now++ {
		lsn += 10
		commit(s, lsn, ms(now), "hot")
		if now%5 == 0 {
			s.flushDue(ms(now))
		}
		if g := s.Gen("hot"); g != last {
			if g != last+1 {
				t.Fatalf("gen jumped %d -> %d", last, g)
			}
			bumps = append(bumps, now)
			last = g
		}
		// Settled never claims a change that the generation doesn't reflect.
		if pf := pending(s, "hot"); pf != 0 && s.Settled("hot") >= pf {
			t.Fatalf("t=%d: Settled %d >= pending %d", now, s.Settled("hot"), pf)
		}
	}
	for i := 1; i < len(bumps); i++ {
		if d := bumps[i] - bumps[i-1]; d < window {
			t.Errorf("bumps %d ms apart at t=%d", d, bumps[i])
		}
	}
	if len(bumps) > 2000/window+1 || len(bumps) < 2000/(window+5) {
		t.Errorf("%d bumps in 2 s with a %d ms window", len(bumps), window)
	}
}

func TestSettledOrdering(t *testing.T) {
	s := NewState()
	s.MaxStaleness = time.Second
	commit(s, 100, ms(0), "a")
	// onCommit has run for LSN 300 but applied has not advanced yet: Settled
	// must report what is applied, not the pending LSN.
	s.onCommit("a", 300, ms(1))
	if got := s.Settled("a"); got != 100 {
		t.Errorf("Settled before applied advances = %d, want 100", got)
	}
	s.applied.Store(300)
	if got := s.Settled("a"); got != 299 {
		t.Errorf("Settled after applied = %d, want 299", got)
	}
	// Keepalives advance applied; the pending change still caps Settled.
	s.applied.Store(900)
	if got := s.Settled("a"); got != 299 {
		t.Errorf("Settled after keepalive = %d, want 299", got)
	}
	if got := s.Settled("unknown"); got != 900 {
		t.Errorf("Settled(unknown) = %d", got)
	}
}

func TestSettledAllIsMinimum(t *testing.T) {
	s := NewState()
	s.MaxStaleness = time.Second
	commit(s, 10, ms(0), "a", "b", "c") // immediate bumps
	commit(s, 300, ms(1), "a")
	commit(s, 200, ms(2), "b") // out of LSN order on purpose: min must win
	commit(s, 500, ms(3), "d") // first commit for d bumps immediately
	s.applied.Store(1000)
	if got := s.SettledAll(); got != 199 {
		t.Errorf("SettledAll = %d, want 199", got)
	}
	if s.Settled("a") != 299 || s.Settled("b") != 199 || s.Settled("c") != 1000 || s.Settled("d") != 1000 {
		t.Errorf("per-table settled a=%d b=%d c=%d d=%d", s.Settled("a"), s.Settled("b"), s.Settled("c"), s.Settled("d"))
	}
	s.flushDue(ms(1000))
	if got := s.SettledAll(); got != 1000 {
		t.Errorf("SettledAll after flush = %d", got)
	}
}

func TestTableCacheable(t *testing.T) {
	s := NewState()
	cat := map[string]tableInfo{
		"orders":   {cacheable: true},
		"v_orders": {cacheable: false, reason: "view"},
		"fresh":    {cacheable: true, readyAtLSN: 1000},
	}
	s.catalog.Store(&cat)

	if ok, why := s.TableCacheable("orders"); !ok || why != "" {
		t.Errorf("orders: %v %q", ok, why)
	}
	if ok, why := s.TableCacheable("v_orders"); ok || why != "view" {
		t.Errorf("view: %v %q", ok, why)
	}
	s.applied.Store(999)
	if ok, why := s.TableCacheable("fresh"); ok || why != "publication_pending" {
		t.Errorf("before readyAtLSN: %v %q", ok, why)
	}
	s.applied.Store(1000)
	if ok, why := s.TableCacheable("fresh"); !ok {
		t.Errorf("at readyAtLSN: %v %q", ok, why)
	}

	// Unknown tables are refused and trigger exactly one pending refresh,
	// without blocking when a refresh is already queued.
	select {
	case <-s.refresh:
		t.Fatal("refresh queued before any unknown table")
	default:
	}
	for i := 0; i < 3; i++ {
		if ok, why := s.TableCacheable("Orders"); ok || why != "unknown_table" {
			t.Errorf("unknown (case differs): %v %q", ok, why)
		}
	}
	select {
	case <-s.refresh:
	default:
		t.Error("unknown table did not request a catalog refresh")
	}
	select {
	case <-s.refresh:
		t.Error("more than one refresh queued")
	default:
	}

	if total, c := s.CatalogSize(); total != 3 || c != 2 {
		t.Errorf("CatalogSize %d %d", total, c)
	}
}

func TestStateConcurrent(t *testing.T) {
	for _, window := range []time.Duration{0, 2 * time.Millisecond} {
		t.Run(fmt.Sprint(window), func(t *testing.T) {
			s := NewState()
			s.MaxStaleness = window
			cat := map[string]tableInfo{"t0": {cacheable: true}, "t1": {cacheable: true}}
			s.catalog.Store(&cat)
			stop := make(chan struct{})
			var readers, writers sync.WaitGroup

			// Readers: generations never go backwards.
			for r := 0; r < 4; r++ {
				readers.Add(1)
				go func() {
					defer readers.Done()
					var last [4]uint64
					for {
						select {
						case <-stop:
							return
						default:
						}
						for i := range last {
							g := s.Gen(fmt.Sprintf("t%d", i))
							if g < last[i] {
								t.Errorf("gen t%d went backwards %d -> %d", i, last[i], g)
								return
							}
							last[i] = g
						}
						_ = s.Settled("t0")
						_ = s.SettledAll()
						_, _ = s.TableCacheable("t1")
						_, _ = s.TableCacheable("nope")
					}
				}()
			}
			// Flusher, as the runner's ticker does.
			readers.Add(1)
			go func() {
				defer readers.Done()
				for {
					select {
					case <-stop:
						return
					default:
						s.flushDue(time.Now())
					}
				}
			}()
			// Several writers (the real worker is single, but onCommit must
			// still be safe against the flusher and readers).
			for w := 0; w < 4; w++ {
				writers.Add(1)
				go func(w int) {
					defer writers.Done()
					for i := 0; i < 3000; i++ {
						lsn := uint64(w*1_000_000 + i + 1)
						s.onCommit(fmt.Sprintf("t%d", i%4), lsn, time.Now())
						if w == 0 {
							s.applied.Store(lsn)
						}
					}
				}(w)
			}
			writers.Wait()
			close(stop)
			readers.Wait()

			s.flushDue(time.Now().Add(time.Hour))
			for i := 0; i < 4; i++ {
				name := fmt.Sprintf("t%d", i)
				if s.Gen(name) == 0 || pending(s, name) != 0 {
					t.Errorf("%s: gen %d pending %d after final flush", name, s.Gen(name), pending(s, name))
				}
			}
			if window == 0 && s.C.Get("gen_bumps") != 12000 {
				t.Errorf("gen_bumps %d, want 12000", s.C.Get("gen_bumps"))
			}
		})
	}
}
