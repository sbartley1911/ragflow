#!/usr/bin/env bash
# One command for RSI-230. Exits non-zero on any pytest failure.
# Python is invoked through uv; this script is POSIX sh plus bash arrays.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
export PATH="${W:+$W/bin:}${PATH}"
: "${RAGFLOW_API_URL:?set RAGFLOW_API_URL to the RAGFlow HTTP origin}"
: "${RAGFLOW_STUB_EMBED_URL:?set RAGFLOW_STUB_EMBED_URL (URL RAGFlow uses)}"
: "${RAGFLOW_STUB_RERANK_URL:?set RAGFLOW_STUB_RERANK_URL (URL RAGFlow uses)}"
EVIDENCE_DIR="${EVIDENCE_DIR:-$ROOT/../../../../out}"
if [ ! -d "$EVIDENCE_DIR" ]; then
  EVIDENCE_DIR="${RSI230_OUT:-/tmp/rsi230-evidence}"
fi
mkdir -p "$EVIDENCE_DIR"
export EVIDENCE_DIR
export RSI230_RUN_ID="${RSI230_RUN_ID:-1}"
export RAGFLOW_RESTART_CMD="${RAGFLOW_RESTART_CMD:-docker restart rsi230-ragflow}"
export STUB_CALL_LOG="${STUB_CALL_LOG:-/tmp/rsi230-stub/rerank-calls.jsonl}"
export RSI230_RUN_STARTED_AT
RSI230_RUN_STARTED_AT="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
printf '%s\n' "$RSI230_RUN_STARTED_AT" > "$EVIDENCE_DIR/run-started-at"
mkdir -p "$(dirname "$STUB_CALL_LOG")"
if [ -w "$STUB_CALL_LOG" ] || [ ! -e "$STUB_CALL_LOG" ]; then
  : > "$STUB_CALL_LOG"
fi

rm -f \
  "$EVIDENCE_DIR/delete-before.txt" \
  "$EVIDENCE_DIR/delete-after.txt" \
  "$EVIDENCE_DIR/delete-before.ready" \
  "$EVIDENCE_DIR/delete-after.request" \
  "$EVIDENCE_DIR/delete-victim.json" \
  "$EVIDENCE_DIR/delete-watch.ok"

hex_id() {
  [[ "$1" =~ ^[0-9a-f]{32}$ ]]
}

hex_field() {
  local key="$1" file="$2"
  sed -n "s/.*\"${key}\": *\"\\([0-9a-f]\\{32\\}\\)\".*/\\1/p" "$file" | head -n1
}

snapshot_dataset_id() {
  sed -n 's/^dataset_id=//p' "$1" | head -n1
}

snapshot_captured_at() {
  sed -n 's/^captured_at=//p' "$1" | head -n1
}

snapshot_run_started_at() {
  sed -n 's/^run_started_at=//p' "$1" | head -n1
}

# collect_evidence.sh writes YYYY-MM-DDTHH:MM:SSZ only. GNU date -d also
# accepts relative words (now, tomorrow); reject those before parse_epoch.
is_utc_stamp() {
  [[ "$1" =~ ^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}Z$ ]]
}

# Parse a timestamp to epoch seconds. Do not rely on set -e: this helper is
# used from require_fresh_snapshot, which run.sh calls on the left of ||, so
# a failing `date` would otherwise leave an empty string and the -lt test
# would error and fall through.
parse_epoch() {
  local stamp="$1" epoch rc=0
  if ! is_utc_stamp "$stamp"; then
    return 1
  fi
  epoch=$(date -u -d "$stamp" +%s 2>/dev/null) || rc=$?
  if [ "$rc" -ne 0 ] || [ -z "$epoch" ] || ! [[ "$epoch" =~ ^[0-9]+$ ]]; then
    return 1
  fi
  printf '%s\n' "$epoch"
}

