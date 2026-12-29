package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func TestRound(t *testing.T) {
	for _, c := range []struct{ in, want float64 }{
		{0, 0}, {1234.567, 1234.6}, {0.04567, 0.0457}, {0.5, 0.5}, {-2.26, -2.3}, {9.95, 10},
	} {
		if got := round(c.in); got != c.want {
			t.Errorf("round(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestBuildFeed(t *testing.T) {
	hr := 69.123
	var pts []livePoint
	for i := 0; i < 400; i++ {
		pts = append(pts, livePoint{T: int64(1000 * i), WritesPS: 50, HitRate: &hr, Sides: []liveSide{
			{Name: "A: RDS read replica", QPS: 98.04, P99: 9100.33, Errors: 1, StaleP99: 10000, StaleTO: 2, Stalled: true},
			{Name: "B: Valkey replica", QPS: 300, P99: 412.2, StaleP99: 2004.4},
		}})
	}
	lag := 12.34
	pts[len(pts)-1].ReplicaLagMS = &lag
	pts = append(pts, livePoint{T: 999_999, Sides: []liveSide{{Name: "A: RDS read replica"}}}) // one side only: skipped
	f := buildFeed(pts, 300, 2*time.Second, "dashboard", 3)
	s := f.Series
	if len(s.T) != feedPoints-1 || len(s.RDS.ReadsPS) != len(s.T) || len(s.Valkey.P99) != len(s.T) || len(s.HitRate) != len(s.T) || len(s.PrimaryPS) != len(s.T) {
		t.Fatalf("series lengths: t=%d rds=%d valkey=%d", len(s.T), len(s.RDS.ReadsPS), len(s.Valkey.P99))
	}
	if f.GeneratedAt != s.T[len(s.T)-1] || f.GeneratedAt != 399_000 {
		t.Errorf("generated_at %d, last t %d", f.GeneratedAt, s.T[len(s.T)-1])
	}
	if s.RDS.ReadsPS[0] != 98 || s.RDS.Stalled[0] != 1 || s.RDS.StaleTimeouts[0] != 2 || s.Valkey.P99[0] != 412.2 || *s.HitRate[0] != 69.1 {
		t.Errorf("values: %+v", s.RDS)
	}
	if len(s.RDS.ReplicaLag) != len(s.T) || s.RDS.ReplicaLag[0] != nil || *s.RDS.ReplicaLag[len(s.T)-1] != 12.3 || s.Valkey.ReplicaLag != nil {
		t.Errorf("replica lag: %v", s.RDS.ReplicaLag)
	}
	if f.MaxStale != 2000 || f.Offered != 300 || f.Replicas != 3 || len(f.Sides) != 2 || f.Sides[1].Key != "valkey" {
		t.Errorf("header: %+v", f)
	}
	b, _ := json.Marshal(f)
	// The feed is public: it must never carry hostnames or error text.
	for _, bad := range []string{"A: ", "B: ", "canceling", "SQLSTATE", ".internal", "amazonaws"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("feed contains %q", bad)
		}
	}
	if len(b) > 40_000 {
		t.Errorf("feed is %d bytes", len(b))
	}
}

func TestSecretArnAcceptsRDSManagedSecrets(t *testing.T) {
	for _, arn := range []string{
		"arn:aws:secretsmanager:us-east-1:123456789012:secret:rds!db-0a1b2c3d-1111-2222-3333-444455556666-AbCdEf",
		"arn:aws:secretsmanager:us-east-1:123456789012:secret:rds!cluster-0a1b2c3d-1111-2222-3333-444455556666-AbCdEf",
		"arn:aws:secretsmanager:us-east-1:123456789012:secret:DbSecret-AbCdEf123456-XyZabc",
	} {
		if !secretArnRe.MatchString(arn) {
			t.Errorf("rejected %s", arn)
		}
	}
	for _, bad := range []string{"arn:aws:secretsmanager:us-east-1:123456789012:secret:x$(id)", "arn:aws:secretsmanager:us-east-1:123456789012:secret:a b"} {
		if secretArnRe.MatchString(bad) {
			t.Errorf("accepted %s", bad)
		}
	}
}
