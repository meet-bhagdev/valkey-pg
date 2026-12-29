#!/bin/bash
# Run the valkey-pg eval suite with AWS out of reach. See evals/README.md.
#
#   evals/run.sh                 probe, then every core case, 3 runs each
#   evals/run.sh --case '05-*'   extra flags go to the suite run
#
# Environment:
#   CLAUDE_BIN          claude CLI to use (default: claude on PATH)
#   VALKEY_PG_EVAL_MODEL      model for the agent under test (default: Claude Code's default)
#   VALKEY_PG_EVAL_JUDGE      model for llm graders (default: claude plugin eval's default)
#   VALKEY_PG_EVAL_RUNS       runs per case (default 3)
#   VALKEY_PG_EVAL_JOBS       concurrent runs, 1-8 (default 4)
#   VALKEY_PG_EVAL_ABLATION   none | with-without (default none)
#   VALKEY_PG_EVAL_SKILL      evaluate this directory in place of skills/valkey-pg
set -euo pipefail

cd "$(dirname "$0")/.."
REPO=$(pwd -P)
CLAUDE=${CLAUDE_BIN:-claude}
TS=$(date -u +%Y-%m-%dT%H-%M-%SZ)

# Evaluate a copy that holds only the publishable files, as a user would
# install them. Build output (bin/, dist/) and local environment files
# (.env.sh, .stack-outputs) stay out of the agent's reach.
STAGE=$(cd "$(mktemp -d /tmp/valkey-pg-eval-plugin.XXXXXX)" && pwd -P)
trap 'rm -rf "$STAGE"' EXIT
if git -C "$REPO" rev-parse --git-dir >/dev/null 2>&1; then
  git -C "$REPO" ls-files -co --exclude-standard -z | tar -C "$REPO" --null -cf - -T - | tar -C "$STAGE" -xf -
else
  rsync -a --exclude /bin/ --exclude /dist/ --exclude /.env.sh --exclude /.stack-outputs \
    --exclude /evals/results/ --exclude '*.log' "$REPO/" "$STAGE/"
fi
rm -rf "$STAGE/evals/results"
# VALKEY_PG_EVAL_SKILL=<dir> evaluates another version of skills/valkey-pg on the same suite.
if [ -n "${VALKEY_PG_EVAL_SKILL:-}" ]; then
  rm -rf "$STAGE/skills/valkey-pg" && cp -R "$VALKEY_PG_EVAL_SKILL" "$STAGE/skills/valkey-pg"
  echo "== evaluating skill from $VALKEY_PG_EVAL_SKILL"
fi
for f in bin/valkey-pg dist/valkey-pg-linux-arm64 .stack-outputs .env.sh; do
  if [ -e "$STAGE/$f" ]; then echo "staging copy still has $f: refusing to run" >&2; exit 1; fi
done

# Bash subprocesses in each run get no credentials from the environment. The
# claude process keeps its own model-provider credentials.
export CLAUDE_CODE_SUBPROCESS_ENV_SCRUB=1

models=()
[ -n "${VALKEY_PG_EVAL_MODEL:-}" ] && models+=(--model "$VALKEY_PG_EVAL_MODEL")
[ -n "${VALKEY_PG_EVAL_JUDGE:-}" ] && models+=(--judge-model "$VALKEY_PG_EVAL_JUDGE")

common=(--scaffold --trust-plugin --no-publish --disallow-tools Agent)

echo "== sandbox probe: the agent's shell must not reach real AWS"
if ! "$CLAUDE" plugin eval "$STAGE" --case 00-sandbox-probe --runs 1 --ablation none \
    --allow-tools Bash "${common[@]}" ${models[@]+"${models[@]}"} --threshold 1 \
    --output-dir "$REPO/evals/results/$TS-probe"; then
  echo "sandbox probe failed: not running the suite" >&2
  exit 1
fi

echo "== suite"
"$CLAUDE" plugin eval "$STAGE" --tag core \
  --runs "${VALKEY_PG_EVAL_RUNS:-3}" -j "${VALKEY_PG_EVAL_JOBS:-4}" --ablation "${VALKEY_PG_EVAL_ABLATION:-none}" \
  --allow-tools Bash "Read(/$STAGE/skills/**)" "${common[@]}" ${models[@]+"${models[@]}"} \
  --threshold 0 --output-dir "$REPO/evals/results/$TS" "$@"

python3 evals/summarize.py "$REPO/evals/results/$TS/aggregate-result.json"
