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

cd "$ROOT"
uv sync --frozen
uv run pytest -vv --tb=short | tee "$EVIDENCE_DIR/pytest-run${RSI230_RUN_ID}.log"
exit "${PIPESTATUS[0]}"
