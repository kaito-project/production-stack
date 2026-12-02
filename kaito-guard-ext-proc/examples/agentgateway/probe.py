# Copyright (c) KAITO authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Run explicitly with python -m pytest examples/agentgateway/probe.py -v."""

import asyncio
import json
import os
import sys
from contextlib import asynccontextmanager, suppress
from http.client import HTTPConnection
from pathlib import Path
from string import Template

import grpc
import pytest

from ext_proc.server import serve
from tests.test_server import chat_body, make_policy
from tests.sse_helpers import DONE, extract_stream_text, make_content_event
from ext_proc.guardrail_stream import GuardrailStream
from guardrail_core.streaming.scanners import ScannerWindowAdapter

HERE = Path(__file__).parent


def request(port):
    client = HTTPConnection("127.0.0.1", port, timeout=8)
    try:
        client.request("POST", "/v1/chat/completions", body=b"{}",
                       headers={"Content-Type": "application/json"})
        response = client.getresponse()
        return response.status, response.headers, response.read()
    finally:
        client.close()


@asynccontextmanager
async def gateway(tmp_path, unused_tcp_port_factory, upstream, *, streaming, action, external=False):
    binary = os.environ["AGENTGATEWAY_BINARY"]
    listener, processor = unused_tcp_port_factory(), unused_tcp_port_factory()
    server = await asyncio.start_server(upstream, "127.0.0.1", 0)
    async with server:
        config = tmp_path / "gateway.yaml"
        config.write_text(Template((HERE / "config.yaml.in").read_text()).substitute(
            listener=listener, upstream=server.sockets[0].getsockname()[1],
            processor=processor, mode="fullDuplexStreamed" if streaming else "buffered"))
        child = task = None
        try:
            if external:
                # Use a separate process for the transport-loss probe, not a mocked gRPC error.
                child = await asyncio.create_subprocess_exec(sys.executable, "-c",
                    "import asyncio, sys; from ext_proc.server import serve; "
                    "from tests.test_server import make_policy; "
                    "asyncio.run(serve('127.0.0.1', int(sys.argv[1]), "
                    "policy=make_policy(action='redact'), full_duplex=True))", str(processor))
            else:
                task = asyncio.create_task(serve("127.0.0.1", processor, full_duplex=streaming,
                                                 policy=make_policy(action=action)))
            async with grpc.aio.insecure_channel(f"127.0.0.1:{processor}") as channel:
                await asyncio.wait_for(channel.channel_ready(), 5)
            with (tmp_path / "agentgateway.log").open("wb") as log:
                process = await asyncio.create_subprocess_exec(
                    binary, "-f", str(config), stdout=log, stderr=log)
                try:
                    async with asyncio.timeout(10):
                        while process.returncode is None:
                            try:
                                _, writer = await asyncio.open_connection("127.0.0.1", listener)
                            except OSError:
                                await asyncio.sleep(.05)
                                continue
                            writer.close()
                            await writer.wait_closed()
                            break
                        else:
                            pytest.fail((tmp_path / "agentgateway.log").read_text())
                    yield listener, child
                finally:
                    if process.returncode is None:
                        process.terminate()
                        try:
                            await asyncio.wait_for(process.wait(), 3)
                        except TimeoutError:
                            process.kill()
                            await process.wait()
        finally:
            if task is not None:
                task.cancel()
                with suppress(asyncio.CancelledError):
                    await task
            if child is not None and child.returncode is None:
                child.kill()
                await child.wait()


@pytest.mark.asyncio
@pytest.mark.parametrize("case", ["allow", "redact", "block", "sse", "sse-clean", "buffered-429", "sse-429"])
async def test_gateway(case, tmp_path, unused_tcp_port_factory):
    streaming = case.startswith("sse")
    error = case.endswith("429")
    body = (b'data: {"error":"secret"}\n\n' if error else
            make_content_event("safe reply") + DONE if case == "sse-clean" else
            (HERE.parent / "local/fixtures/chat.sse").read_bytes() if streaming else
            chat_body("safe reply" if case == "allow" else "a secret"))
    content_type = "text/event-stream" if streaming or error else "application/json"
    upstream_called = asyncio.Event()

    async def upstream(reader, writer):
        try:
            await reader.readuntil(b"\r\n\r\n")
            upstream_called.set()
            status_line = "429 Too Many Requests" if error else "200 OK"
            writer.write(f"HTTP/1.1 {status_line}\r\nContent-Type: {content_type}\r\n"
                         f'ETag: "original"\r\nContent-Length: {len(body)}\r\n'
                         "Retry-After: 30\r\nConnection: close\r\n\r\n".encode() + body)
            await writer.drain()
        finally:
            writer.close()
            await writer.wait_closed()

    async with gateway(tmp_path, unused_tcp_port_factory, upstream, streaming=streaming,
                       action="block" if case == "block" else "redact") as (port, _):
        status, headers, received = await asyncio.to_thread(request, port)
    assert upstream_called.is_set()
    if "Content-Length" in headers:
        assert int(headers["Content-Length"]) == len(received)
    if case == "allow":
        assert (status, received) == (200, body)
        assert headers["ETag"] == '"original"'
    elif case == "block":
        assert (status, received) == (403, b"Blocked by test policy.")
    elif case == "redact":
        assert status == 200 and b"secret" not in received
        assert "ETag" not in headers
        assert json.loads(received)["choices"][0]["message"]["content"] == "a [REDACTED]"
    elif error:
        assert (status, received, headers["Retry-After"]) == (429, body, "30")
    else:
        expected = "safe reply" if case == "sse-clean" else "hello [REDACTED]"
        assert status == 200 and extract_stream_text(received) == expected
        assert received.endswith(DONE) and received.count(DONE) == 1


