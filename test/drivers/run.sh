#!/usr/bin/env bash
# Client-driver compatibility matrix for the valkey-pg proxy.
#
# Every driver/mode runs the same transcript program three times: directly
# against Postgres, then twice through the proxy (run 1 fills the cache, run 2
# should hit it). A case passes when all three transcripts are byte-identical
# and run 2 was answered from cache. Proxy counters are recorded per run.
#
#   test/drivers/run.sh                  fixture + proxy + every case + cleanup
#   ONLY='^jdbc' test/drivers/run.sh      only labels matching the regex
#   REUSE_PROXY=1 test/drivers/run.sh     use a proxy already on 58432/58187; no fixture, no cleanup
#
# Needs local Postgres 18 on 127.0.0.1:55432 (wal_level=logical) and Valkey on
# 127.0.0.1:56379. Uses only database valkey_pg_drivers. Output goes to test/drivers/out/.
set -uo pipefail

HERE="$(cd "$(dirname "$0")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
DEPS="$HERE/.deps"
OUT="$HERE/out"
PGBIN="${PGBIN:-$(dirname "$(command -v psql)")}"
NODE="${NODE:-$(command -v node)}"
JAVA="${JAVA:-$(command -v java)}"
JAVAC="${JAVAC:-$(command -v javac)}"
PYBASE="${PYBASE:-$(command -v python3)}"
RUBY="${RUBY:-$(command -v ruby)}"
PGJDBC_VERSION=42.7.15
PASSFILE="${PASSFILE:-/tmp/valkey-pg-local/pass}"
VPASSFILE="${VPASSFILE:-/tmp/valkey-pg-local/vpass}"
BIN="${VALKEY_PG_BIN:-/tmp/valkey-pg-drivers-bin}"
ONLY="${ONLY:-.}"

PG_PORT=55432
PX_PORT=58432
STATUS="http://127.0.0.1:58187/status"
export T_HOST=127.0.0.1 T_USER=pgadmin T_DB=valkey_pg_drivers
export T_PASS PGPASSWORD
T_PASS="$(cat "$PASSFILE")"
PGPASSWORD="$T_PASS"
export GOPROXY=direct
export NODE_PATH="$DEPS/npm/node_modules"
export GEM_HOME="$DEPS/gems" GEM_PATH="$DEPS/gems"
JAR="$DEPS/jar/postgresql-$PGJDBC_VERSION.jar"
PY="$DEPS/py/venv/bin/python"
H() { "$PY" -I "$HERE/harness.py" "$@"; }

mkdir -p "$OUT"
psql_direct() { "$PGBIN/psql" "host=127.0.0.1 port=$PG_PORT user=pgadmin dbname=valkey_pg_drivers sslmode=disable" -X -q "$@"; }
log() { printf '%s\n' "$*" >&2; }

# ---------------- dependencies (local only, no sudo) ----------------

deps() {
	if [ ! -x "$PY" ]; then
		log "installing python drivers into .deps/py"
		mkdir -p "$DEPS/py" && "$PYBASE" -m venv "$DEPS/py/venv" &&
			"$PY" -m pip install -q "psycopg[binary]" psycopg2-binary asyncpg || log "python drivers: install failed"
	fi
	if [ ! -d "$DEPS/npm/node_modules/pg" ]; then
		log "installing node drivers into .deps/npm"
		mkdir -p "$DEPS/npm" && (cd "$DEPS/npm" && echo '{"name":"valkey-pg-driver-deps","private":true}' >package.json &&
			PATH="$(dirname "$NODE"):$PATH" npm install -q --no-audit --no-fund pg pg-cursor postgres) || log "node drivers: install failed"
	fi
	if [ ! -f "$JAR" ]; then
		log "downloading pgjdbc $PGJDBC_VERSION into .deps/jar"
		mkdir -p "$DEPS/jar" && (cd "$DEPS/jar" &&
			curl -sfO "https://repo1.maven.org/maven2/org/postgresql/postgresql/$PGJDBC_VERSION/postgresql-$PGJDBC_VERSION.jar" &&
			curl -sf "https://repo1.maven.org/maven2/org/postgresql/postgresql/$PGJDBC_VERSION/postgresql-$PGJDBC_VERSION.jar.sha1" -o expected.sha1 &&
			echo "$(cat expected.sha1)  postgresql-$PGJDBC_VERSION.jar" | shasum -a 1 -c - >/dev/null) || log "pgjdbc: download failed"
	fi
	if [ ! -d "$DEPS/gems/gems" ] || ! ls "$DEPS/gems/gems" | grep -q '^pg-'; then
		log "installing ruby pg gem into .deps/gems"
		"$(dirname "$RUBY")/gem" install pg --no-document -- --with-pg-config="$PGBIN/pg_config" >/dev/null || log "ruby pg: install failed"
	fi
	(cd "$HERE/go" && GOMODCACHE="$DEPS/go/mod" GOFLAGS=-modcacherw go build -o "$OUT/godrv" .) || log "go drivers: build failed"
	if [ -f "$HERE/java/DriverTest.java" ] && [ -f "$JAR" ]; then
		mkdir -p "$OUT/classes" && "$JAVAC" -nowarn -d "$OUT/classes" -cp "$JAR" "$HERE/java/DriverTest.java" || log "java: compile failed"
	fi
}

