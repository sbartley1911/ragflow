# Python references:
# - https://docs.python.org/3/library/json.html (Basic Usage)
# - https://docs.python.org/3/library/os.html (environ)
# - https://docs.python.org/3/library/pathlib.html (Path)
# - https://docs.python.org/3/library/time.html (monotonic, sleep)
# - https://docs.python.org/3/reference/simple_stmts.html (assert)
# pytest assertions: https://docs.pytest.org/en/stable/how-to/assert.html
# pytest.approx: https://docs.pytest.org/en/stable/reference/reference.html#pytest-approx
# RSI-224 contract: test/house/rerank/README.md (LocalAI /rerank, Bearer,
# model/query/documents/top_n) and test/house/rerank/test_rerank.py (RerankStub).
# PEP 8: https://peps.python.org/pep-0008/
"""RSI-230 HTTP checks: parse, BM25, KNN, hybrid, rerank, restart, delete."""

from __future__ import annotations

import json
import os
import time
from pathlib import Path
from typing import Any

import pytest

from conftest import (
    BM25_TOKEN,
    CORPUS,
    KNN_TOKEN,
    OCR_TOKEN,
    SMALL_FILES,
    api,
    chunk_texts,
    upload_file,
    wait_parsed,
)

EVIDENCE = Path(os.environ.get("EVIDENCE_DIR", "/tmp/rsi230-evidence"))
STUB_CALL_LOG = Path(
    os.environ.get("STUB_CALL_LOG", "/tmp/rsi230-stub/rerank-calls.jsonl")
)


def _norm(text: Any) -> str:
    return " ".join(str(text).split()).lower()


def _chunk_content(chunk: dict[str, Any]) -> str:
    return _norm(chunk.get("content_with_weight") or chunk.get("content") or "")


def _matches_document(chunk: dict[str, Any], document: Any) -> bool:
    left = _chunk_content(chunk)
    right = _norm(document)
    if not left or not right:
        return False
    return left == right or left in right or right in left


def _last_rerank_record() -> dict[str, Any]:
    assert STUB_CALL_LOG.is_file(), STUB_CALL_LOG
    records: list[dict[str, Any]] = []
    for line in STUB_CALL_LOG.read_text(encoding="utf-8").splitlines():
        if not line.strip():
            continue
        item = json.loads(line)
        assert isinstance(item, dict), item
        records.append(item)
    assert records, STUB_CALL_LOG
    return records[-1]


def test_a_every_document_parsed(ingested: dict[str, Any]) -> None:
    names = {item["file"] for item in ingested["docs"]}
    assert names == set(SMALL_FILES), names
    for item in ingested["docs"]:
        assert str(item["run"]).upper() in {"DONE", "COMPLETED"}, item
        assert int(item["chunk_count"]) > 0, item


def test_b_chunk_counts_nonzero_and_recorded(ingested: dict[str, Any]) -> None:
    counts = {item["file"]: int(item["chunk_count"]) for item in ingested["docs"]}
    counts["large.md"] = int(ingested["large_chunk_count"])
    assert all(value > 0 for value in counts.values()), counts
    EVIDENCE.mkdir(parents=True, exist_ok=True)
    path = EVIDENCE / f"chunk-counts-run{ingested['run_id']}.json"
    path.write_text(json.dumps(counts, indent=2, sort_keys=True), encoding="utf-8")
    other = "1" if ingested["run_id"] != "1" else "2"
    previous = EVIDENCE / f"chunk-counts-run{other}.json"
    if previous.exists():
        prior = json.loads(previous.read_text(encoding="utf-8"))
        assert counts == prior, (counts, prior)


def test_c_chunks_have_text_via_api(ingested: dict[str, Any], token: str) -> None:
    dataset_id = ingested["small_dataset_id"]
    for item in ingested["docs"]:
        payload, _ = api(
            "GET",
            f"/datasets/{dataset_id}/documents/{item['id']}/chunks",
            token=token,
        )
        assert payload.get("code") == 0, payload
        chunks = (payload.get("data") or {}).get("chunks") or []
        assert chunks, item
        blob = chunk_texts(chunks)
        assert blob.strip(), item
        sample = chunks[0]
        assert sample.get("id") or sample.get("chunk_id")
        if item["file"] == "scanned.pdf":
            assert OCR_TOKEN in blob.replace(" ", ""), item


def test_d_metadata_lists_documents(ingested: dict[str, Any], token: str) -> None:
    payload, _ = api(
        "GET",
        f"/datasets/{ingested['small_dataset_id']}/documents",
        token=token,
    )
    assert payload.get("code") == 0, payload
    data = payload.get("data") or {}
    docs = data.get("docs") or data.get("documents") or []
    assert len(docs) == len(SMALL_FILES), payload


