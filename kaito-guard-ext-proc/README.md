# KAITO guardrail ext_proc

This package is the Envoy gateway adapter, not a guardrail implementation.
SSE framing, OpenAI chunk parsing, and scan-before-release holdback come directly
from the KAITO-owned `kaito-guardrail-core` package. There is no local parser,
holdback algorithm, scanner, or guard engine.

The server registers Envoy's `envoy.service.ext_proc.v3.ExternalProcessor`
service and listens on `[::]:9000`. With an injected policy, `Process` scans
buffered OpenAI Chat Completions JSON responses through core's policy scanning API.
Set `streaming=True` at startup to process single-choice text SSE responses instead.

In either mode, an upstream HTTP 4xx or 5xx is an error response, not a model
completion. With a single valid `:status` in that range the processor finishes
at response headers without inspecting or rewriting the error body. Envoy
forwards the upstream status, body bytes and application headers (including
`WWW-Authenticate` and `Retry-After`); error bodies are **not scanned**, even
when their media type is `text/event-stream`. Envoy may reframe the message;
the original `Content-Length` or transfer encoding is not guaranteed.
This follows the [data-plane error contract](../docs/proposals/20260519-data-plane-error-handling.md).
An HTTP 200 response does not take this path, even if its JSON contains `error`.

With no arguments, the processor logs a warning and forwards responses without
scanning. Pass `--policy PATH` to enable scanning. See the
[local container example](#container).

## Run and test

Requires Python 3.12 or newer, matching the shared core's minimum. From the
repository root:

```sh
cd kaito-guard-ext-proc
python -m pip install -e '.[dev]'
python -m ext_proc.server
```

```sh
python -m pytest
```

Runtime dependencies are defined in `setup.py`. The shared core is pinned to
the published PyPI package `kaito-guardrail-core==0.2.2`, which supplies scanner
configuration, buffered policy scanning, real scanner/window adaptation, and
SSE/parser/window APIs. See
the [0.2.2 release](https://github.com/kaito-project/kaito-guardrail-core/releases/tag/kaito-guardrail-core-v0.2.2).
`xds-protos`, published by the gRPC project, supplies the generated Envoy
protobuf messages and service.

For a pinned compatibility matrix, reproducible characterization tests, and
unresolved product decisions, see [the compatibility audit](COMPATIBILITY.md).
It distinguishes rejection, omission, and unscanned pass-through; it is not a
claim of full OpenAI/vLLM or agentgateway compatibility.

## Guardrail policy configuration adaptation

`ext_proc.policy.GuardrailPolicyConfig` validates an already-decoded guardrail
policy configuration and delegates scanner configuration and construction to
`guardrail_core.config`. It does not load files or define a local scanner registry.

```python
from ext_proc.policy import GuardrailPolicyConfig

policy = GuardrailPolicyConfig.from_dict({
    "action": "block",
    "blockMessage": "The response was blocked.",
    "scanner_configs": [
        {"type": "ban_substrings", "substrings": ["secret"]},
        {"type": "regex", "patterns": ["private"], "action": "redact"},
    ],
})
scanners = policy.build_scanners()
```

Only `action`, `blockMessage`, and `scanner_configs` are accepted at the policy level.
The default action is `block`; each scanner can override it with `block` or
`redact`. `blockMessage` defaults to
`The model output was blocked by output guardrails.` and must be a non-empty
string. `scanner_configs` must be a non-empty list of configuration mappings;
the old `scanners` key is rejected as an unknown field. Shared core owns scanner names,
field normalization, validation, and construction. Buffered scanner construction
preserves configured order; streaming execution follows the core ordering below.

Malformed policies raise `PolicyConfigError` instead of silently disabling
guardrails or skipping entries. Core validation errors include the scanner
entry index and retain the original cause. Scanner construction exceptions
propagate unchanged. Returned scanners implement core's buffered
`scan(prompt, output)` protocol. `build_window_scanner(prompt=..., holdback_len=...)`
delegates streaming adaptation and fresh scanner construction to the shared
`ScannerWindowAdapter`; no local scanner execution or detection logic is added.

## Buffered Envoy response processing (Phase 3.1)

Inject a validated policy at startup, not through Envoy metadata or client input:

```python
import asyncio

from ext_proc.policy import GuardrailPolicyConfig
from ext_proc.server import serve

policy = GuardrailPolicyConfig.from_dict({
    "action": "block",
    "scanner_configs": [
        {"type": "ban_substrings", "substrings": ["secret"]},
    ],
})
asyncio.run(serve(policy=policy))
```

Tests can pass the same policy directly to `ExternalProcessorServicer(policy)`.
Scanner construction is checked before starting the server; invalid policies or
construction errors fail startup rather than disabling protection. The CLI
loads a local JSON policy file and polls its contents every second. Valid updates
are applied without restarting the server, after strict JSON/configuration
validation and successful scanner construction for the startup mode (including
streaming support for SSE). Invalid updates, scanner construction failures, and
temporarily unreadable or missing files are logged and leave the last valid
policy active; they never disable scanning.

Each `Process` call takes one policy snapshot at entry. In-flight JSON responses
and SSE streams keep that snapshot, including its block message, while new calls
use the latest valid policy. Each SSE stream still builds its own scanners and
window; no mutable stream state is shared. Policies injected directly in Python
remain static unless a file-backed `ext_proc.policy_reload.PolicyStore` is passed
as `policy_store` to `serve`.

The poller reopens the configured path on every check, so Kubernetes ConfigMap
symlink switches are detected. One second is the check interval, not a guarantee
that Kubernetes propagates mounted ConfigMap updates within one second. Mount
the ConfigMap directory rather than a `subPath` file, which Kubernetes does not
update. The background task is cancelled and awaited when the server stops.
Response-body mode remains fixed at startup; policy reload does not switch
between `BUFFERED` and `STREAMED`. No file-watching dependency is required.

Configure Envoy's ext_proc filter with `failure_mode_allow: false`,
`allow_mode_override: false`, and these processing modes:

```yaml
processing_mode:
  request_header_mode: SKIP
  request_body_mode: NONE
  request_trailer_mode: SKIP
  response_header_mode: SEND
  response_body_mode: BUFFERED
  response_trailer_mode: SKIP
```

Keep Envoy's response buffering limit configured for the deployment. Do not use
observability mode, partial buffering, or streamed body modes. Envoy configuration
owns mode selection; the processor never returns `mode_override`. When Envoy
provides `protocol_config`, an explicit response-body mode other than `BUFFERED`
is rejected with HTTP 502. Without that field, the processor still requires a
complete body but cannot independently verify the configured mode. Request
headers, if sent, are acknowledged without capturing a prompt; scans use an
empty prompt.
Envoy is responsible for message ordering and delivering the buffered body;
the processor does not maintain per-RPC sequencing state.

- Only uncompressed `application/json` responses are supported. Content-type
  parameters are accepted. SSE, plain text, compressed bodies, header-only
  responses, and bodies without `end_of_stream` are rejected with HTTP 502.
  Responses carrying trailers are outside this phase's scope.
- Each `choices[*].message.content` must be a string. The optional message
  fields `reasoning`, `reasoning_content`, and `refusal` must be strings or null.
  Within each choice, these text fields are scanned independently after content, in the order listed,
  through `guardrail_core.buffered.scan_policy_output()`, which constructs fresh
  scanners for each field. Fields and choices are not concatenated. The gateway
  delegates policy execution directly to core rather than maintaining a local
  scanning wrapper.
  Empty strings are allowed. Tool-call-only responses, null/missing content,
  multipart content, empty choices, malformed UTF-8/JSON, duplicate JSON object
  keys at any depth (including escaped equivalents), and unexpected
  structures are outside this scope and produce HTTP 502, never a successful
  scan or an uninspected pass-through. The only supported non-null message
  metadata is `role: "assistant"`. Non-null `tool_calls`, `function_call`, and
  unknown message fields reject the whole response with HTTP 502, even when
  empty or accompanied by text. Tool arguments are never rewritten. Missing or
  null optional fields are preserved. All choices are validated before any
  policy scan: invalid structure takes precedence over a policy block (502, not 403).
  This allowlist applies to `message`, not
  to choice-level or top-level metadata.
- Core executes scanners in configured order, respecting per-scanner action overrides.
  A blocker hit rejects the entire response with HTTP 403 and `blockMessage`,
  including when reasoning or a later choice is blocked, even after an earlier
  field was redacted. A redactor hit uses its sanitized string, including an
  empty string; missing or unchanged sanitization blocks.
  Secrets sanitization is rescanned and must pass unchanged before release.
  Unlike streaming, this path does not reorder redactors before blockers.
- Passing responses retain the original body bytes. Redaction replaces only the
  corresponding scanned strings, preserving other accepted JSON fields,
  including `usage` and `finish_reason`. JSON whitespace/escaping may change. Body
  replacement sets `content-length` to the actual UTF-8 body byte count and removes
  stale digest/cache-validator headers through the buffered body response's
  header mutation.
- Parsing/scanning errors return a fixed HTTP 502 response and a generic server
  log without model text or scanner exception details. Unsupported processing
  message types abort the RPC; Envoy must fail closed on RPC errors.
  Cancellation discards the call without releasing a pending body.

The gRPC tests use the real protobuf service, transport, and core scanners to
verify pass, redact, block, and failure paths. Additional tests run a real
Envoy 1.36.11 between an HTTP client, a split-write upstream, and the gRPC
processor. They assert HTTP 403 with exactly the block message and no original
body content, and HTTP 200 with the expected redacted content/reasoning JSON,
correct byte-level `Content-Length`, and no stale ETag. This is not the full
deployment E2E matrix.

CI downloads the checksum-pinned official Envoy binary and runs these tests.
Locally, provide an Envoy binary to include them (otherwise they are explicitly
skipped):

```sh
ENVOY_BINARY=/path/to/envoy python -m pytest tests/test_envoy.py
```

## Guardrail stream adapter

`ext_proc.guardrail_stream.GuardrailStream` connects SSE bytes, shared OpenAI
parsing, and the shared scan-before-release window for one response:

```python
from ext_proc.guardrail_stream import GuardrailStream
from ext_proc.policy import GuardrailPolicyConfig

policy = GuardrailPolicyConfig.from_dict({
    "action": "block",
    "scanner_configs": [
        {
            "type": "ban_substrings",
            "substrings": ["secret"],
        },
        {"type": "invisible_text", "action": "redact"},
    ],
})
stream = GuardrailStream.from_policy(policy, prompt=prompt)
try:
    for wire_bytes in upstream:
        result = stream.feed(wire_bytes)
        emit(result.chunks)
        if result.blocked:
            refuse(policy.block_message)
            break
    else:
        result = stream.finish()
        emit(result.chunks)
        if result.blocked:
            refuse(policy.block_message)
finally:
    stream.cancel()
    upstream.close()
```

`from_policy()` builds fresh real core scanners for each response, forwards the
request prompt, and honors per-scanner action overrides. Core runs **all redactors
before blockers**, even when a blocker is configured first; relative order is
preserved within each group. Core derives the minimum holdback with a **256
Unicode-code-point floor**, increasing it for longer configured substrings.
An explicitly smaller `holdback_len` is rejected. Short responses are retained
until valid completion rather than immediately scanned or progressively emitted.
Blocking discards the current batch and retained
tail; redaction is applied before release, including an empty sanitized output.
The existing `GuardrailStream(scanner, holdback_len=...)` API remains available
for caller-supplied `WindowScanner` implementations.

Core 0.2.2 supports `ban_substrings` in default `word` or explicit `str` mode,
`invisible_text`, `secrets`, and `sensitive`, in block/redact modes. Word matching
uses the previously released character as left context and defers an unconfirmed
right boundary until more text or normal EOF. Secrets redaction requires
`redact_mode="all"`; core rescans the sanitized text and blocks if verification
fails. There is no blanket requirement that every redactor be a fixed point.

`contains_all=True`, regexes, JSON, and cumulative reading/token limits remain
unsupported for streaming and raise an indexed `StreamingPolicyError` before a
stream is created. Buffered construction still supports all eight scanner types.
Detection is bounded by the retained window, not a whole-response guarantee;
the core owns these scanner-specific semantics. Scanner exceptions propagate
through `WindowScanError` and close the stream without flushing.

The caller supplies upstream ownership, emission, and refusal/error policy.
Only emit returned chunks; stop and refuse on block.
The adapter accepts empty choices as metadata; non-empty choices must contain
exactly one choice with index zero. It requires `[DONE]` **and** successful EOF
framing validation before flushing. Data after DONE is rejected; comments are
ignored. Finish, block, errors, and cancellation permanently close the adapter;
subsequent input or finish raises `RuntimeError`. `cancel()` is idempotent and
discards pending text without scanning or flushing.

Shared framing and scanner exceptions propagate. Invalid parsed events or
choice policy violations raise `GuardrailStreamError`, without including model
text. Call `cancel()` on upstream failure/cancellation, never `finish()`.
`sse_output=True` opts into rebuilt SSE instead of plain approved text chunks.
The default text-only API is unchanged.

### Rebuilt SSE output

Text, role, and finish events carry the upstream `id`,
`object="chat.completion.chunk"`, `created`, and `model`. The first chunk with a
non-empty `choices` array (even a role-only choice) must supply all four fields
with valid values. The adapter uses these cached values for all rebuilt chunks
and ignores later response metadata, even a different `id`. Later text still
goes through the scanner. Chunks with `choices: []` neither initialize the
cache nor produce output.

Only one text choice with index zero is supported. Assistant-role events are
preserved separately; `finish_reason` is recorded and emitted after approved text,
followed by exactly one `[DONE]`, only when `finish()` validates normal completion.
An omitted or `null` `finish_reason` is allowed. A non-null reason must be
`stop`, `length`, `tool_calls`, `content_filter`, or `function_call`; otherwise
the stream is rejected without emitting a terminal event or `[DONE]`.
Receiving `[DONE]` alone never flushes held-back text. The caller must wait for
normal upstream EOF before calling `finish()` and use `cancel()` on failure.
Choice-level `logprobs` and the vLLM extensions `stop_reason` and `token_ids`
may be omitted or `null` and are never forwarded. A non-negative integer
`stop_reason` (including zero) is also accepted on a terminal chunk with a valid,
non-null `finish_reason`, and is dropped from rebuilt output. This supports
vLLM token-ID stop reasons such as Gemma's `stop_reason: 106`. Booleans, strings,
floats, negative values, and non-null `stop_reason` on non-terminal chunks
are rejected. Non-null `logprobs` and `token_ids` remain unsupported.
Usage and non-allowlisted top-level metadata
are not forwarded. `tool_calls`,
`function_call`, `refusal`, other non-text delta fields, and unsupported choice
fields fail closed.

## Streaming Envoy processing

Inject a [validated policy](#guardrail-policy-configuration-adaptation) into
`ExternalProcessorServicer(policy, streaming=True)` or
`serve(policy=policy, streaming=True)`. Core streaming-policy
validation and scanner construction fail startup for unsupported policies.
The equivalent CLI flags are `--policy PATH --response-body-mode STREAMED`. Request headers
are acknowledged without capturing a prompt; scans use an empty prompt.

Configure Envoy with `failure_mode_allow: false`, `allow_mode_override: false`,
and the following static modes (the complete runnable test configuration is in
[`tests/envoy_sse.yaml`](tests/envoy_sse.yaml)):

```yaml
processing_mode:
  request_header_mode: SKIP
  request_body_mode: NONE
  request_trailer_mode: SKIP
  response_header_mode: SEND
  response_body_mode: STREAMED
  response_trailer_mode: SKIP
```

Use blocking ext_proc with uncompressed `text/event-stream` responses; media-type
parameters are accepted. Observability, buffered, partial-buffered, full-duplex,
HTTP trailers, JSON, and ordinary text are unsupported. Unsupported response
types and explicit incompatible modes fail closed. Configuration owns mode
selection; header acknowledgements never override it.

Every Envoy body chunk gets exactly one body response, including an explicit
empty replacement while the core holds text. Upstream bytes are never forwarded
directly. The header response removes content length and stale validators and
sets `Cache-Control: no-store`; streaming output has no fixed content length.

### HTTP completion

Only `choices[0].delta.content` enters the scanner/window. Chunk boundaries may
change; assistant-role events may precede held-back text.
**Receiving `[DONE]` does not finish the response or release held-back text.**
Only a body request carrying normal HTTP EOF (`end_of_stream`) permits
`finish()`. Missing DONE, truncated SSE (even after DONE), or extra data after
DONE is an error. Comments after DONE are harmless. RPC EOF is not HTTP EOF.
An SSE data event named `error`, or a JSON chunk with a non-null top-level
`error`, terminates the stream without forwarding the error details, flushing
pending text, or emitting finish/`[DONE]`. Usage-only chunks without an error
remain valid metadata. The JSON check uses the shared parser's decoded object:
duplicate keys are not rejected separately (the last value wins). The adapter
does not parse the payload a second time.

### Fail-closed boundary and cancellation

Blocks and parse/scanner errors discard the current output batch and holdback.
While downstream headers remain replaceable, Envoy can return HTTP 403 with
`blockMessage` for blocks or a fixed 502 for processing/unsupported-response
errors. **After headers commit, even before any body bytes are sent, Envoy can
only abort the stream, not change the status to 403/502.** No terminal event or
`[DONE]` is emitted; clients may see HTTP 200 followed by an incomplete stream.
Already-delivered approved text and metadata cannot be retracted. Model text
and scanner exception details are not logged or returned.

Cancellation and upstream resets discard per-RPC state without `finish()` or
flushing. Missing HTTP EOF aborts the RPC.

### Integration tests

[Real Envoy tests](tests/test_envoy_sse.py) cover completion, truncation, blocks,
scanner errors, cancellation, and cross-event redaction over HTTP.
CI uses checksum-pinned Envoy 1.36.11 with mode overrides disabled.
Locally these tests skip unless an Envoy binary is available. From this directory:

```sh
ENVOY_BINARY=/path/to/envoy python -m pytest tests/test_envoy_sse.py
```
## Shared streaming contracts

Import the APIs from their owning package; no ext_proc compatibility layer is
needed:

```python
from guardrail_core.streaming.openai import (
    OpenAIChatChunkParseStatus,
    parse_openai_chat_sse_event,
)
from guardrail_core.streaming.sse import SSEFramer
from guardrail_core.streaming.window import (
    StreamingBufferWindow,
    WindowScanner,
    WindowScanError,
    WindowScanResult,
)
```

The old `ext_proc.streaming.sse_parser` module and its `split_sse_events`,
`parse_sse_event`, `is_done_event`, and `SSEParseError` interfaces are removed.
They had no production callers. This intentionally
adopts the shared contracts rather than reproducing the old compatibility rules.

### Framing and parsing

Create one `SSEFramer(max_event_bytes=...)` per response, feed upstream bytes
in order, and call `finish()` once at normal EOF.

- Keep the framer's event-size bound: the default is 1 MiB, including wire
  delimiters. Do not set the bound from the size of the current input buffer.
- `feed()` and `finish()` return `SSEEvent` objects. `event.raw_bytes` preserves
  the original bytes, including delimiters, and `event.data` contains joined SSE
  data fields. LF, CRLF, CR, split UTF-8 characters, and an initial BOM are handled
  by core, not decoded or normalized locally.
- Incomplete EOF, invalid UTF-8, and oversized events raise shared framing
  exceptions. There is no incomplete-remainder success fallback.
- `parse_openai_chat_sse_event(event)` returns a shared result with `PARSED`,
  `DONE`, `NO_DATA`, `MALFORMED_JSON`, or `INVALID_PAYLOAD` status. Malformed or
  invalid data enters the adapter's explicit failure path, not be
  treated as harmless empty content.
- Choice indexes must be explicit integers; omitted indexes are not defaulted
  locally. A bare `[DONE]` without a data field is not an SSE DONE event.
- The shared parser retains all choices, including non-text entries. It does
  not enforce a product's single-choice policy. The guardrail stream adapter
  validates this policy; future `Process` integration must also restrict
  requests to `n=1`. Do not concatenate different choices.

### Holdback and stream lifecycle

Create one `StreamingBufferWindow(scanner, holdback_len=...)` per response
(or per choice). Pass decoded content to `feed()` and release only the returned
`WindowEmitResult.chunks`. Core owns buffering, scanner invocation, redaction,
blocking, and safe-prefix release.

- `holdback_len` is measured in Unicode code points, not bytes or graphemes.
  The caller must choose enough holdback for the scanner's cross-chunk matching
  requirements; an insufficient value cannot prevent partial-match release.
- The scanner implements `WindowScanner.scan(text, *, flush, preceding_char)`
  and returns `WindowScanResult`. Configured real scanners use core's
  `ScannerWindowAdapter`, not a second local scanner or holdback implementation.
- Stop emission and discard the response window when a result is blocked.
  Scanner exceptions permanently block the shared window and raise
  `WindowScanError` with the original exception chained.
- Call `flush()` only after normal completion and successful framer `finish()`.
  EOF truncation, parse failures, cancellation, and upstream errors must discard
  the window **without flushing retained text**. A DONE marker does not excuse a
  truncated trailing event.
- Cancellation propagates; the caller owns upstream closure, refusal responses,
  and terminal response state. Unlike `SSEFramer.finish()`, window `flush()` does
  not close the window. Do not reuse a completed or abandoned response's window.

The guardrail stream adapter manages these lifecycle rules; `Process` supplies
transport and policy handling, not a second scanner or holdback implementation.

## CI

The `kaito-guard-ext-proc` job installs `.[dev]` with Python 3.12, exercises the
pinned shared framing/parser/window APIs and the policy-created real scanners,
runs the gRPC lifecycle tests, downloads the checksum-pinned official Envoy
1.36.11 binary for the buffered and streaming integration tests, and builds the container.
The image is not published.

To run just the CI end-to-end suite from this package directory:

```sh
ENVOY_BINARY=/absolute/path/to/envoy python -m pytest -v tests/test_envoy.py tests/test_envoy_sse.py
```

These tests send HTTP requests through a real Envoy process backed by the gRPC
processor and a local HTTP upstream (no model or cluster required). Both modes
cover clean, redacted, blocked, and malformed responses. Streaming also checks
matches split across SSE events: redaction completes with `[DONE]`, while a
block after headers are committed interrupts the stream without a success marker.

## Container

The [local Compose example](examples/local/compose.yaml) builds the processor
image from the [ext_proc Dockerfile](../docker/Dockerfile.kaito-guard-ext-proc), mounts
[policy.json](examples/local/policy.json) read-only, and starts Envoy and an
HTTP fixture upstream. No model, API key, or cluster is needed. Only Envoy
is exposed, at `127.0.0.1:18080`. Requires Docker Compose 2.23.1+.
From the repository root:

```sh
cd kaito-guard-ext-proc/examples/local
export BODY_MODE=BUFFERED
docker compose up --build -d
curl --retry 8 --retry-all-errors --retry-delay 1 -fsS http://127.0.0.1:18080/chat.json
```

Expect HTTP 200 and `hello [REDACTED]` in `choices[0].message.content`.
Switch the same processor and Envoy route to streaming:

```sh
export BODY_MODE=STREAMED
docker compose up -d --force-recreate
curl --retry 8 --retry-all-errors --retry-delay 1 -fsSN http://127.0.0.1:18080/chat.sse
```

The content deltas combine to form `hello [REDACTED]`, and the stream ends
with `data: [DONE]`.
The fixture splits `secret` between two SSE events. The demo serves files
with GET; it is not a model API. `BODY_MODE` sets the response body mode for
both Envoy and the processor at startup.

To use your own JSON policy, set `POLICY_FILE` to its absolute host path and
run `docker compose up -d --force-recreate`. Policy changes require restart.
For a buffered block example, copy `policy.json` to `block.json` and change
its `action` to `block`. Recreate the containers with that policy, then request
the JSON fixture:

```sh
export POLICY_FILE="$PWD/block.json" BODY_MODE=BUFFERED
docker compose up -d --force-recreate
curl --retry 8 --retry-all-errors --retry-delay 1 -i http://127.0.0.1:18080/chat.json
```

Expect HTTP 403. With streaming, a block after headers are sent aborts the
stream rather than changing the HTTP status.

To check fail-closed behavior, stop the processor **without** stopping Envoy:

```sh
docker compose stop processor
curl -i http://127.0.0.1:18080/chat.json
docker compose down
```

Expect a 5xx, not the upstream fixture. The example uses blocking ext_proc,
`failure_mode_allow: false` and `allow_mode_override: false`. An explicitly
selected mode without a policy, or a supplied policy that cannot be read,
parsed or used in that mode, fails startup; it does not fall back to passthrough.
