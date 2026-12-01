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
from contextlib import suppress
from http.client import HTTPConnection
from pathlib import Path
from string import Template

import grpc
import pytest

from ext_proc.server import serve
from tests.test_server import chat_body, make_policy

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


@pytest.mark.asyncio
@pytest.mark.parametrize("case", ["allow", "redact", "block", "sse"])
async def test_gateway(case, tmp_path, unused_tcp_port_factory):
    binary = os.environ["AGENTGATEWAY_BINARY"]
    streaming = case == "sse"
    body = ((HERE.parent / "local/fixtures/chat.sse").read_bytes() if streaming
            else chat_body("safe reply" if case == "allow" else "a secret"))
    content_type = "text/event-stream" if streaming else "application/json"
    upstream_called = asyncio.Event()

    async def upstream(reader, writer):
        try:
            await reader.readuntil(b"\r\n\r\n")
            upstream_called.set()
            writer.write(f"HTTP/1.1 200 OK\r\nContent-Type: {content_type}\r\n"
                         f'ETag: "original"\r\nContent-Length: {len(body)}\r\n'
                         "Connection: close\r\n\r\n".encode()
                         + body)
            await writer.drain()
        finally:
            writer.close()
            await writer.wait_closed()

    listener, processor = unused_tcp_port_factory(), unused_tcp_port_factory()
    server = await asyncio.start_server(upstream, "127.0.0.1", 0)
    async with server:
        config = tmp_path / "gateway.yaml"
        config.write_text(Template((HERE / "config.yaml.in").read_text()).substitute(
            listener=listener, upstream=server.sockets[0].getsockname()[1],
            processor=processor, mode="fullDuplexStreamed" if streaming else "buffered"))
        task = asyncio.create_task(serve("127.0.0.1", processor, streaming=streaming,
            policy=make_policy(action="block" if case == "block" else "redact")))
        try:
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
                    status, headers, received = await asyncio.to_thread(request, listener)
                finally:
                    if process.returncode is None:
                        process.terminate()
                        try:
                            await asyncio.wait_for(process.wait(), 3)
                        except TimeoutError:
                            process.kill()
                            await process.wait()
        finally:
            task.cancel()
            with suppress(asyncio.CancelledError):
                await task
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
    else:
        assert (status, received) == (502, b"Unsupported guardrail mode.")
