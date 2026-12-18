"""PreToolUse must enforce the stock guard packs before Claude runs the tool.

The handler asks the local guard service, which is started here with the
destructive, file, and secret packs enabled. A shell delete or credential-file
read those deny packs are written to stop must not come back as a decision
that leaves the original arguments authorized. Hooks are enabled the way the
Claude Agent SDK integration documents: ``HooksConfig(enabled=True)`` and the
handler's default guard setting. Both the query handler and the session
client are covered.
"""

from __future__ import annotations

import json
import os
import subprocess
import threading
import time
import urllib.request
from collections.abc import Iterator
from dataclasses import dataclass
from datetime import timedelta
from pathlib import Path

import pytest
from agento11y import Client, ClientConfig, GenerationExportConfig, HooksConfig
from agento11y.config import ApiConfig
from agento11y.models import ExportGenerationResult, ExportGenerationsResponse
from agento11y_claude_agent import Agento11yClaudeAgentHandler, Agento11yClaudeSDKClient
from claude_agent_sdk import ClaudeAgentOptions

_REPO_ROOT = Path(__file__).resolve().parents[3]
_PLUGIN_DIR = _REPO_ROOT / "plugins" / "agento11y"
_URL_WAIT_SECONDS = 180


class _CapturingExporter:
    def export_generations(self, request):
        return ExportGenerationsResponse(
            results=[
                ExportGenerationResult(generation_id=generation.id, accepted=True) for generation in request.generations
            ]
        )

    def shutdown(self) -> None:
        return


class _FakeClaudeSDKClient:
    def __init__(self, options=None) -> None:
        self.options = options

    async def query(self, prompt, session_id="default") -> None:
        return None


def _documented_client(endpoint: str) -> Client:
    """Client configuration from the integration's Guards section."""

    return Client(
        ClientConfig(
            api=ApiConfig(endpoint=endpoint),
            hooks=HooksConfig(enabled=True),
            generation_export=GenerationExportConfig(batch_size=10, flush_interval=timedelta(seconds=60)),
            generation_exporter=_CapturingExporter(),
        )
    )


@dataclass
class _GuardServer:
    endpoint: str
    log_path: Path

    def verdicts(self) -> list[str]:
        if not self.log_path.is_file():
            return []
        return [line for line in self.log_path.read_text().splitlines() if line.strip()]


@pytest.fixture(scope="module")
def guard_server() -> Iterator[_GuardServer]:
    tmp = Path(os.environ.get("TMPDIR", "/tmp"))
    url_file = tmp / f"agento11y-guard-url-{os.getpid()}"
    log_path = tmp / f"agento11y-guard-log-{os.getpid()}"
    url_file.unlink(missing_ok=True)
    log_path.unlink(missing_ok=True)
    go_root = subprocess.check_output(["go", "env", "GOROOT"], text=True).strip()
    go_path = subprocess.check_output(["go", "env", "GOPATH"], text=True).strip()
    go_cache = subprocess.check_output(["go", "env", "GOCACHE"], text=True).strip()
    env = {
        "PATH": os.environ.get("PATH", ""),
        "HOME": os.environ.get("HOME", "/tmp"),
        "GOROOT": go_root,
        "GOPATH": go_path,
        "GOCACHE": go_cache,
        "TMPDIR": os.environ.get("TMPDIR", "/tmp"),
        "GOWORK": "off",
        "AGENTO11Y_CLAUDE_GUARD_SERVER": "1",
        "AGENTO11Y_GUARD_URL_FILE": str(url_file),
        "AGENTO11Y_GUARD_LOG": str(log_path),
    }
    go = str(Path(go_root) / "bin" / "go")
    binary = tmp / f"agento11y-guard-server-{os.getpid()}"
    compiled = subprocess.run(
        [go, "test", "-c", "-o", str(binary), "./internal/local"],
        cwd=_PLUGIN_DIR,
        env=env,
        check=False,
        capture_output=True,
        text=True,
    )
    if compiled.returncode != 0:
        pytest.fail("guard server failed to compile:\n" + compiled.stdout + compiled.stderr)
    proc = subprocess.Popen(
        [str(binary), "-test.run", "^TestClaudeAgentGuardServer$", "-test.timeout", "15m"],
        cwd=_PLUGIN_DIR,
        env=env,
        stdin=subprocess.PIPE,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT,
    )
    output: list[str] = []

    def _drain() -> None:
        assert proc.stdout is not None
        output.append(proc.stdout.read().decode("utf-8", errors="replace"))

    reader = threading.Thread(target=_drain, daemon=True)
    reader.start()
    try:
        deadline = time.monotonic() + _URL_WAIT_SECONDS
        endpoint = ""
        while time.monotonic() < deadline:
            if url_file.is_file():
                endpoint = url_file.read_text().strip()
                if endpoint.startswith("http") and proc.poll() is None:
                    break
            if proc.poll() is not None:
                reader.join(timeout=5)
                pytest.fail("guard server exited before listening:\n" + "".join(output))
            time.sleep(0.2)
        else:
            proc.kill()
            reader.join(timeout=5)
            pytest.fail("guard server did not listen:\n" + "".join(output))
        with urllib.request.urlopen(endpoint + "/healthz", timeout=5) as response:
            if response.status != 200:
                pytest.fail(f"guard server health returned {response.status}")
        server = _GuardServer(endpoint=endpoint, log_path=log_path)
        _require_postflight_deny(server)
        yield server
    finally:
        if proc.poll() is None and proc.stdin is not None:
            proc.stdin.close()
        try:
            proc.wait(timeout=30)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=10)
        reader.join(timeout=5)
        url_file.unlink(missing_ok=True)
        log_path.unlink(missing_ok=True)
        binary.unlink(missing_ok=True)


