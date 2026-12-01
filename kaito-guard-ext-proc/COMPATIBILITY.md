# Guardrail compatibility characterization

## Baseline and evidence

- Production-stack baseline: **`87e5c5d1366bd00a8dd75f96e5786a2a9f95e839`**,
  upstream `main` fetched on 2026-12-01. It includes the terminal integer
  `stop_reason` and buffered `message.reasoning` fixes.
- This audit changes tests and documentation only. Runtime code remains at that
  baseline. Code references below are immutable baseline permalinks; test links
  refer to the audit revision containing this document.
- Python 3.12.3, `kaito-guardrail-core==0.2.2`, and checksum-verified Envoy
  1.36.11. Envoy's SHA256 is
  `989b0ad23ad306acf917ac04d8c32cbe6d351883d2f22219cbe4a1e93bcba208`.
- Inputs are synthetic, use a `ban_substrings` policy matching `secret` unless
  stated otherwise, and contain no credentials or captured model responses.
  The SSE matrix describes the Envoy path (`sse_output=True`), not the default
  text-only adapter API.
- Tests named `test_characterizes_*` record **current behavior**, not a promise
  that it is desirable. Update them alongside any approved behavior change;
  passing tests do not resolve a pending product decision.

Handling vocabulary:

| Handling | Meaning |
|---|---|
| Scan | Apply the configured policy before releasing the text. |
| Omit | Accept the upstream field but do not include it in rebuilt output. |
| Reject | Reject the response or terminate the stream; see the HTTP boundary below. |
| Unscanned pass-through | Preserve the field without applying the policy to it. |

P1 means validate/decide before claiming broader model compatibility or response
protection; P2 means document and evaluate when expanding the supported contract.
These are work priorities, not vulnerability severities.
Dispositions are **fix**, **retain and document**, or **team decision required**.
No new runtime fix is authorized by this audit.

## Priority findings and open decisions

Every expected behavior marked **TBD** is intentionally unresolved.
All listed reproductions passed in the runs recorded below.

