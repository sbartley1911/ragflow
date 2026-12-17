# Python references:
# - https://docs.python.org/3/library/http.server.html (BaseHTTPRequestHandler, ThreadingHTTPServer)
# - https://docs.python.org/3/library/json.html (Basic Usage)
# - https://docs.python.org/3/library/os.html (environ)
# - https://docs.python.org/3/library/pathlib.html (Path)
# - https://docs.python.org/3/library/urllib.parse.html (urlsplit)
# PEP 8: https://peps.python.org/pep-0008/
"""RSI-224 LocalAI rerank stub: Cohere-shaped results, index 1 then 0.

Contract: test/house/rerank/README.md (LocalAI appends /rerank, Bearer auth,
JSON model/query/documents/top_n) and test/house/rerank/test_rerank.py
(RerankStub records the received path, headers and body as received).
The handler answers only POST /rerank; anything else is 404. The request
body is recorded exactly as parsed JSON — omitted keys stay omitted; they
are not filled with .get() defaults. Presence and JSON types of model,
query, documents and top_n are recorded alongside. Query text is kept;
the Authorization value is never stored — only Bearer presence/type.
"""

from __future__ import annotations

import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any
from urllib.parse import urlsplit

CALL_LOG = Path(os.environ.get("STUB_CALL_LOG", "/tmp/rsi230-rerank-calls.jsonl"))
CONTRACT_FIELDS = ("model", "query", "documents", "top_n")


def _request_path(raw: str) -> str:
    return urlsplit(raw).path


def _json_type_name(value: object) -> str:
    if value is None:
        return "null"
    if isinstance(value, bool):
        return "bool"
    if isinstance(value, int):
        return "int"
    if isinstance(value, float):
        return "float"
    if isinstance(value, str):
        return "str"
    if isinstance(value, list):
        return "list"
    if isinstance(value, dict):
        return "dict"
    return type(value).__name__


def _field_presence(body: Any) -> tuple[dict[str, bool], dict[str, str]]:
    present: dict[str, bool] = {}
    types: dict[str, str] = {}
    if not isinstance(body, dict):
        for key in CONTRACT_FIELDS:
            present[key] = False
        return present, types
    for key in CONTRACT_FIELDS:
        if key in body:
            present[key] = True
            types[key] = _json_type_name(body[key])
        else:
            present[key] = False
    return present, types


class RerankStub(BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        self._send(404, {"error": "not found"})

    def do_POST(self) -> None:
        path = _request_path(self.path)
        length = int(self.headers.get("Content-Length", "0"))
        body: Any = json.loads(self.rfile.read(length) or b"{}")
        auth = self.headers.get("Authorization") or self.headers.get("authorization") or ""
        bearer = auth.lower().startswith("bearer ") and len(auth.split(None, 1)) == 2
        fields_present, field_types = _field_presence(body)
        record = {
            "path": path,
            "authorization_present": bool(auth),
            "authorization_is_bearer": bearer,
            "body": body,
            "fields_present": fields_present,
            "field_types": field_types,
        }
        CALL_LOG.parent.mkdir(parents=True, exist_ok=True)
        with CALL_LOG.open("a", encoding="utf-8") as handle:
            handle.write(json.dumps(record) + "\n")
        if path != "/rerank":
            self._send(404, {"error": "not found"})
            return
        documents = body.get("documents") if isinstance(body, dict) else None
        results: list[dict[str, float | int]] = []
        if isinstance(documents, list) and len(documents) >= 2:
            results = [
                {"index": 1, "relevance_score": 0.9},
                {"index": 0, "relevance_score": 0.2},
            ]
            for extra in range(2, len(documents)):
                results.append({"index": extra, "relevance_score": 0.1 / extra})
        elif isinstance(documents, list) and len(documents) == 1:
            results = [{"index": 0, "relevance_score": 0.5}]
        payload = {"id": "stub-rerank", "results": results}
        encoded = json.dumps(payload).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def log_message(self, format: str, *args: object) -> None:
        return

    def _send(self, status: int, payload: dict[str, Any]) -> None:
        encoded = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)


def main() -> None:
    host = os.environ.get("STUB_BIND", "0.0.0.0")
    port = int(os.environ.get("STUB_PORT", "8081"))
    server = ThreadingHTTPServer((host, port), RerankStub)
    server.serve_forever()


if __name__ == "__main__":
    main()
