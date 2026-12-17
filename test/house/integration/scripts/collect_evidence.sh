#!/usr/bin/env bash
# Sidecar evidence: SQL plans, sizes, restarts, dataset-scoped delete counts.
# Not called from pytest. Pytest stays HTTP-only.
set -euo pipefail
OUT="${EVIDENCE_DIR:?EVIDENCE_DIR required}"
mkdir -p "$OUT"

sql_doc() {
  docker exec -i rsi230-pg psql -U postgres -d ragflow_doc -v ON_ERROR_STOP=1 "$@"
}

sql_meta() {
  docker exec -i rsi230-pg psql -U postgres -d ragflow -v ON_ERROR_STOP=1 "$@"
}

hex_id() {
  [[ "$1" =~ ^[0-9a-f]{32}$ ]]
}

hex_field() {
  local key="$1" file="$2"
  sed -n "s/.*\"${key}\": *\"\\([0-9a-f]\\{32\\}\\)\".*/\\1/p" "$file" | head -n1
}

s3_object_count() {
  local ds="$1"
  local listing rc err n
  err=$(mktemp)
  set +e
  listing=$(docker exec rsi230-s3 mc ls --recursive "local/owt-ragflow/objects/${ds}/" 2>"$err")
  rc=$?
  set -e
  if [ "$rc" -ne 0 ]; then
    cat "$err" >&2
    rm -f "$err"
    echo "s3 listing failed for objects/${ds}/ (mc ls exit ${rc})" >&2
    return 1
  fi
  rm -f "$err"
  if [ -z "$listing" ]; then
    echo 0
    return 0
  fi
  n=$(printf '%s\n' "$listing" | wc -l | tr -d ' ')
  echo "$n"
}

chunk_counts_sql() {
  local table="$1" ds="$2"
  sql_doc -c "SELECT count(*) AS row_count,
    count(*) FILTER (WHERE q_1536_vec IS NOT NULL) AS vector_nonnull,
    count(*) FILTER (WHERE content_ltks IS NOT NULL AND btrim(content_ltks) <> '') AS content_ltks_nonnull,
    count(*) FILTER (WHERE content_sm_ltks IS NOT NULL AND btrim(content_sm_ltks) <> '') AS content_sm_ltks_nonnull
    FROM \"${table}\" WHERE kb_id = '${ds}';"
}

dump_delete_phase() {
  local phase="$1" ds="$2" tenant="$3"
  local table="ragflow_${tenant}"
  local s3_n captured
  captured=$(date -u +%Y-%m-%dT%H:%M:%SZ)
  echo "## delete phase=${phase} dataset_id=${ds} table=${table}"
  echo "dataset_id=${ds}"
  echo "run_started_at=${RSI230_RUN_STARTED_AT:-}"
  echo "captured_at=${captured}"
  echo "### chunk rows (counts only; vector and tokenised columns non-null; no contents)"
  chunk_counts_sql "$table" "$ds"
  s3_n=$(s3_object_count "$ds")
  echo "s3_prefix=objects/${ds}/"
  echo "s3_object_count=${s3_n}"
}

sql_dump() {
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
  echo "## chunk row sample (counts and column non-null checks, not table names only)"
  sql_doc -Atc "SELECT tablename FROM pg_tables WHERE schemaname='public' AND tablename LIKE 'ragflow_%' ORDER BY 1;" \
    | while IFS= read -r tbl; do
        [[ "$tbl" =~ ^ragflow_[0-9a-f]+$ ]] || continue
        echo "### ${tbl}"
        sql_doc -c "SELECT count(*) AS row_count,
          count(*) FILTER (WHERE q_1536_vec IS NOT NULL) AS vector_nonnull,
          count(*) FILTER (WHERE content_ltks IS NOT NULL AND btrim(content_ltks) <> '') AS content_ltks_nonnull,
          count(*) FILTER (WHERE content_sm_ltks IS NOT NULL AND btrim(content_sm_ltks) <> '') AS content_sm_ltks_nonnull
          FROM \"${tbl}\";"
        sql_doc -c "SELECT kb_id, count(*) AS rows,
          count(*) FILTER (WHERE q_1536_vec IS NOT NULL) AS vector_nonnull,
          count(*) FILTER (WHERE content_ltks IS NOT NULL AND btrim(content_ltks) <> '') AS content_ltks_nonnull
          FROM \"${tbl}\" GROUP BY kb_id ORDER BY kb_id;"
      done
} > "$OUT/sql-evidence.txt" 2>&1
  echo "wrote $OUT/sql-evidence.txt"
}

watch_delete() {
  local victim="$OUT/delete-victim.json"
  local i=0
  while [ ! -f "$victim" ]; do
    i=$((i + 1))
    if [ "$i" -gt 600 ]; then
      echo "watch-delete: no delete-victim.json after 600s" >&2
      exit 1
    fi
    sleep 1
  done
  local ds tenant
  ds=$(hex_field dataset_id "$victim")
  tenant=$(hex_field tenant_id "$victim")
  hex_id "$ds"
  hex_id "$tenant"
  {
    dump_delete_phase before "$ds" "$tenant"
  } | tee "$OUT/delete-before.txt"
  touch "$OUT/delete-before.ready"
  i=0
  while [ ! -f "$OUT/delete-after.request" ]; do
    i=$((i + 1))
    if [ "$i" -gt 120 ]; then
      echo "watch-delete: no delete-after.request after 120s" >&2
      exit 1
    fi
    sleep 1
  done
  sleep 2
  dump_delete_phase after "$ds" "$tenant" | tee "$OUT/delete-after.txt"
  {
    echo
    echo "## comparison (after vs before; counts only)"
    echo "before:"
    grep -E 'row_count|vector_nonnull|content_ltks_nonnull|s3_object_count=' "$OUT/delete-before.txt" || true
    echo "after:"
    grep -E 'row_count|vector_nonnull|content_ltks_nonnull|s3_object_count=' "$OUT/delete-after.txt" || true
  } | tee -a "$OUT/delete-after.txt"
  printf '%s\n' "$ds" > "$OUT/delete-watch.ok"
}

delete_report() {
  echo "## delete evidence (dataset-scoped; counts only)"
  echo
  echo "### saved before snapshot"
  if [ -f "$OUT/delete-before.txt" ]; then
    cat "$OUT/delete-before.txt"
  else
    echo "(no before snapshot at $OUT/delete-before.txt)"
  fi
  echo
  echo "### live after"
  local victim="$OUT/delete-victim.json"
  if [ -f "$victim" ]; then
    local ds tenant
    ds=$(hex_field dataset_id "$victim")
    tenant=$(hex_field tenant_id "$victim")
    if hex_id "$ds" && hex_id "$tenant"; then
      dump_delete_phase after "$ds" "$tenant"
    else
      echo "delete-victim.json missing hex dataset/tenant id"
    fi
  else
    echo "(no $victim)"
  fi
  echo
  echo "### saved after snapshot"
  if [ -f "$OUT/delete-after.txt" ]; then
    cat "$OUT/delete-after.txt"
  fi
}

cmd="${1:-sql}"
case "$cmd" in
  sql) sql_dump ;;
  watch-delete) watch_delete ;;
  delete) delete_report ;;
  *)
    echo "usage: $0 [sql|watch-delete|delete]" >&2
    exit 2
    ;;
esac
