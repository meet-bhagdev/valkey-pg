package e2e

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Scenario 13: differential randomized test. Random reads through the proxy
// while writers change the data directly on Postgres and through the proxy;
// whenever writes pause and the proxy has caught up, every generated query
// must return exactly what Postgres returns.

var d13Cleanup = []string{`DROP TABLE IF EXISTS d13_items, d13_orders, d13_products, d13_customers CASCADE`}

var d13Setup = []string{
	`CREATE TABLE d13_customers (id int PRIMARY KEY, name text NOT NULL, region text, tier int NOT NULL,
		score numeric(8,2), created date NOT NULL)`,
	`CREATE TABLE d13_products (id int PRIMARY KEY, sku text NOT NULL UNIQUE, price numeric(10,2) NOT NULL,
		category text NOT NULL, active bool NOT NULL)`,
	`CREATE TABLE d13_orders (id int PRIMARY KEY, customer_id int NOT NULL REFERENCES d13_customers(id) ON DELETE CASCADE,
		status text NOT NULL, total numeric(12,2), note text, created_at timestamp NOT NULL)`,
	`CREATE TABLE d13_items (order_id int NOT NULL REFERENCES d13_orders(id) ON DELETE CASCADE, line int NOT NULL,
		product_id int NOT NULL REFERENCES d13_products(id), qty int NOT NULL, price numeric(10,2) NOT NULL,
		PRIMARY KEY (order_id, line))`,
	`INSERT INTO d13_customers SELECT g, 'cust-' || g,
		CASE WHEN g % 11 = 0 THEN NULL ELSE (ARRAY['north','south','east','west'])[g % 4 + 1] END,
		g % 5, CASE WHEN g % 13 = 0 THEN NULL ELSE ((g * 37) % 1000) / 10.0 END, DATE '2024-01-01' + g % 365
		FROM generate_series(1, 400) g`,
	`INSERT INTO d13_products SELECT g, 'sku-' || g, ((g * 13) % 500) + 0.99,
		(ARRAY['books','games','tools','food','toys'])[g % 5 + 1], g % 6 <> 0 FROM generate_series(1, 200) g`,
	`INSERT INTO d13_orders SELECT g, ((g * 7) % 400) + 1, (ARRAY['open','paid','shipped','cancelled'])[g % 4 + 1],
		CASE WHEN g % 17 = 0 THEN NULL ELSE ((g * 3) % 900) + 0.5 END,
		CASE WHEN g % 5 = 0 THEN NULL ELSE 'n' || g END,
		TIMESTAMP '2024-01-01' + g * interval '37 minutes' FROM generate_series(1, 2400) g`,
	`INSERT INTO d13_items SELECT o, l, ((o * l * 31) % 200) + 1, (o + l) % 5 + 1, (((o * l * 31) % 200) + 1) % 50 + 0.25
		FROM generate_series(1, 2400) o, generate_series(1, 3) l WHERE l <= o % 3 + 1`,
	`ANALYZE d13_customers, d13_products, d13_orders, d13_items`,
}

type dq struct {
	sql  string
	args []any
}

func (d dq) String() string { return fmt.Sprintf("%s %v", d.sql, d.args) }

var (
	d13Regions  = []any{"north", "south", "east", "west", nil}
	d13Statuses = []string{"open", "paid", "shipped", "cancelled"}
	d13Cats     = []string{"books", "games", "tools", "food", "toys"}
)

