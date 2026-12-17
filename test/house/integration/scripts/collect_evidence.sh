#!/usr/bin/env bash
# Sidecar evidence: SQL plans, sizes, restarts. Not called from pytest.
set -euo pipefail
OUT="${EVIDENCE_DIR:?EVIDENCE_DIR required}"
mkdir -p "$OUT"

sql_doc() {
  docker exec -i rsi230-pg psql -U postgres -d ragflow_doc -v ON_ERROR_STOP=1 "$@"
}

sql_meta() {
  docker exec -i rsi230-pg psql -U postgres -d ragflow -v ON_ERROR_STOP=1 "$@"
}

{
  echo "## timestamps"
  date -u +%Y-%m-%dT%H:%M:%SZ
  echo
  echo "## docker restart / oom"
  docker inspect --format '{{.Name}} restart={{.RestartCount}} oom={{.State.OOMKilled}} status={{.State.Status}}' \
    rsi230-ragflow rsi230-kvrocks rsi230-nats rsi230-embed rsi230-rerank rsi230-s3 rsi230-pg 2>/dev/null || true
  echo
  echo "## ragflow memory"
  docker stats --no-stream --format '{{.Name}} {{.MemUsage}} {{.MemPerc}}' rsi230-ragflow || true
  echo
  echo "## pg_stat_statements (doc db) — BM25 / KNN / hybrid"
  sql_doc -c "SELECT LEFT(query, 500) AS query, calls, total_exec_time, mean_exec_time FROM pg_stat_statements WHERE query ILIKE '%to_bm25query%' OR query ILIKE '%<@>%' OR query ILIKE '%<=>%' OR query ILIKE '%bm25%' OR query ILIKE '%iterative_scan%' OR query ILIKE '%hnsw%' ORDER BY calls DESC LIMIT 60;" || true
  echo
  echo "## pg_stat_statements counts by operator"
  sql_doc -c "SELECT COUNT(*) FILTER (WHERE query ILIKE '%to_bm25query%') AS bm25_to_bm25query, COUNT(*) FILTER (WHERE query ILIKE '%<@>%') AS bm25_op, COUNT(*) FILTER (WHERE query ILIKE '%<=>%') AS knn_cosine FROM pg_stat_statements;" || true
  echo
  echo "## SET LOCAL / GUCs"
  sql_doc -c "SELECT LEFT(query, 200), calls FROM pg_stat_statements WHERE query ILIKE '%iterative_scan%';" || true
  echo
  echo "## relation sizes (doc)"
  sql_doc -c "SELECT n.nspname, c.relname, pg_size_pretty(pg_total_relation_size(c.oid)) AS total, pg_size_pretty(pg_relation_size(c.oid)) AS heap, pg_size_pretty(pg_indexes_size(c.oid)) AS indexes FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname NOT IN ('pg_catalog','information_schema') AND c.relkind IN ('r','i','m') ORDER BY pg_total_relation_size(c.oid) DESC LIMIT 40;" || true
  echo
  echo "## database sizes"
  sql_meta -c "SELECT datname, pg_size_pretty(pg_database_size(datname)) FROM pg_database WHERE datname IN ('ragflow','ragflow_doc','postgres');" || true
  echo
  echo "## chunk row sample (vectors + tokenised columns)"
  sql_doc -c "SELECT table_name FROM information_schema.tables WHERE table_schema='public' AND table_name LIKE 'ragflow_%' ORDER BY 1;" || true
} > "$OUT/sql-evidence.txt" 2>&1

echo "wrote $OUT/sql-evidence.txt"
