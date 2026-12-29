#!/bin/bash
# Runs the A/B scorecard matrix from the bench host. Each scenario runs side A
# (RDS read replica) then side B (Valkey replica) with the same write stream.
# usage: scripts/run-matrix.sh [scenario ...]   (default: all)
#   DUR, WARM, CLIENTS override duration, warmup and connections per side.
set -uo pipefail
source "$(dirname "$0")/lib.sh"
P=$(out PrimaryEndpoint) R=$(out ReplicaEndpoint) S=$(out DbSecretArn)
read -r PI V < <(replica_instance)
DUR=${DUR:-90s} WARM=${WARM:-20s} CLIENTS=${CLIENTS:-64}
PRIMARY_ID=$(out PrimaryId)
# The always-on demo loads the same primary and replicas, which would skew every scenario.
if T=60 scripts/remote.sh "systemctl is-active --quiet valkey-pg-live" >/dev/null 2>&1; then
  echo "the live demo is running on the bench host: scripts/live-demo.sh stop first, and start it again after" >&2; exit 1
fi
COMMON="--upstream $P:5432 --upstream-ca /opt/valkey-pg/rds-ca.pem --db shop --db-secret-arn $S --region $AWS_REGION \
 --replica $R:5432 --valkey-replica $V:5432 --status-url http://$V:9187/status \
 --cw-primary $PRIMARY_ID --cw-replica ${PRIMARY_ID%-primary}-replica --cw-valkey $NAME --cw-proxy $PI --cw-region $AWS_REGION \
 --out /opt/valkey-pg/results --clients $CLIENTS --duration $DUR --warmup $WARM --settled-checks 10 --verify-every 500ms"

run() { # run <id> <max-staleness> <l1-mb> <label> <bench args...>
  local id=$1 ms=$2 l1=$3 label=$4; shift 4
  echo "=== $id: $label"
  scripts/proxy-mode.sh "$ms" "$l1" | tail -1
  T=3600 scripts/remote.sh "valkey-pg bench $COMMON --freshness '$label' $* 2>&1 | sed -n '/^## /,\$p'"
}

scenarios=${*:-"dash-40 dash-1000 dash-max agg agg-1s zipf zipf-1s zipf-1s-l1 uniform shop-300 shop-300-strict"}
for s in $scenarios; do
  case $s in
    # closed loop (capacity), 50 writes/s to the same table the reads hit
    agg)             run $s 0  0   "invalidate on every commit"            --workload pgbench-agg  --write-rate 50 --settle 3s ;;
    agg-1s)          run $s 1s 0   "max staleness 1s"                      --workload pgbench-agg  --write-rate 50 --settle 4s --sides b ;;
    zipf)            run $s 0  0   "invalidate on every commit"            --workload pgbench-zipf --write-rate 50 --settle 3s ;;
    zipf-1s)         run $s 1s 0   "max staleness 1s"                      --workload pgbench-zipf --write-rate 50 --settle 4s --sides b ;;
    zipf-1s-l1)      run $s 1s 512 "max staleness 1s + 512 MB in-proxy tier" --workload pgbench-zipf --write-rate 50 --settle 4s --sides b ;;
    uniform)         run $s 0  0   "invalidate on every commit"            --workload pgbench-select --write-rate 0 --settle 3s ;;
    # fixed rate the replica can sustain: latency at equal load
    shop-300)        run $s 1s 0   "max staleness 1s"                      --workload shop --read-rate 300 --write-rate 50 --settle 4s ;;
    shop-300-strict) run $s 0  0   "invalidate on every commit"            --workload shop --read-rate 300 --write-rate 50 --settle 3s --sides b ;;
    # high fan-in dashboards (the lead story): 2s window, the valkey-pg add default
    dash-40)         run $s 2s 0   "max staleness 2s (default)"            --workload dashboard --read-rate 40   --write-rate 50 --settle 5s ;;
    dash-1000)       run $s 2s 0   "max staleness 2s (default)"            --workload dashboard --read-rate 1000 --write-rate 50 --settle 5s ;;
    dash-max)        run $s 2s 0   "max staleness 2s (default)"            --workload dashboard --write-rate 50 --settle 5s ;;
    *) echo "unknown scenario $s"; exit 2 ;;
  esac
done