func genQueries(rng *rand.Rand, n int) []dq {
	pick := func(xs []string) string { return xs[rng.Intn(len(xs))] }
	region := func() any { return d13Regions[rng.Intn(len(d13Regions))] }
	ints := func(k, max int) []int32 {
		out := make([]int32, k)
		for i := range out {
			out[i] = int32(rng.Intn(max) + 1)
		}
		return out
	}
	inList := func(k, max int) string {
		var parts []string
		for _, v := range ints(k, max) {
			parts = append(parts, fmt.Sprint(v))
		}
		return strings.Join(parts, ", ")
	}
	templates := []func() dq{
		func() dq {
			return dq{"SELECT id, name, region, tier FROM d13_customers WHERE tier = $1 ORDER BY id LIMIT $2", []any{rng.Intn(5), rng.Intn(30) + 1}}
		},
		func() dq {
			return dq{"SELECT region, count(*), avg(tier), sum(score) FROM d13_customers GROUP BY region", nil}
		},
		func() dq {
			return dq{"SELECT o.id, o.total, c.name FROM d13_orders o JOIN d13_customers c ON c.id = o.customer_id WHERE o.status = $1 AND c.region = $2", []any{pick(d13Statuses), region()}}
		},
		func() dq {
			return dq{"SELECT p.category, sum(i.qty * i.price), count(DISTINCT i.order_id) FROM d13_items i JOIN d13_products p ON p.id = i.product_id GROUP BY p.category", nil}
		},
		func() dq {
			return dq{"SELECT id, sku, price, active FROM d13_products WHERE id IN (" + inList(rng.Intn(6)+1, 220) + ")", nil}
		},
		func() dq {
			return dq{"SELECT count(*) FROM d13_orders WHERE total IS NULL AND status = '" + pick(d13Statuses) + "'", nil}
		},
		func() dq {
			return dq{"SELECT customer_id, max(total), min(created_at), count(*) FROM d13_orders WHERE customer_id = ANY($1) GROUP BY customer_id", []any{ints(rng.Intn(8)+1, 420)}}
		},
		func() dq {
			return dq{"SELECT id, name FROM d13_customers WHERE name LIKE $1 ORDER BY id", []any{fmt.Sprintf("cust-%d%%", rng.Intn(40)+1)}}
		},
		func() dq {
			return dq{"SELECT c.id FROM d13_customers c WHERE EXISTS (SELECT 1 FROM d13_orders o WHERE o.customer_id = c.id AND o.status = $1) AND c.tier = $2", []any{pick(d13Statuses), rng.Intn(5)}}
		},
		func() dq {
			return dq{"SELECT customer_id, count(*) FROM d13_orders GROUP BY customer_id HAVING count(*) > $1", []any{rng.Intn(8) + 3}}
		},
		func() dq {
			return dq{"SELECT DISTINCT category FROM d13_products WHERE active = $1", []any{rng.Intn(2) == 0}}
		},
		func() dq {
			lo := rng.Intn(800)
			return dq{"SELECT id, total FROM d13_orders WHERE total BETWEEN $1 AND $2 ORDER BY total DESC NULLS LAST, id LIMIT 20 OFFSET $3", []any{lo, lo + rng.Intn(200), rng.Intn(5)}}
		},
		func() dq {
			return dq{"SELECT coalesce(region, 'none') AS r, string_agg(name, ',' ORDER BY id) FROM d13_customers WHERE tier = $1 GROUP BY 1", []any{rng.Intn(5)}}
		},
		func() dq {
			return dq{"SELECT id, rank() OVER (PARTITION BY region ORDER BY tier, id) FROM d13_customers WHERE id <= $1", []any{rng.Intn(100) + 1}}
		},
		func() dq {
			return dq{"WITH big AS (SELECT customer_id, sum(total) AS s FROM d13_orders GROUP BY customer_id) SELECT c.region, max(big.s), count(*) FROM big JOIN d13_customers c ON c.id = big.customer_id GROUP BY c.region", nil}
		},
		func() dq {
			return dq{"SELECT o.status, count(*), sum(i.qty) FROM d13_orders o LEFT JOIN d13_items i ON i.order_id = o.id GROUP BY o.status", nil}
		},
		func() dq {
			var v any
			if rng.Intn(3) > 0 {
				v = fmt.Sprintf("%d.%d0", rng.Intn(100), rng.Intn(10))
			}
			return dq{"SELECT id, score FROM d13_customers WHERE score IS NOT DISTINCT FROM $1::numeric", []any{v}}
		},
		func() dq {
			return dq{"SELECT id FROM d13_customers WHERE region = $1 AND tier IN ($2, $3)", []any{region(), rng.Intn(5), rng.Intn(5)}}
		},
		func() dq {
			return dq{fmt.Sprintf("SELECT count(*), sum(qty) FROM d13_items WHERE product_id = %d", rng.Intn(200)+1), nil}
		},
		func() dq {
			return dq{"SELECT upper(name), length(name), tier * 2 + 1, score FROM d13_customers WHERE id = $1", []any{rng.Intn(420) + 1}}
		},
		func() dq {
			return dq{"SELECT p.id, p.price, (SELECT count(*) FROM d13_items i WHERE i.product_id = p.id) FROM d13_products p WHERE p.category = $1", []any{pick(d13Cats)}}
		},
		func() dq {
			return dq{"SELECT o.id, c.name, p.sku, i.qty, i.price FROM d13_orders o JOIN d13_customers c ON c.id = o.customer_id JOIN d13_items i ON i.order_id = o.id JOIN d13_products p ON p.id = i.product_id WHERE o.customer_id = $1", []any{rng.Intn(400) + 1}}
		},
		func() dq {
			return dq{"SELECT created, count(*) FROM d13_customers WHERE created >= $1::date GROUP BY created", []any{fmt.Sprintf("2024-%02d-01", rng.Intn(12)+1)}}
		},
		func() dq {
			return dq{"SELECT tier, count(*) FILTER (WHERE region IS NULL), count(region), min(score), max(score) FROM d13_customers GROUP BY tier", nil}
		},
		func() dq {
			return dq{"SELECT id FROM d13_orders WHERE note IS NULL AND status <> $1 ORDER BY id LIMIT 50", []any{pick(d13Statuses)}}
		},
		func() dq {
			return dq{"SELECT count(*) FROM d13_customers c LEFT JOIN d13_orders o ON o.customer_id = c.id WHERE o.id IS NULL", nil}
		},
		func() dq {
			return dq{"SELECT id FROM d13_customers WHERE tier = $1 UNION SELECT customer_id FROM d13_orders WHERE status = $2", []any{rng.Intn(5), pick(d13Statuses)}}
		},
		func() dq {
			return dq{"SELECT status, total FROM d13_orders WHERE id = $1", []any{rng.Intn(2400) + 1}}
		},
		func() dq {
			return dq{"SELECT c.name, count(o.id), coalesce(sum(o.total), 0) FROM d13_customers c LEFT JOIN d13_orders o ON o.customer_id = c.id WHERE c.id BETWEEN $1 AND $1 + 5 GROUP BY c.name", []any{rng.Intn(400) + 1}}
		},
		func() dq {
			return dq{"SELECT sum(price), avg(price), count(*) FILTER (WHERE active) FROM d13_products WHERE category IN ('" + pick(d13Cats) + "', '" + pick(d13Cats) + "')", nil}
		},
		// CTE names that shadow real tables, in the same and in other scopes.
		func() dq {
			return dq{"WITH d13_orders AS (SELECT * FROM d13_orders WHERE status = $1) SELECT c.region, count(*), sum(o.total) FROM d13_customers c JOIN d13_orders o ON o.customer_id = c.id GROUP BY c.region", []any{pick(d13Statuses)}}
		},
		func() dq {
			return dq{"SELECT c.id, (SELECT count(*) FROM d13_items i JOIN d13_orders o ON o.id = i.order_id WHERE o.customer_id = c.id) FROM d13_customers c WHERE c.id IN (WITH d13_items AS (SELECT $1::int AS id) SELECT id FROM d13_items) OR c.id = $2", []any{rng.Intn(400) + 1, rng.Intn(400) + 1}}
		},
	}
	out := make([]dq, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, templates[i%len(templates)]())
	}
	return out
}

