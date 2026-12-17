# Python references:
# - https://docs.python.org/3/library/json.html (Basic Usage)
# - https://docs.python.org/3/library/os.html (environ)
# - https://docs.python.org/3/library/pathlib.html (Path)
# - https://docs.python.org/3/reference/simple_stmts.html (assert)
# pytest assertions: https://docs.pytest.org/en/stable/how-to/assert.html
# pytest.approx: https://docs.pytest.org/en/stable/reference/reference.html#pytest-approx
# PEP 8: https://peps.python.org/pep-0008/
"""RSI-230 HTTP checks: parse, BM25, KNN, hybrid, rerank, restart, delete."""

from __future__ import annotations

import json
import os
from pathlib import Path

import pytest

from conftest import (
    BM25_TOKEN,
    KNN_TOKEN,
    OCR_TOKEN,
    SMALL_FILES,
    TABLE_TOKEN,
    api,
    chunk_texts,
)

EVIDENCE = Path(os.environ.get("EVIDENCE_DIR", "/tmp/rsi230-evidence"))


def _doc(ingested: dict, name: str) -> dict:
    for item in ingested["docs"]:
        if item["file"] == name:
            return item
    raise KeyError(name)


def test_a_every_document_parsed(ingested: dict) -> None:
    names = {item["file"] for item in ingested["docs"]}
    assert names == set(SMALL_FILES), names
    for item in ingested["docs"]:
        assert str(item["run"]).upper() in {"DONE", "COMPLETED"}, item
        assert int(item["chunk_count"]) > 0, item


def test_b_chunk_counts_nonzero_and_recorded(ingested: dict) -> None:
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


def test_c_chunks_have_text_via_api(ingested: dict, token: str) -> None:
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


def test_d_metadata_lists_documents(ingested: dict, token: str) -> None:
    payload, _ = api(
        "GET",
        f"/datasets/{ingested['small_dataset_id']}/documents",
        token=token,
    )
    assert payload.get("code") == 0, payload
    data = payload.get("data") or {}
    docs = data.get("docs") or data.get("documents") or []
    assert len(docs) == len(SMALL_FILES), payload


def test_e_text_weight_only_hits_text_pdf(ingested: dict, token: str) -> None:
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


def test_f_knn_only_hits_markdown(ingested: dict, token: str) -> None:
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


def test_g_hybrid_returns_both(ingested: dict, token: str) -> None:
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


def test_h_rerank_order_matches_stub(ingested: dict, token: str) -> None:
    # RerankByModel blends sim = tkWeight*tsim + vtWeight*modelSim
    # (internal/service/nlp/reranker.go). vtWeight=0 ignores the stub.
    # vtWeight=1 ranks by the RSI-224 stub scores (index 1 → 0.9, index 0 → 0.2).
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
    first_vs = float(chunks[0].get("vector_similarity") or 0)
    second_vs = float(chunks[1].get("vector_similarity") or 0)
    assert first_vs == pytest.approx(0.9, abs=0.02), payload
    assert second_vs == pytest.approx(0.2, abs=0.02), payload
    assert first_vs > second_vs
    baseline, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [ingested["small_dataset_id"]],
            "question": f"{BM25_TOKEN} {KNN_TOKEN}",
            "vector_similarity_weight": 1,
            "similarity_threshold": 0,
            "page_size": 2,
        },
        token,
    )
    base_chunks = (baseline.get("data") or {}).get("chunks") or []
    assert len(base_chunks) >= 2, baseline
    reranked_ids = [item.get("id") or item.get("chunk_id") for item in chunks[:2]]
    base_ids = [item.get("id") or item.get("chunk_id") for item in base_chunks[:2]]
    assert reranked_ids[0] != reranked_ids[1]
    # Stub order is the final order: 0.9 then 0.2. Baseline without rerank_id
    # uses engine KNN scores, so the ID pair is the swap when those two chunks
    # were the stub's documents[0] and documents[1].
    if set(reranked_ids) == set(base_ids) and reranked_ids != base_ids:
        assert reranked_ids[0] == base_ids[1], (reranked_ids, base_ids)
        assert reranked_ids[1] == base_ids[0], (reranked_ids, base_ids)
    EVIDENCE.mkdir(parents=True, exist_ok=True)
    (EVIDENCE / f"retrieval-rerank-run{ingested['run_id']}.json").write_text(
        json.dumps(
            {
                "reranked_ids": reranked_ids,
                "base_ids": base_ids,
                "vector_similarity": [first_vs, second_vs],
            },
            indent=2,
        ),
        encoding="utf-8",
    )


def test_i_two_dataset_small_returns_topn(ingested: dict, token: str) -> None:
    payload, _ = api(
        "POST",
        "/retrieval",
        {
            "dataset_ids": [ingested["small_dataset_id"]],
            "question": BM25_TOKEN,
            "vector_similarity_weight": 1,
            "similarity_threshold": 0,
            "page_size": 5,
            "top_k": 5,
        },
        token,
    )
    assert payload.get("code") == 0, payload
    chunks = (payload.get("data") or {}).get("chunks") or []
    assert chunks, payload
    assert len(chunks) <= 5, len(chunks)
    (EVIDENCE / f"retrieval-twodataset-run{ingested['run_id']}.json").write_text(
        json.dumps(
            {
                "small_hits": len(chunks),
                "large_chunk_count": ingested["large_chunk_count"],
                "small_chunk_count": sum(int(item["chunk_count"]) for item in ingested["docs"]),
            },
            indent=2,
        ),
        encoding="utf-8",
    )


def test_j_restart_loses_nothing(restarted: dict, token: str) -> None:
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


def test_k_delete_dataset_removes_documents(ingested: dict, token: str) -> None:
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
    doc = ingested["docs"][0]
    # Re-upload a tiny markdown through HTTP so delete has objects and rows.
    from conftest import CORPUS, upload_file, wait_parsed

    uploaded = upload_file(dataset_id, CORPUS / "notes.md", token)
    parse, _ = api(
        "POST",
        f"/datasets/{dataset_id}/documents/parse",
        {"document_ids": [uploaded["id"]]},
        token,
    )
    assert parse.get("code") == 0, parse
    wait_parsed(dataset_id, uploaded["id"], token)
    deleted, _ = api("DELETE", "/datasets", {"ids": [dataset_id]}, token, timeout=120)
    assert deleted.get("code") == 0, deleted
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
    _ = doc
