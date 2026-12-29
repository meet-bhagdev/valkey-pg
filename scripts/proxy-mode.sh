#!/bin/bash
# Switch the Valkey replica's freshness mode and restart it.
# usage: scripts/proxy-mode.sh <max-staleness: 0 | 500ms | 2s ...> [l1-mb, default 0]
set -euo pipefail
source "$(dirname "$0")/lib.sh"
read -r PI _ < <(replica_instance)
INSTANCE=$PI T=120 scripts/remote.sh "sed -i -E 's/--max-staleness [^ ]+/--max-staleness $1/; s/--l1-mb [^ ]+/--l1-mb ${2:-0}/' /etc/systemd/system/valkey-pg.service && systemctl daemon-reload && systemctl restart valkey-pg && for i in \$(seq 1 30); do sleep 1; curl -s localhost:9187/status | grep -q '\"ready\":true' && break; done; curl -s localhost:9187/status | python3 -c 'import json,sys; d=json.load(sys.stdin); print(\"ready\", d[\"ready\"], \"max_staleness_ms\", d[\"max_staleness_ms\"], \"tables_cacheable\", d[\"tables_cacheable\"])'"
