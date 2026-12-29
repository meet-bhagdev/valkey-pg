#!/usr/bin/env bash
# Smoke test for a valkey-pg image. .github/workflows/image.yml runs it on
# linux/amd64 and linux/arm64, and it runs anywhere with Docker, curl and jq.
#
#   test/image/smoke.sh <image> [<expected version>]
#
# It checks `version` and `--help`, then starts postgres:18 with
# wal_level=logical and valkey/valkey:9 on a private Docker network, runs the
# image's `serve` against them the way the proxy host does (read-only root,
# no capabilities, no new privileges), sends one SELECT twice through it with
# psql over TLS, and requires a cache hit on the status endpoint. Nothing is
# published except the status port, on 127.0.0.1.
set -euo pipefail

IMG=${1:?usage: test/image/smoke.sh <image> [<expected version>]}
WANT=${2:-}
STATUS_PORT=${STATUS_PORT:-59187}
PG_IMAGE=${PG_IMAGE:-postgres:18}
VALKEY_IMAGE=${VALKEY_IMAGE:-valkey/valkey:9}
P=vpg-smoke-$$

cleanup() {
  docker rm -f "$P-proxy" "$P-pg" "$P-valkey" >/dev/null 2>&1 || true
  docker network rm "$P" >/dev/null 2>&1 || true
}
trap cleanup EXIT
fail() {
  echo "FAIL: $*" >&2
  docker logs "$P-proxy" 2>&1 | tail -40 >&2 || true
  exit 1
}

echo "== version"
v=$(docker run --rm "$IMG" version)
echo "$v"
[[ -z "$WANT" || "$v" == "valkey-pg $WANT" ]] || fail "version printed '$v', want 'valkey-pg $WANT'"

echo "== --help"
help=$(docker run --rm "$IMG" --help)
grep -q '^usage: valkey-pg <command>' <<<"$help" || fail "--help has no usage line"
grep -qx "${v}" <<<"$help" || fail "--help does not show '$v'"

echo "== serve against PostgreSQL and Valkey on network $P"
# One throwaway password for this run, passed to containers by name only.
POSTGRES_PASSWORD=$(openssl rand -hex 16)
[[ -z "${GITHUB_ACTIONS:-}" ]] || echo "::add-mask::$POSTGRES_PASSWORD"
export POSTGRES_PASSWORD PGPASSWORD=$POSTGRES_PASSWORD VALKEY_PG_DB_PASSWORD=$POSTGRES_PASSWORD

docker network create "$P" >/dev/null
docker run -d --name "$P-pg" --network "$P" -e POSTGRES_PASSWORD "$PG_IMAGE" -c wal_level=logical >/dev/null
docker run -d --name "$P-valkey" --network "$P" "$VALKEY_IMAGE" >/dev/null
for _ in $(seq 1 60); do
  docker exec "$P-pg" pg_isready -q -h 127.0.0.1 -U postgres && break
  sleep 1
done
docker exec "$P-pg" pg_isready -q -h 127.0.0.1 -U postgres || fail "postgres did not start"
docker exec "$P-pg" psql -qX -v ON_ERROR_STOP=1 -U postgres -c \
  "CREATE TABLE items (id int PRIMARY KEY, name text NOT NULL); INSERT INTO items SELECT g, 'item ' || g FROM generate_series(1, 100) g;"

docker run -d --name "$P-proxy" --network "$P" -p "127.0.0.1:$STATUS_PORT:9187" \
  --read-only --cap-drop ALL --security-opt no-new-privileges -e VALKEY_PG_DB_PASSWORD \
  "$IMG" serve --listen 0.0.0.0:5432 --status-listen 0.0.0.0:9187 \
  --upstream "$P-pg:5432" --upstream-tls disable --db postgres --db-user postgres \
  --valkey "$P-valkey:6379" >/dev/null

status() { curl -fsS --max-time 2 "http://127.0.0.1:$STATUS_PORT/status"; }
for _ in $(seq 1 60); do
  status 2>/dev/null | jq -e '.ready' >/dev/null && break
  sleep 1
done
status | jq -e '.ready' >/dev/null || fail "proxy not ready: $(status 2>&1 | head -c 400)"

query() {
  docker run --rm --network "$P" -e PGPASSWORD "$PG_IMAGE" \
    psql "host=$P-proxy port=5432 dbname=postgres user=postgres sslmode=require" -XAtc 'SELECT name FROM items WHERE id = 42'
}
r1=$(query)
sleep 1 # fills are asynchronous
r2=$(query)
[[ "$r1" == "item 42" && "$r2" == "item 42" ]] || fail "SELECT returned '$r1', then '$r2'"
hits=$(status | jq -r '.counters.hits // 0')
[[ "$hits" -ge 1 ]] || fail "no cache hit after two identical SELECTs: $(status | jq -c .counters)"
echo "PASS: $(status | jq -c '{ready, hits: .counters.hits, misses: .counters.misses, tables_cacheable}')"
