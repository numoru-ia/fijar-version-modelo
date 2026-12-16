#!/usr/bin/env bash
# End-to-end demo against the local mock (fictitious models, no API key, no network
# beyond 127.0.0.1). Build first: go build -o bin/ ./cmd/...
#
# 1. The alias "deepseek-flash" is served by demo-flash-a; we run the evals (baseline).
# 2. The "provider" moves the alias to demo-flash-b, as an alias can move without notice.
# 3. Same evals again (candidate): the trace flags the drift, the gate blocks.
# 4. One turn with parallel tool calls that include the same order twice: the naive
#    runner creates 2 orders, the executor creates 1.
set -euo pipefail
cd "$(dirname "$0")/.."
BIN=${BIN:-bin}
PORT=${PORT:-18090}
OUT=$(mktemp -d)
BASE="http://127.0.0.1:$PORT/v1"

"$BIN/mock-llm" -addr "127.0.0.1:$PORT" -alias deepseek-flash=demo-flash-a -regressed demo-flash-b >"$OUT/mock.log" 2>&1 &
MOCK=$!
cleanup() { kill "$MOCK" 2>/dev/null || true; wait "$MOCK" 2>/dev/null || true; rm -rf "$OUT"; }
trap cleanup EXIT
for _ in $(seq 50); do curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && break; sleep 0.1; done

fail() { echo "DEMO FAILED: $*" >&2; exit 1; }

echo "== 1. baseline: deepseek-flash -> demo-flash-a"
"$BIN/eval-run" -base-url "$BASE" -model deepseek-flash -cases examples/cases.jsonl -trace "$OUT/trace.jsonl" -out "$OUT/baseline.jsonl"
"$BIN/drift-check" -trace "$OUT/trace.jsonl" -expect deepseek-flash=demo-flash-a || fail "no drift expected yet"

echo "== 2. the alias moves to demo-flash-b (no code change on our side)"
curl -fsS -X POST "http://127.0.0.1:$PORT/admin/alias" -d '{"alias":"deepseek-flash","model":"demo-flash-b"}' >/dev/null

echo "== 3. candidate run on the same alias"
"$BIN/eval-run" -base-url "$BASE" -model deepseek-flash -cases examples/cases.jsonl -trace "$OUT/trace.jsonl" -out "$OUT/candidate.jsonl"
set +e
"$BIN/drift-check" -trace "$OUT/trace.jsonl" -expect deepseek-flash=demo-flash-a; DRIFT=$?
"$BIN/eval-gate" -baseline "$OUT/baseline.jsonl" -candidate "$OUT/candidate.jsonl" -max-drop 0; GATE=$?
set -e
[ "$DRIFT" -eq 1 ] || fail "drift-check should exit 1, got $DRIFT"
[ "$GATE" -eq 1 ] || fail "eval-gate should block (exit 1), got $GATE"
echo "OK: drift detected and gate blocked"

echo "== 4. parallel tool calls with a duplicated write"
NAIVE=$("$BIN/tool-demo" -base-url "$BASE" -model deepseek-flash -policy examples/policy.json -naive | jq .orders_created)
SAFE=$("$BIN/tool-demo" -base-url "$BASE" -model deepseek-flash -policy examples/policy.json | tee "$OUT/safe.json" | jq .orders_created)
DEDUP=$(jq '[.outcomes[] | select(.deduplicated)] | length' "$OUT/safe.json")
echo "naive runner: $NAIVE orders; executor: $SAFE order ($DEDUP write deduplicated)"
[ "$NAIVE" -eq 2 ] || fail "naive runner should create 2 orders, got $NAIVE"
[ "$SAFE" -eq 1 ] || fail "executor should create 1 order, got $SAFE"
[ "$DEDUP" -eq 1 ] || fail "executor should report 1 deduplicated write, got $DEDUP"

echo "DEMO OK"
