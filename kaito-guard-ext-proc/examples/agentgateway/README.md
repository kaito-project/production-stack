# agentgateway response guard: local compatibility probe

For Kubernetes manifests, Azure Cloud Shell scripts, and separate managed
routing vs standalone guard acceptance criteria, see the [AKS demo](aks/README.md).

The PoC supports buffered JSON and guarded text SSE through agentgateway.
For SSE, pair gateway `fullDuplexStreamed` with processor
`--response-body-mode FULL_DUPLEX_STREAMED --policy PATH`. This is a separate
wire adapter, not Envoy `STREAMED`. Both reuse the same parser, policy,
scanner, holdback, normal finish and cancellation.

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
ENVOY_BINARY="$d/envoy" "$d/venv/bin/python" -m pytest -q tests -rs
```

The [probe](probe.py) starts the official gateway executable, the PoC
Python gRPC server, and a synthetic HTTP upstream on local ports, then tears
them down after each case. No Docker, account, model, or cluster is needed.
It sends a POST through the [response-only route](config.yaml.in), not directly
to the processor. The policy matches `secret`. A missing gateway binary is
an error, not a skipped test.

## Results and compatibility matrix

Versions: [agentgateway v1.8.1](https://github.com/agentgateway/agentgateway/tree/b22a72a024a29699b559ea8df2deb32c7bcb4ccf),
[processor baseline](https://github.com/kaito-project/production-stack/tree/e33a70a77b1cf1ec0606fe9b8f37c241a160b398/kaito-guard-ext-proc),
[`kaito-guardrail-core==0.2.2`](https://pypi.org/project/kaito-guardrail-core/0.2.2/),
Envoy 1.36.11. The branch includes the SSE error fix
[`2c7a34a`](https://github.com/kaito-project/production-stack/pull/303) and HTTP error fix
[`da050d9`](https://github.com/kaito-project/production-stack/pull/305).

| Capability | Result on agentgateway | Evidence |
|---|---|---|
| Request phases / buffered response | Request headers skipped, request body disabled; response headers sent, body buffered. Clean JSON returned HTTP 200 byte-for-byte, with original ETag. | HTTP `allow` |
| Body and header mutation | HTTP 200, `a secret` became `a [REDACTED]`; original ETag removed. Any returned Content-Length must match the bytes read. | HTTP `redact` |
| ImmediateResponse before delivery | HTTP 403, only `Blocked by test policy.` reached the client. | HTTP `block` |
| Text SSE | Approved prefixes emitted in two gated reads before upstream EOF. A short safe reply completes normally, `se` + `cret` is redacted across events, and exactly one `[DONE]` ends a successful stream. | `progress`, `sse`, `sse-clean`; [gateway modes][modes] |
| HTTP EOF vs gRPC close | Full-duplex output uses `streamed_response` and its own end flag. Input HTTP end plus valid SSE completion is required to flush. Cutting HTTP before the last chunk, even *after* upstream `[DONE]`, does not release pending text. | `truncated`, `missing-done`; [gateway mutations][mutations] |
| Late block or failure | No pending text or normal completion on block, scanner exception, or upstream SSE error. Killing a separate processor process after approved output leaves only the released prefix. | `block` in the live SSE suite, `scanner`, `in-band`, `rpc-stop` |
| Client cancellation | Downstream disconnect while holding text or after approved output closes the guard stream without `finish`. The controlled upstream observes socket EOF before teardown in both cases. | `cancel-pending`, `cancel-after-output` |
| Native upstream HTTP errors | Buffered switches body mode to `NONE` only on a validated error status (gateway must allow overrides); full duplex explicitly relays error bytes without scanning. Both preserve 429, `Retry-After`, and the SSE-shaped error body. | `buffered-429`, `sse-429` |

**Client contract:** after headers are committed the gateway cannot replace HTTP
200 or retract approved text. On the tested gateway, failed streams can end
with a normal HTTP chunk terminator but **without SSE `[DONE]`**. A client
must treat missing `[DONE]` as incomplete; HTTP EOF alone does not mean success.
The upstream cancellation observation is a socket close, not proof that an
arbitrary model server stops compute. This is a loopback text-only PoC with
separately configured buffered and SSE routes/modes, not a deployment or
an automatic per-request mode selector. HTTP trailer handling is not certified.

[modes]: https://github.com/agentgateway/agentgateway/blob/b22a72a024a29699b559ea8df2deb32c7bcb4ccf/crates/agentgateway/src/http/ext_proc/processing.rs
[mutations]: https://github.com/agentgateway/agentgateway/blob/b22a72a024a29699b559ea8df2deb32c7bcb4ccf/crates/agentgateway/src/http/ext_proc/mutation.rs
