"""Workflow-step export must not keep text the generation sanitizer removes.

These tests fail while workflow steps are queued without the configured
generation sanitizer. They pass once an exported step no longer carries that
text.
"""

from __future__ import annotations

import asyncio
import inspect
import json
import sys
import threading
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from typing import Any
from uuid import uuid4

import pytest
from agento11y import (
    Client,
    ClientConfig,
    Generation,
    GenerationExportConfig,
    GenerationStart,
    Message,
    MessageRole,
    ModelRef,
    Part,
    PartKind,
    ToolResult,
    WorkflowStep,
    create_secret_redaction_sanitizer,
)
from agento11y.exporters.http import HTTPGenerationExporter

_REPO = Path(__file__).resolve().parents[2]
for _framework in ("langchain", "langgraph"):
    _framework_path = str(_REPO / "python-frameworks" / _framework)
    if _framework_path not in sys.path:
        sys.path.insert(0, _framework_path)

from agento11y_langchain import Agento11yAsyncLangChainHandler, Agento11yLangChainHandler  # noqa: E402
from agento11y_langgraph import Agento11yAsyncLangGraphHandler, Agento11yLangGraphHandler  # noqa: E402


def _token_placeholder() -> str:
    """Obvious placeholder in the built-in high-confidence token shape.

    This is not a credential. The generation sanitizer removes this shape from
    assistant text, tool results, and call errors.
    """

    return "glc_" + ("PLACEHOLDER" * 3)


def _node_input(secret: str) -> dict[str, Any]:
    return {"messages": [{"role": "tool", "content": f"tool payload {secret}"}]}


def _node_output(secret: str) -> dict[str, Any]:
    return {"messages": [{"role": "assistant", "content": f"model output {secret}"}]}


class _ExportCapture(BaseHTTPRequestHandler):
    """Records the JSON bodies the SDK posts. Accepts every batch."""

    captured: list[tuple[str, dict[str, Any]]] = []

    def do_POST(self) -> None:  # noqa: N802
        length = int(self.headers.get("Content-Length", "0"))
        body = json.loads(self.rfile.read(length).decode("utf-8"))
        type(self).captured.append((self.path, body))
        if "generations" in body:
            results = [
                {
                    "generation_id": item.get("id") or item.get("generation_id") or "",
                    "accepted": True,
                    "error": "",
                }
                for item in body.get("generations", [])
            ]
        else:
            results = [
                {"step_id": item.get("id") or item.get("step_id") or "", "accepted": True, "error": ""}
                for item in body.get("workflow_steps", [])
            ]
        payload = json.dumps({"results": results}).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, *args: Any, **kwargs: Any) -> None:
        return


class _CaptureServer:
    def __init__(self) -> None:
        _ExportCapture.captured = []
        self._httpd = HTTPServer(("127.0.0.1", 0), _ExportCapture)
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()

    @property
    def endpoint(self) -> str:
        host, port = self._httpd.server_address
        return f"http://{host}:{port}"

    @property
    def captured(self) -> list[tuple[str, dict[str, Any]]]:
        return list(_ExportCapture.captured)

    def close(self) -> None:
        self._httpd.shutdown()
        self._thread.join(timeout=2)
        self._httpd.server_close()


def _client(endpoint: str, sanitizer) -> Client:
    return Client(
        ClientConfig(
            generation_export=GenerationExportConfig(
                batch_size=20,
                flush_interval=timedelta(0),
                queue_size=20,
                max_retries=0,
                initial_backoff=timedelta(milliseconds=1),
                max_backoff=timedelta(milliseconds=1),
            ),
            generation_exporter=HTTPGenerationExporter(endpoint=endpoint),
            generation_sanitizer=sanitizer,
        )
    )


def _record_generation(client: Client, secret: str) -> None:
    """Records the same text on the surfaces the generation sanitizer covers."""

    recorder = client.start_generation(GenerationStart(model=ModelRef(provider="openai", name="gpt-test")))
    recorder.set_call_error(RuntimeError(secret))
    recorder.set_result(
        Generation(
            output=[
                Message(role=MessageRole.ASSISTANT, parts=[Part(kind=PartKind.TEXT, text=f"model output {secret}")]),
                Message(
                    role=MessageRole.TOOL,
                    parts=[
                        Part(
                            kind=PartKind.TOOL_RESULT,
                            tool_result=ToolResult(
                                tool_call_id="call-1",
                                name="lookup",
                                content=f"tool payload {secret}",
                            ),
                        )
                    ],
                ),
            ]
        )
    )
    recorder.end()
    assert recorder.err() is None


