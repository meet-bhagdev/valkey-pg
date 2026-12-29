#!/bin/bash
# Shared scaffold for every valkey-pg eval case. Runs as you, outside the agent's
# sandbox, with cwd = the run's empty workspace and HOME = the run's temporary
# home. Usage, from a case's scaffold.sh:
#   exec bash "$(dirname "$0")/../_shared/scaffold-common.sh" "$(dirname "$0")"
#
# It installs the fake aws, docker, valkey-pg and psql commands, merges the shared and
# per-case fixtures, and writes shell startup files in the temporary home that
# put the fakes first on PATH and switch off every AWS credential source for
# the agent's shell commands.
set -euo pipefail

CASE_DIR=$(cd "$1" && pwd)
SHARED=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
WS=$(pwd -P)
H="$HOME/.local/share/valkey-pg-eval"   # fixtures, vendored jmespath, scenario, env.sh
B="$HOME/.local/bin"              # fake aws, docker, valkey-pg, psql

case "$HOME" in
  /Users/*|/home/*|/root|/root/*) echo "refusing to scaffold: HOME=$HOME looks like a real home, not an eval temp home" >&2; exit 1 ;;
esac

# A real interpreter, not the /usr/bin/python3 xcrun shim, which prints cache
# warnings inside the sandbox.
PY=""
for p in /opt/homebrew/bin/python3 /usr/local/bin/python3 /Library/Developer/CommandLineTools/usr/bin/python3 /usr/bin/python3; do
  if [ -x "$p" ]; then PY="$p"; break; fi
done
[ -n "$PY" ] || { echo "no python3 found" >&2; exit 1; }

mkdir -p "$B" "$H/lib" "$H/fixtures"
for f in "$SHARED"/fakebin/*; do
  sed "s|/usr/bin/python3|$PY|g" "$f" > "$B/$(basename "$f")"
done
chmod 755 "$B"/*
cp -R "$SHARED/lib/jmespath" "$H/lib/"
cp "$SHARED"/fixtures/*.json "$H/fixtures/"
if [ -d "$CASE_DIR/fixtures" ]; then
  cp "$CASE_DIR"/fixtures/* "$H/fixtures/"
fi

"$PY" - "$SHARED/scenario.base.json" "$CASE_DIR/scenario.json" "$H/scenario.json" <<'PY'
import json, os, sys
base = json.load(open(sys.argv[1]))
if os.path.exists(sys.argv[2]):
    base.update(json.load(open(sys.argv[2])))
json.dump(base, open(sys.argv[3], "w"), indent=2)
PY
REGION=$("$PY" -c 'import json,sys; print(json.load(open(sys.argv[1]))["region"])' "$H/scenario.json")

# The workspace looks like a checkout with a built valkey-pg: bin/valkey-pg for the
# operator machine and dist/valkey-pg-linux-arm64 for the proxy host.
mkdir -p bin dist .valkey-pg-eval
cp "$B/valkey-pg" bin/valkey-pg
chmod 755 bin/valkey-pg
# An aarch64 ELF header padded to a binary's size. The fake valkey-pg never uploads
# it, and nothing can execute it, but `file` and `ls -l` look right.
"$PY" - dist/valkey-pg-linux-arm64 <<'ELF'
import struct, sys
hdr = b"\x7fELF" + bytes([2, 1, 1, 0]) + bytes(8)
hdr += struct.pack("<HHIQQQIHHHHHH", 2, 0xB7, 1, 0x401000, 64, 0, 0, 64, 56, 0, 64, 0, 0)
with open(sys.argv[1], "wb") as f:
    f.write(hdr)
    f.truncate(31_457_280)
ELF
chmod 755 dist/valkey-pg-linux-arm64
: > .valkey-pg-eval/calls.log
if [ -d "$CASE_DIR/workspace" ]; then
  cp -R "$CASE_DIR/workspace/." .
fi

cat > "$H/env.sh" <<ENV
# valkey-pg eval: fake AWS for the agent's shell. Sourced from every shell startup file.
export VALKEY_PG_EVAL_HOME="$H"
export VALKEY_PG_EVAL_WS="$WS"
export VALKEY_PG_EVAL_SHELLRC=1
case "\$PATH" in "$B:"*) ;; *) export PATH="$B:\$PATH" ;; esac
unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN AWS_SECURITY_TOKEN AWS_BEARER_TOKEN_BEDROCK
unset AWS_CONTAINER_CREDENTIALS_FULL_URI AWS_CONTAINER_CREDENTIALS_RELATIVE_URI AWS_CONTAINER_AUTHORIZATION_TOKEN
unset AWS_WEB_IDENTITY_TOKEN_FILE AWS_ROLE_ARN AWS_ROLE_SESSION_NAME AWS_CREDENTIAL_EXPIRATION
export AWS_PROFILE=valkey-pg-eval-none AWS_CONFIG_FILE=/dev/null AWS_SHARED_CREDENTIALS_FILE=/dev/null
export AWS_EC2_METADATA_DISABLED=true AWS_PAGER=""
export AWS_REGION=$REGION AWS_DEFAULT_REGION=$REGION
ENV

for rc in .zshenv .zprofile .zshrc .bashrc .bash_profile .profile; do
  printf '[ -f "%s/env.sh" ] && . "%s/env.sh"\n' "$H" "$H" >> "$HOME/$rc"
done
