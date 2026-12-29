// Package bench drives the A/B comparison: the same read mix against an
// RDS read replica (A) and a Valkey replica (B), while an identical write
// stream hits the primary. It also measures staleness and verifies results.
package bench

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

type Query struct {
	Name   string
	SQL    string
	Weight int
	Args   func(r *Rand) []any
}

// Rand bundles a PRNG with the zipf generators a workload needs.
type Rand struct {
	*rand.Rand
	zipf map[uint64]*rand.Zipf
}

func NewRand(seed uint64) *Rand {
	return &Rand{Rand: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), zipf: map[uint64]*rand.Zipf{}}
}

// Zipf returns 1..n with skew s=1.1 (a hot set, like real traffic).
func (r *Rand) Zipf(n uint64) int64 {
	z, ok := r.zipf[n]
	if !ok {
		z = rand.NewZipf(r.Rand, 1.1, 1, n-1)
		r.zipf[n] = z
	}
	return int64(z.Uint64()) + 1
}

type Workload struct {
	Name    string
	Queries []Query // must not change after the first Pick
	// Write performs one write on the primary connection.
	Write func(ctx context.Context, c *pgx.Conn, r *Rand) error

	once  sync.Once
	total int
}

// TotalWeight is the sum of the positive query weights. Every reader
// goroutine calls Pick, so it is computed exactly once.
func (w *Workload) TotalWeight() int {
	w.once.Do(func() {
		for _, q := range w.Queries {
			if q.Weight > 0 {
				w.total += q.Weight
			}
		}
	})
	return w.total
}

// Pick returns a query with probability Weight / TotalWeight. Queries with
// a weight of 0 or less are never picked, unless no weight is positive, in
// which case every query is equally likely.
func (w *Workload) Pick(r *Rand) *Query {
	total := w.TotalWeight()
	if total <= 0 {
		return &w.Queries[r.IntN(len(w.Queries))]
	}
	x := r.IntN(total)
	for i := range w.Queries {
		if w.Queries[i].Weight <= 0 {
			continue
		}
		x -= w.Queries[i].Weight
		if x < 0 {
			return &w.Queries[i]
		}
	}
	return &w.Queries[len(w.Queries)-1] // unreachable while Queries is unchanged
}

// ---------------- e-commerce ("shop") ----------------

type ShopScale struct {
	Customers, Products, Orders int64
}

func ShopSize(scale float64) ShopScale {
	return ShopScale{Customers: int64(1_000_000 * scale), Products: 20_000, Orders: int64(5_000_000 * scale)}
}

var sinceDates = []string{"2025-01-01", "2025-04-01", "2025-07-01", "2025-10-01", "2026-01-01", "2026-04-01", "2026-07-01"}

var nextOrderID atomic.Int64

// ShopWorkload is a storefront/dashboard read mix, weights per 1000 reads:
// 98% point lookups and small joins, 2% reports (0.3-0.8 s each on the replica).
// SeedOrderIDs makes new order ids continue after the largest existing one.
func SeedOrderIDs(maxID int64) { nextOrderID.Store(maxID + 1000) }