# ---------------- fixture + proxy ----------------

fixture() {
	log "loading fixture into valkey_pg_drivers"
	psql_direct -v ON_ERROR_STOP=1 -f "$HERE/setup.sql" >/dev/null 2>&1 || { log "setup.sql failed"; exit 1; }
	"$PGBIN/pgbench" -i -s 1 -q -h 127.0.0.1 -p $PG_PORT -U pgadmin valkey_pg_drivers >/dev/null 2>&1 || { log "pgbench -i failed"; exit 1; }
}

PROXY_PID=""
start_proxy() {
	(cd "$REPO" && go build -o "$BIN" ./cmd/valkey-pg) || { log "proxy build failed"; exit 1; }
	VALKEY_PG_DB_PASSWORD="$T_PASS" VALKEY_PG_VALKEY_PASSWORD="$(cat "$VPASSFILE")" \
		"$BIN" serve --listen 127.0.0.1:$PX_PORT --status-listen 127.0.0.1:58187 \
		--upstream 127.0.0.1:$PG_PORT --upstream-tls disable --db valkey_pg_drivers --db-user pgadmin \
		--valkey 127.0.0.1:56379 --publication valkey_pg_drivers_pub >"$OUT/proxy.log" 2>&1 &
	PROXY_PID=$!
	for _ in $(seq 1 100); do
		if curl -sf "$STATUS" 2>/dev/null | grep -q '"ready":true' &&
			[ "$(curl -sf "$STATUS" | "$PY" -I -c 'import json,sys; print(json.load(sys.stdin)["tables_cacheable"])')" -ge 6 ]; then
			log "proxy ready (pid $PROXY_PID)"
			return
		fi
		sleep 0.2
	done
	log "proxy did not become ready; see $OUT/proxy.log"
	exit 1
}

cleanup() {
	if [ -n "$PROXY_PID" ]; then
		kill "$PROXY_PID" 2>/dev/null
		wait "$PROXY_PID" 2>/dev/null
		VALKEY_PG_DB_PASSWORD="$T_PASS" "$BIN" dbclean --upstream 127.0.0.1:$PG_PORT --upstream-tls disable \
			--db valkey_pg_drivers --db-user pgadmin --publication valkey_pg_drivers_pub >"$OUT/dbclean.log" 2>&1 &&
			log "proxy stopped, valkey_pg_drivers cleaned" || log "dbclean failed; see $OUT/dbclean.log"
	fi
}

# Wait until the proxy's change stream has applied everything committed so
# far, so a run never starts inside the replication-lag window of the last one.
settle() { H settle "$STATUS" "$(psql_direct -Atc 'SELECT pg_current_wal_insert_lsn()')" || log "settle timed out"; }

# ---------------- cases ----------------

RESULTS="${RESULTS:-$OUT/results.tsv}"

