# Python references:
# - https://docs.python.org/3/library/json.html (Basic Usage)
# - https://docs.python.org/3/library/os.html (environ)
# - https://docs.python.org/3/library/pathlib.html (Path)
# - https://docs.python.org/3/library/time.html (monotonic, sleep)
# - https://docs.python.org/3/library/uuid.html (uuid4)
# - https://docs.python.org/3/library/urllib.request.html (Request, urlopen)
# - https://docs.python.org/3/library/urllib.error.html (HTTPError, URLError)
# - https://docs.python.org/3/library/http.client.html (HTTPResponse)
# - https://docs.python.org/3/library/subprocess.html (run, TimeoutExpired)
# - https://docs.python.org/3/reference/compound_stmts.html (try)
# - https://typing.python.org/en/latest/spec/syntax.html (X | Y unions)
# pytest fixtures: https://docs.pytest.org/en/stable/how-to/fixtures.html
# PEP 8: https://peps.python.org/pep-0008/
"""HTTP-only RAGFlow client fixtures for RSI-230. No direct database calls."""

from __future__ import annotations

import json
import os
import subprocess
import time
import uuid
from pathlib import Path
from typing import Any
from urllib.error import HTTPError, URLError
from urllib.request import Request, urlopen

import pytest

CORPUS = Path(__file__).resolve().parent / "corpus"
BM25_TOKEN = "xanthophyllous"
KNN_TOKEN = "knnprobealpha"
OCR_TOKEN = "ocrprobetoken"
TABLE_TOKEN = "rsi230tablecell"
SMALL_FILES = (
    "notes.md",
    "letter.docx",
    "figures.xlsx",
    "text.pdf",
    "table.pdf",
    "scanned.pdf",
)
RESTART_DEADLINE_S = 300.0


def _mapping(value: Any) -> dict[str, Any]:
    assert isinstance(value, dict), value
    return value


def api_root() -> str:
    return os.environ["RAGFLOW_API_URL"].rstrip("/")


def api(
    method: str,
    path: str,
    body: Any | None = None,
    token: str | None = None,
    timeout: int = 60,
    data: bytes | None = None,
    content_type: str | None = None,
) -> tuple[Any, dict[str, str]]:
    headers: dict[str, str] = {}
    if token:
        headers["Authorization"] = token
    encoded = data
    if encoded is None and body is not None:
        encoded = json.dumps(body).encode("utf-8")
        headers["Content-Type"] = content_type or "application/json"
    elif content_type:
        headers["Content-Type"] = content_type
    request = Request(
        api_root() + "/api/v1" + path,
        data=encoded,
        headers=headers,
        method=method,
    )
    try:
        with urlopen(request, timeout=timeout) as response:
            raw = response.read()
            payload = json.loads(raw) if raw else {}
            return payload, dict(response.headers)
    except HTTPError as error:
        raw = error.read()
        try:
            payload = json.loads(raw) if raw else {"error": str(error)}
        except json.JSONDecodeError:
            payload = {"error": raw.decode("utf-8", "replace")}
        return payload, dict(error.headers)


def upload_file(dataset_id: str, path: Path, token: str) -> dict[str, Any]:
    boundary = uuid.uuid4().hex
    filename = path.name
    file_bytes = path.read_bytes()
    parts = [
        f"--{boundary}\r\n".encode(),
        (
            f'Content-Disposition: form-data; name="file"; filename="{filename}"\r\n'
            "Content-Type: application/octet-stream\r\n\r\n"
        ).encode(),
        file_bytes,
        b"\r\n",
        f"--{boundary}--\r\n".encode(),
    ]
    payload, _ = api(
        "POST",
        f"/datasets/{dataset_id}/documents",
        token=token,
        data=b"".join(parts),
        content_type=f"multipart/form-data; boundary={boundary}",
        timeout=120,
    )
    assert payload.get("code") == 0, payload
    data = payload.get("data")
    assert isinstance(data, list) and data, payload
    return _mapping(data[0])


def wait_parsed(dataset_id: str, document_id: str, token: str, timeout: int = 600) -> dict[str, Any]:
    deadline = time.monotonic() + timeout
    last: dict[str, Any] = {}
    while time.monotonic() < deadline:
        payload, _ = api(
            "GET",
            f"/datasets/{dataset_id}/documents",
            token=token,
        )
        docs: list[dict[str, Any]] = []
        if payload.get("code") == 0:
            data = payload.get("data") or {}
            raw: Any
            if isinstance(data, list):
                raw = data
            else:
                raw = data.get("docs") or data.get("documents") or []
            docs = [_mapping(item) for item in raw if isinstance(item, dict)]
        for doc in docs:
            if doc.get("id") == document_id:
                last = doc
                run = str(doc.get("run") or doc.get("ingestion_status") or "").upper()
                if run in {"DONE", "COMPLETED"}:
                    return doc
                if run in {"FAIL", "FAILED", "CANCEL", "CANCELLED"}:
                    raise AssertionError(f"parse ended {run}: {doc}")
        time.sleep(2)
    raise TimeoutError(f"parse timeout for {document_id}: {last}")