async def _maybe(value: Any) -> None:
    if inspect.isawaitable(value):
        await value


async def _drive_handler(handler: Any, secret: str) -> None:
    root, node, failed = uuid4(), uuid4(), uuid4()
    await _maybe(handler.on_chain_start(None, {}, run_id=root))
    await _maybe(
        handler.on_chain_start(
            {"name": "agent"},
            _node_input(secret),
            run_id=node,
            parent_run_id=root,
        )
    )
    await _maybe(handler.on_chain_end(_node_output(secret), run_id=node))
    await _maybe(
        handler.on_chain_start(
            {"name": "tools"},
            _node_input(secret),
            run_id=failed,
            parent_run_id=root,
        )
    )
    await _maybe(handler.on_chain_error(RuntimeError(f"tool failed: {secret}"), run_id=failed))
    await _maybe(handler.on_chain_end({}, run_id=root))


def _bodies(captured: list[tuple[str, dict[str, Any]]], path_part: str) -> list[dict[str, Any]]:
    return [body for path, body in captured if path_part in path]


def _assert_generation_redacted(captured: list[tuple[str, dict[str, Any]]], secret: str) -> None:
    generations = _bodies(captured, "/api/v1/generations")
    assert generations, "the generation was exported"
    assert secret not in json.dumps(generations)


def _assert_steps_exported_without_secret(captured: list[tuple[str, dict[str, Any]]], secret: str) -> None:
    steps = _bodies(captured, "/api/v1/workflow-steps")
    assert steps, "workflow steps were exported"
    exported = [step for body in steps for step in body.get("workflow_steps", [])]
    assert exported, "workflow steps were exported"
    assert secret not in json.dumps(steps)


@pytest.mark.parametrize(
    "handler_cls",
    [
        Agento11yLangChainHandler,
        Agento11yAsyncLangChainHandler,
        Agento11yLangGraphHandler,
        Agento11yAsyncLangGraphHandler,
    ],
)
def test_framework_workflow_steps_do_not_export_text_the_sanitizer_removes(handler_cls) -> None:
    secret = _token_placeholder()
    server = _CaptureServer()
    client = _client(server.endpoint, create_secret_redaction_sanitizer())
    try:
        _record_generation(client, secret)
        handler = handler_cls(client=client, capture_workflow_steps=True)
        asyncio.run(_drive_handler(handler, secret))
        client.flush()
    finally:
        client.shutdown()
        server.close()

    _assert_generation_redacted(server.captured, secret)
    _assert_steps_exported_without_secret(server.captured, secret)


def test_enqueue_workflow_step_does_not_export_text_the_sanitizer_removes() -> None:
    secret = _token_placeholder()
    server = _CaptureServer()
    client = _client(server.endpoint, create_secret_redaction_sanitizer())
    try:
        _record_generation(client, secret)
        client.enqueue_workflow_step(
            WorkflowStep(
                id="wfs_direct",
                conversation_id="conv-direct",
                step_name="direct",
                input_state=_node_input(secret),
                output_state=_node_output(secret),
                error=f"tool failed: {secret}",
            )
        )
        client.flush()
    finally:
        client.shutdown()
        server.close()

    _assert_generation_redacted(server.captured, secret)
    _assert_steps_exported_without_secret(server.captured, secret)


def test_workflow_step_export_drops_state_when_the_sanitizer_fails() -> None:
    secret = _token_placeholder()

    def _fail(_generation: Generation) -> Generation:
        raise RuntimeError("sanitizer failed")

    server = _CaptureServer()
    client = _client(server.endpoint, _fail)
    try:
        _record_generation(client, secret)
        handler = Agento11yLangChainHandler(client=client, capture_workflow_steps=True)
        asyncio.run(_drive_handler(handler, secret))
        client.enqueue_workflow_step(
            WorkflowStep(
                id="wfs_direct",
                conversation_id="conv-direct",
                step_name="direct",
                input_state=_node_input(secret),
                output_state=_node_output(secret),
                error=f"tool failed: {secret}",
            )
        )
        client.flush()
    finally:
        client.shutdown()
        server.close()

    _assert_generation_redacted(server.captured, secret)
    _assert_steps_exported_without_secret(server.captured, secret)