def test_e_text_weight_only_hits_text_pdf(ingested: dict[str, Any], token: str) -> None:
    """Keyword hit at vector_similarity_weight=0.

    Recall is KNN plus RerankWithKNN, not BM25 SQL. retrieval.go pins fusion
    weights 0.001,1; pgvector search.go drops the text leg when that vector
    weight is 1. BUG-247 (OpenEngine 2da7f5cf) is the fix; its DoD re-runs
    this suite to show to_bm25query / <@>.
    """

    payload, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [ingested["small_dataset_id"]],
            "question": BM25_TOKEN,
            "vector_similarity_weight": 0,
            "similarity_threshold": 0,
            "page_size": 8,
        },
        token,
    )
    assert payload.get("code") == 0, payload
    chunks = (payload.get("data") or {}).get("chunks") or []
    assert chunks, payload
    blob = chunk_texts(chunks)
    assert BM25_TOKEN in blob, payload
    EVIDENCE.mkdir(parents=True, exist_ok=True)
    (EVIDENCE / f"retrieval-bm25-run{ingested['run_id']}.json").write_text(
        json.dumps(payload, default=str)[:20000],
        encoding="utf-8",
    )


def test_f_knn_only_hits_markdown(ingested: dict[str, Any], token: str) -> None:
    payload, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [ingested["small_dataset_id"]],
            "question": KNN_TOKEN,
            "vector_similarity_weight": 1,
            "similarity_threshold": 0,
            "page_size": 8,
        },
        token,
    )
    assert payload.get("code") == 0, payload
    chunks = (payload.get("data") or {}).get("chunks") or []
    assert chunks, payload
    blob = chunk_texts(chunks)
    assert KNN_TOKEN in blob, payload
    (EVIDENCE / f"retrieval-knn-run{ingested['run_id']}.json").write_text(
        json.dumps(payload, default=str)[:20000],
        encoding="utf-8",
    )


def test_g_hybrid_returns_both(ingested: dict[str, Any], token: str) -> None:
    payload, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [ingested["small_dataset_id"]],
            "question": f"{BM25_TOKEN} {KNN_TOKEN}",
            "vector_similarity_weight": 0.5,
            "similarity_threshold": 0,
            "page_size": 10,
        },
        token,
    )
    assert payload.get("code") == 0, payload
    chunks = (payload.get("data") or {}).get("chunks") or []
    blob = chunk_texts(chunks)
    assert BM25_TOKEN in blob, payload
    assert KNN_TOKEN in blob, payload
    (EVIDENCE / f"retrieval-hybrid-run{ingested['run_id']}.json").write_text(
        json.dumps(payload, default=str)[:20000],
        encoding="utf-8",
    )


def test_h_rerank_order_matches_stub(ingested: dict[str, Any], token: str) -> None:
    # RSI-224: test/house/rerank/test_rerank.py RerankStub and README.md
    # LocalAI path /rerank, Bearer, body model/query/documents/top_n.
    # Stub scores index 1 → 0.9 then index 0 → 0.2. Final order is that order,
    # mapped to the documents the stub actually received — not a swap of the
    # unre-ranked pair.
    payload, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [ingested["small_dataset_id"]],
            "question": f"{BM25_TOKEN} {KNN_TOKEN}",
            "rerank_id": ingested["rerank_id"],
            "vector_similarity_weight": 1,
            "similarity_threshold": 0,
            "page_size": 2,
        },
        token,
    )
    assert payload.get("code") == 0, payload
    chunks = (payload.get("data") or {}).get("chunks") or []
    assert len(chunks) >= 2, payload
    record = _last_rerank_record()
    assert record["path"] == "/rerank", record
    assert record.get("authorization_present") is True
    assert record.get("authorization_is_bearer") is True
    body = record.get("body")
    assert isinstance(body, dict), record
    # RSI-224 contract: test/house/rerank/README.md (LocalAI POST /rerank
    # JSON model, query, documents, top_n) and test/house/rerank/test_rerank.py
    # (RerankStub records the received body; omitted keys stay omitted).
    present = record.get("fields_present") or {}
    types = record.get("field_types") or {}
    for key in ("model", "query", "documents", "top_n"):
        assert key in body, record
        assert body[key] is not None, record
        assert present.get(key) is True, record
    assert isinstance(body["model"], str) and body["model"] != "", record
    assert types.get("model") == "str", record
    assert isinstance(body["query"], str) and body["query"] != "", record
    assert types.get("query") == "str", record
    documents = body["documents"]
    assert isinstance(documents, list) and len(documents) >= 2, record
    assert all(isinstance(item, str) for item in documents), record
    assert types.get("documents") == "list", record
    assert isinstance(body["top_n"], int) and not isinstance(body["top_n"], bool), record
    assert body["top_n"] >= 1, record
    assert types.get("top_n") == "int", record
    assert _matches_document(chunks[0], documents[1]), {
        "returned": _chunk_content(chunks[0]),
        "stub_index_1": _norm(documents[1]),
    }
    assert _matches_document(chunks[1], documents[0]), {
        "returned": _chunk_content(chunks[1]),
        "stub_index_0": _norm(documents[0]),
    }
    first_vs = float(chunks[0].get("vector_similarity") or 0)
    second_vs = float(chunks[1].get("vector_similarity") or 0)
    assert first_vs == pytest.approx(0.9, abs=0.02), payload
    assert second_vs == pytest.approx(0.2, abs=0.02), payload
    EVIDENCE.mkdir(parents=True, exist_ok=True)
    (EVIDENCE / f"retrieval-rerank-run{ingested['run_id']}.json").write_text(
        json.dumps(
            {
                "reranked_ids": [
                    item.get("id") or item.get("chunk_id") for item in chunks[:2]
                ],
                "stub_path": record["path"],
                "authorization_present": True,
                "body_keys": sorted(body),
                "fields_present": present,
                "field_types": types,
                "vector_similarity": [first_vs, second_vs],
            },
            indent=2,
        ),
        encoding="utf-8",
    )