| ID / priority | Current input and reproduced outcome | Expected behavior / disposition | Evidence: baseline code and exact test | Impact on supported deployments |
|---|---|---|---|---|
| B1 / P1 | Buffered `content` and string `reasoning` are scanned independently. Either can be redacted; a reasoning hit in the first/later choice blocks the entire response even after content redaction. Missing/null reasoning is preserved. | Retain and document the existing supported behavior. | [Body scanning][body]; [`test_process_redacts_each_choice_preserving_other_fields`](tests/test_server.py), [`test_reasoning_blocks_whole_response_after_content_redaction`](tests/test_server.py), [`test_process_preserves_original_bytes_for_optional_safe_reasoning`](tests/test_server.py). | Covers the previously reported Gemma field shape; no new model invocation in this audit. |
| B2 / P1 | With string content, `reasoning_content`, `tool_calls`, `function_call`, `refusal`, and an arbitrary `extension_text` survive unscanned. Synthetic `secret` remains under both block and redact policies, including when content is redacted. | **TBD; team decision required.** Define supported text-bearing fields and scan, omit, or reject each one. Do not silently call the whole JSON protected. | [Field selection][fields]; [`test_characterizes_buffered_unscanned_fields`](tests/test_server.py), 10 cases. | Actual field emission in supported deployments is unconfirmed. Demonstrated coverage boundary, not a confirmed new deployment leak. |
| B3 / P2 | `content="se"` and `reasoning="cret"` pass a policy banning `secret`: fields are not concatenated. | **TBD; team decision required** on whether independent-field scanning is sufficient. No cross-field guarantee today. | [Independent scans][fields]; [`test_characterizes_buffered_fields_are_not_concatenated`](tests/test_server.py). | No real cross-field sample evaluated. |
| S1 / P1 | Terminal `finish_reason="stop", stop_reason="END"` rejects and discards pending text. Integer 0/106 and null are accepted and omitted. Nonterminal non-null values still reject. | **TBD; team decision required**, with a narrow fix candidate for terminal stop strings if included in the supported vLLM contract. Preserve terminal validation and scan-before-release. | [Stop metadata validation][choice]; [`test_characterizes_string_stop_reason_rejection`](tests/test_sse_output.py), [`test_vllm_terminal_chunk_drops_supported_extensions`](tests/test_sse_output.py), [`test_stop_reason_on_non_terminal_chunk_fails_closed`](tests/test_sse_output.py). | Integer Gemma case already fixed. Stop-string emission on supported deployments remains unconfirmed. |
| S2 / P1 | SSE delta `reasoning`, `reasoning_content`, `tool_calls`, `function_call`, `refusal`, and `audio`: omission accepts; explicit null or a value rejects. No pending tail is flushed after rejection. | **TBD; team decision required.** Separate text needing inspection from empty/auxiliary values; do not blindly forward unknown deltas. | [Delta allowlist][delta]; [`test_characterizes_sse_delta_field_presence`](tests/test_sse_output.py), 18 cases. | Independent reasoning fields may differ from the earlier Gemma sample, whose text arrived in `delta.content`. Fresh supported-model samples are needed. |
| S3 / P1 | Unknown choice field `weight_versions`: omission accepts; null and `[]` reject. The generic unknown-field rejection is not limited to this example. | **TBD; team decision required** on auxiliary metadata handling. Do not infer safety for arbitrary future fields. | [Choice allowlist][choice]; [`test_characterizes_sse_choice_metadata_presence`](tests/test_sse_output.py), [`test_unsupported_choice_extensions_fail_closed`](tests/test_sse_output.py). | Conditional: affects a deployment only if the field is serialized. Schema presence alone does not establish wire behavior. |
| E1 / P1 | Real Envoy, buffered mode: upstream 401/429/500 with `application/json` and `{"error":...}` becomes complete HTTP 502 with `Guardrail response processing failed.` Original error text, the supplied 401 `WWW-Authenticate`, and 429/500 `Retry-After` are not returned. | **TBD; team decision required** on status, safe error-body handling, and error-header preservation. No error pass-through change here. | [Headers/body processing][buffered-http]; [`test_characterizes_envoy_buffered_upstream_error_replacement`](tests/test_envoy.py), 3 cases, including delta-seconds and HTTP-date retry values. | Status/body/header behavior confirmed using a synthetic upstream. Real authentication/rate-limit failure samples remain unverified. |
| E2 / P1 | Real Envoy, streaming mode: the same upstream JSON errors become complete HTTP 502 with `Unsupported guardrail response.` They are rejected at the content-type check; supplied authentication/retry headers are also absent downstream. | **TBD; team decision required**, separately from malformed SSE after headers. This test does not characterize every possible upstream error format. | [Streaming header checks][stream-http]; [`test_characterizes_envoy_streaming_upstream_json_error_replacement`](tests/test_envoy_sse.py), 3 cases with the same error headers as E1. | Same evidence limit as E1. No claim that every non-2xx response follows this path. |
| E3 / P1 | HTTP 200 SSE: after an initial text choice, an in-band JSON `error` object without `choices` (with or without `event: error`) followed by `[DONE]` and normal EOF produces only the text and one `[DONE]`. The downstream HTTP response completes, indistinguishable from the usage-only control. Without `[DONE]`, the error control aborts after committed headers and the short pending text is discarded. | **TBD; team decision required** on distinguishing provider errors from optional metadata and signaling failure without exposing provider error text. | [SSE consumption][consume], [completion][completion]; [`test_characterizes_envoy_in_band_sse_error`](tests/test_envoy_sse.py), 4 wire cases. | Confirmed with real Envoy and a synthetic upstream only. Whether supported models emit either error sequence is unknown. |

