# agentgateway response guard: local compatibility probe

The existing KAITO processor works unchanged for **buffered** JSON on the
tested agentgateway release. **Streaming is not interchangeable** with the
Envoy configuration: the gateway connects but the processor rejects its
full-duplex mode at headers. Do not remove the processor's mode check to
make the probe green.

## Reproduce

From `kaito-guard-ext-proc/` on the PoC branch, on Linux x86-64 with Python 3.12:

```bash
set -e
d=$(mktemp -d)
python3.12 -m venv "$d/venv"
"$d/venv/bin/python" -m pip install -e '.[dev]'
curl -fsSL https://github.com/agentgateway/agentgateway/releases/download/v1.8.1/agentgateway-linux-amd64 -o "$d/agentgateway"
echo "69ed119d794b772eaeab84e7384043a8557c3b336c7a1988284ad682549bb191  $d/agentgateway" | sha256sum -c -
chmod +x "$d/agentgateway"
AGENTGATEWAY_BINARY="$d/agentgateway" "$d/venv/bin/python" -m pytest -v examples/agentgateway/probe.py

# Reference implementation: same processor tree, real Envoy.
curl -fsSL https://github.com/envoyproxy/envoy/releases/download/v1.36.11/envoy-1.36.11-linux-x86_64 -o "$d/envoy"
echo "989b0ad23ad306acf917ac04d8c32cbe6d351883d2f22219cbe4a1e93bcba208  $d/envoy" | sha256sum -c -
chmod +x "$d/envoy"
ENVOY_BINARY="$d/envoy" "$d/venv/bin/python" -m pytest -q tests/test_envoy.py tests/test_envoy_sse.py -rs
```

The [probe](probe.py) starts the official gateway executable, the unmodified
Python gRPC server, and a synthetic HTTP upstream on local ports, then tears
them down after each case. No Docker, account, model, or cluster is needed.
It sends a POST through the [response-only route](config.yaml.in), not directly
to the processor. The policy matches `secret`. A missing gateway binary is
an error, not a skipped test.

## Results and compatibility matrix

Versions: [agentgateway v1.8.1](https://github.com/agentgateway/agentgateway/tree/b22a72a024a29699b559ea8df2deb32c7bcb4ccf),
[processor baseline](https://github.com/kaito-project/production-stack/tree/e33a70a77b1cf1ec0606fe9b8f37c241a160b398/kaito-guard-ext-proc),
[`kaito-guardrail-core==0.2.2`](https://pypi.org/project/kaito-guardrail-core/0.2.2/),
Envoy 1.36.11. No fix PRs are overlaid on this baseline.

| Capability | Result on agentgateway | Evidence |
|---|---|---|
| Request phases / buffered response | Request headers skipped, request body disabled; response headers sent, body buffered. Clean JSON returned HTTP 200 byte-for-byte, with original ETag. | HTTP `allow` |
| Body and header mutation | HTTP 200, `a secret` became `a [REDACTED]`; original ETag removed. Any returned Content-Length must match the bytes read. | HTTP `redact` |
| ImmediateResponse before delivery | HTTP 403, only `Blocked by test policy.` reached the client. | HTTP `block` |
| Stream mode negotiation | Agentgateway exposes `fullDuplexStreamed`, not ordinary `streamed`. Its reported mode is rejected by KAITO, which requires Envoy `STREAMED`. Client received HTTP 502 with exactly `Unsupported guardrail mode.`, no upstream SSE or `[DONE]`. | HTTP `sse` (expected **rejection**, not SSE support); [gateway modes][modes], [processor validation][processor] |
| Mode override / partial buffering | Override disabled here; the gateway's state machine restricts overrides from full duplex. `bufferedPartial` is not a substitute for one complete buffered JSON document. | [Gateway code][modes], not wire-tested |
| HTTP EOF vs gRPC close | KAITO finishes its text window on HTTP body `end_of_stream`, not on iterator exhaustion. Full-duplex output has a separate `streamed_response` mutation with its own end flag. Renaming a mode would not implement this contract. | [Processor][processor], [gateway mutations][mutations]; not exercised after the SSE rejection |
| Cancellation, disconnects, committed headers | No agentgateway claim for client cancellation, upstream cancellation, scanner failure, or behavior after response headers commit. `failClosed` is configured, not proof for all failure paths. | Not tested in phase 1 |

Observed: **4 agentgateway probes passed** (3 buffered successes, 1 expected
stream incompatibility); **21 existing real Envoy tests passed**, none skipped,
including positive SSE controls. The latter are the Envoy suites, not 21
additional agentgateway cases.

Reuse: policy loading, scanners, JSON rewriting, gRPC service, and the SSE
fixture are unchanged. Keep Envoy for guarded SSE on this baseline. A future
agentgateway adapter would need to implement full-duplex framing, output EOF,
and cancellation before testing holdback, progressive release, or late errors.
The [compatibility audit](https://github.com/kaito-project/production-stack/pull/301)
tracks buffered field coverage, native upstream HTTP errors, and in-band SSE
errors separately; this probe does not implement or validate those fixes.

[modes]: https://github.com/agentgateway/agentgateway/blob/b22a72a024a29699b559ea8df2deb32c7bcb4ccf/crates/agentgateway/src/http/ext_proc/processing.rs
[mutations]: https://github.com/agentgateway/agentgateway/blob/b22a72a024a29699b559ea8df2deb32c7bcb4ccf/crates/agentgateway/src/http/ext_proc/mutation.rs
[processor]: https://github.com/kaito-project/production-stack/blob/e33a70a77b1cf1ec0606fe9b8f37c241a160b398/kaito-guard-ext-proc/ext_proc/server.py