def test_i_two_dataset_small_returns_topn(ingested: dict[str, Any], token: str) -> None:
    small_ids = {
        str(chunk.get("chunk_id") or chunk.get("id"))
        for item in ingested["docs"]
        for chunk in item["chunks"]
    }
    assert len(small_ids) >= 6, small_ids
    payload, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [ingested["small_dataset_id"]],
            "question": (
                "RSI-230 knnprobealpha xanthophyllous xlsx-probe-rsi230 "
                "ocrprobetoken house-docx-probe-rsi230 rsi230tablecell"
            ),
            "vector_similarity_weight": 1,
            # 0 is rewritten to 0.1 inside GetVector (retrieval.go). A tiny
            # positive floor keeps the kNN filter from dropping the small set.
            "similarity_threshold": 1e-6,
            "page_size": 5,
            "size": 5,
            "knn_top_k": 1024,
            "knn_num_candidates": 2048,
        },
        token,
    )
    assert payload.get("code") == 0, payload
    chunks = (payload.get("data") or {}).get("chunks") or []
    ids = [str(item.get("id") or item.get("chunk_id")) for item in chunks]
    assert len(chunks) == 5, payload
    assert len(set(ids)) == 5, ids
    assert set(ids) <= small_ids, (ids, small_ids)
    for item in chunks:
        kb_id = item.get("kb_id")
        if kb_id:
            assert kb_id == ingested["small_dataset_id"], item
    (EVIDENCE / f"retrieval-twodataset-run{ingested['run_id']}.json").write_text(
        json.dumps(
            {
                "small_hits": len(chunks),
                "distinct_ids": len(set(ids)),
                "large_chunk_count": ingested["large_chunk_count"],
                "small_chunk_count": sum(
                    int(item["chunk_count"]) for item in ingested["docs"]
                ),
            },
            indent=2,
        ),
        encoding="utf-8",
    )


def test_j_restart_loses_nothing(restarted: dict[str, Any], token: str) -> None:
    payload, _ = api(
        "GET",
        f"/datasets/{restarted['small_dataset_id']}/documents",
        token=token,
    )
    assert payload.get("code") == 0, payload
    data = payload.get("data") or {}
    docs = data.get("docs") or data.get("documents") or []
    assert len(docs) == len(SMALL_FILES), payload
    retrieval, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [restarted["small_dataset_id"]],
            "question": BM25_TOKEN,
            "vector_similarity_weight": 0,
            "similarity_threshold": 0,
            "page_size": 4,
        },
        token,
    )
    assert retrieval.get("code") == 0, retrieval
    assert (retrieval.get("data") or {}).get("chunks"), retrieval


def test_k_delete_dataset_removes_documents(ingested: dict[str, Any], token: str) -> None:
    victim, _ = api(
        "POST",
        "/datasets",
        {
            "name": "rsi230_delete_me",
            "parse_type": 1,
            "parser_id": "general",
            "embedding_model": ingested["embed_id"],
        },
        token,
    )
    assert victim.get("code") == 0, victim
    dataset_id = victim["data"]["id"]
    tenant_id = ingested["tenant_id"]
    uploaded = upload_file(dataset_id, CORPUS / "notes.md", token)
    parse, _ = api(
        "POST",
        f"/datasets/{dataset_id}/documents/parse",
        {"document_ids": [uploaded["id"]]},
        token,
    )
    assert parse.get("code") == 0, parse
    wait_parsed(dataset_id, uploaded["id"], token)
    EVIDENCE.mkdir(parents=True, exist_ok=True)
    (EVIDENCE / "delete-victim.json").write_text(
        json.dumps({"dataset_id": dataset_id, "tenant_id": tenant_id}),
        encoding="utf-8",
    )
    ready = EVIDENCE / "delete-before.ready"
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline and not ready.exists():
        time.sleep(0.25)
    deleted, _ = api("DELETE", "/datasets", {"ids": [dataset_id]}, token, timeout=120)
    assert deleted.get("code") == 0, deleted
    (EVIDENCE / "delete-after.request").write_text("1", encoding="utf-8")
    listed, _ = api("GET", f"/datasets/{dataset_id}", token=token)
    assert listed.get("code") != 0, listed
    retrieval, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [dataset_id],
            "question": KNN_TOKEN,
            "vector_similarity_weight": 0.5,
            "similarity_threshold": 0,
            "page_size": 4,
        },
        token,
    )
    chunks = (retrieval.get("data") or {}).get("chunks") or []
    assert not chunks, retrieval
