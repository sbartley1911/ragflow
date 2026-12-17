#!/usr/bin/env bash
# Start the RSI-230 Docker stack (RSI-219 replica + Compose). Secrets go into a
# 0600 file and are never printed.
# kind rsi230 was tried on this ticket and failed (inotify); see OpenEngine bad48135.
set -euo pipefail

W="${W:-/home/agent/workspace/rsi230-papirius-20261217}"
export PATH="$W/bin:$PATH"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
STACK="$ROOT/stack"
OUT="${RSI230_OUT:-$W/out}"
SECRET_DIR="$W/secrets"
mkdir -p "$OUT" "$SECRET_DIR" /tmp/rsi230-stub
chmod 700 "$SECRET_DIR"
ENV_FILE="$SECRET_DIR/stack.env"
STACK_KIND_FILE="$OUT/stack-kind.txt"

memory_gate() {
  local avail
  avail=$(free -g | awk '/Mem:/ {print $7}')
  echo "available_gi=$avail"
  [ "${avail:-0}" -ge 20 ]
}

wait_memory() {
  local n=0
  while ! memory_gate; do
    n=$((n + 1))
    if [ "$n" -gt 24 ]; then
      echo "memory gate failed after 4h" >&2
      return 1
    fi
    echo "waiting 10m for 20Gi available (try $n/24)"
    sleep 600
  done
}

gen_secret() {
  openssl rand -hex 24
}

write_env() {
  local pg_host="$1" pg_port="$2" ssl_mode="$3" s3_url="$4" s3_region="$5"
  umask 077
  cat > "$ENV_FILE" <<EOF
POSTGRES_HOST=${pg_host}
POSTGRES_PORT=${pg_port}
POSTGRES_USER=ragflow
POSTGRES_PASSWORD=$(cat "$SECRET_DIR/pg_ragflow")
POSTGRES_DBNAME=ragflow
POSTGRES_SSL_MODE=${ssl_mode}
PGVECTOR_HOST=${pg_host}
PGVECTOR_PORT=${pg_port}
PGVECTOR_USER=ragflow_doc
PGVECTOR_PASSWORD=$(cat "$SECRET_DIR/pg_ragflow_doc")
PGVECTOR_DBNAME=ragflow_doc
PGVECTOR_SSL_MODE=${ssl_mode}
REDIS_PASSWORD=$(cat "$SECRET_DIR/kvrocks")
NATS_HOST=nats
NATS_PORT=4222
RAGFLOW_S3_ACCESS_KEY=$(cat "$SECRET_DIR/s3_access")
RAGFLOW_S3_SECRET_KEY=$(cat "$SECRET_DIR/s3_secret")
RAGFLOW_S3_ENDPOINT_URL=${s3_url}
RAGFLOW_S3_REGION=${s3_region}
STACK_ENV_FILE=${ENV_FILE}
STUB_LOG_DIR=/tmp/rsi230-stub
EOF
}