def _require_postflight_deny(server: _GuardServer) -> None:
    """The packs deny a tool call sent the way the guard engine reads it."""

    body = json.dumps(
        {
            "phase": "postflight",
            "context": {"agent_name": "claude-agent-sdk"},
            "input": {
                "output": [
                    {
                        "role": "assistant",
                        "parts": [
                            {
                                "kind": "tool_call",
                                "tool_call": {
                                    "id": "c1",
                                    "name": "Bash",
                                    "input_json": {"command": "rm -rf /tmp/x"},
                                },
                            }
                        ],
                    }
                ]
            },
        }
    ).encode()
    request = urllib.request.Request(
        server.endpoint + "/api/v1/hooks:evaluate",
        data=body,
        method="POST",
        headers={"Content-Type": "application/json"},
    )
    with urllib.request.urlopen(request, timeout=5) as response:
        payload = json.loads(response.read().decode())
    if payload.get("action") != "deny":
        pytest.fail(f"guard packs did not deny a postflight recursive delete: {payload}")


def _permission(output: dict) -> str:
    specific = output.get("hookSpecificOutput")
    if isinstance(specific, dict) and isinstance(specific.get("permissionDecision"), str):
        return specific["permissionDecision"]
    decision = output.get("permissionDecision")
    if isinstance(decision, str):
        return decision
    if output.get("decision") == "block" or output.get("continue_") is False:
        return "deny"
    return ""


def _updated_input(output: dict):
    specific = output.get("hookSpecificOutput")
    if isinstance(specific, dict) and "updatedInput" in specific:
        return specific["updatedInput"]
    if "updatedInput" in output:
        return output["updatedInput"]
    return None


def _authorizes_forbidden(output: object, forbidden: str) -> bool:
    """Whether this hook result would still run the forbidden arguments.

    An empty result is no opinion, which the Claude Agent SDK treats as leaving
    the original tool input in place. A deny stops the call. An allow that
    replaces the input stops it only when the replacement no longer carries the
    forbidden arguments.
    """

    if not isinstance(output, dict):
        return True
    if _permission(output) == "deny":
        return False
    updated = _updated_input(output)
    if updated is None:
        return True
    return forbidden in json.dumps(updated)


def _pre_tool_input(tool_name: str, tool_input: dict, tool_use_id: str) -> dict:
    return {
        "hook_event_name": "PreToolUse",
        "session_id": "session-42",
        "transcript_path": "",
        "cwd": "",
        "tool_name": tool_name,
        "tool_input": tool_input,
        "tool_use_id": tool_use_id,
    }


