import argparse
import asyncio
import json
import logging
from collections.abc import AsyncGenerator, AsyncIterator
from contextlib import aclosing, suppress
from pathlib import Path

import grpc
from envoy.config.core.v3 import base_pb2
from envoy.extensions.filters.http.ext_proc.v3 import processing_mode_pb2
from envoy.service.ext_proc.v3 import (
    external_processor_pb2,
    external_processor_pb2_grpc,
)
from envoy.type.v3 import http_status_pb2
from guardrail_core.buffered import scan_policy_output

from ext_proc.guardrail_stream import GuardrailStream
from ext_proc.policy import GuardrailPolicyConfig
from ext_proc.policy_reload import (
    PolicyStore,
    _reject_json_constant,
    _unique_json_object,
)

logger = logging.getLogger(__name__)

pb = external_processor_pb2
ProcessingMode = processing_mode_pb2.ProcessingMode
_BUFFERED_TEXT_FIELDS = ("content", "reasoning", "reasoning_content", "refusal")


def _header_value(key: str, value: bytes) -> base_pb2.HeaderValueOption:
    return base_pb2.HeaderValueOption(
        header=base_pb2.HeaderValue(key=key, raw_value=value),
        append_action=base_pb2.HeaderValueOption.OVERWRITE_IF_EXISTS_OR_ADD,
    )


def _is_upstream_http_error(headers: base_pb2.HeaderMap) -> bool:
    statuses = [
        h.raw_value or h.value.encode() for h in headers.headers if h.key == ":status"
    ]
    return (
        len(statuses) == 1
        and len(statuses[0]) == 3
        and statuses[0].isdigit()
        and b"400" <= statuses[0] <= b"599"
    )


def _build_sse_header_update() -> pb.ProcessingResponse:
    mutation = pb.HeaderMutation(
        remove_headers=[
            "content-length",
            "etag",
            "content-md5",
            "digest",
            "content-digest",
            "repr-digest",
        ],
        set_headers=[_header_value("cache-control", b"no-store")],
    )
    return pb.ProcessingResponse(
        response_headers=pb.HeadersResponse(
            response=pb.CommonResponse(header_mutation=mutation)
        )
    )


def _immediate_response(status: int, message: str, details: str) -> pb.ProcessingResponse:
    return pb.ProcessingResponse(
        immediate_response=pb.ImmediateResponse(
            status=http_status_pb2.HttpStatus(code=status),
            headers=pb.HeaderMutation(
                set_headers=[
                    _header_value("content-type", b"text/plain; charset=utf-8")
                ]
            ),
            body=message.encode("utf-8"),
            details=details,
        )
    )


