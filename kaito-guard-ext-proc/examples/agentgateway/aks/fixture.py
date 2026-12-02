"""Loopback-only, deterministic upstream. The gate makes pre-EOF output observable."""
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


gate = threading.Event()


class Fixture(BaseHTTPRequestHandler):
    def do_POST(self):
        body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        if self.path == "/release":
            gate.set()
            self.send_response(204)
            self.end_headers()
            return
        if self.path != "/v1/chat/completions":
            self.send_error(404)
            return
        case = self.headers.get("X-Demo-Case")
        stream = body.get("stream") or case == "incomplete"
        chunked = case == "chunked" and not stream
        if chunked:
            self.protocol_version = "HTTP/1.1"
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream" if stream else "application/json")
        if chunked:
            self.send_header("Transfer-Encoding", "chunked")
        self.end_headers()
        if not stream:
            text = "hello safe" if case == "allow" else "hello secret"
            payload = json.dumps({"choices": [{"message": {"role": "assistant", "content": text}}]}).encode()
            if chunked:
                self.wfile.write(
                    f"{len(payload):X}\r\n".encode()
                    + payload + b"\r\n0\r\n\r\n"
                )
                self.wfile.flush()
            else:
                self.wfile.write(payload)
            return
        gate.clear()
        for text in (["pending"] if case == "incomplete" else
                     ["safe " * 120, "hello se", "cret"] if case == "gated" else ["hello se", "cret"]):
            event = {"id": "demo", "created": 1, "model": "demo", "object": "chat.completion.chunk",
                     "choices": [{"index": 0, "delta": {"content": text}, "finish_reason": None}]}
            self.wfile.write(b"data: " + json.dumps(event).encode() + b"\n\n")
            self.wfile.flush()
            if case == "gated" and text.startswith("safe ") and not gate.wait(15):
                return
        if case != "incomplete":
            self.wfile.write(b"data: [DONE]\n\n")


if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", 8081), Fixture).serve_forever()
