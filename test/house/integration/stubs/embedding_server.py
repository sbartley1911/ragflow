# Python references:
# - https://docs.python.org/3/library/http.server.html (BaseHTTPRequestHandler, ThreadingHTTPServer)
# - https://docs.python.org/3/library/json.html (Basic Usage)
# - https://docs.python.org/3/library/hashlib.html (sha256)
# - https://docs.python.org/3/library/math.html (sqrt)
# - https://docs.python.org/3/library/re.html (findall)
# - https://docs.python.org/3/library/os.html (environ)
# PEP 8: https://peps.python.org/pep-0008/
"""OpenAI-compatible embedding stub. Fixed 1,536-d bag-of-tokens vectors."""

from __future__ import annotations

import hashlib
import json
import math
import os
import re
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

DIM = 1536
TOKEN_RE = re.compile(r"[a-z0-9]+", re.IGNORECASE)


def embed_text(text: str) -> list[float]:
    vector = [0.0] * DIM
    tokens = TOKEN_RE.findall(text.lower()) or ["empty"]
    for token in tokens:
        digest = hashlib.sha256(token.encode("utf-8")).digest()
        index = int.from_bytes(digest[:2], "big") % DIM
        sign = 1.0 if digest[2] & 1 else -1.0
        vector[index] += sign
        vector[(index + 257) % DIM] += 0.25 * sign
    norm = math.sqrt(sum(value * value for value in vector)) or 1.0
    return [value / norm for value in vector]


class EmbeddingHandler(BaseHTTPRequestHandler):
    def do_GET(self) -> None:
        if self.path in ("/health", "/v1/health"):
            self._send(200, {"status": "ok", "dim": DIM})
            return
        self._send(404, {"error": "not found"})

    def do_POST(self) -> None:
        if self.path not in ("/embeddings", "/v1/embeddings"):
            self._send(404, {"error": "not found"})
            return
        length = int(self.headers.get("Content-Length", "0"))
        body = json.loads(self.rfile.read(length) or b"{}")
        raw = body.get("input", "")
        if isinstance(raw, str):
            texts = [raw]
        elif isinstance(raw, list):
            texts = [str(item) for item in raw]
        else:
            self._send(400, {"error": "input must be a string or array of strings"})
            return
        payload = {
            "object": "list",
            "model": body.get("model", "house-embed-1536"),
            "data": [
                {
                    "object": "embedding",
                    "index": index,
                    "embedding": embed_text(text),
                }
                for index, text in enumerate(texts)
            ],
            "usage": {"prompt_tokens": 0, "total_tokens": 0},
        }
        self._send(200, payload)

    def log_message(self, format: str, *args: object) -> None:
        return

    def _send(self, status: int, payload: dict[str, object]) -> None:
        encoded = json.dumps(payload).encode("utf-8")
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(encoded)))
        self.end_headers()
        self.wfile.write(encoded)


def main() -> None:
    host = os.environ.get("STUB_BIND", "0.0.0.0")
    port = int(os.environ.get("STUB_PORT", "8080"))
    server = ThreadingHTTPServer((host, port), EmbeddingHandler)
    server.serve_forever()


if __name__ == "__main__":
    main()