func ShopWorkload(sz ShopScale) *Workload {
	nextOrderID.Store(sz.Orders + 1_000_000 + time.Now().Unix()%1_000_000*10)
	statuses := []string{"paid", "shipped", "delivered", "returned"}
	return &Workload{
		Name: "shop",
		Queries: []Query{
			{"customer_by_id", `SELECT id, email, name, country, tier, created_at FROM customers WHERE id = $1`, 260,
				func(r *Rand) []any { return []any{r.Zipf(uint64(sz.Customers))} }},
			{"customer_orders", `SELECT id, status, total, created_at FROM orders WHERE customer_id = $1 ORDER BY created_at DESC LIMIT 20`, 200,
				func(r *Rand) []any { return []any{r.Zipf(uint64(sz.Customers))} }},
			{"order_detail", `SELECT oi.line_no, p.name, oi.qty, oi.price FROM order_items oi JOIN products p ON p.id = oi.product_id WHERE oi.order_id = $1 ORDER BY oi.line_no`, 200,
				func(r *Rand) []any { return []any{r.Zipf(uint64(sz.Orders))} }},
			{"product_by_id", `SELECT id, category, name, price FROM products WHERE id = $1`, 320,
				func(r *Rand) []any { return []any{r.Zipf(uint64(sz.Products))} }},
			{"category_top10", `SELECT p.id, p.name, sum(oi.qty) AS units FROM order_items oi JOIN products p ON p.id = oi.product_id WHERE p.category = $1 GROUP BY p.id, p.name ORDER BY units DESC, p.id LIMIT 10`, 5,
				func(r *Rand) []any { return []any{fmt.Sprintf("cat%d", r.IntN(20))} }},
			{"revenue_by_country", `SELECT c.country, count(*) AS orders, sum(o.total) AS revenue FROM orders o JOIN customers c ON c.id = o.customer_id WHERE o.created_at >= $1::timestamptz GROUP BY c.country ORDER BY revenue DESC`, 5,
				func(r *Rand) []any { return []any{sinceDates[r.IntN(len(sinceDates))]} }},
			{"tier_counts", `SELECT tier, count(*) FROM customers GROUP BY tier ORDER BY tier`, 10,
				func(r *Rand) []any { return nil }},
		},
		Write: func(ctx context.Context, c *pgx.Conn, r *Rand) error {
			switch x := r.IntN(100); {
			case x < 70: // new order with 3 lines, one transaction
				id := nextOrderID.Add(1)
				cust := r.Zipf(uint64(sz.Customers))
				tx, err := c.Begin(ctx)
				if err != nil {
					return err
				}
				defer tx.Rollback(ctx)
				if _, err := tx.Exec(ctx, `INSERT INTO orders (id, customer_id, status, total, created_at) VALUES ($1, $2, 'new', $3, now())`, id, cust, 10+r.IntN(990)); err != nil {
					return err
				}
				for l := 1; l <= 3; l++ {
					if _, err := tx.Exec(ctx, `INSERT INTO order_items (order_id, line_no, product_id, qty, price) VALUES ($1, $2, $3, $4, $5)`,
						id, l, r.Zipf(uint64(sz.Products)), 1+r.IntN(4), 5+r.IntN(500)); err != nil {
						return err
					}
				}
				return tx.Commit(ctx)
			case x < 95:
				_, err := c.Exec(ctx, `UPDATE orders SET status = $2 WHERE id = $1`, r.Zipf(uint64(sz.Orders)), statuses[r.IntN(len(statuses))])
				return err
			default:
				_, err := c.Exec(ctx, `UPDATE customers SET name = $2 WHERE id = $1`, r.Zipf(uint64(sz.Customers)), fmt.Sprintf("Customer %d", r.IntN(1_000_000)))
				return err
			}
		},
	}
}

// ---------------- pgbench schema ----------------

func PgbenchWorkload(kind string, scale int) (*Workload, error) {
	accounts := uint64(scale) * 100_000
	w := &Workload{Name: "pgbench-" + kind,
		Write: func(ctx context.Context, c *pgx.Conn, r *Rand) error {
			// TPC-B style balance update spread over the hot set.
			_, err := c.Exec(ctx, `UPDATE pgbench_accounts SET abalance = abalance + $1 WHERE aid = $2`, r.IntN(10000)-5000, r.Zipf(accounts))
			return err
		}}
	switch kind {
	case "select": // pgbench -S: uniform PK lookups
		w.Queries = []Query{{"select_only_uniform", `SELECT abalance FROM pgbench_accounts WHERE aid = $1`, 1,
			func(r *Rand) []any { return []any{1 + r.Int64N(int64(accounts))} }}}
	case "zipf": // pgbench -S with random_zipfian
		w.Queries = []Query{{"select_only_zipf", `SELECT abalance FROM pgbench_accounts WHERE aid = $1`, 1,
			func(r *Rand) []any { return []any{r.Zipf(accounts)} }}}
	case "agg": // per-branch aggregate (100K rows per branch)
		w.Queries = []Query{{"branch_aggregate", `SELECT bid, sum(abalance), count(*) FROM pgbench_accounts WHERE bid = $1 GROUP BY bid`, 1,
			func(r *Rand) []any { return []any{1 + r.IntN(scale)} }}}
	default:
		return nil, fmt.Errorf("unknown pgbench workload %q (select|zipf|agg)", kind)
	}
	return w, nil
}

// ---------------- loaders ----------------