class ExternalProcessorServicer(external_processor_pb2_grpc.ExternalProcessorServicer):
    def __init__(
        self, policy: GuardrailPolicyConfig | None = None, *, streaming: bool = False,
        policy_store: PolicyStore | None = None,
    ) -> None:
        if policy_store is not None and (
            policy is not None or policy_store.streaming != streaming
        ):
            raise ValueError("Policy store must match the server mode without a policy")
        self.policy_store = (
            policy_store if policy_store is not None
            else PolicyStore(policy, streaming=streaming)
        )
        self.streaming = streaming
        if self.policy_store.get_current() is None:
            logger.warning(
                "No guardrail policy configured; response protection is disabled"
            )

    def _scan_body(
        self, body: bytes, policy: GuardrailPolicyConfig
    ) -> bytes | None:
        document = json.loads(
            body.decode("utf-8"),
            parse_constant=_reject_json_constant,
            object_pairs_hook=_unique_json_object,
        )
        if not isinstance(document, dict):
            raise ValueError("Expected a Chat Completions object")
        choices = document.get("choices")
        if not isinstance(choices, list) or not choices:
            raise ValueError("Expected non-empty choices")
        for choice in choices:
            if not isinstance(choice, dict) or not isinstance(choice.get("message"), dict):
                raise ValueError("Expected a choice message")
            message = choice["message"]
            if not isinstance(message.get("content"), str):
                raise ValueError("Non-text choices are outside the supported scan scope")
            for field, value in message.items():
                if value is None or (field == "role" and value == "assistant"):
                    continue
                if field not in _BUFFERED_TEXT_FIELDS or not isinstance(value, str):
                    raise ValueError("Unsupported buffered message field")

        body_changed = False
        for choice in choices:
            message = choice["message"]
            for field in _BUFFERED_TEXT_FIELDS:
                original_text = message.get(field)
                if original_text is None:
                    continue
                result = scan_policy_output(
                    policy.scanner_configs, "", original_text,
                    default_action=policy.action,
                )
                if result.blocked:
                    return None
                if result.output is None:
                    raise ValueError("Allowed guardrail result is missing output")
                message[field] = result.output
                body_changed |= result.output != original_text
        if not body_changed:
            return body
        return json.dumps(document, ensure_ascii=False, allow_nan=False).encode("utf-8")

    async def Process(
        self,
        request_iterator: AsyncIterator[pb.ProcessingRequest],
        context: grpc.aio.ServicerContext,
    ) -> AsyncIterator[pb.ProcessingResponse]:
        policy = self.policy_store.get_current()
        if self.streaming and policy is not None:
            async with aclosing(
                self._process_sse_response(request_iterator, context, policy)
            ) as responses:
                async for response in responses:
                    yield response
            return
        async for request in request_iterator:
            request_type = request.WhichOneof("request")
            if policy is None:
                if request_type is None:
                    await context.abort(
                        grpc.StatusCode.INVALID_ARGUMENT, "Missing processing phase"
                    )
                    return
                response = pb.ProcessingResponse()
                getattr(response, request_type).SetInParent()
                yield response
                continue
            if request.observability_mode:
                await context.abort(
                    grpc.StatusCode.FAILED_PRECONDITION,
                    "Guardrails require blocking ext_proc mode",
                )
                return
            if (
                request.HasField("protocol_config")
                and request.protocol_config.response_body_mode != ProcessingMode.BUFFERED
            ):
                logger.warning("Guardrail requires BUFFERED response body mode")
                yield _immediate_response(
                    502, "Unsupported guardrail mode.", "guardrail_unsupported_mode"
                )
                return
            if request_type == "request_headers":
                yield pb.ProcessingResponse(
                    request_headers=pb.HeadersResponse(),
                )
                continue
            if request_type == "response_headers":
                if _is_upstream_http_error(request.response_headers.headers):
                    # Clean ext_proc completion lets Envoy forward the original response.
                    yield pb.ProcessingResponse(response_headers=pb.HeadersResponse())
                    return
                headers = {
                    header.key.lower(): (
                        header.raw_value.decode("latin-1")
                        if header.raw_value else header.value
                    )
                    for header in request.response_headers.headers.headers
                }
                content_type = (
                    headers.get("content-type", "").split(";", 1)[0].strip().lower()
                )
                content_encoding = (
                    headers.get("content-encoding", "identity").strip().lower()
                )
                if (
                    content_type != "application/json"
                    or content_encoding != "identity"
                    or request.response_headers.end_of_stream
                ):
                    logger.warning("Guardrail rejected unsupported response headers")
                    yield _immediate_response(
                        502,
                        "Unsupported guardrail response.",
                        "guardrail_unsupported_response",
                    )
                    return
                yield pb.ProcessingResponse(
                    response_headers=pb.HeadersResponse(),
                )
                continue
            if request_type == "response_body":
                if not request.response_body.end_of_stream:
                    logger.warning("Guardrail requires a complete buffered response body")
                    yield _immediate_response(
                        502,
                        "Incomplete guardrail response.",
                        "guardrail_incomplete_response",
                    )
                    return
                try:
                    scanned_body = await asyncio.to_thread(
                        self._scan_body, request.response_body.body, policy
                    )
                except Exception:
                    # Do not log model text or chained scanner exceptions.
                    logger.error("Guardrail response parsing or scanning failed")
                    yield _immediate_response(
                        502,
                        "Guardrail response processing failed.",
                        "guardrail_processing_error",
                    )
                    return
                if scanned_body is None:
                    logger.info("Guardrail blocked response")
                    yield _immediate_response(
                        403, policy.block_message, "guardrail_blocked"
                    )
                    return
                response = pb.BodyResponse()
                if scanned_body != request.response_body.body:
                    response.response.body_mutation.body = scanned_body
                    response.response.header_mutation.set_headers.append(
                        _header_value(
                            "content-length", str(len(scanned_body)).encode("ascii")
                        )
                    )
                    response.response.header_mutation.remove_headers.extend(
                        [
                            "etag", "content-md5", "digest",
                            "content-digest", "repr-digest",
                        ]
                    )
                yield pb.ProcessingResponse(response_body=response)
                continue
            logger.warning("Guardrail received an unexpected processing phase")
            await context.abort(
                grpc.StatusCode.INVALID_ARGUMENT, "Unexpected guardrail processing phase"
            )
            return


    async def _process_sse_response(
        self,
        request_iterator: AsyncIterator[external_processor_pb2.ProcessingRequest],
        context: grpc.aio.ServicerContext,
        policy: GuardrailPolicyConfig,
    ) -> AsyncGenerator[pb.ProcessingResponse, None]:
        guardrail_stream: GuardrailStream | None = None
        try:
            async for request in request_iterator:
                request_type = request.WhichOneof("request")
                if request.observability_mode:
                    await context.abort(
                        grpc.StatusCode.FAILED_PRECONDITION,
                        "Guardrails require blocking ext_proc mode",
                    )
                    return
                if (
                    request.HasField("protocol_config")
                    and request.protocol_config.response_body_mode
                    != ProcessingMode.STREAMED
                ):
                    logger.warning("Guardrail requires STREAMED response body mode")
                    yield _immediate_response(
                        502, "Unsupported guardrail mode.", "guardrail_unsupported_mode"
                    )
                    return
                if request_type == "request_headers" and guardrail_stream is None:
                    yield pb.ProcessingResponse(
                        request_headers=pb.HeadersResponse(),
                    )
                    continue
                if request_type == "response_headers" and guardrail_stream is None:
                    if _is_upstream_http_error(request.response_headers.headers):
                        yield pb.ProcessingResponse(response_headers=pb.HeadersResponse())
                        return
                    headers = {
                        header.key.lower(): (
                            header.raw_value.decode("latin-1")
                            if header.raw_value
                            else header.value
                        )
                        for header in request.response_headers.headers.headers
                    }
                    if (
                        headers.get("content-type", "").split(";", 1)[0].strip().lower()
                        != "text/event-stream"
                        or headers.get("content-encoding", "identity").strip().lower()
                        != "identity"
                        or request.response_headers.end_of_stream
                    ):
                        logger.warning(
                            "Guardrail rejected unsupported streaming headers"
                        )
                        yield _immediate_response(
                            502,
                            "Unsupported guardrail response.",
                            "guardrail_unsupported_response",
                        )
                        return
                    try:
                        guardrail_stream = GuardrailStream.from_policy(
                            policy, sse_output=True
                        )
                    except Exception:
                        logger.error("Guardrail streaming initialization failed")
                        yield _immediate_response(
                            502,
                            "Guardrail initialization failed.",
                            "guardrail_init_error",
                        )
                        return
                    yield _build_sse_header_update()
                    continue
                if request_type == "response_body" and guardrail_stream is not None:
                    try:
                        result = await asyncio.to_thread(
                            guardrail_stream.feed, request.response_body.body
                        )
                        output_chunks = result.chunks
                        if request.response_body.end_of_stream and not result.blocked:
                            result = await asyncio.to_thread(guardrail_stream.finish)
                            output_chunks += result.chunks
                    except Exception:
                        # Do not expose model text or chained scanner exception details.
                        logger.error("Guardrail streaming processing failed")
                        yield _immediate_response(
                            502,
                            "Guardrail streaming processing failed.",
                            "guardrail_stream_error",
                        )
                        return
                    if result.blocked:
                        logger.info("Guardrail blocked streaming response")
                        yield _immediate_response(
                            403, policy.block_message, "guardrail_blocked"
                        )
                        return
                    yield pb.ProcessingResponse(
                        response_body=pb.BodyResponse(
                            response=pb.CommonResponse(
                                body_mutation=pb.BodyMutation(
                                    body="".join(output_chunks).encode("utf-8")
                                )
                            )
                        )
                    )
                    if request.response_body.end_of_stream:
                        return
                    continue
                await context.abort(
                    grpc.StatusCode.INVALID_ARGUMENT,
                    f"Unexpected ext_proc message {request_type!r} in the current stream state",
                )
                return
            logger.warning("Guardrail stream ended without a complete HTTP response")
            await context.abort(
                grpc.StatusCode.FAILED_PRECONDITION, "Incomplete guardrail stream"
            )
        finally:
            if guardrail_stream is not None:
                guardrail_stream.cancel()


