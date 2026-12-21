#!/usr/bin/env python3
"""Local mock of an OpenAI-compatible /v1/embeddings endpoint.

Deterministic, recorded-shaped vectors for the mocked agent-ab run only:
the same input always gets the same vector, so indexing succeeds offline
with no paid embedder. The vectors carry no semantics -- a search built on
them would rank arbitrarily -- so this proves the harness and the
accounting, not retrieval quality and not the 2.0x trim bound.

    python3 mockembed.py [--host 127.0.0.1] [--port 0] [--ready-file FILE]

Prints the base URL (http://host:port) and, with --ready-file, writes it
there too, so a harness can start it on an ephemeral port and then pass
the URL to run.py --llm-url.
"""
import argparse
import hashlib
import json
import math
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

DIM = 32


def vector(text):
    """One deterministic unit vector per input string, from its hash."""
    vals = []
    for i in range(DIM):
        digest = hashlib.sha256(f"{text}\0{i}".encode()).digest()
        vals.append(int.from_bytes(digest[:4], "big") / 2**32 * 2 - 1)
    norm = math.sqrt(sum(v * v for v in vals)) or 1.0
    return [v / norm for v in vals]


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *args):  # keep the harness log readable
        pass

    def do_GET(self):
        if self.path.rstrip("/").endswith("/health"):
            self._send(200, {"status": "ok"})
        else:
            self._send(404, {"error": "not found"})

    def do_POST(self):
        if not self.path.rstrip("/").endswith("/embeddings"):
            self._send(404, {"error": "not found"})
            return
        length = int(self.headers.get("Content-Length") or 0)
        try:
            req = json.loads(self.rfile.read(length) or b"{}")
        except ValueError:
            self._send(400, {"error": "invalid JSON"})
            return
        inputs = req.get("input", [])
        if isinstance(inputs, str):
            inputs = [inputs]
        data = [{"index": i, "embedding": vector(t)} for i, t in enumerate(inputs)]
        self._send(200, {"object": "list", "model": req.get("model", ""),
                         "data": data, "usage": {"prompt_tokens": sum(len(t) for t in inputs),
                                                 "total_tokens": sum(len(t) for t in inputs)}})

    def _send(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=0)
    ap.add_argument("--ready-file", default="")
    a = ap.parse_args()
    server = ThreadingHTTPServer((a.host, a.port), Handler)
    url = f"http://{a.host}:{server.server_address[1]}"
    print(url, flush=True)
    if a.ready_file:
        Path(a.ready_file).write_text(url + "\n")
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass


if __name__ == "__main__":
    main()
