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

"""Keep the last validated policy while polling a JSON policy file."""

import asyncio
import json
import logging
from pathlib import Path

from ext_proc.policy import GuardrailPolicyConfig

logger = logging.getLogger(__name__)


def _reject_json_constant(value: str) -> None:
    raise ValueError("Non-standard JSON constant")


def _unique_json_object(pairs: list[tuple[str, object]]) -> dict[str, object]:
    result: dict[str, object] = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("Duplicate JSON key")
        result[key] = value
    return result


class PolicyStore:
    """Publish validated configuration, never shared scanner or stream state."""

    def __init__(
        self,
        policy: GuardrailPolicyConfig | None = None,
        *,
        policy_path: Path | None = None,
        streaming: bool = False,
    ) -> None:
        if policy is not None and policy_path is not None:
            raise ValueError("Specify either policy or policy_path, not both")
        self.policy_path = policy_path
        self.streaming = streaming
        self._contents: bytes | None = None
        self._current = policy
        if policy_path is not None:
            candidate = self._load_candidate()
            assert candidate is not None
            self._contents, self._current = candidate
        elif policy is not None:
            self._validate_scanners(policy)

    def _validate_scanners(self, policy: GuardrailPolicyConfig) -> None:
        if self.streaming:
            policy.build_window_scanner()
        else:
            policy.build_scanners()

    def _load_candidate(self) -> tuple[bytes, GuardrailPolicyConfig] | None:
        assert self.policy_path is not None
        # Reopen the original path so ConfigMap symlink switches are visible.
        contents = self.policy_path.read_bytes()
        if contents == self._contents:
            return None
        raw = json.loads(
            contents.decode("utf-8"),
            object_pairs_hook=_unique_json_object,
            parse_constant=_reject_json_constant,
        )
        policy = GuardrailPolicyConfig.from_dict(raw)
        self._validate_scanners(policy)
        return contents, policy

    def get_current(self) -> GuardrailPolicyConfig | None:
        return self._current

    async def reload(self) -> None:
        if self.policy_path is None:
            raise ValueError("Policy reload requires a policy_path")
        try:
            candidate = await asyncio.to_thread(self._load_candidate)
        except Exception as exc:
            # Scanner errors may contain policy text; log only the error type.
            logger.error(
                "Guardrail policy reload failed (%s); keeping the previous policy",
                type(exc).__name__,
            )
            return
        if candidate is not None:
            self._contents, self._current = candidate
            logger.info("Guardrail policy reloaded")

    async def run(self) -> None:
        while True:
            await asyncio.sleep(1)
            await self.reload()