ensure_secrets() {
  [ -f "$SECRET_DIR/pg_ragflow" ] || gen_secret > "$SECRET_DIR/pg_ragflow"
  [ -f "$SECRET_DIR/pg_ragflow_doc" ] || gen_secret > "$SECRET_DIR/pg_ragflow_doc"
  [ -f "$SECRET_DIR/kvrocks" ] || gen_secret > "$SECRET_DIR/kvrocks"
  [ -f "$SECRET_DIR/s3_access" ] || gen_secret > "$SECRET_DIR/s3_access"
  [ -f "$SECRET_DIR/s3_secret" ] || gen_secret > "$SECRET_DIR/s3_secret"
  chmod 600 "$SECRET_DIR"/*
}

start_s3() {
  # Garage v2.6.0 does not extract here (archive/tar: insecure file path).
  # Official minio/minio is denied. House image uses pgsty/silo.
  # storage/s3.go never sets UsePathStyle (BUG-246); MINIO_DOMAIN plus the
  # bucket.endpoint alias make virtual-hosted URLs work.
  echo "Garage not used; silo stand-in (see out/garage-pull.err on the ticket)" > "$OUT/s3-backend.txt"
  local silo="pgsty/silo:RELEASE.2026-08-06T00-00-00Z@sha256:29a498b24669cae1fed11c1a2fb2b3d73c68829a0a9c0b14e71b386671d38fac"
  docker rm -f rsi230-s3 >/dev/null 2>&1 || true
  docker run -d --name rsi230-s3 --network rsi230 \
    --network-alias rsi230-s3 --network-alias owt-ragflow.rsi230-s3 \
    -e MINIO_ROOT_USER="$(cat "$SECRET_DIR/s3_access")" \
    -e MINIO_ROOT_PASSWORD="$(cat "$SECRET_DIR/s3_secret")" \
    -e MINIO_DOMAIN=rsi230-s3 \
    -p 19000:9000 \
    "$silo" server /data --console-address :9001 >/dev/null
  sleep 3
  docker exec rsi230-s3 mc alias set local http://127.0.0.1:9000 \
    "$(cat "$SECRET_DIR/s3_access")" "$(cat "$SECRET_DIR/s3_secret")" >/dev/null
  docker exec rsi230-s3 mc mb -p local/owt-ragflow >/dev/null
  {
    echo "silo_image=$silo"
    echo "s3_url=http://rsi230-s3:9000"
    echo "workaround=MINIO_DOMAIN=rsi230-s3 and network alias owt-ragflow.rsi230-s3"
  } >> "$OUT/s3-backend.txt"
  echo "http://rsi230-s3:9000 minio"
}

start_replica() {
  local replica_src="$W/src/ragflow/test/replica"
  if ! docker image inspect ragflow-pg-replica:18 >/dev/null 2>&1; then
    docker build -t ragflow-pg-replica:18 "$replica_src"
  fi
  docker rm -f rsi230-pg >/dev/null 2>&1 || true
  docker run -d --name rsi230-pg --network rsi230 \
    -e POSTGRES_PASSWORD="$(cat "$SECRET_DIR/pg_ragflow")" \
    -p 15432:5432 \
    ragflow-pg-replica:18 \
    -c shared_preload_libraries=pg_textsearch,pg_stat_statements \
    -c pg_stat_statements.track=all
  for _ in $(seq 1 60); do
    docker exec rsi230-pg pg_isready -U postgres && break
    sleep 2
  done
  docker exec -i rsi230-pg psql -U postgres -v ON_ERROR_STOP=1 <<SQL
CREATE USER ragflow WITH PASSWORD '$(cat "$SECRET_DIR/pg_ragflow")';
CREATE USER ragflow_doc WITH PASSWORD '$(cat "$SECRET_DIR/pg_ragflow_doc")';
CREATE DATABASE ragflow OWNER ragflow;
CREATE DATABASE ragflow_doc OWNER ragflow_doc;
SQL
  for db in ragflow ragflow_doc; do
    docker exec -i rsi230-pg psql -U postgres -d "$db" -v ON_ERROR_STOP=1 <<'SQL'
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_textsearch;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS unaccent;
CREATE EXTENSION IF NOT EXISTS btree_gin;
CREATE EXTENSION IF NOT EXISTS pg_stat_statements;
SQL
  done
}

main() {
  wait_memory
  ensure_secrets
  docker network create rsi230 >/dev/null 2>&1 || true
  local s3_url s3_region
  start_s3 >/dev/null
  s3_url="http://rsi230-s3:9000"
  s3_region="us-east-1"
  start_replica
  echo docker-replica > "$STACK_KIND_FILE"
  write_env rsi230-pg 5432 disable "$s3_url" "$s3_region"
  export STACK_ENV_FILE="$ENV_FILE"
  export STUB_LOG_DIR=/tmp/rsi230-stub
  docker compose -f "$STACK/docker-compose.yaml" --env-file "$ENV_FILE" up -d
  # Bound restart used by pytest test_j. run.sh also exports this for the
  # documented full run; an unset value there is a test failure, not a skip.
  echo "docker restart rsi230-ragflow" > "$OUT/ragflow-restart-cmd"
  echo "RAGFLOW_API_URL=http://127.0.0.1:19380"
  echo "RAGFLOW_RESTART_CMD=docker restart rsi230-ragflow"
  echo "stack started kind=$(cat "$STACK_KIND_FILE")"
}

main "$@"
