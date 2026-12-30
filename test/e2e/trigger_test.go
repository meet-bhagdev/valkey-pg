package e2e

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/meet-bhagdev/valkey-pg/internal/cdc"
)

// Every valkey-pg replica of a database installs the same shared DDL trigger
// when its change stream connects, and after a writer failover they all
// reconnect at once. Concurrent CREATE OR REPLACE FUNCTION used to fail with
// "tuple concurrently updated" on Aurora, so a replica reported
// ddl_trigger_missing although the trigger was in place.
func TestRegression_ConcurrentTriggerInstall(t *testing.T) {
	needDDLTrigger(t, startProxy(t, opts{}).St)
	const runners, rounds = 8, 3
	for round := 0; round < rounds; round++ {
		var wg sync.WaitGroup
		gate := make(chan struct{})
		states := make([]*cdc.State, runners)
		sinks := make([]*logSink, runners)
		for i := range states {
			pub := fmt.Sprintf("valkey_pg_e2e_%s_%d", runID, pubSeq.Add(1))
			t.Cleanup(func() { _ = cdc.Teardown(context.Background(), pgCfg(), pub) })
			states[i], sinks[i] = cdc.NewState(), &logSink{}
			r := &cdc.Runner{Cfg: pgCfg(), Pub: pub, St: states[i], Log: slog.New(sinks[i])}
			ctx, cancel := context.WithCancel(context.Background())
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-gate
				done := make(chan struct{})
				go func() { defer close(done); r.Run(ctx) }()
				deadline := time.Now().Add(30 * time.Second)
				for !r.St.Ready() && time.Now().Before(deadline) {
					time.Sleep(10 * time.Millisecond)
				}
				cancel()
				<-done
			}()
		}
		close(gate)
		wg.Wait()
		for i, st := range states {
			if n := st.C.Get("ddl_trigger_missing"); n != 0 {
				t.Errorf("round %d runner %d: ddl_trigger_missing = %d with the trigger installed by a sibling\n%s", round, i, n, sinks[i].String())
			}
		}
	}
	if n := scalar(t, admin(t), `SELECT count(*)::text FROM pg_event_trigger WHERE evtname = 'valkey_pg_ddl' AND evtenabled = 'A'`); n != "1" {
		t.Errorf("valkey_pg_ddl triggers enabled always: %s, want 1", n)
	}
}