// ---------------- writers ----------------

type d13Writer struct {
	k        int // owns customers with id % 4 == k and their orders, products with id % 4 == k
	rng      *rand.Rand
	c        *pgx.Conn
	viaProxy bool
	custs    []int
	orders   map[int]int // order id -> customer id
	seq      int
	ops      int
	errs     []string
	rywFails []string
}

func newWriter(k int, c *pgx.Conn, viaProxy bool, seed int64) *d13Writer {
	w := &d13Writer{k: k, rng: rand.New(rand.NewSource(seed)), c: c, viaProxy: viaProxy, orders: map[int]int{}}
	for id := 1; id <= 400; id++ {
		if id%4 == k {
			w.custs = append(w.custs, id)
		}
	}
	for id := 1; id <= 2400; id++ {
		if cust := (id*7)%400 + 1; cust%4 == k {
			w.orders[id] = cust
		}
	}
	return w
}

func (w *d13Writer) anyOrder() (int, bool) {
	for id := range w.orders {
		return id, true
	}
	return 0, false
}

func (w *d13Writer) exec(ctx context.Context, sql string, args ...any) bool {
	if _, err := w.c.Exec(ctx, sql, args...); err != nil {
		if ctx.Err() == nil {
			w.errs = append(w.errs, fmt.Sprintf("%s: %v", sql, err))
		}
		return false
	}
	return true
}

