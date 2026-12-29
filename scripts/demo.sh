#!/bin/bash
# Live A-vs-B dashboard: runs the dashboard workload against both setups on the
# bench host and forwards the page to http://localhost:8080 on this machine.
# usage: scripts/demo.sh start [reads/s per side, default 300] | stop
set -uo pipefail
source "$(dirname "$0")/lib.sh"
export PATH="$HOME/.local/bin:$PATH"   # session-manager-plugin, if installed there
BENCH=$(out BenchInstanceId)
case "${1:-start}" in
stop)
  T=60 scripts/remote.sh "systemctl stop valkey-pg-dash 2>/dev/null && echo stopped || echo 'not running'"
  pkill -f "AWS-StartPortForwardingSession" 2>/dev/null; exit 0 ;;
start)
  if T=60 scripts/remote.sh "systemctl is-active --quiet valkey-pg-live" >/dev/null 2>&1; then
    echo "the always-on demo (scripts/live-demo.sh) is running: forwarding its dashboard to http://localhost:8080"
    exec aws ssm start-session --target "$BENCH" --document-name AWS-StartPortForwardingSession --parameters portNumber=8080,localPortNumber=8080
  fi
  RATE=${2:-300}
  P=$(out PrimaryEndpoint) R=$(out ReplicaEndpoint) S=$(out DbSecretArn)
  read -r _ V < <(replica_instance)
  # a transient systemd unit: SSM kills plain background processes when its command ends
  T=60 scripts/remote.sh "systemctl stop valkey-pg-dash 2>/dev/null; systemd-run --unit=valkey-pg-dash --collect -p StandardOutput=file:/opt/valkey-pg/dash.log -p StandardError=file:/opt/valkey-pg/dash.log /usr/local/bin/valkey-pg dash --addr 127.0.0.1:8080 --upstream $P:5432 --upstream-ca /opt/valkey-pg/rds-ca.pem --db shop --db-secret-arn $S --region $AWS_REGION --replica $R:5432 --valkey-replica $V:5432 --status-url http://$V:9187/status --workload dashboard --clients 64 --read-rate $RATE --write-rate 50 --verify-every 0 --settled-checks 0 --out /opt/valkey-pg/results/live && sleep 5 && curl -s -m 3 -o /dev/null -w 'dashboard on bench host: HTTP %{http_code}\\n' http://127.0.0.1:8080/"
  echo "forwarding http://localhost:8080 (Ctrl-C to stop forwarding; 'scripts/demo.sh stop' stops the load)"
  exec aws ssm start-session --target "$BENCH" --document-name AWS-StartPortForwardingSession --parameters portNumber=8080,localPortNumber=8080 ;;
esac
