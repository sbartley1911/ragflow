# RSI-230 Docker stack

This directory is the stack that produced the passing pytest runs: the RSI-219
replica image, Compose for RAGFlow (`house-ragflow:34125dfa-sbx`), Kvrocks,
NATS, the S3 stand-in, and the embedding/rerank stubs.

A kind cluster (`rsi230`, RSI-221 manifests) was tried in the same sandbox and
failed because host `fs.inotify.max_user_instances=128` could not be raised
while RSI-228 already held three kind nodes. Evidence is on OpenEngine
`bad48135` / Linear RSI-230. Those manifests are not in this tree.

## S3

RAGFlow uses `general.storage_engine: s3` (RSI-225). Garage v2.6.0 would not
extract in this Docker (`archive/tar: insecure file path`). The stand-in is
`pgsty/silo` by digest (MinIO-compatible). Virtual-hosted URLs need
`MINIO_DOMAIN` plus a `<bucket>.<host>` alias until BUG-246.

## Start

`../scripts/start-stack.sh` generates secrets (never printed), starts the
replica, the S3 container, and Compose.
