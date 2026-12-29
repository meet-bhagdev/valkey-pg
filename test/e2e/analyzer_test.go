package e2e

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// A CTE named like a real table must not hide that table from the analyzer
// where the name refers to the real table (inside the CTE body, or in another
// scope). Otherwise writes to it never invalidate the query.
func TestCTEShadowsTableName(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s14_orders, s14_cust`},
		`CREATE TABLE s14_cust (id int PRIMARY KEY, name text NOT NULL)`,
		`CREATE TABLE s14_orders (id int PRIMARY KEY, cust_id int NOT NULL, v int NOT NULL)`,
		`INSERT INTO s14_cust VALUES (1, 'c1'), (2, 'c2')`,
		`INSERT INTO s14_orders VALUES (1, 1, 10), (2, 2, 20)`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s14_cust", "s14_orders")
	a := admin(t)
	queries := []string{
		// The CTE body reads the real s14_orders.
		`WITH s14_orders AS (SELECT * FROM s14_orders WHERE v > 0) SELECT c.name, o.v FROM s14_cust c JOIN s14_orders o ON o.cust_id = c.id ORDER BY c.id`,
		// A CTE in one subquery, the real table in another.
		`SELECT c.name, (SELECT max(v) FROM s14_orders o WHERE o.cust_id = c.id) FROM s14_cust c
		 WHERE c.id IN (WITH s14_orders AS (SELECT 1 AS id) SELECT id FROM s14_orders) OR c.id = 2 ORDER BY c.id`,
	}
	for i, sql := range queries {
		pc := e.connect(t, pgx.QueryExecModeSimpleProtocol)
		dc := direct(t, pgx.QueryExecModeSimpleProtocol)
		e.untilHit(t, pc, sql)
		mustExec(t, a, "UPDATE s14_orders SET v = v + 100")
		time.Sleep(time.Second) // strict mode: invalidation lands in milliseconds
		want := q(t, dc, sql)
		if got := q(t, pc, sql); !got.equal(want) {
			t.Errorf("query %d still returns the pre-write result 1s after a direct write:\n  proxy:  %v\n  direct: %v", i, got, want)
		}
	}
}

// Table inheritance (not declarative partitioning): SELECT from the parent
// also reads the children, and the change stream reports child writes under
// the child's name, so the parent's key alone cannot carry them.
func TestInheritanceChildWrites(t *testing.T) {
	setupSQL(t, []string{`DROP TABLE IF EXISTS s15_parent CASCADE`},
		`CREATE TABLE s15_parent (id int PRIMARY KEY, v int NOT NULL)`,
		`CREATE TABLE s15_child (PRIMARY KEY (id)) INHERITS (s15_parent)`,
		`INSERT INTO s15_parent VALUES (1, 1)`,
		`INSERT INTO s15_child VALUES (2, 2)`)
	e := startProxy(t, opts{})
	e.waitCacheable(t, "s15_child")
	a := admin(t)
	pc := e.connect(t, pgx.QueryExecModeSimpleProtocol)
	dc := direct(t, pgx.QueryExecModeSimpleProtocol)
	sql := "SELECT count(*), sum(v) FROM s15_parent"
	if ok, why := e.St.TableCacheable("s15_parent"); ok {
		e.untilHit(t, pc, sql)
	} else {
		t.Logf("s15_parent is not cached (%s)", why)
		for i := 0; i < 3; i++ {
			q(t, pc, sql)
		}
	}
	mustExec(t, a, "INSERT INTO s15_child VALUES (3, 30)")
	time.Sleep(time.Second)
	want := q(t, dc, sql)
	if got := q(t, pc, sql); !got.equal(want) {
		t.Errorf("1s after a direct INSERT into the inheritance child: proxy %v, direct %v", got, want)
	}
}
