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

import asyncio
import json
from contextlib import asynccontextmanager
from unittest.mock import Mock

import grpc
import pytest
from envoy.service.ext_proc.v3 import external_processor_pb2 as pb
from envoy.service.ext_proc.v3.external_processor_pb2_grpc import ExternalProcessorStub

from ext_proc.policy import GuardrailPolicyConfig
from ext_proc.policy_reload import PolicyStore
from ext_proc.server import serve
from tests.sse_helpers import DONE, extract_stream_text, make_content_event
from tests.test_server import chat_body, exchange, response_headers
from tests.test_sse_process import (
    extract_replacement_body,
    open_sse_call,
    send_body_and_read_response,
)


def write_policy(path, word="secret", *, action="block"):
    path.write_text(json.dumps({
        "action": action,
        "blockMessage": f"Blocked {word}.",
        "scanner_configs": [{"type": "ban_substrings", "substrings": [word]}],
    }))


@asynccontextmanager
async def running_processor(store, port):
    task = asyncio.create_task(serve(
        "127.0.0.1", port, policy_store=store, streaming=store.streaming,
    ))
    try:
        async with grpc.aio.insecure_channel(f"127.0.0.1:{port}") as channel:
            await asyncio.wait_for(channel.channel_ready(), timeout=5)
            yield ExternalProcessorStub(channel)
    finally:
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task


@pytest.mark.asyncio
async def test_polling_applies_new_rules_without_restart(tmp_path, unused_tcp_port):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path)
    old = store.get_current()
    async with running_processor(store, unused_tcp_port) as stub:
        _, before = await exchange(stub, chat_body("secret"))
        assert before.immediate_response.status.code == 403
        write_policy(path, "private", action="redact")
        async with asyncio.timeout(5):
            while store.get_current() is old:
                await asyncio.sleep(0.01)
        _, after = await exchange(stub, chat_body("secret"))
        assert after.HasField("response_body")
        assert not after.response_body.response.HasField("body_mutation")
        _, redacted = await exchange(stub, chat_body("private"))
        body = json.loads(redacted.response_body.response.body_mutation.body)
        assert body["choices"][0]["message"]["content"] == "[REDACTED]"


@pytest.mark.asyncio
@pytest.mark.parametrize("contents", [
    None,
    b"{",
    b"\xff",
    b"null",
    b'{"scanner_configs":[]}',
    b'{"scanner_configs":[{"type":"unknown"}]}',
    b'{"action":"block","action":"redact","scanner_configs":[]}',
    b'{"scanner_configs":[{"type":"reading_time","max_time":Infinity}]}',
    b'{"scanner_configs":[{"type":"regex","patterns":["["]}]}',
    b'{"response_body_mode":"STREAMED","scanner_configs":[]}',
])
async def test_bad_update_keeps_previous_rules(
    tmp_path, unused_tcp_port, caplog, contents,
):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path)
    old = store.get_current()
    async with running_processor(store, unused_tcp_port) as stub:
        if contents is None:
            path.unlink()
        else:
            path.write_bytes(contents)
        await store.reload()
        assert store.get_current() is old
        assert "keeping the previous policy" in caplog.text
        _, blocked = await exchange(stub, chat_body("secret"))
        assert blocked.immediate_response.status.code == 403
        assert blocked.immediate_response.body == b"Blocked secret."
        write_policy(path, "private")
        await store.reload()
        _, recovered = await exchange(stub, chat_body("private"))
        assert recovered.immediate_response.body == b"Blocked private."


@pytest.mark.asyncio
async def test_configmap_symlink_switch_reopens_original_path(tmp_path):
    first = tmp_path / "..first"
    second = tmp_path / "..second"
    first.mkdir()
    second.mkdir()
    write_policy(first / "policy.json")
    write_policy(second / "policy.json", "private")
    data = tmp_path / "..data"
    data.symlink_to(first.name)
    path = tmp_path / "policy.json"
    path.symlink_to("..data/policy.json")
    store = PolicyStore(policy_path=path)
    old = store.get_current()
    next_data = tmp_path / "..data_tmp"
    next_data.symlink_to(second.name)
    next_data.replace(data)
    await store.reload()
    assert store.get_current() is not old
    assert store.get_current().block_message == "Blocked private."


@pytest.mark.asyncio
@pytest.mark.parametrize("streaming", [False, True])
async def test_only_changed_content_rebuilds_scanners(tmp_path, monkeypatch, streaming):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path, streaming=streaming)
    method = "build_window_scanner" if streaming else "build_scanners"
    builder = Mock(wraps=getattr(GuardrailPolicyConfig, method))
    monkeypatch.setattr(GuardrailPolicyConfig, method, lambda self: builder(self))
    await store.reload()
    path.write_bytes(path.read_bytes())
    await store.reload()
    builder.assert_not_called()
    write_policy(path, "private")
    await store.reload()
    assert builder.call_count == 1