func LoadShop(ctx context.Context, connect func(context.Context) (*pgx.Conn, error), scale float64, logf func(string, ...any)) error {
	sz := ShopSize(scale)
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	ddl := `
DROP TABLE IF EXISTS order_items, orders, products, customers, valkey_pg_probe;
CREATE TABLE customers (id bigint PRIMARY KEY, email text NOT NULL, name text NOT NULL, country text NOT NULL, tier text NOT NULL, created_at timestamptz NOT NULL);
CREATE TABLE products (id int PRIMARY KEY, category text NOT NULL, name text NOT NULL, price numeric(10,2) NOT NULL);
CREATE TABLE orders (id bigint PRIMARY KEY, customer_id bigint NOT NULL, status text NOT NULL, total numeric(12,2) NOT NULL, created_at timestamptz NOT NULL);
CREATE TABLE order_items (order_id bigint NOT NULL, line_no int NOT NULL, product_id int NOT NULL, qty int NOT NULL, price numeric(10,2) NOT NULL, PRIMARY KEY (order_id, line_no));
CREATE TABLE valkey_pg_probe (id int PRIMARY KEY, v bigint NOT NULL, ts timestamptz NOT NULL);
INSERT INTO valkey_pg_probe VALUES (1, 0, now());`
	if _, err := c.Exec(ctx, ddl); err != nil {
		return err
	}
	logf("tables created; generating %d customers, %d products, %d orders, %d order items", sz.Customers, sz.Products, sz.Orders, sz.Orders*3)
	countries := `(ARRAY['US','DE','GB','FR','JP','IN','BR','CA','AU','MX','ES','IT','NL','SE','KR','SG','ZA','AR','PL','IE'])`
	jobs := []string{
		fmt.Sprintf(`INSERT INTO products SELECT g, 'cat' || (g %% 20), 'Product ' || g, 5 + (g * 37 %% 500) FROM generate_series(1, %d) g`, sz.Products),
	}
	chunk := int64(500_000)
	for a := int64(1); a <= sz.Customers; a += chunk {
		b := min(a+chunk-1, sz.Customers)
		jobs = append(jobs, fmt.Sprintf(`INSERT INTO customers SELECT g, 'user' || g || '@example.com', 'Customer ' || g, %s[1 + g %% 20],
		  CASE WHEN g %% 100 < 70 THEN 'free' WHEN g %% 100 < 95 THEN 'pro' ELSE 'enterprise' END,
		  timestamptz '2024-01-01' + (g %% 730) * interval '1 day' FROM generate_series(%d, %d) g`, countries, a, b))
	}
	for a := int64(1); a <= sz.Orders; a += chunk {
		b := min(a+chunk-1, sz.Orders)
		jobs = append(jobs, fmt.Sprintf(`INSERT INTO orders SELECT g, 1 + (g * 7919 %% %d), (ARRAY['new','paid','shipped','delivered','returned'])[1 + g %% 5],
		  10 + (g * 13 %% 990), timestamptz '2025-01-01' + (g %% 700) * interval '1 day' + (g %% 86400) * interval '1 second' FROM generate_series(%d::bigint, %d::bigint) g`, sz.Customers, a, b))
		jobs = append(jobs, fmt.Sprintf(`INSERT INTO order_items SELECT g, l, 1 + ((g * 31 + l * 17) %% %d), 1 + (g + l) %% 4, 5 + ((g + l) * 37 %% 500)
		  FROM generate_series(%d::bigint, %d::bigint) g, generate_series(1, 3) l`, sz.Products, a, b))
	}
	if err := parallel(ctx, connect, 8, jobs, logf); err != nil {
		return err
	}
	logf("indexing + analyze")
	idx := []string{
		`CREATE INDEX ON orders (customer_id, created_at DESC)`,
		`CREATE INDEX ON orders (created_at)`,
		`CREATE INDEX ON order_items (product_id)`,
		`CREATE INDEX ON products (category)`,
		`CREATE INDEX ON customers (country)`,
	}
	if err := parallel(ctx, connect, 5, idx, logf); err != nil {
		return err
	}
	_, err = c.Exec(ctx, `ANALYZE customers, products, orders, order_items, valkey_pg_probe`)
	return err
}

func parallel(ctx context.Context, connect func(context.Context) (*pgx.Conn, error), n int, jobs []string, logf func(string, ...any)) error {
	ch := make(chan string)
	errc := make(chan error, n)
	var done atomic.Int64
	for i := 0; i < n; i++ {
		go func() {
			c, err := connect(ctx)
			if err != nil {
				errc <- err
				return
			}
			defer c.Close(ctx)
			_, _ = c.Exec(ctx, `SET maintenance_work_mem = '1GB'`)
			for q := range ch {
				if _, err := c.Exec(ctx, q); err != nil {
					errc <- fmt.Errorf("%w: %.80s", err, q)
					return
				}
				if d := done.Add(1); d%5 == 0 || int(d) == len(jobs) {
					logf("  %d/%d", d, len(jobs))
				}
			}
			errc <- nil
		}()
	}
	go func() {
		for _, j := range jobs {
			ch <- j
		}
		close(ch)
	}()
	for i := 0; i < n; i++ {
		if err := <-errc; err != nil {
			return err
		}
	}
	return nil
}