# run_case LABEL COMMAND: COMMAND reads T_* and prints a transcript on stdout.
run_case() {
	local label="$1" cmd="$2"
	[[ "$label" =~ $ONLY ]] || return 0
	export T_LABEL="$label" T_MODE="$label"
	psql_direct -c "INSERT INTO drv.rw (k) VALUES ('$label') ON CONFLICT (k) DO NOTHING" >/dev/null
	local f="$OUT/$label" rc0 rc1 rc2
	settle
	T_PORT=$PG_PORT T_SSL=disable bash -c "$cmd" >"$f.direct" 2>&1
	rc0=$?
	settle
	H counters "$STATUS" >"$f.c0"
	T_PORT=$PX_PORT T_SSL=require bash -c "$cmd" >"$f.run1" 2>&1
	rc1=$?
	H counters "$STATUS" >"$f.c1"
	settle
	H counters "$STATUS" >"$f.c1s"
	T_PORT=$PX_PORT T_SSL=require bash -c "$cmd" >"$f.run2" 2>&1
	rc2=$?
	H counters "$STATUS" >"$f.c2"
	local d1 d2 verdict note=""
	d1="$(H delta "$f.c0" "$f.c1")"
	d2="$(H delta "$f.c1s" "$f.c2")"
	{ diff "$f.direct" "$f.run1" | sed 's/^/run1 /'; diff "$f.direct" "$f.run2" | sed 's/^/run2 /'; } >"$f.diff"
	if [ $rc0 -ne 0 ]; then
		verdict="ERROR"
		note="direct run exit $rc0: $(grep -m1 -E 'FATAL|Error|error' "$f.direct" | cut -c1-160)"
	elif [ $rc1 -ne 0 ] || [ $rc2 -ne 0 ] || [ -s "$f.diff" ]; then
		verdict="FAIL"
		note="exit $rc1/$rc2; $(grep -c '^run[12] [<>]' "$f.diff") differing lines; first in $(first_diff_op "$f")"
	else
		verdict="$(hits_verdict "$d2")"
	fi
	printf '%s\t%s\t%s\t%s\t%s\n' "$label" "$verdict" "$d1" "$d2" "$note" >>"$RESULTS"
	log "$(printf '%-28s %-7s run2 %s' "$label" "$verdict" "$d2")"
}

# Run 2 repeats run 1 exactly, so nearly every cacheable statement should hit.
# The standard program has about 50 cacheable executions; under MIN_HITS the
# cache is effectively off for that driver even though results are correct.
MIN_HITS="${MIN_HITS:-10}"
hits_verdict() {
	local hits
	hits="$(echo "$1" | "$PY" -I -c 'import json,sys; print(json.load(sys.stdin)["hits"])')"
	if [ "$hits" -eq 0 ]; then echo NO-HITS; elif [ "$hits" -lt "$MIN_HITS" ]; then echo LOW-HITS; else echo PASS; fi
}

# Name of the first operation whose output differs between direct and a proxy run.
first_diff_op() {
	local f="$1" run
	for run in run1 run2; do
		"$PY" -I - "$f.direct" "$f.$run" <<'EOF'
import sys
a, b = open(sys.argv[1], errors="replace").read().splitlines(), open(sys.argv[2], errors="replace").read().splitlines()
op = "?"
for i in range(max(len(a), len(b))):
    x = a[i] if i < len(a) else None
    y = b[i] if i < len(b) else None
    if x is not None and x.startswith("## "):
        op = x[3:]
    if x != y:
        print("%s (%s)" % (op, sys.argv[2].rsplit(".", 1)[1]))
        sys.exit(0)
sys.exit(1)
EOF
		[ $? -eq 0 ] && return
	done
}

