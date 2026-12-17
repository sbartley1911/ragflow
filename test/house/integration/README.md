# RSI-230 house integration test

One command, from a checkout that already has the stack running:

```sh
./test/house/integration/scripts/run.sh
```

That documented run exports `RAGFLOW_RESTART_CMD` (default
`docker restart rsi230-ragflow`) for the Compose stack
`scripts/start-stack.sh` starts. An unset command is a test failure, not a
skip. The restart subprocess is bounded by the 300s readiness deadline.

`uv run pytest` in this directory is the same HTTP suite, but without
`RAGFLOW_RESTART_CMD` the restart test fails. Pytest talks to RAGFlow only
over HTTP (`/api/v1`). SQL plans, index sizes, S3 object counts and
dataset-scoped delete evidence are collected by `scripts/collect_evidence.sh`
(`sql` or `delete`), not by pytest.

## RAGFLOW_RESTART_CMD

- Set by `scripts/run.sh` and recorded by `scripts/start-stack.sh` for the
  `rsi230-ragflow` container.
- Override if the stack uses a different restart command.
- `conftest.py` fails the suite when it is unset, and `subprocess.run` uses
  `timeout` so a hung restart cannot outlast the readiness deadline.

## Corpus (CC0-1.0, original house text)

See `corpus/LICENSES.md`. Files: text PDF, scanned PDF, table PDF, DOCX, XLSX,
Markdown, plus `large.md` for the two-dataset case.

## Stubs

- `stubs/embedding_server.py`: OpenAI-compatible `/embeddings`, 1,536-d vectors.
- `stubs/rerank_server.py`: RSI-224 LocalAI `/rerank` stub (index 1 then 0).

No paid model API is called.

## Stack

Docker Compose plus the RSI-219 replica image. See `stack/README.md`. A kind
cluster `rsi230` was tried in this ticket and failed (`fs.inotify.max_user_instances=128`
with concurrent RSI-228); evidence is on OpenEngine `bad48135`.

## Does not prove

- Real embedding model, Bedrock rerank, AWS S3, Garage, backups, decision-point-6 corpus size
- Path-style S3 addressing (BUG-246)
- BM25 SQL (`to_bm25query` / `<@>`) at retrieval time (BUG-247). `test_e_text_weight_only_hits_text_pdf` is KNN recall plus RerankWithKNN until that bug is fixed.