@pytest.mark.asyncio
@pytest.mark.parametrize("case", [
    "progress", "block", "scanner", "rpc-stop", "truncated", "in-band",
    "missing-done", "cancel-pending", "cancel-after-output",
])
async def test_live_sse(case, tmp_path, unused_tcp_port_factory, monkeypatch):
    """Keep HTTP EOF under test control; observe cancellation before fixture teardown."""
    loop = asyncio.get_running_loop()
    fed, closed, upstream_closed = (asyncio.Event() for _ in range(3))
    send = asyncio.Queue()
    finishes = []
    feed, finish, cancel = GuardrailStream.feed, GuardrailStream.finish, GuardrailStream.cancel

    def observe_feed(stream, data):
        result = feed(stream, data)
        loop.call_soon_threadsafe(fed.set)
        return result

    def observe_finish(stream):
        finishes.append(True)
        return finish(stream)

    def observe_cancel(stream):
        cancel(stream)
        if stream.closed:
            loop.call_soon_threadsafe(closed.set)

    monkeypatch.setattr(GuardrailStream, "feed", observe_feed)
    monkeypatch.setattr(GuardrailStream, "finish", observe_finish)
    monkeypatch.setattr(GuardrailStream, "cancel", observe_cancel)

    async def upstream(reader, writer):
        try:
            await reader.readuntil(b"\r\n\r\n")
            writer.write(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n"
                         b"Transfer-Encoding: chunked\r\nConnection: close\r\n\r\n")
            await writer.drain()
            while True:
                data = await send.get()
                if data == "watch-close":
                    assert await reader.read(1) == b""
                    upstream_closed.set()
                    break
                if data is None:  # Truncate: no terminal HTTP chunk.
                    break
                writer.write(f"{len(data):x}\r\n".encode() + data + b"\r\n")
                await writer.drain()
                if not data:
                    break
        finally:
            writer.close()
            await writer.wait_closed()

    async def read_chunk(reader):
        size = int(await reader.readuntil(b"\r\n"), 16)
        payload = await reader.readexactly(size)
        assert await reader.readexactly(2) == b"\r\n"
        return payload

    async with gateway(tmp_path, unused_tcp_port_factory, upstream, streaming=True,
                       action="block" if case == "block" else "redact",
                       external=case == "rpc-stop") as (port, processor):
        reader, writer = await asyncio.open_connection("127.0.0.1", port)
        try:
            async with asyncio.timeout(8):
                writer.write(b"POST /v1/chat/completions HTTP/1.1\r\nHost: localhost\r\n"
                             b"Content-Length: 0\r\nConnection: close\r\n\r\n")
                await writer.drain()
                headers = await reader.readuntil(b"\r\n\r\n")
                assert headers.startswith(b"HTTP/1.1 200")
                assert b"transfer-encoding: chunked" in headers.lower()
                pending = "se"
                total = b""
                if case == "rpc-stop":
                    await send.put(make_content_event("safe prefix " * 50 + "PENDING"))
                    approved = extract_stream_text(await read_chunk(reader))
                    assert approved and ("safe prefix " * 50).startswith(approved)
                    processor.kill()
                    await processor.wait()
                    assert await read_chunk(reader) == b""
                    return
                if case in {"progress", "cancel-after-output"}:
                    for prefix in ("safe prefix " * 50, "more text " * 50):
                        await send.put(make_content_event(prefix))
                        chunk = await read_chunk(reader)
                        assert extract_stream_text(chunk)
                        total += chunk
                fed.clear()
                await send.put(make_content_event(pending))
                await fed.wait()
                if case.startswith("cancel-"):
                    await send.put("watch-close")
                    writer.transport.abort()
                    await asyncio.gather(closed.wait(), upstream_closed.wait())
                    assert not finishes
                    return
                if case == "scanner":
                    def broken_scan(*args, **kwargs):
                        raise RuntimeError("synthetic scanner failure")
                    monkeypatch.setattr(ScannerWindowAdapter, "scan", broken_scan)
                    await send.put(make_content_event("cret " + "x" * 512))
                elif case == "block":
                    await send.put(make_content_event("cret " + "x" * 512))
                elif case == "in-band":
                    await send.put(b'event: error\ndata: {"message":"private"}\n\n')
                elif case == "progress":
                    await send.put(make_content_event("cret"))
                    await send.put(DONE)
                elif case == "truncated":
                    await send.put(DONE)  # SSE sentinel alone must not flush.
                await send.put(None if case == "truncated" else b"")
                while chunk := await read_chunk(reader):
                    total += chunk
                if case == "progress":
                    assert extract_stream_text(total) == "safe prefix " * 50 + "more text " * 50 + "[REDACTED]"
                    assert total.endswith(DONE) and total.count(DONE) == 1
                else:
                    assert total == b""
                    if case != "missing-done":
                        assert not finishes
                await closed.wait()
        finally:
            send.put_nowait(None)
            writer.close()
            await writer.wait_closed()
