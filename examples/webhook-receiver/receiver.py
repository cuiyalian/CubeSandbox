#!/usr/bin/env python3
"""Minimal CubeSandbox Webhook receiver with optional HMAC verification."""

import hashlib
import hmac
import json
import os
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


SECRET = os.environ.get("CUBE_WEBHOOK_SECRET", "")


class Receiver(BaseHTTPRequestHandler):
    def do_POST(self):
        size = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(size)
        received = self.headers.get("X-Cube-Signature-256", "")
        if SECRET:
            expected = "sha256=" + hmac.new(SECRET.encode(), body, hashlib.sha256).hexdigest()
            if not hmac.compare_digest(received, expected):
                self.send_error(401, "invalid webhook signature")
                return
        try:
            event = json.loads(body)
        except json.JSONDecodeError:
            self.send_error(400, "invalid JSON")
            return
        print(json.dumps(event, ensure_ascii=False))
        self.send_response(204)
        self.end_headers()

    def log_message(self, format, *args):
        return


if __name__ == "__main__":
    port = int(os.environ.get("PORT", "9010"))
    print(f"listening on http://127.0.0.1:{port}/webhooks/cube")
    ThreadingHTTPServer(("127.0.0.1", port), Receiver).serve_forever()