// rywCheck reads back a write through the same proxy session.
func (w *d13Writer) rywCheck(ctx context.Context, what, sql string, want string, args ...any) {
	if !w.viaProxy || ctx.Err() != nil {
		return
	}
	r := runQuery(ctx, w.c, sql, args...)
	if r.Err != "" {
		if ctx.Err() == nil {
			w.errs = append(w.errs, fmt.Sprintf("ryw read %s: %s", sql, r.Err))
		}
		return
	}
	got := strings.Join(r.Rows, ";")
	if got != want {
		w.rywFails = append(w.rywFails, fmt.Sprintf("%s: %s %v got %s want %s", what, sql, args, got, want))
	}
}

func (w *d13Writer) step(ctx context.Context) {
	w.ops++
	switch op := w.rng.Intn(10); op {
	case 0, 1:
		id := w.custs[w.rng.Intn(len(w.custs))]
		tier := w.rng.Intn(5)
		reg := d13Regions[w.rng.Intn(len(d13Regions))]
		if w.exec(ctx, "UPDATE d13_customers SET tier = $1, region = $2 WHERE id = $3", tier, reg, id) {
			want := fmt.Sprintf("%q|NULL", fmt.Sprint(tier))
			if reg != nil {
				want = fmt.Sprintf("%q|%q", fmt.Sprint(tier), reg)
			}
			w.rywCheck(ctx, "update customer", "SELECT tier::text, region FROM d13_customers WHERE id = $1", want, id)
		}
	case 2:
		id := w.custs[w.rng.Intn(len(w.custs))]
		var score any
		if w.rng.Intn(4) > 0 {
			score = fmt.Sprintf("%d.%d0", w.rng.Intn(100), w.rng.Intn(10))
		}
		w.exec(ctx, "UPDATE d13_customers SET score = $1::numeric WHERE id = $2", score, id)
	case 3:
		if id, ok := w.anyOrder(); ok {
			var total any
			if w.rng.Intn(6) > 0 {
				total = fmt.Sprintf("%d.50", w.rng.Intn(900))
			}
			st := d13Statuses[w.rng.Intn(4)]
			if w.exec(ctx, "UPDATE d13_orders SET status = $1, total = $2::numeric WHERE id = $3", st, total, id) {
				w.rywCheck(ctx, "update order", "SELECT status FROM d13_orders WHERE id = $1", fmt.Sprintf("%q", st), id)
			}
		}
	case 4: // new order with items, in a transaction
		w.seq++
		oid := 100000 + w.k + 4*w.seq
		cust := w.custs[w.rng.Intn(len(w.custs))]
		lines := w.rng.Intn(3) + 1
		tx, err := w.c.Begin(ctx)
		if err != nil {
			return
		}
		ok := true
		if _, err := tx.Exec(ctx, "INSERT INTO d13_orders VALUES ($1, $2, 'open', $3::numeric, NULL, TIMESTAMP '2025-01-01' + $4 * interval '1 minute')", oid, cust, fmt.Sprintf("%d.00", w.rng.Intn(500)), w.seq); err != nil {
			ok = false
		}
		for l := 1; ok && l <= lines; l++ {
			p := w.rng.Intn(200) + 1
			if _, err := tx.Exec(ctx, "INSERT INTO d13_items VALUES ($1, $2, $3, $4, (SELECT price FROM d13_products WHERE id = $3))", oid, l, p, w.rng.Intn(5)+1); err != nil {
				ok = false
			}
		}
		if ok && tx.Commit(ctx) == nil {
			w.orders[oid] = cust
			w.rywCheck(ctx, "insert order", "SELECT count(*)::text FROM d13_items WHERE order_id = $1", fmt.Sprintf("%q", fmt.Sprint(lines)), oid)
		} else {
			_ = tx.Rollback(context.Background())
			if ctx.Err() == nil {
				w.errs = append(w.errs, "insert order tx failed")
			}
		}
	case 5:
		if id, ok := w.anyOrder(); ok && len(w.orders) > 200 {
			if w.exec(ctx, "DELETE FROM d13_orders WHERE id = $1", id) {
				delete(w.orders, id)
				w.rywCheck(ctx, "delete order", "SELECT count(*)::text FROM d13_items WHERE order_id = $1", `"0"`, id)
			}
		}
	case 6:
		if id, ok := w.anyOrder(); ok {
			w.exec(ctx, "UPDATE d13_items SET qty = qty % 9 + 1 WHERE order_id = $1", id)
		}
	case 7:
		p := (w.rng.Intn(50) * 4) + w.k
		if p == 0 {
			p = 4
		}
		price := fmt.Sprintf("%d.%02d", w.rng.Intn(500), w.rng.Intn(100))
		if w.exec(ctx, "UPDATE d13_products SET price = $1::numeric, active = $2 WHERE id = $3", price, w.rng.Intn(5) > 0, p) {
			w.rywCheck(ctx, "update product", "SELECT price::text FROM d13_products WHERE id = $1", fmt.Sprintf("%q", price), p)
		}
	case 8: // new customer, sometimes delete one (cascades to orders and items)
		if w.rng.Intn(2) == 0 && len(w.custs) > 60 {
			i := w.rng.Intn(len(w.custs))
			id := w.custs[i]
			if w.exec(ctx, "DELETE FROM d13_customers WHERE id = $1", id) {
				w.custs = append(w.custs[:i], w.custs[i+1:]...)
				for o, c := range w.orders {
					if c == id {
						delete(w.orders, o)
					}
				}
				w.rywCheck(ctx, "delete customer", "SELECT count(*)::text FROM d13_orders WHERE customer_id = $1", `"0"`, id)
			}
		} else {
			w.seq++
			id := 10000 + w.k + 4*w.seq
			if w.exec(ctx, "INSERT INTO d13_customers VALUES ($1::int, 'cust-' || $1::int::text, $2, $3, NULL, DATE '2024-06-01')", id, d13Regions[w.rng.Intn(len(d13Regions))], w.rng.Intn(5)) {
				w.custs = append(w.custs, id)
			}
		}
	case 9: // multi-table transaction
		tx, err := w.c.Begin(ctx)
		if err != nil {
			return
		}
		id := w.custs[w.rng.Intn(len(w.custs))]
		_, e1 := tx.Exec(ctx, "UPDATE d13_customers SET tier = (tier + 1) % 5 WHERE id = $1", id)
		var e2 error
		if oid, ok := w.anyOrder(); ok {
			_, e2 = tx.Exec(ctx, "UPDATE d13_orders SET note = $1 WHERE id = $2", fmt.Sprintf("tx%d", w.ops), oid)
		}
		if e1 != nil || e2 != nil || tx.Commit(ctx) != nil {
			_ = tx.Rollback(context.Background())
		}
	}
}

