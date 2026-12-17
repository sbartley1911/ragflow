# Python references:
# - https://docs.python.org/3/library/http.server.html (BaseHTTPRequestHandler, ThreadingHTTPServer)
# - https://docs.python.org/3/library/json.html (Basic Usage)
# - https://docs.python.org/3/library/os.html (environ)
# - https://docs.python.org/3/library/pathlib.html (Path)
# PEP 8: https://peps.python.org/pep-0008/
"""RSI-224 LocalAI rerank stub: Cohere-shaped results, index 1 then 0.

The handler matches test/house/rerank/test_rerank.py RerankStub (path /rerank,
JSON model/query/documents/top_n, results[].index and relevance_score).
"""

from __future__ import annotations

import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

CALL_LOG = Path(os.environ.get("STUB_CALL_LOG", "/tmp/rsi230-rerank-calls.jsonl"))


class RerankStub(BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        if self.path == "/health":
            self._send(200, {"status": "ok"})
            return
        self._send(404, {"error": "not found"})

    def do_POST(self) -> None:
        length = int(self.headers.get("Content-Length", "0"))
        body = json.loads(self.rfile.read(length) or b"{}")
        record = {"path": self.path, "body": body}
        CALL_LOG.parent.mkdir(parents=True, exist_ok=True)
        with CALL_LOG.open("a", encoding="utf-8") as handle:
            handle.write(json.dumps(record) + "\n")
        documents = body.get("documents") or []
        results = []
        if len(documents) >= 2:
            results = [
                {"index": 1, "relevance_score": 0.9},
                {"index": 0, "relevance_score": 0.2},
            ]
            for extra in range(2, len(documents)):
                results.append({"index": extra, "relevance_score": 0.1 / extra})
        elif len(documents) == 1:
            results = [{"index": 0, "relevance_score": 0.5}]
        payload = {"id": "stub-rerank", "results": results}
        encoded = json.dumps(payload).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)

    def log_message(self, format: str, *args: object) -> None:
        return

    def _send(self, status: int, payload: dict) -> None:
        encoded = json.dumps(payload).encode("utf-8")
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
