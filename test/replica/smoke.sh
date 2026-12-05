#!/bin/sh
set -eu

container=${1:-ragflow-pg-replica}

docker exec -i "$container" psql -U postgres -d postgres -v ON_ERROR_STOP=1 <<'SQL'
CREATE EXTENSION IF NOT EXISTS vector;
CREATE EXTENSION IF NOT EXISTS pg_textsearch;
CREATE EXTENSION IF NOT EXISTS pg_trgm;
CREATE EXTENSION IF NOT EXISTS unaccent;
CREATE EXTENSION IF NOT EXISTS btree_gin;

CREATE TABLE smoke_chunks (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, body text, embedding vector(3));
INSERT INTO smoke_chunks (body, embedding) VALUES
  ('orange apple', '[1,0,0]'),
  ('banana pear', '[0,1,0]'),
  ('orange citrus', '[0.9,0.1,0]');
CREATE INDEX smoke_embedding_hnsw ON smoke_chunks USING hnsw (embedding vector_cosine_ops);
CREATE INDEX smoke_body_bm25 ON smoke_chunks USING bm25 (body) WITH (text_config='simple');

SET enable_seqscan=off;
EXPLAIN SELECT id, body FROM smoke_chunks ORDER BY embedding <=> '[1,0,0]'::vector LIMIT 2;
EXPLAIN SELECT id, body FROM smoke_chunks ORDER BY body <@> to_bm25query('orange', 'smoke_body_bm25') LIMIT 2;
SELECT id, body FROM smoke_chunks ORDER BY embedding <=> '[1,0,0]'::vector LIMIT 2;
SELECT id, body FROM smoke_chunks ORDER BY body <@> to_bm25query('orange', 'smoke_body_bm25') LIMIT 2;
SQL