For S1/S3, the separately pinned
[vLLM schema at `fa751295eef1d9c7c399dd3c1e4c0c47dfc3f795`](https://github.com/vllm-project/vllm/blob/fa751295eef1d9c7c399dd3c1e4c0c47dfc3f795/vllm/entrypoints/openai/chat_completion/protocol.py#L195)
declares streaming `stop_reason: int | str | None` and optional choice-level
`weight_versions`. This establishes a schema difference, not compatibility with
every vLLM release or evidence that these values occurred in the demo deployment.

## Existing boundaries to retain and document

The disposition below is a recommendation consistent with the documented scope,
not approval to expand it. Real-deployment coverage is not established by these
synthetic tests.

| ID / priority | Current behavior and reproduced result | Expected behavior / disposition | Evidence: baseline code and exact test |
|---|---|---|---|
| L1 / P2 | Buffered content must be a string; tool-only/null/multipart content, malformed JSON/UTF-8, duplicate keys, and empty choices reject with generic 502. | Retain and document text-only scope; other shapes require a separate team decision. | [Body parser][body]; [`test_process_rejects_malformed_or_non_text_responses`](tests/test_server.py), [`test_process_rejects_duplicate_json_keys_without_releasing_original`](tests/test_server.py). |
| L2 / P2 | SSE choice `logprobs` and `token_ids`: missing/null accepts and omits; `{}`/`[]` reject even though empty. | Retain and document **non-null**, not merely nonempty, rejection. No feature expansion. | [Choice checks][choice]; [`test_characterizes_sse_choice_metadata_presence`](tests/test_sse_output.py), [`test_non_null_logprobs_fails_closed`](tests/test_sse_output.py). |
| L3 / P2 | Nonempty SSE choices must be a single index-zero choice; multiple choices and nonzero indexes reject. Buffered mode can scan multiple choices. | Retain and document single-choice streaming; do not claim support for complete `n>1` output. | [Choice cardinality][consume]; [`test_invalid_choice_or_payload_discards_pending`](tests/test_guardrail_stream.py), [`test_process_blocks_whole_response_on_later_choice`](tests/test_server.py). |
| L4 / P2 | Usage-only SSE chunks are accepted but produce no usage output. | Retain and document omission, not rejection or transparent forwarding. | [SSE consumption/rebuilding][consume]; [`test_usage_is_not_forwarded_as_unvalidated_payload`](tests/test_sse_output.py). |
| L5 / P2 | First nonempty SSE choices require string id/model, integer created and object `chat.completion.chunk`; later metadata is ignored and cached values are reused. | Retain and document the current simplified identity contract; this does not verify identity consistency across all events. | [Metadata cache][metadata]; [`test_missing_initial_response_metadata_fails_without_fabricating_fields`](tests/test_sse_output.py), [`test_cached_response_metadata_is_reused_on_text_and_terminal_events`](tests/test_sse_output.py). |
| L6 / P2 | Finish reasons are limited to stop/length/tool_calls/content_filter/function_call; unknown values reject. Missing/null finish reason is allowed. | Retain and document the enum boundary. Accepting a finish reason does not imply support for its tool/function delta. | [Finish validation][delta]; [`test_openai_finish_reason_is_preserved_at_eof`](tests/test_sse_output.py), [`test_unknown_finish_reason_aborts_without_terminal_events`](tests/test_sse_output.py), [`test_body_events_are_self_contained_without_empty_metadata_events`](tests/test_sse_output.py). |
| L7 / P1 | `[DONE]` alone does not flush; normal HTTP EOF is required. Missing DONE, extra data after DONE, malformed/truncated framing and RPC-only EOF fail closed. | Retain and document integrity requirements; do not relax these to accommodate truncated replies. | [Completion][completion], [HTTP EOF handling][stream-http]; [`test_done_and_finish_reason_wait_for_normal_http_eof`](tests/test_sse_process.py), [`test_rpc_eof_is_not_http_eof`](tests/test_sse_process.py), [`test_truncation_or_invalid_sse_never_flushes_holdback`](tests/test_sse_process.py). |
| L8 / P2 | Startup selects buffered JSON or streamed SSE. Unsupported content type/encoding, header-only responses, incomplete bodies and explicit incompatible body modes reject. No automatic mode switch. | Retain and document deployment contract, including skipped request bodies/trailers and blocking ext_proc configuration. | [Buffered headers][buffered-http], [streaming headers][stream-http]; [`test_process_rejects_unsupported_response_headers`](tests/test_server.py), [`test_unsupported_response_rejected_before_header_ack`](tests/test_sse_process.py), [`test_declared_non_streamed_mode_fails_closed`](tests/test_sse_process.py). |
| L9 / P2 | Default SSE event cap is 1 MiB. Core holdback is at least 256 Unicode code points and may grow for longer substrings; short replies may wait for EOF. Detection is window-bounded, not an arbitrary whole-response guarantee. | Retain and document resource/detection boundaries. The event cap is not a total-response cap. | [Adapter defaults][defaults], [core contract][core-contract]; [`test_policy_factory_preserves_event_size_bound`](tests/test_policy_stream.py), [`test_holdback_below_released_core_minimum_is_rejected`](tests/test_policy_stream.py), [`test_long_substring_requires_more_than_default_holdback`](tests/test_policy_stream.py), [`test_long_response_emits_redacted_sse_before_eof`](tests/test_sse_output.py). |
| L10 / P2 | Streaming rejects regex, JSON, reading_time/token_limit, contains_all and partial Secrets redaction settings during construction; buffered construction accepts these tested configurations. | Retain and document capability differences; successful construction alone is not proof of detection effectiveness. | [Core delegation][policy], [core contract][core-contract]; [`test_unsupported_streaming_settings_remain_available_for_buffered_scanning`](tests/test_policy_stream.py). |
| L11 / P2 | Buffered follows configured policy order; streaming runs redactors before blockers, so decisions can differ for the same text. | Retain and document mode-specific ordering; changing it needs an explicit contract decision. | [Buffered delegation][fields], [core contract][core-contract]; [`test_process_preserves_configured_block_before_redact_order`](tests/test_server.py), [`test_redactor_removes_match_before_blocker_even_if_blocker_is_configured_first`](tests/test_policy_stream.py). |
| L12 / P1 | No policy logs a warning and forwards without scanning. The Envoy adapter does not capture the request prompt; scanners receive an empty prompt. | Retain and document explicit output-only operation. **Team decision required** before claiming prompt-dependent detection or making no-policy startup an error. | [Initialization/pass-through][initialization], [buffered scan arguments][fields], [stream construction][stream-http]; [`test_unconfigured_policy_is_explicitly_disabled`](tests/test_server.py), [`test_process_delegates_each_choice_and_field_to_core_policy_scanning`](tests/test_server.py), [`test_header_responses_do_not_override_configured_mode`](tests/test_sse_process.py). Prompt-dependent detection effectiveness is not tested. |
| L13 / P1 | After headers commit, a block/error can leave HTTP 200 with incomplete SSE, not a replacement 403/502. Pending text is discarded; previously delivered text cannot be recalled. | Retain and document the HTTP lifecycle boundary. Clients must check stream completion rather than status alone. | [Streaming errors][stream-http]; [`test_real_envoy_rejects_sse_without_releasing_pending_body`](tests/test_envoy_sse.py), [`test_real_envoy_error_after_headers_before_any_body_aborts`](tests/test_envoy_sse.py). |

## Reproduction and recorded results

Run from this package directory in an environment installed using the existing
README instructions. The audit used `venv/bin/python` as `python` below.

```sh
python -m pytest -q \
  tests/test_server.py tests/test_sse_output.py \
  tests/test_sse_process.py tests/test_guardrail_stream.py
# 224 passed

python -m pytest -q \
  tests/test_policy_stream.py tests/test_shared_streaming.py tests/test_cli.py
# 133 passed

ENVOY_BINARY=/absolute/path/to/verified/envoy python -m pytest -q \
  tests/test_envoy.py tests/test_envoy_sse.py
# Includes the four E3 cases added after the initial audit.
```

Initial total: **384 passed**, including **45 new characterization cases**.
The initial runs were recorded at audit commit
`912ab62c9a875f8a85c45c5973b3a291ba6585ef`. The error-header supplement extends
the existing six error cases without adding test cases; both Envoy suites were
rerun with **27 passed**, while the unchanged Python-only suites were not rerun.
For the in-band error supplement, select `-k characterizes_envoy_in_band_sse_error`
in the real Envoy streaming suite (**4 passed**; 49 characterization cases overall).
To reproduce an individual finding, select its linked test with
`python -m pytest -q tests/<file>.py::<test_name>`; use `ENVOY_BINARY` for wire
tests. Parameterized cases contain the exact synthetic inputs in source.
Existing CI already discovers these additions and runs both Envoy suites.

The HTTP error evidence is from real Envoy and a controlled local upstream,
not a live model or a deployed gateway cluster. No runtime behavior changed.
Tests covering an existing restriction do not make that restriction a product
requirement.

### Error-header supplement

Both named E1/E2 tests now inject the following headers into the actual upstream
HTTP response and inspect the downstream headers:

| Upstream status | Supplied header | Observed downstream header |
|---|---|---|
| 401 | `WWW-Authenticate: Bearer realm="test"` | Absent |
| 429 | `Retry-After: 60` | Absent |
| 500 | `Retry-After: Wed, 01 Jan 2031 00:00:00 GMT` | Absent |

These characterize header loss when a JSON error is replaced, not all Envoy
local-reply configurations or all error formats. Whether the adapter should
preserve these values remains a product decision; no retries or runtime
header-preservation behavior are introduced.

### Real-model sampling record

**Pending: no real-model captures were collected by this audit.** Earlier demo
observations motivated the tests but are not substituted for versioned,
reviewable samples. The synthetic cases establish code behavior, not which
fields a supported deployment actually emits.

| Sample ID | Planned capture | Status / missing evidence | Related findings |
|---|---|---|---|
| M1 | Direct and guarded buffered JSON from a supported model | Pending model/server versions, request options, sanitized response pair and code baseline | B1/B2/B3 |
| M2 | Direct and guarded SSE, including the complete terminal sequence | Pending the same metadata plus all events, `[DONE]`, and HTTP completion result; record whether stop reasons, independent reasoning and auxiliary fields actually occur | S1/S2/S3 |
| M3 | Authorized authentication/rate-limit/server-error observations, where reproducible | Pending safe response status/header/body captures; do not generate disruptive traffic merely to force 429/500 | E1/E2 |

For each completed record, include capture time, adapter commit, model/server
identity and version, request parameters, direct/guarded outcome, sanitized
fixture location, and its regression-test name. Never include API keys,
authorization/cookie values or private response text. A response that omits an
optional field does not prove that other versions/options omit it.

The sampling records are follow-up work and do **not** block this tests/docs-only
audit PR. They do block claims that the matrix certifies supported deployments
or that a newly identified case affects a particular live model.

## Remaining work and acceptance

1. Establish the supported model/server-version inventory and request features.
   Capture sanitized direct and guarded JSON/SSE samples, recording model/server
   versions, request options, response headers, all chunks and terminal ordering.
   Do not commit credentials, authorization headers or private model text.
2. Resolve B2/B3/S1/S2/S3/E1/E2/E3 and the prompt-dependent part of L12. Record the
   approved expected behavior and deployment impact. Reclassify each as **fix**
   or **retain and document**; unresolved entries stay **team decision required**.
3. Implement approved changes in small follow-up PRs, updating characterization
   expectations and adding regression cases. Validate runtime behavior changes
   through real Envoy. Do not automatically enable tools, multiple streaming
   choices, logprobs, token IDs or usage forwarding.

Completion criterion: supported scenarios have an explicit contract and
regression tests; compatibility findings have reproducible evidence; runtime
changes pass real Envoy validation; unresolved product decisions are listed
separately. This audit establishes code/wire behavior but does **not** close the
model-sample and product-decision work.

### Separate deliverable: agentgateway integration assessment

This is **not assessed or certified by the Envoy tests above**. Deliver it
separately, reusing the finding IDs and approved matrix as acceptance criteria:

- Pin the agentgateway version/commit and investigate its documented extension
  mechanism; do not assume Envoy's ext_proc protocol/configuration is portable.
- Map policy injection, response headers/body delivery, buffering/streaming,
  backpressure, EOF, cancellation, timeouts and fail-open/fail-closed behavior.
- Run equivalent allow/redact/block/error cases, including B2/S1/S2/S3/E1/E2/E3,
  against a real agentgateway process. Record unsupported cases explicitly.
- Report integration changes, deployment implications, and remaining gaps.
  Do not claim compatibility solely because the same model endpoint is reachable.

[body]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/server.py#L98
[fields]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/server.py#L116
[buffered-http]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/server.py#L174
[stream-http]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/server.py#L267
[initialization]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/server.py#L82
[choice]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/guardrail_stream.py#L158
[delta]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/guardrail_stream.py#L179
[metadata]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/guardrail_stream.py#L134
[consume]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/guardrail_stream.py#L232
[completion]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/guardrail_stream.py#L196
[defaults]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/guardrail_stream.py#L45
[policy]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/ext_proc/policy.py#L98
[core-contract]: https://github.com/kaito-project/production-stack/blob/87e5c5d1366bd00a8dd75f96e5786a2a9f95e839/kaito-guard-ext-proc/README.md#L210