async def serve(
    host: str = "[::]", port: int = 9000, *, policy: GuardrailPolicyConfig | None = None,
    streaming: bool = False,
    policy_store: PolicyStore | None = None,
) -> None:
    servicer = ExternalProcessorServicer(
        policy, streaming=streaming, policy_store=policy_store
    )
    server = grpc.aio.server()
    external_processor_pb2_grpc.add_ExternalProcessorServicer_to_server(
        servicer, server
    )
    address = f"{host}:{port}"
    reload_task: asyncio.Task[None] | None = None
    try:
        if server.add_insecure_port(address) == 0:
            raise RuntimeError(f"Failed to bind ext_proc server to {address}")
        await server.start()
        if servicer.policy_store.policy_path is not None:
            reload_task = asyncio.create_task(servicer.policy_store.run())
        logger.info("ext_proc server listening on %s", address)
        await server.wait_for_termination()
    finally:
        if reload_task is not None:
            reload_task.cancel()
            with suppress(asyncio.CancelledError):
                await reload_task
        await server.stop(grace=0)


def main(argv: list[str] | None = None) -> None:
    parser = argparse.ArgumentParser(description="Run the Envoy guardrail processor.")
    parser.add_argument("--policy", type=Path, help="Path to a JSON guardrail policy")
    parser.add_argument("--response-body-mode", choices=("BUFFERED", "STREAMED"))
    args = parser.parse_args(argv)
    if args.response_body_mode and args.policy is None:
        parser.error("--response-body-mode requires --policy")
    streaming = args.response_body_mode == "STREAMED"
    try:
        policy_store = PolicyStore(policy_path=args.policy, streaming=streaming)
    except (OSError, ValueError) as exc:
        parser.exit(2, f"Cannot load guardrail policy {args.policy}: {exc}\n")
    asyncio.run(serve(policy_store=policy_store, streaming=streaming))


if __name__ == "__main__":
    logging.basicConfig(
        level=logging.INFO,
        format="[ext_proc] %(asctime)s - %(name)s - %(levelname)s - %(message)s",
    )
    main()
