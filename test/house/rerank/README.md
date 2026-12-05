# RSI-224 rerank spike

The selected RAGFlow provider is **LocalAI**. Set its instance base URL to
`http://litellm.litellm.svc:4000`, model name to `cohere-rerank-3.5`, and API
key to RAGFlow's own LiteLLM virtual key. LocalAI appends `/rerank`, sends
`Authorization: Bearer <key>` with `model`, `query`, `documents`, and `top_n`,
and reads `results[].index` and `results[].relevance_score`. The model name is
custom: it does not need to appear in `conf/models/localai.json`.

## Reading at the upstream pin

The source pin is `ebb71552a2653d5c9719d1348037e15efe853b80`. At the
merged house head, the following paths have the same rerank behavior.

| Provider | URL from custom base URL | Request and response |
| --- | --- | --- |
| Cohere | `base/v2/rerank` (`cohere.go:467-474`, `conf/models/cohere.json:11`) | Bearer auth; JSON `model`, `query`, `documents`, `top_n`; reads `results[].index` and `relevance_score` (`cohere.go:479-523`). |
| Jina | `base/rerank` (`jina.go:552-556`, `conf/models/jina.json:11`) | Bearer auth; same four JSON fields; reads `results[].index` and `relevance_score` (`jina.go:564-615`). |
| LocalAI | `base/rerank` (`localai.go:258-262`, `conf/models/localai.json:7`) | Bearer auth when a key is set; same four JSON fields; reads `results[].index` and `relevance_score` (`localai.go:264-321`). |
| RAGcon | `base/rerank` (`ragcon.go:219-224`, `conf/models/ragcon.json:10`) | Bearer auth; same four JSON fields; reads `results[].index` and `relevance_score` (`ragcon.go:227-281`). |

`BaseModel.GetBaseURL` takes the instance override (`base_model.go:325-328`),
and `ModelFactory` passes the instance's `extra.base_url` into `APIConfig`
(`internal/service/model_factory.go:770-792`). The HTTP API accepts
`base_url` and a custom model in `POST /api/v1/providers/:provider/instances`
(`internal/handler/providers.go:414-493`). The test proves both through that
API, then calls `/api/v1/rerank` and `/api/v1/retrieval`.

## Local check

Run the merged house RAGFlow API and admin servers on a disposable PostgreSQL
metadata database with `DOC_ENGINE=pgvector`, the local PostgreSQL replica,
and the sandbox `preflight` Kvrocks, MinIO, and NATS services. Set
`RAGFLOW_API_URL=http://127.0.0.1:9380` and
`RAGFLOW_TEST_PG_CONTAINER=ragflow-pg-replica`, then run `uv run pytest` in
this directory. The test creates a disposable user and dataset through the
RAGFlow HTTP API, creates its chunk store through that API, inserts two local
test rows with `docker exec ... psql`, and makes a retrieval with rerank. Its
stub records and asserts the exact `/rerank` path, bearer header and JSON body.

The optional second test uses LiteLLM 1.93.0 in this sandbox from
`ghcr.io/berriai/litellm@sha256:a1745e629abfb17d434426ff48b115f54f4f4c4a0f5af241de569e93c63c411e`.
Configure one local LiteLLM model named `cohere-rerank-3.5` with
`model: cohere/rerank-v3.5`, `api_base` pointing to a local Cohere-shaped stub,
and a disposable local master key. Set `RAGFLOW_TEST_LITELLM_URL` to the
container's published base URL and `RAGFLOW_TEST_LITELLM_KEY` to that local
key, then run `uv run pytest`. The test confirms that RAGFlow parses the
LiteLLM response. The local stub is the only model backend; no paid API is
called. Without those two variables the LiteLLM test skips.

In the sandbox run, `uv run pytest -q` passed both tests. The real Bedrock
call, production virtual key, IAM grant, and production network path remain
unproven until deployment. RSI-227 supplies the LiteLLM model entry; RSI-234
checks the first Bedrock call under the separate production go.