// ---------------- the test ----------------

func TestDifferential(t *testing.T) {
	dur := 2 * time.Minute
	if v := os.Getenv("VALKEY_PG_E2E_DIFF_DURATION"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			dur = d
		}
	}
	for _, tc := range []struct {
		name   string
		window time.Duration
	}{{"strict", 0}, {"window_1s", time.Second}} {
		t.Run(tc.name, func(t *testing.T) { runDifferential(t, tc.window, dur) })
	}
}

type mismatch struct {
	cycle      int
	mode       string
	q          dq
	got, want  result
	persistent bool
}

func runDifferential(t *testing.T, window, dur time.Duration) {
	setupSQL(t, d13Cleanup, d13Setup...)
	e := startProxy(t, opts{maxStale: window})
	e.waitCacheable(t, "d13_customers", "d13_products", "d13_orders", "d13_items")
	seed := time.Now().UnixNano()
	t.Logf("seed %d", seed)
	rng := rand.New(rand.NewSource(seed))
	queries := genQueries(rng, 360)

	const nReaders = 16
	type reader struct {
		mode pgx.QueryExecMode
		pc   *pgx.Conn
		dc   *pgx.Conn
	}
	readers := make([]reader, nReaders)
	for i := range readers {
		m := allModes[i%len(allModes)]
		readers[i] = reader{mode: m, pc: e.connect(t, m), dc: direct(t, m)}
	}
	// Sanity: every query runs directly without error.
	for _, qq := range queries {
		if r := q(t, readers[0].dc, qq.sql, qq.args...); r.Err != "" {
			t.Fatalf("generated query fails directly: %v: %s", qq, r.Err)
		}
	}
	writers := []*d13Writer{
		newWriter(0, direct(t, pgx.QueryExecModeCacheStatement), false, seed+1),
		newWriter(1, direct(t, pgx.QueryExecModeSimpleProtocol), false, seed+2),
		newWriter(2, e.connect(t, pgx.QueryExecModeCacheStatement), true, seed+3),
		newWriter(3, e.connect(t, pgx.QueryExecModeSimpleProtocol), true, seed+4),
	}
	settle := 500*time.Millisecond + window

	var (
		mu          sync.Mutex
		mismatches  []mismatch
		readErrs    []string
		checked     int
		checkHits   int64
		checkRuns   int64
		readsDuring atomic.Int64
	)
	start := time.Now()
	cycle := 0
	for time.Since(start) < dur {
		cycle++
		// Phase 1: concurrent reads and writes.
		// Statements are never interrupted mid-flight (pgx closes the connection
		// on a context deadline); each loop stops at the phase end instead.
		phaseEnd := time.Now().Add(6 * time.Second)
		var wg sync.WaitGroup
		for _, w := range writers {
			wg.Add(1)
			go func(w *d13Writer) {
				defer wg.Done()
				for time.Now().Before(phaseEnd) {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					w.step(ctx)
					cancel()
					time.Sleep(time.Duration(w.rng.Intn(12)) * time.Millisecond)
				}
			}(w)
		}
		for i := range readers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				r := readers[i]
				lr := rand.New(rand.NewSource(seed + int64(100*cycle+i)))
				for time.Now().Before(phaseEnd) {
					qq := queries[lr.Intn(len(queries))]
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					res := runQuery(ctx, r.pc, qq.sql, qq.args...)
					cancel()
					readsDuring.Add(1)
					if res.Err != "" {
						mu.Lock()
						readErrs = append(readErrs, fmt.Sprintf("%s %v: %s", modeName(r.mode), qq, res.Err))
						mu.Unlock()
					}
				}
			}(i)
		}
		wg.Wait()
		// A session left mid-transaction by the deadline would hold locks.
		for _, w := range writers {
			if w.c.PgConn().TxStatus() != 'I' {
				_, _ = w.c.Exec(context.Background(), "ROLLBACK")
			}
			if w.c.IsClosed() {
				t.Fatalf("writer %d connection closed: %v", w.k, w.errs)
			}
		}
		for i := range readers {
			if readers[i].pc.IsClosed() {
				readers[i].pc = e.connect(t, readers[i].mode)
			}
		}
		if cycle%3 == 2 { // exercise TRUNCATE in the change stream
			a := admin(t)
			mustExec(t, a, `BEGIN; CREATE TEMP TABLE d13_keep ON COMMIT DROP AS SELECT * FROM d13_items;
				TRUNCATE d13_items; INSERT INTO d13_items SELECT * FROM d13_keep WHERE qty <> 3; COMMIT`)
		}

		// Phase 2: writes stopped; wait for the proxy to catch up, then compare everything.
		time.Sleep(settle)
		h0, m0 := e.hits(), e.misses()
		var cwg sync.WaitGroup
		for i := range readers {
			cwg.Add(1)
			go func(i int) {
				defer cwg.Done()
				r := readers[i]
				for j := i; j < len(queries); j += nReaders {
					qq := queries[j]
					want := runQuery(context.Background(), r.dc, qq.sql, qq.args...).sorted()
					for pass := 0; pass < 2; pass++ {
						got := runQuery(context.Background(), r.pc, qq.sql, qq.args...).sorted()
						mu.Lock()
						checked++
						mu.Unlock()
						if got.equal(want) {
							continue
						}
						mm := mismatch{cycle: cycle, mode: modeName(r.mode), q: qq, got: got, want: want}
						time.Sleep(2 * time.Second)
						again := runQuery(context.Background(), r.pc, qq.sql, qq.args...).sorted()
						mm.persistent = !again.equal(want)
						mu.Lock()
						mismatches = append(mismatches, mm)
						mu.Unlock()
						break
					}
				}
			}(i)
		}
		cwg.Wait()
		checkHits += e.hits() - h0
		checkRuns += (e.hits() - h0) + (e.misses() - m0)
		t.Logf("cycle %d at %s: %d checks so far, %d mismatches, check-phase hits %d/%d",
			cycle, time.Since(start).Round(time.Second), checked, len(mismatches), e.hits()-h0, (e.hits()-h0)+(e.misses()-m0))
	}

	ops, ryw := 0, 0
	for _, w := range writers {
		ops += w.ops
		ryw += len(w.rywFails)
		for i, f := range w.rywFails {
			if i < 5 {
				t.Errorf("read-your-writes (writer %d): %s", w.k, f)
			}
		}
		if len(w.errs) > 0 {
			t.Logf("writer %d had %d errors, first: %s", w.k, len(w.errs), w.errs[0])
		}
	}
	t.Logf("%d cycles, %d write ops, %d reads during writes, %d checks, check-phase hit ratio %d/%d, counters %v",
		cycle, ops, readsDuring.Load(), checked, checkHits, checkRuns, e.Srv.C.Snapshot())
	for i, m := range mismatches {
		if i >= 10 {
			break
		}
		t.Errorf("cycle %d %s persistent=%v\n  query: %v\n  proxy:  %v\n  direct: %v", m.cycle, m.mode, m.persistent, m.q, m.got, m.want)
	}
	if len(mismatches) > 0 {
		t.Errorf("%d mismatches after settle", len(mismatches))
	}
	if ryw > 0 {
		t.Errorf("%d read-your-writes failures", ryw)
	}
	for i, re := range readErrs {
		if i >= 5 {
			break
		}
		t.Errorf("read error during writes: %s", re)
	}
	if checkHits == 0 {
		t.Errorf("check phase never hit the cache; the comparison did not exercise cached results")
	}
}