@pytest.mark.asyncio
@pytest.mark.parametrize("streaming", [False, True])
async def test_construction_failure_keeps_policy_and_retries(
    tmp_path, monkeypatch, caplog, streaming,
):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path, streaming=streaming)
    old = store.get_current()
    write_policy(path, "private")
    method = "build_window_scanner" if streaming else "build_scanners"
    with monkeypatch.context() as patch:
        patch.setattr(
            GuardrailPolicyConfig, method,
            Mock(side_effect=RuntimeError("sensitive-policy-text")),
        )
        await store.reload()
    assert store.get_current() is old
    assert "RuntimeError" in caplog.text
    assert "sensitive-policy-text" not in caplog.text
    await store.reload()
    assert store.get_current().block_message == "Blocked private."


@pytest.mark.asyncio
async def test_sse_rejects_policy_without_streaming_support(tmp_path, caplog):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path, streaming=True)
    old = store.get_current()
    path.write_text('{"scanner_configs":[{"type":"regex","patterns":["private"]}]}')
    assert PolicyStore(policy_path=path).get_current() is not None
    await store.reload()
    assert store.get_current() is old
    assert "StreamingPolicyError" in caplog.text
    with pytest.raises(ValueError):
        PolicyStore(policy_path=path, streaming=True)


@pytest.mark.asyncio
async def test_buffered_call_pins_policy_before_response_headers(tmp_path, unused_tcp_port):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path)
    async with running_processor(store, unused_tcp_port) as stub:
        call = stub.Process(timeout=5)
        await call.write(pb.ProcessingRequest(request_headers=pb.HttpHeaders()))
        assert (await call.read()).HasField("request_headers")
        write_policy(path, "private")
        await store.reload()
        await call.write(response_headers())
        assert (await call.read()).HasField("response_headers")
        await call.write(pb.ProcessingRequest(response_body=pb.HttpBody(
            body=chat_body("secret"), end_of_stream=True,
        )))
        blocked = await call.read()
        assert blocked.immediate_response.body == b"Blocked secret."
        await call.done_writing()
        assert await call.read() is grpc.aio.EOF
        _, next_response = await exchange(stub, chat_body("private"))
        assert next_response.immediate_response.body == b"Blocked private."


@pytest.mark.asyncio
@pytest.mark.parametrize("word,old_blocks", [("secret", True), ("private", False)])
async def test_sse_reload_keeps_inflight_snapshot(
    tmp_path, unused_tcp_port, word, old_blocks,
):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path, streaming=True)
    async with running_processor(store, unused_tcp_port) as stub:
        call = await open_sse_call(stub)
        prefix = extract_replacement_body(await send_body_and_read_response(
            call, make_content_event(word[:2]),
        ))
        write_policy(path, "private")
        await store.reload()
        # A concurrent new stream must not inherit the first stream's holdback.
        concurrent = await open_sse_call(stub)
        safe = await send_body_and_read_response(
            concurrent, make_content_event("safe") + DONE, end_of_stream=True,
        )
        assert extract_stream_text(extract_replacement_body(safe)) == "safe"
        result = await send_body_and_read_response(
            call, make_content_event(word[2:]) + DONE, end_of_stream=True,
        )
        if old_blocks:
            assert result.immediate_response.status.code == 403
            assert result.immediate_response.body == b"Blocked secret."
        else:
            wire = prefix + extract_replacement_body(result)
            assert extract_stream_text(wire) == word
            assert wire.count(DONE) == 1
        next_call = await open_sse_call(stub)
        next_result = await send_body_and_read_response(
            next_call, make_content_event(word) + DONE, end_of_stream=True,
        )
        if old_blocks:
            assert extract_stream_text(extract_replacement_body(next_result)) == word
        else:
            assert next_result.immediate_response.status.code == 403
            assert next_result.immediate_response.body == b"Blocked private."


@pytest.mark.asyncio
async def test_server_cancels_and_awaits_poller(tmp_path, unused_tcp_port, monkeypatch):
    path = tmp_path / "policy.json"
    write_policy(path)
    store = PolicyStore(policy_path=path)
    started = asyncio.Event()
    stopped = asyncio.Event()
    tasks = []
    original_run = PolicyStore.run

    async def tracked_run(self):
        tasks.append(asyncio.current_task())
        started.set()
        try:
            await original_run(self)
        finally:
            stopped.set()

    monkeypatch.setattr(PolicyStore, "run", tracked_run)
    async with running_processor(store, unused_tcp_port):
        await asyncio.wait_for(started.wait(), timeout=5)
    assert stopped.is_set()
    assert len(tasks) == 1
    assert tasks[0].done()
    assert tasks[0].cancelled()
