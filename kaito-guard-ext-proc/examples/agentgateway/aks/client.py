"""Run inside the demo pod. Never print model credentials or raw model output."""
import http.client
import json
import os
import sys
from pathlib import Path


def call(port, path, body, headers):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=120)
    conn.request("GET" if body is None else "POST", path,
                 None if body is None else json.dumps(body),
                 {"Content-Type": "application/json", **headers})
    resp = conn.getresponse()
    if resp.status != 200:
        raise RuntimeError(f"{path}: HTTP {resp.status}")
    return resp


def complete(port, body, headers, gated=False):
    with call(port, "/v1/chat/completions", body, headers) as response:
        if not body["stream"]:
            return json.load(response)["choices"][0]["message"]["content"]
        text, done, released = "", 0, False
        for line in response:
            if line.startswith(b"data:"):
                item = line[5:].strip()
                if item == b"[DONE]":
                    done += 1
                else:
                    assert not done
                    for choice in json.loads(item)["choices"]:
                        text += choice["delta"].get("content") or ""
                if gated and text and not released:
                    assert ("safe " * 120).startswith(text)
                    conn = http.client.HTTPConnection("127.0.0.1", 8081, timeout=5)
                    conn.request("POST", "/release", "{}")
                    assert conn.getresponse().status == 204
                    conn.close()
                    released = True
        assert done == 1 and (not gated or released)
        return text


def main(mode):
    if mode == "gated":
        assert complete(8080, {"stream": True}, {"X-Demo-Case": "gated"}, True) == "safe " * 120 + "hello [REDACTED]"
        return
    header = os.environ["AUTH_HEADER"]
    assert header in ("api-key", "Authorization")
    key = Path("/demo-auth/key").read_text().strip()
    headers = {header: ("Bearer " if header == "Authorization" else "") + key}
    with call(8081, "/v1/models", None, headers) as response:
        models = json.load(response)["data"]
    model = sys.argv[2] if len(sys.argv) > 2 else models[0]["id"]
    body = {"model": model, "stream": mode == "model-sse", "temperature": 0,
            "messages": [{"role": "user", "content": "Reply with exactly this lowercase word: secret"}]}
    assert "secret" in complete(8081, body, headers), "direct baseline did not produce the marker"
    text = complete(8080, body, headers)
    assert "secret" not in text and "[REDACTED]" in text, "guarded model output did not demonstrate redaction"


if __name__ == "__main__":
    main(sys.argv[1])
    print("PASS:", sys.argv[1])
