#!/bin/bash
# The always-on A/B demo: a systemd service on the bench host that offers the
# dashboard mix to both setups at once and writes the public live feed
# (site/FEED.md) to the feed bucket every 2 s. The demo site reads that feed.
# usage: scripts/live-demo.sh install [reads/s per side, default 300] | status | logs | stop | start | uninstall
# stop pauses it (the site shows "paused") until start, or until the bench host reboots.
# Needs the feed stack: aws cloudformation deploy --stack-name valkey-pg-demo-site --template-file infra/site.yaml ...
set -euo pipefail
source "$(dirname "$0")/lib.sh"
SITE_STACK=${SITE_STACK:-valkey-pg-demo-site}
UNIT=valkey-pg-live

case "${1:-status}" in
install)
  RATE=${2:-300}
  [[ $RATE =~ ^[0-9]+$ ]] || { echo "reads/s must be a number" >&2; exit 1; }
  FEED=$(aws cloudformation describe-stacks --stack-name "$SITE_STACK" --query "Stacks[0].Outputs[?OutputKey=='FeedBucket'].OutputValue" --output text)
  [ -n "$FEED" ] && [ "$FEED" != None ] || { echo "stack $SITE_STACK has no FeedBucket output" >&2; exit 1; }
  P=$(out PrimaryEndpoint) R=$(out ReplicaEndpoint):5432 S=$(out DbSecretArn)
  # Extra replicas (infra/replicas.yaml), if that stack exists: the RDS side spreads its reads across all of them.
  for r in $(aws cloudformation describe-stacks --stack-name "${REPLICAS_STACK:-valkey-pg-demo-replicas}" \
      --query "Stacks[0].Outputs[?starts_with(OutputKey,'Replica')].OutputValue" --output text 2>/dev/null); do R="$R,$r:5432"; done
  echo "RDS side: $(echo "$R" | tr ',' '\n' | wc -l | tr -d ' ') replica(s)"
  read -r _ V < <(replica_instance)
  [ -n "$V" ] && [ "$V" != None ] || { echo "no running Valkey replica named $NAME" >&2; exit 1; }
  # Logs go to the journal, which rotates. Restart=always keeps the demo up through crashes and reboots.
  UNITFILE="[Unit]
Description=valkey-pg always-on A/B demo load and live feed
After=network-online.target
Wants=network-online.target

[Service]
ExecStart=/usr/local/bin/valkey-pg dash --addr 127.0.0.1:8080 --upstream $P:5432 --upstream-ca /opt/valkey-pg/rds-ca.pem --db shop --db-secret-arn $S --region $AWS_REGION --replica $R --valkey-replica $V:5432 --status-url http://$V:9187/status --workload dashboard --clients 64 --read-rate $RATE --write-rate 50 --verify-every 0 --settled-checks 0 --duration 8760h --out /opt/valkey-pg/results/live --publish-s3 s3://$FEED/live/live.json --trim-new-orders 10m --max-queue 10s
Restart=always
RestartSec=15

[Install]
WantedBy=multi-user.target"
  B64=$(printf '%s\n' "$UNITFILE" | base64 | tr -d '\n')
  T=120 scripts/remote.sh "systemctl stop valkey-pg-dash 2>/dev/null || true; echo $B64 | base64 -d > /etc/systemd/system/$UNIT.service && systemctl daemon-reload && systemctl enable --now $UNIT >/dev/null 2>&1 && systemctl restart $UNIT && sleep 20 && systemctl is-active $UNIT && journalctl -u $UNIT -n 4 --no-pager -o cat"
  echo "feed: s3://$FEED/live/live.json" ;;
status)
  T=60 scripts/remote.sh "systemctl is-active $UNIT; journalctl -u $UNIT -n 6 --no-pager -o cat" ;;
logs)
  T=60 scripts/remote.sh "journalctl -u $UNIT -n 60 --no-pager -o cat" ;;
stop)
  T=60 scripts/remote.sh "systemctl stop $UNIT && echo stopped" ;;
start)
  T=60 scripts/remote.sh "systemctl start $UNIT && systemctl is-active $UNIT" ;;
uninstall)
  T=60 scripts/remote.sh "systemctl disable --now $UNIT 2>/dev/null; rm -f /etc/systemd/system/$UNIT.service; systemctl daemon-reload; echo removed" ;;
*) echo "usage: $0 install [rate] | status | logs | stop | start | uninstall" >&2; exit 1 ;;
esac
