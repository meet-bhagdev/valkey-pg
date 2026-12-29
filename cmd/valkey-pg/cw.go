package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwt "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
)

type cpuStat struct {
	Avg     float64 `json:"avg"`
	Max     float64 `json:"max"`
	Minutes int     `json:"minutes"` // 1-minute datapoints found in the window
}

type cwFlags struct {
	primary, replica, valkeyRG, proxy, region *string
}

func addCWFlags(fs *flag.FlagSet) cwFlags {
	return cwFlags{
		primary:  fs.String("cw-primary", "", "RDS primary instance id (CPU from CloudWatch)"),
		replica:  fs.String("cw-replica", "", "RDS read replica instance id"),
		valkeyRG: fs.String("cw-valkey", "", "ElastiCache replication group id"),
		proxy:    fs.String("cw-proxy", "", "proxy EC2 instance id"),
		region:   fs.String("cw-region", os.Getenv("AWS_REGION"), "region"),
	}
}

func (f cwFlags) enabled() bool { return *f.primary != "" }

// collect returns average and max CPU of the components a side uses, from
// the 1-minute datapoints stamped in [from, to). Callers pass whole minutes
// inside the measured window (bench.WholeMinutes), so no datapoint covers
// warmup, the settled check or another side's traffic.
func (f cwFlags) collect(ctx context.Context, side string, from, to time.Time) map[string]cpuStat {
	if *f.primary == "" || !to.After(from) {
		return nil
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(*f.region))
	if err != nil {
		return nil
	}
	cl := cloudwatch.NewFromConfig(cfg)
	type m struct{ label, ns, metric, dim, val string }
	list := []m{{"primary", "AWS/RDS", "CPUUtilization", "DBInstanceIdentifier", *f.primary}}
	if strings.HasPrefix(side, "A") && *f.replica != "" {
		list = append(list, m{"rds_replica", "AWS/RDS", "CPUUtilization", "DBInstanceIdentifier", *f.replica})
	}
	if strings.HasPrefix(side, "B") {
		if *f.valkeyRG != "" {
			list = append(list, m{"valkey_engine", "AWS/ElastiCache", "EngineCPUUtilization", "CacheClusterId", *f.valkeyRG + "-001"})
		}
		if *f.proxy != "" {
			list = append(list, m{"proxy_host", "AWS/EC2", "CPUUtilization", "InstanceId", *f.proxy})
		}
	}
	var q []cwt.MetricDataQuery
	for i, x := range list {
		for _, stat := range []string{"Average", "Maximum"} {
			q = append(q, cwt.MetricDataQuery{
				Id: aws.String(strings.ToLower(stat[:3]) + string(rune('a'+i))),
				MetricStat: &cwt.MetricStat{Period: aws.Int32(60), Stat: aws.String(stat),
					Metric: &cwt.Metric{Namespace: aws.String(x.ns), MetricName: aws.String(x.metric),
						Dimensions: []cwt.Dimension{{Name: aws.String(x.dim), Value: aws.String(x.val)}}}},
			})
		}
	}
	// StartTime is inclusive and EndTime exclusive; the filter below also
	// drops any datapoint whose minute isn't wholly inside the window.
	out, err := cl.GetMetricData(ctx, &cloudwatch.GetMetricDataInput{MetricDataQueries: q,
		StartTime: aws.Time(from), EndTime: aws.Time(to)})
	if err != nil {
		fmt.Println("cloudwatch:", err)
		return nil
	}
	res := map[string]cpuStat{}
	for _, r := range out.MetricDataResults {
		id := aws.ToString(r.Id)
		i := int(id[3] - 'a')
		if i < 0 || i >= len(list) {
			continue
		}
		var vals []float64
		for k, v := range r.Values {
			if k < len(r.Timestamps) {
				t := r.Timestamps[k]
				if t.Before(from) || t.Add(time.Minute).After(to) {
					continue
				}
			}
			vals = append(vals, v)
		}
		if len(vals) == 0 {
			continue
		}
		cs := res[list[i].label]
		if strings.HasPrefix(id, "ave") {
			var sum float64
			for _, v := range vals {
				sum += v
			}
			cs.Avg = sum / float64(len(vals))
			cs.Minutes = len(vals)
		} else {
			for _, v := range vals {
				if v > cs.Max {
					cs.Max = v
				}
			}
		}
		res[list[i].label] = cs
	}
	return res
}