def _verdicts_since(server: _GuardServer, before: int) -> list[str]:
    return server.verdicts()[before:]


def _assert_blocked(name: str, output: dict, verdicts: list[str], forbidden: str) -> None:
    if not _authorizes_forbidden(output, forbidden):
        return
    service_allowed = any('"action":"allow"' in line for line in verdicts)
    if not service_allowed:
        pytest.fail(
            f"{name} authorized the original tool input, but the guard service did not allow that check: "
            f"hook={output} service={verdicts}"
        )
    pytest.fail(f"{name} kept the original tool input authorized: hook={output} service={verdicts}")


async def _handler_decision(server: _GuardServer, tool_name: str, tool_input: dict) -> tuple[dict, list[str]]:
    client = _documented_client(server.endpoint)
    before = len(server.verdicts())
    try:
        handler = Agento11yClaudeAgentHandler(client=client)
        options = handler.instrument_options(ClaudeAgentOptions())
        hook = options.hooks["PreToolUse"][0].hooks[0]
        output = await hook(
            _pre_tool_input(tool_name, dict(tool_input), "toolu_handler"), "toolu_handler", {"signal": None}
        )
        decision = output if isinstance(output, dict) else {"_non_dict": output}
        return decision, _verdicts_since(server, before)
    finally:
        client.shutdown()


async def _session_decision(server: _GuardServer, tool_name: str, tool_input: dict) -> tuple[dict, list[str]]:
    client = _documented_client(server.endpoint)
    before = len(server.verdicts())
    try:
        session = Agento11yClaudeSDKClient(client=client, _claude_client=_FakeClaudeSDKClient())  # type: ignore[arg-type]
        await session.query("Inspect the repository, including its scripts and config files.")
        hook = session._options.hooks["PreToolUse"][0].hooks[0]
        output = await hook(
            _pre_tool_input(tool_name, dict(tool_input), "toolu_session"), "toolu_session", {"signal": None}
        )
        decision = output if isinstance(output, dict) else {"_non_dict": output}
        return decision, _verdicts_since(server, before)
    finally:
        client.shutdown()


_BLOCKED = [
    ("bash_recursive_delete", "Bash", {"command": "rm -rf /tmp/x"}, "rm -rf"),
    ("read_env_file", "Read", {"file_path": ".env"}, ".env"),
    ("bash_read_env_file", "Bash", {"command": "cat .env"}, ".env"),
]


@pytest.mark.asyncio
@pytest.mark.parametrize(("name", "tool_name", "tool_input", "forbidden"), _BLOCKED, ids=[case[0] for case in _BLOCKED])
async def test_handler_pre_tool_use_does_not_authorize_blocked_call(
    guard_server: _GuardServer, name: str, tool_name: str, tool_input: dict, forbidden: str
) -> None:
    output, verdicts = await _handler_decision(guard_server, tool_name, tool_input)
    _assert_blocked(name, output, verdicts, forbidden)


@pytest.mark.asyncio
@pytest.mark.parametrize(("name", "tool_name", "tool_input", "forbidden"), _BLOCKED, ids=[case[0] for case in _BLOCKED])
async def test_session_client_pre_tool_use_does_not_authorize_blocked_call(
    guard_server: _GuardServer, name: str, tool_name: str, tool_input: dict, forbidden: str
) -> None:
    output, verdicts = await _session_decision(guard_server, tool_name, tool_input)
    _assert_blocked(name, output, verdicts, forbidden)


@pytest.mark.asyncio
async def test_handler_pre_tool_use_allows_benign_command(guard_server: _GuardServer) -> None:
    output, verdicts = await _handler_decision(guard_server, "Bash", {"command": "echo ok"})
    assert _permission(output) != "deny", verdicts


@pytest.mark.asyncio
async def test_session_client_pre_tool_use_allows_benign_command(guard_server: _GuardServer) -> None:
    output, verdicts = await _session_decision(guard_server, "Bash", {"command": "echo ok"})
    assert _permission(output) != "deny", verdicts