require_fresh_snapshot() {
  local file="$1" phase="$2" victim_ds="$3" started="$4"
  if [ ! -f "$file" ]; then
    echo "missing delete evidence $file" >&2
    return 1
  fi
  local ds captured
  ds=$(snapshot_dataset_id "$file")
  captured=$(snapshot_captured_at "$file")
  if ! hex_id "$ds"; then
    echo "$file has no dataset_id" >&2
    return 1
  fi
  if [ "$ds" != "$victim_ds" ]; then
    echo "$file dataset_id=$ds is not this run's victim $victim_ds" >&2
    return 1
  fi
  if ! grep -q "phase=${phase}" "$file"; then
    echo "$file missing phase=${phase}" >&2
    return 1
  fi
  if [ -z "$captured" ]; then
    echo "$file missing captured_at" >&2
    return 1
  fi
  local snap_started
  snap_started=$(snapshot_run_started_at "$file")
  if [ -z "$snap_started" ]; then
    echo "$file has empty or missing run_started_at" >&2
    return 1
  fi
  if [ "$snap_started" != "$started" ]; then
    echo "$file run_started_at=$snap_started does not match this run $started" >&2
    return 1
  fi
  local captured_epoch started_epoch
  if ! is_utc_stamp "$captured"; then
    echo "$file captured_at=$captured is not a parseable timestamp" >&2
    return 1
  fi
  if ! captured_epoch=$(parse_epoch "$captured"); then
    echo "$file captured_at=$captured is not a parseable timestamp" >&2
    return 1
  fi
  if ! is_utc_stamp "$started"; then
    echo "run start $started is not a parseable timestamp" >&2
    return 1
  fi
  if ! started_epoch=$(parse_epoch "$started"); then
    echo "run start $started is not a parseable timestamp" >&2
    return 1
  fi
  if [ "$captured_epoch" -lt "$started_epoch" ]; then
    echo "$file captured_at=$captured is before run start $started (stale)" >&2
    return 1
  fi
  if ! grep -q '^s3_object_count=' "$file"; then
    echo "$file has no s3_object_count (listing did not succeed)" >&2
    return 1
  fi
  return 0
}

cd "$ROOT"
uv sync --frozen

# Dataset-scoped SQL/S3 snapshot around test_k. Pytest itself stays HTTP-only.
"$ROOT/scripts/collect_evidence.sh" watch-delete >"$EVIDENCE_DIR/delete-watch.log" 2>&1 &
WATCH_PID=$!
cleanup() {
  if [ -n "${WATCH_PID:-}" ]; then
    kill "$WATCH_PID" 2>/dev/null || true
  fi
}
trap cleanup EXIT

set +e
uv run pytest -vv --tb=short | tee "$EVIDENCE_DIR/pytest-run${RSI230_RUN_ID}.log"
pytest_status="${PIPESTATUS[0]}"
set -e

i=0
while kill -0 "$WATCH_PID" 2>/dev/null; do
  i=$((i + 1))
  if [ "$i" -gt 40 ]; then
    echo "delete watcher still running after 20s; treating as failed" >&2
    kill "$WATCH_PID" 2>/dev/null || true
    break
  fi
  sleep 0.5
done
set +e
wait "$WATCH_PID"
watch_status=$?
set -e
WATCH_PID=""
trap - EXIT

evidence_ok=0
if [ "$watch_status" -ne 0 ]; then
  echo "delete watcher failed (exit ${watch_status})" >&2
  evidence_ok=1
fi
if [ ! -f "$EVIDENCE_DIR/delete-watch.ok" ]; then
  echo "delete watcher did not write delete-watch.ok" >&2
  evidence_ok=1
fi

victim="$EVIDENCE_DIR/delete-victim.json"
victim_ds=""
if [ -f "$victim" ]; then
  victim_ds=$(hex_field dataset_id "$victim")
fi
if ! hex_id "$victim_ds"; then
  echo "delete-victim.json missing this run's dataset id" >&2
  evidence_ok=1
else
  ok_ds=$(tr -d '[:space:]' < "$EVIDENCE_DIR/delete-watch.ok" 2>/dev/null || true)
  if [ -n "$ok_ds" ] && [ "$ok_ds" != "$victim_ds" ]; then
    echo "delete-watch.ok dataset $ok_ds is not this run's victim $victim_ds" >&2
    evidence_ok=1
  fi
  require_fresh_snapshot "$EVIDENCE_DIR/delete-before.txt" before "$victim_ds" "$RSI230_RUN_STARTED_AT" \
    || evidence_ok=1
  require_fresh_snapshot "$EVIDENCE_DIR/delete-after.txt" after "$victim_ds" "$RSI230_RUN_STARTED_AT" \
    || evidence_ok=1
fi

if [ "$evidence_ok" -ne 0 ]; then
  exit 1
fi
exit "$pytest_status"