def chunk_texts(chunks: list[dict[str, Any]]) -> str:
    parts = []
    for chunk in chunks:
        parts.append(str(chunk.get("content_with_weight") or chunk.get("content") or ""))
        parts.append(str(chunk.get("content_ltks") or ""))
    return " ".join(parts).lower()


def _admin_origin() -> str:
    explicit = os.environ.get("RAGFLOW_ADMIN_URL")
    if explicit:
        return explicit.rstrip("/")
    root = api_root()
    return root.replace(":19380", ":19381").replace(":9380", ":9381")


def wait_api_ready(timeout: int = 180) -> None:
    """Fail the suite if RAGFlow HTTP (9380) or admin (9381) is not up."""
    deadline = time.monotonic() + timeout
    last = "not probed"
    admin = _admin_origin()
    while time.monotonic() < deadline:
        errors = []
        for origin in (api_root(), admin):
            try:
                request = Request(origin + "/", method="GET")
                with urlopen(request, timeout=5) as response:
                    response.read()
            except HTTPError as error:
                if error.code < 500:
                    continue
                errors.append(f"{origin}: HTTP {error.code}")
            except (URLError, TimeoutError, OSError) as error:
                errors.append(f"{origin}: {error}")
        if not errors:
            return
        last = "; ".join(errors)
        time.sleep(2)
    raise TimeoutError(
        f"RAGFlow not ready within {timeout}s (9380 health and 9381 admin): {last}"
    )


@pytest.fixture(scope="session", autouse=True)
def api_ready() -> None:
    wait_api_ready()


@pytest.fixture(scope="session")
def token() -> str:
    ident = uuid.uuid4().hex
    password = uuid.uuid4().hex
    email = f"rsi230-{ident}@example.invalid"
    registered, _ = api(
        "POST",
        "/users",
        {"email": email, "nickname": "rsi230", "password": password},
    )
    assert registered.get("code") == 0, registered
    logged_in: dict[str, Any] = {}
    headers: dict[str, str] = {}
    for _ in range(30):
        logged_in, headers = api(
            "POST",
            "/auth/login",
            {"email": email, "password": password},
        )
        if logged_in.get("code") == 0:
            break
        time.sleep(2)
    assert logged_in.get("code") == 0, logged_in
    auth = headers.get("Authorization") or headers.get("authorization")
    assert auth, "login did not return Authorization"
    return auth


@pytest.fixture(scope="session")
def models(token: str) -> dict[str, str]:
    embed_url = os.environ["RAGFLOW_STUB_EMBED_URL"]
    rerank_url = os.environ["RAGFLOW_STUB_RERANK_URL"]
    provider, _ = api("PUT", "/providers", {"provider_name": "LocalAI"}, token)
    assert provider.get("code") == 0, provider
    embed, _ = api(
        "POST",
        "/providers/LocalAI/instances",
        {
            "instance_name": "house_embed",
            "api_key": "local-stand-in-key",
            "base_url": embed_url,
            "model_info": [
                {
                    "model_name": "house-embed-1536",
                    "model_type": ["embedding"],
                    "max_tokens": 8192,
                }
            ],
        },
        token,
    )
    assert embed.get("code") == 0, embed
    rerank, _ = api(
        "POST",
        "/providers/LocalAI/instances",
        {
            "instance_name": "house_rerank",
            "api_key": "local-stand-in-key",
            "base_url": rerank_url,
            "model_info": [
                {
                    "model_name": "cohere-rerank-3.5",
                    "model_type": ["rerank"],
                    "max_tokens": 4096,
                }
            ],
        },
        token,
    )
    assert rerank.get("code") == 0, rerank
    patched, _ = api(
        "PATCH",
        "/models/default",
        {
            "model_provider": "LocalAI",
            "model_instance": "house_embed",
            "model_name": "house-embed-1536",
            "model_type": "embedding",
        },
        token,
    )
    assert patched.get("code") == 0, patched
    tenant, _ = api("GET", "/users/me/models", token=token)
    assert tenant.get("code") == 0, tenant
    tenant_id = (tenant.get("data") or {}).get("tenant_id")
    return {
        "embed_id": "house-embed-1536@house_embed@LocalAI",
        "rerank_id": "cohere-rerank-3.5@house_rerank@LocalAI",
        "tenant_id": tenant_id or "",
    }


