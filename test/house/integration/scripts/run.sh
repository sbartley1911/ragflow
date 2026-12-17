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
mkdir -p "$(dirname "$STUB_CALL_LOG")"
if [ -w "$STUB_CALL_LOG" ] || [ ! -e "$STUB_CALL_LOG" ]; then
  : > "$STUB_CALL_LOG"
fi

cd "$ROOT"
uv sync --frozen

# Dataset-scoped SQL/S3 snapshot around test_k. Pytest itself stays HTTP-only.
"$ROOT/scripts/collect_evidence.sh" watch-delete >"$EVIDENCE_DIR/delete-watch.log" 2>&1 &
WATCH_PID=$!
cleanup() { kill "$WATCH_PID" 2>/dev/null || true; }
trap cleanup EXIT

set +e
uv run pytest -vv --tb=short | tee "$EVIDENCE_DIR/pytest-run${RSI230_RUN_ID}.log"
status="${PIPESTATUS[0]}"
set -e
for _ in $(seq 1 20); do
  if [ -f "$EVIDENCE_DIR/delete-after.txt" ]; then
    break
  fi
  sleep 0.5
done
kill "$WATCH_PID" 2>/dev/null || true
wait "$WATCH_PID" 2>/dev/null || true
trap - EXIT
exit "$status"
