#!/bin/bash
# Run a shell command on a host through SSM Run Command and print its output.
# usage: scripts/remote.sh '<command>'
#   INSTANCE=<id>  target (default: the demo bench host)
#   T=<seconds>    timeout (default 3600)
set -uo pipefail
source "$(dirname "$0")/lib.sh"
I=${INSTANCE:-$(out BenchInstanceId)}
T=${T:-3600}
P=$(python3 -c 'import json,sys; print(json.dumps({"commands":[sys.argv[1]],"executionTimeout":[sys.argv[2]]}))' "$1" "$T")
CID=$(aws ssm send-command --instance-ids "$I" --document-name AWS-RunShellScript --timeout-seconds 60 --parameters "$P" --query Command.CommandId --output text) || exit 1
while :; do
  sleep 5
  S=$(aws ssm get-command-invocation --command-id "$CID" --instance-id "$I" --query Status --output text 2>/dev/null)
  case "$S" in Success|Failed|Cancelled|TimedOut) break;; esac
done
aws ssm get-command-invocation --command-id "$CID" --instance-id "$I" --query '[StandardOutputContent,StandardErrorContent]' --output text
[ "$S" = Success ]