def _create_dataset(token: str, models: dict[str, str], name: str) -> dict[str, Any]:
    payload, _ = api(
        "POST",
        "/datasets",
        {
            "name": name,
            "parse_type": 1,
            "parser_id": "general",
            "embedding_model": models["embed_id"],
        },
        token,
    )
    assert payload.get("code") == 0, payload
    return _mapping(payload.get("data"))


@pytest.fixture(scope="session")
def ingested(token: str, models: dict[str, str]) -> dict[str, Any]:
    evidence = Path(os.environ.get("EVIDENCE_DIR", "/tmp/rsi230-evidence"))
    evidence.mkdir(parents=True, exist_ok=True)
    small = _create_dataset(token, models, "rsi230_small_" + uuid.uuid4().hex[:8])
    large = _create_dataset(token, models, "rsi230_large_" + uuid.uuid4().hex[:8])
    timings: dict[str, float] = {}
    small_docs: list[dict[str, Any]] = []
    for name in SMALL_FILES:
        path = CORPUS / name
        started = time.monotonic()
        doc = upload_file(small["id"], path, token)
        parse, _ = api(
            "POST",
            f"/datasets/{small['id']}/documents/parse",
            {"document_ids": [doc["id"]]},
            token,
        )
        assert parse.get("code") == 0, parse
        finished = wait_parsed(small["id"], doc["id"], token)
        timings[name] = time.monotonic() - started
        chunks, _ = api(
            "GET",
            f"/datasets/{small['id']}/documents/{doc['id']}/chunks",
            token=token,
        )
        assert chunks.get("code") == 0, chunks
        chunk_list = (chunks.get("data") or {}).get("chunks") or []
        small_docs.append(
            {
                "file": name,
                "id": doc["id"],
                "run": finished.get("run") or finished.get("ingestion_status"),
                "chunk_count": len(chunk_list) or finished.get("chunk_count") or finished.get("chunk_num") or 0,
                "chunks": chunk_list,
            }
        )
    large_path = CORPUS / "large.md"
    started = time.monotonic()
    large_doc = upload_file(large["id"], large_path, token)
    parse, _ = api(
        "POST",
        f"/datasets/{large['id']}/documents/parse",
        {"document_ids": [large_doc["id"]]},
        token,
    )
    assert parse.get("code") == 0, parse
    large_finished = wait_parsed(large["id"], large_doc["id"], token)
    timings["large.md"] = time.monotonic() - started
    large_chunks, _ = api(
        "GET",
        f"/datasets/{large['id']}/documents/{large_doc['id']}/chunks",
        token=token,
        timeout=120,
    )
    large_list = (large_chunks.get("data") or {}).get("chunks") or []
    record = {
        "small_dataset_id": small["id"],
        "large_dataset_id": large["id"],
        "tenant_id": small.get("tenant_id") or models["tenant_id"],
        "rerank_id": models["rerank_id"],
        "embed_id": models["embed_id"],
        "docs": small_docs,
        "large_chunk_count": len(large_list) or large_finished.get("chunk_count") or 0,
        "timings": timings,
        "run_id": os.environ.get("RSI230_RUN_ID", "1"),
    }
    (evidence / f"ingest-{record['run_id']}.json").write_text(
        json.dumps(record, indent=2, default=str),
        encoding="utf-8",
    )
    return record


@pytest.fixture(scope="session")
def restarted(ingested: dict[str, Any], token: str) -> dict[str, Any]:
    command = os.environ.get("RAGFLOW_RESTART_CMD")
    if not command:
        pytest.fail(
            "RAGFLOW_RESTART_CMD is unset; the documented full run "
            "(scripts/run.sh / scripts/start-stack.sh) must set it"
        )
    started = time.monotonic()
    try:
        subprocess.run(
            command,
            shell=True,
            check=True,
            capture_output=True,
            timeout=RESTART_DEADLINE_S,
        )
    except subprocess.TimeoutExpired as error:
        raise TimeoutError(
            f"RAGFLOW_RESTART_CMD exceeded the {RESTART_DEADLINE_S:.0f}s "
            "readiness deadline"
        ) from error
    last_error = ""
    while time.monotonic() - started < RESTART_DEADLINE_S:
        try:
            payload, _ = api("GET", "/datasets", token=token, timeout=5)
            if payload.get("code") == 0:
                listed, _ = api(
                    "GET",
                    f"/datasets/{ingested['small_dataset_id']}/documents",
                    token=token,
                    timeout=5,
                )
                if listed.get("code") == 0:
                    return ingested
                last_error = str(listed)
            else:
                last_error = str(payload)
        except (URLError, TimeoutError, json.JSONDecodeError, OSError) as error:
            last_error = str(error)
        time.sleep(2)
    raise TimeoutError(f"RAGFlow did not return after restart: {last_error}")
