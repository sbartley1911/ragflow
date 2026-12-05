# Python references: docs.python.org/3/library/http.server.html, HTTPServer and
# BaseHTTPRequestHandler; docs.python.org/3/library/urllib.request.html,
# Request and urlopen; docs.python.org/3/library/threading.html, Thread.
# docs.python.org/3/library/json.html, Basic Usage; docs.python.org/3/library/uuid.html,
# uuid4; docs.python.org/3/library/subprocess.html, run. pytest fixture and
# assertion behavior: pytest docs, How to use fixtures.

import json
import os
import subprocess
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from threading import Thread
from urllib.request import Request, urlopen
from uuid import uuid4

import pytest


def api(method, path, body=None, token=None):
    root = os.environ["RAGFLOW_API_URL"].rstrip("/")
    headers = {"Content-Type": "application/json"}
    if token:
        headers["Authorization"] = token
    request = Request(
        root + "/api/v1" + path,
        data=json.dumps(body).encode() if body is not None else None,
        headers=headers,
        method=method,
    )
    with urlopen(request, timeout=30) as response:
        return json.load(response), response.headers


class RerankStub(BaseHTTPRequestHandler):
    calls = []

    def do_POST(self):
        length = int(self.headers["Content-Length"])
        body = json.loads(self.rfile.read(length))
        self.calls.append((self.path, dict(self.headers), body))
        payload = {"id": "stub-rerank", "results": [
            {"index": 1, "relevance_score": 0.9},
            {"index": 0, "relevance_score": 0.2},
        ]}
        encoded = json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def log_message(self, format, *args):
        pass


@pytest.fixture
def stub():
    RerankStub.calls = []
    server = ThreadingHTTPServer(("127.0.0.1", 0), RerankStub)
    thread = Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server
    finally:
        server.shutdown()
        thread.join(timeout=5)
        server.server_close()


def test_localai_forwards_rerank_to_litellm_shape(stub):
    ident = uuid4().hex
    password = uuid4().hex
    email = f"rsi224-{ident}@example.invalid"
    registered, _ = api("POST", "/users", {
        "email": email, "nickname": "rsi224", "password": password,
    })
    assert registered["code"] == 0, registered
    logged_in, login_headers = api("POST", "/auth/login", {
        "email": email, "password": password,
    })
    assert logged_in["code"] == 0, logged_in
    token = login_headers["Authorization"]
    provider, _ = api("PUT", "/providers", {"provider_name": "LocalAI"}, token)
    assert provider["code"] == 0, provider
    model = "cohere-rerank-3.5"
    instance, _ = api("POST", "/providers/LocalAI/instances", {
        "instance_name": "house_stand_in",
        "api_key": "local-stand-in-key",
        "base_url": f"http://127.0.0.1:{stub.server_port}",
        "model_info": [{"model_name": model, "model_type": ["rerank"], "max_tokens": 4096}],
    }, token)
    assert instance["code"] == 0, instance
    ranked, _ = api("POST", "/rerank", {
        "provider_name": "LocalAI", "instance_name": "house_stand_in",
        "model_name": model, "query": "second", "documents": ["first", "second"],
        "top_n": 2,
    }, token)
    assert ranked["code"] == 0, ranked
    assert [item["index"] for item in ranked["data"]] == [1, 0]
    assert len(RerankStub.calls) == 1
    path, headers, body = RerankStub.calls[0]
    assert path == "/rerank"
    assert headers["Authorization"] == "Bearer local-stand-in-key"
    assert body == {"model": model, "query": "second", "documents": ["first", "second"], "top_n": 2}
    dataset, _ = api("POST", "/datasets", {
        "name": "rsi224_" + ident,
        "parse_type": 1,
        "parser_id": "general",
    }, token)
    assert dataset["code"] == 0, dataset
    dataset_id = dataset["data"]["id"]
    tenant_id = dataset["data"]["tenant_id"]
    assert all(len(value) == 32 and all(char in "0123456789abcdef" for char in value)
               for value in (dataset_id, tenant_id))
    created, _ = api("POST", "/tenant/chunk_store", {
        "kb_id": dataset_id, "vector_size": 3,
    }, token)
    assert created["code"] == 0, created
    table = "ragflow_" + tenant_id
    rows = [
        (uuid4().hex, "second first candidate"),
        (uuid4().hex, "second second candidate"),
    ]
    sql = "".join(
        f"INSERT INTO {table} (id,kb_id,content_ltks,content_with_weight,available_int) "
        f"VALUES ('{chunk_id}','{dataset_id}','{content}','{content}',1);\n"
        for chunk_id, content in rows
    )
    subprocess.run(
        ["docker", "exec", "-i", "-u", "postgres",
         os.environ["RAGFLOW_TEST_PG_CONTAINER"], "psql", "-d",
         os.environ.get("RAGFLOW_TEST_PG_DB", "postgres"), "-q"],
        input=sql, text=True, check=True, capture_output=True,
    )
    retrieved, _ = api("POST", "/retrieval", {
        "dataset_ids": [dataset_id], "question": "second", "rerank_id":
        model + "@house_stand_in@LocalAI", "vector_similarity_weight": 0,
        "similarity_threshold": 0, "page_size": 2,
    }, token)
    assert retrieved["code"] == 0, retrieved
    assert len(retrieved["data"]["chunks"]) == 2
    assert len(RerankStub.calls) == 2
    assert RerankStub.calls[1][0] == "/rerank"


def test_localai_parses_litellm_response():
    base_url = os.environ.get("RAGFLOW_TEST_LITELLM_URL")
    key = os.environ.get("RAGFLOW_TEST_LITELLM_KEY")
    if not base_url or not key:
        pytest.skip("local LiteLLM container URL and key are required")
    ident = uuid4().hex
    password = uuid4().hex
    email = f"rsi224-{ident}@example.invalid"
    registered, _ = api("POST", "/users", {
        "email": email, "nickname": "rsi224", "password": password,
    })
    assert registered["code"] == 0, registered
    logged_in, login_headers = api("POST", "/auth/login", {
        "email": email, "password": password,
    })
    assert logged_in["code"] == 0, logged_in
    token = login_headers["Authorization"]
    provider, _ = api("PUT", "/providers", {"provider_name": "LocalAI"}, token)
    assert provider["code"] == 0, provider
    model = "cohere-rerank-3.5"
    instance, _ = api("POST", "/providers/LocalAI/instances", {
        "instance_name": "house_litellm",
        "api_key": key,
        "base_url": base_url,
        "model_info": [{"model_name": model, "model_type": ["rerank"], "max_tokens": 4096}],
    }, token)
    assert instance["code"] == 0, instance
    ranked, _ = api("POST", "/rerank", {
        "provider_name": "LocalAI", "instance_name": "house_litellm",
        "model_name": model, "query": "second", "documents": ["first", "second"],
        "top_n": 2,
    }, token)
    assert ranked["code"] == 0, ranked
    assert [item["index"] for item in ranked["data"]] == [1, 0]
