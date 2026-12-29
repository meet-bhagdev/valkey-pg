package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/jackc/pgx/v5"
)

// The public live feed (site/FEED.md). It carries numbers and fixed labels
// only: no hostnames, IDs or error text, because the demo site is public.

type feedSideSeries struct {
	ReplicaLag    []*float64 `json:"replica_lag_ms,omitempty"` // rds only
	ReadsPS       []float64  `json:"reads_ps"`
	P50           []float64  `json:"p50_ms"`
	P99           []float64  `json:"p99_ms"`
	Stalled       []int      `json:"stalled"`
	Errors        []int64    `json:"errors"`
	StaleP99      []float64  `json:"stale_p99_ms"`
	StaleTimeouts []int64    `json:"stale_timeouts"`
}

type feedSeries struct {
	T         []int64        `json:"t"`
	WritesPS  []float64      `json:"writes_ps"`
	HitRate   []*float64     `json:"hit_rate_pct"`
	PrimaryPS []*float64     `json:"primary_reads_ps"`
	RDS       feedSideSeries `json:"rds"`
	Valkey    feedSideSeries `json:"valkey"`
}

type feedSide struct {
	Key   string `json:"key"`
	Label string `json:"label"`
}

type feed struct {
	V           int        `json:"v"`
	GeneratedAt int64      `json:"generated_at"`
	IntervalMS  int        `json:"interval_ms"`
	Offered     float64    `json:"offered_reads_ps"`
	Replicas    int        `json:"rds_replicas"`
	MaxStale    int64      `json:"max_staleness_ms"`
	Workload    string     `json:"workload"`
	Sides       []feedSide `json:"sides"`
	Series      feedSeries `json:"series"`
}

const feedPoints = 300 // 5 minutes at 1 s

// round keeps feeds small: 1 decimal place, or 3 significant digits under 1.
func round(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	if math.Abs(v) < 1 && v != 0 {
		p := math.Pow(10, 2-math.Floor(math.Log10(math.Abs(v))))
		return math.Round(v*p) / p
	}
	return math.Round(v*10) / 10
}

func roundPtr(v *float64) *float64 {
	if v == nil {
		return nil
	}
	r := round(*v)
	return &r
}

func buildFeed(points []livePoint, offered float64, maxStale time.Duration, workload string, replicas int) feed {
	f := feed{V: 1, IntervalMS: 1000, Offered: offered, Replicas: replicas, MaxStale: maxStale.Milliseconds(), Workload: workload,
		Sides: []feedSide{{"rds", "RDS read replica"}, {"valkey", "Valkey replica"}}}
	if len(points) > feedPoints {
		points = points[len(points)-feedPoints:]
	}
	add := func(dst *feedSideSeries, s liveSide) {
		dst.ReadsPS = append(dst.ReadsPS, round(s.QPS))
		dst.P50 = append(dst.P50, round(s.P50))
		dst.P99 = append(dst.P99, round(s.P99))
		st := 0
		if s.Stalled {
			st = 1
		}
		dst.Stalled = append(dst.Stalled, st)
		dst.Errors = append(dst.Errors, s.Errors)
		dst.StaleP99 = append(dst.StaleP99, round(s.StaleP99))
		dst.StaleTimeouts = append(dst.StaleTimeouts, s.StaleTO)
	}
	for _, p := range points {
		var rds, vk *liveSide
		for i := range p.Sides {
			if strings.HasPrefix(p.Sides[i].Name, "B") {
				vk = &p.Sides[i]
			} else {
				rds = &p.Sides[i]
			}
		}
		if rds == nil || vk == nil {
			continue // the feed always has both sides
		}
		f.Series.T = append(f.Series.T, p.T)
		f.Series.WritesPS = append(f.Series.WritesPS, round(p.WritesPS))
		f.Series.HitRate = append(f.Series.HitRate, roundPtr(p.HitRate))
		f.Series.PrimaryPS = append(f.Series.PrimaryPS, roundPtr(p.PrimaryPS))
		add(&f.Series.RDS, *rds)
		f.Series.RDS.ReplicaLag = append(f.Series.RDS.ReplicaLag, roundPtr(p.ReplicaLagMS))
		add(&f.Series.Valkey, *vk)
		f.GeneratedAt = p.T
	}
	return f
}

// publisher writes the feed to one S3 object every interval.
type publisher struct {
	client  *s3.Client
	bucket  string
	key     string
	owner   string
	offered float64
	stale   time.Duration
}

func newPublisher(ctx context.Context, region, dest string, offered float64, stale time.Duration) (*publisher, error) {
	rest, ok := strings.CutPrefix(dest, "s3://")
	bucket, key, ok2 := strings.Cut(rest, "/")
	if !ok || !ok2 || bucket == "" || key == "" {
		return nil, fmt.Errorf("--publish-s3 wants s3://bucket/key, got %q", dest)
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, err
	}
	id, err := sts.NewFromConfig(cfg).GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
	if err != nil {
		return nil, err
	}
	return &publisher{client: s3.NewFromConfig(cfg), bucket: bucket, key: key, owner: aws.ToString(id.Account), offered: offered, stale: stale}, nil
}

func (p *publisher) run(l *liveState, every time.Duration) {
	t := time.NewTicker(every)
	var lastErr string
	for range t.C {
		l.mu.Lock()
		pts := append([]livePoint(nil), l.points[max(0, len(l.points)-feedPoints):]...)
		l.mu.Unlock()
		f := buildFeed(pts, p.offered, p.stale, l.workload, l.replicas)
		if len(f.Series.T) == 0 {
			continue
		}
		b, _ := json.Marshal(f)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		// ExpectedBucketOwner: never write the feed into a bucket another account owns.
		_, err := p.client.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(p.bucket), Key: aws.String(p.key), Body: bytes.NewReader(b),
			ContentType: aws.String("application/json"), CacheControl: aws.String("no-store"), ExpectedBucketOwner: aws.String(p.owner)})
		cancel()
		if err != nil && err.Error() != lastErr {
			fmt.Printf("%s  publish: %v\n", time.Now().Format("15:04:05"), err)
		}
		if err != nil {
			lastErr = err.Error()
		} else {
			lastErr = ""
		}
	}
}

// trimNewOrders keeps a long-running demo from growing the shop tables: it
// deletes orders the writers inserted (ids above the loaded baseline) once
// they are older than keep, with their items, in batches.
func trimNewOrders(conn func(context.Context) (*pgx.Conn, error), baseline int64, keep time.Duration) {
	const batch = 20000
	t := time.NewTicker(time.Minute)
	for range t.C {
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Second)
		c, err := conn(ctx)
		if err != nil {
			cancel()
			continue
		}
		total := int64(0)
		for i := 0; i < 10; i++ {
			tag, err := c.Exec(ctx, `WITH old AS (
				DELETE FROM orders WHERE id IN (SELECT id FROM orders WHERE id > $1 AND created_at < now() - $2::interval ORDER BY id LIMIT $3)
				RETURNING id)
			DELETE FROM order_items WHERE order_id IN (SELECT id FROM old)`, baseline, fmt.Sprintf("%d seconds", int(keep.Seconds())), batch)
			if err != nil {
				fmt.Printf("%s  trim: %v\n", time.Now().Format("15:04:05"), err)
				break
			}
			total += tag.RowsAffected()
			if tag.RowsAffected() < batch*3 {
				break
			}
		}
		_ = c.Close(ctx)
		cancel()
		if total > 0 {
			fmt.Printf("%s  trim: deleted %d order items of demo orders older than %s\n", time.Now().Format("15:04:05"), total, keep)
		}
	}
}