# pgbench has no transcript: it passes when every transaction succeeds, the
# assertion script (pgbench/types.sql) never trips, and run 2 hits the cache.
run_pgbench() {
	local mode="$1" label="pgbench-$1"
	[[ "$label" =~ $ONLY ]] || return 0
	local f="$OUT/$label" expect
	expect="$(psql_direct -Atc "SELECT sum(('x' || substr(md5(t::text), 1, 7))::bit(28)::int) FROM drv.types t")"
	pb() {
		"$PGBIN/pgbench" -n -M "$mode" -c 4 -j 2 -t 100 --random-seed=42 -D expect_h="$expect" \
			-b select-only -f "$HERE/pgbench/types.sql" "$@" 2>&1 &&
			"$PGBIN/pgbench" -n -M "$mode" -c 2 -t 25 --random-seed=42 -b tpcb-like "$@" 2>&1
	}
	local rc0 rc1 rc2
	settle
	pb "host=127.0.0.1 port=$PG_PORT user=pgadmin dbname=valkey_pg_drivers sslmode=disable" >"$f.direct"
	rc0=$?
	settle
	H counters "$STATUS" >"$f.c0"
	pb "host=127.0.0.1 port=$PX_PORT user=pgadmin dbname=valkey_pg_drivers sslmode=require" >"$f.run1"
	rc1=$?
	H counters "$STATUS" >"$f.c1"
	settle
	H counters "$STATUS" >"$f.c1s"
	pb "host=127.0.0.1 port=$PX_PORT user=pgadmin dbname=valkey_pg_drivers sslmode=require" >"$f.run2"
	rc2=$?
	H counters "$STATUS" >"$f.c2"
	local d1 d2 verdict note
	d1="$(H delta "$f.c0" "$f.c1")"
	d2="$(H delta "$f.c1s" "$f.c2")"
	note="$(grep -h -E 'failed transactions' "$f.run2" | head -1 | sed 's/ *$//')"
	if [ $rc0 -ne 0 ]; then
		verdict="ERROR"
		note="direct exit $rc0"
	elif [ $rc1 -ne 0 ] || [ $rc2 -ne 0 ] || grep -q -E 'aborted|failed transactions: [1-9]' "$f.run1" "$f.run2"; then
		verdict="FAIL"
		note="exit $rc1/$rc2: $(grep -h -m1 -E 'error|aborted' "$f.run1" "$f.run2" | head -1 | cut -c1-160)"
	else
		verdict="$(hits_verdict "$d2")"
	fi
	printf '%s\t%s\t%s\t%s\t%s\n' "$label" "$verdict" "$d1" "$d2" "$note" >>"$RESULTS"
	log "$(printf '%-28s %-7s run2 %s' "$label" "$verdict" "$d2")"
}

PSQL_CONN='"$PGBIN/psql" "host=$T_HOST port=$T_PORT user=$T_USER dbname=$T_DB sslmode=$T_SSL" -X -q -v label="$T_LABEL"'
export PGBIN HERE OUT JAR PY NODE JAVA RUBY

matrix() {
	run_case psql-simple "$PSQL_CONN -f \"\$HERE/psql/ops.sql\""
	run_case psql-extended "$PSQL_CONN -f \"\$HERE/psql/ops_extended.sql\""
	for m in simple extended prepared; do run_pgbench $m; done
	for m in pgx-cache_statement pgx-cache_describe pgx-describe_exec pgx-exec pgx-simple_protocol pq pq-binary_parameters; do
		run_case $m '"$OUT/godrv"'
	done
	for m in psycopg3 psycopg3-prepare0 psycopg3-binary psycopg3-client_cursor; do
		run_case $m '"$PY" "$HERE/python/psycopg3_test.py"'
	done
	run_case psycopg2 '"$PY" "$HERE/python/psycopg2_test.py"'
	run_case asyncpg '"$PY" "$HERE/python/asyncpg_test.py"'
	for m in node-pg node-pg-named; do run_case $m '"$NODE" "$HERE/node/pg_test.js"'; done
	for m in postgresjs postgresjs-noprepare; do run_case $m '"$NODE" "$HERE/node/postgresjs_test.js"'; done
	for m in jdbc-default jdbc-prepareThreshold1 jdbc-simple jdbc-extendedCacheEverything; do
		run_case $m '"$JAVA" -cp "$JAR:$OUT/classes" DriverTest'
	done
	for m in ruby-pg-exec ruby-pg-params ruby-pg-prepared; do run_case $m '"$RUBY" "$HERE/ruby/pg_test.rb"'; done
	run_case probes '"$PY" "$HERE/python/probes.py"'
}

deps
if [ -z "${REUSE_PROXY:-}" ]; then
	trap cleanup EXIT
	fixture
	start_proxy
fi
: >"$RESULTS"
matrix
echo
H report "$RESULTS" | tee "${RESULTS%.tsv}.md"
awk -F'\t' '$2 != "PASS" { bad = 1 } END { exit bad }' "$RESULTS"