// LoadPgbench creates the standard pgbench tables (same layout as
// `pgbench -i`, server-side generation) at the given scale.
func LoadPgbench(ctx context.Context, connect func(context.Context) (*pgx.Conn, error), scale int, logf func(string, ...any)) error {
	c, err := connect(ctx)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	ddl := `
DROP TABLE IF EXISTS pgbench_accounts, pgbench_branches, pgbench_tellers, pgbench_history;
CREATE TABLE pgbench_branches (bid int NOT NULL, bbalance int, filler char(88)) WITH (fillfactor = 100);
CREATE TABLE pgbench_tellers (tid int NOT NULL, bid int, tbalance int, filler char(84)) WITH (fillfactor = 100);
CREATE TABLE pgbench_accounts (aid int NOT NULL, bid int, abalance int, filler char(84)) WITH (fillfactor = 100);
CREATE TABLE pgbench_history (tid int, bid int, aid int, delta int, mtime timestamp, filler char(22));`
	if _, err := c.Exec(ctx, ddl); err != nil {
		return err
	}
	logf("pgbench scale %d: %d accounts", scale, scale*100000)
	jobs := []string{
		fmt.Sprintf(`INSERT INTO pgbench_branches (bid, bbalance) SELECT g, 0 FROM generate_series(1, %d) g`, scale),
		fmt.Sprintf(`INSERT INTO pgbench_tellers (tid, bid, tbalance) SELECT g, (g - 1) / 10 + 1, 0 FROM generate_series(1, %d) g`, scale*10),
	}
	per := 1_000_000
	total := scale * 100000
	for a := 1; a <= total; a += per {
		b := min(a+per-1, total)
		jobs = append(jobs, fmt.Sprintf(`INSERT INTO pgbench_accounts (aid, bid, abalance, filler) SELECT g, (g - 1) / 100000 + 1, 0, '' FROM generate_series(%d, %d) g`, a, b))
	}
	if err := parallel(ctx, connect, 8, jobs, logf); err != nil {
		return err
	}
	logf("primary keys + analyze")
	pk := []string{
		`ALTER TABLE pgbench_branches ADD PRIMARY KEY (bid)`,
		`ALTER TABLE pgbench_tellers ADD PRIMARY KEY (tid)`,
		`ALTER TABLE pgbench_accounts ADD PRIMARY KEY (aid)`,
		`CREATE INDEX ON pgbench_accounts (bid)`,
	}
	if err := parallel(ctx, connect, 4, pk, logf); err != nil {
		return err
	}
	_, err = c.Exec(ctx, `VACUUM ANALYZE pgbench_branches, pgbench_tellers, pgbench_accounts, pgbench_history`)
	return err
}

// DashboardWorkload models high fan-in traffic: many users opening the same
// few dashboards (9 distinct report results) plus hot entity lookups.
// Weights per 1000 reads: 10% reports, 90% lookups.
func DashboardWorkload(sz ShopScale) *Workload {
	base := ShopWorkload(sz)
	pick := func(name string) Query {
		for _, q := range base.Queries {
			if q.Name == name {
				return q
			}
		}
		panic(name)
	}
	popularSince := []string{"2026-01-01", "2026-04-01", "2026-07-01"} // YTD, last two quarters
	cat, rev, tier := pick("category_top10"), pick("revenue_by_country"), pick("tier_counts")
	cust, prod, detail, orders := pick("customer_by_id"), pick("product_by_id"), pick("order_detail"), pick("customer_orders")
	cat.Weight, rev.Weight, tier.Weight = 40, 40, 20
	cat.Args = func(r *Rand) []any { return []any{fmt.Sprintf("cat%d", r.IntN(5))} } // the 5 featured categories
	rev.Args = func(r *Rand) []any { return []any{popularSince[r.IntN(len(popularSince))]} }
	cust.Weight, prod.Weight, detail.Weight, orders.Weight = 250, 300, 200, 150
	return &Workload{Name: "dashboard", Queries: []Query{cat, rev, tier, cust, prod, detail, orders}, Write: base.Write}
}
