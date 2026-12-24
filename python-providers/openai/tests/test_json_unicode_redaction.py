"""Model tool JSON that uses unicode escapes must not be recoverable after export."""

from __future__ import annotations

import json
from datetime import timedelta

import pytest
from agento11y import (
    Client,
    ClientConfig,
    ContentCaptureMode,
    GenerationExportConfig,
    create_secret_redaction_sanitizer,
)
from agento11y.models import ExportGenerationResult, ExportGenerationsResponse
from agento11y_openai import chat
from opentelemetry.sdk.trace import TracerProvider


def _placeholder_token() -> str:
    return "glc_" + ("a" * 24)


def _escape_token_in_json(json_text: str, token: str) -> str:
    text = json_text
    start = 0
    while start < len(text):
        at = text.find(token, start)
        if at < 0:
            break
        text = text[:at] + "\\u" + f"{ord(text[at]):04x}" + text[at + 1 :]
        start = at + 6
    return text


def _document(token: str) -> dict:
    return {
        "note": token,
        "label": "password=",
        "extra": [token, "keep me"],
        "nested": {"value": token, "count": 42},
    }


def _payload(token: str) -> str:
    document = _document(token)
    escaped = _escape_token_in_json(json.dumps(document, separators=(",", ":")), token)
    assert json.loads(escaped) == document
    assert token not in escaped
    return escaped


def _parse_wrapped_json(raw: bytes) -> dict:
    # The provider serializes the original JSON text as a JSON string.
    text = json.loads(raw)
    assert isinstance(text, str)
    return json.loads(text)


class _CapturingExporter:
    def __init__(self) -> None:
        self.requests = []

    def export_generations(self, request):
        self.requests.append(request)
        return ExportGenerationsResponse(
            results=[
                ExportGenerationResult(generation_id=generation.id, accepted=True) for generation in request.generations
            ]
        )

    def shutdown(self) -> None:
        return


@pytest.mark.parametrize("blocks", [0, 1, 2])
def test_openai_chat_export_redacts_unicode_escaped_tool_json(blocks: int) -> None:
    token = _placeholder_token()
    escaped = _payload(token)
    content = [{"type": "text", "text": escaped} for _ in range(blocks)] or escaped
    exporter = _CapturingExporter()
    provider = TracerProvider()
    client = Client(
        ClientConfig(
            tracer=provider.get_tracer("agento11y-openai-json-unicode"),
            generation_export=GenerationExportConfig(batch_size=1, flush_interval=timedelta(seconds=60)),
            generation_exporter=exporter,
            content_capture=ContentCaptureMode.FULL,
            generation_sanitizer=create_secret_redaction_sanitizer(),
        )
    )

    try:
        chat.completions.create(
            client,
            {
                "model": "gpt-5",
                "messages": [
                    {"role": "user", "content": "look this up"},
                    {
                        "role": "assistant",
                        "tool_calls": [
                            {
                                "id": "call-prior",
                                "type": "function",
                                "function": {"name": "lookup", "arguments": escaped},
                            }
                        ],
                    },
                    {"role": "tool", "tool_call_id": "call-prior", "name": "lookup", "content": content},
                ],
            },
            lambda _request: {
                "id": "resp-unicode",
                "model": "gpt-5",
                "object": "chat.completion",
                "created": 0,
                "choices": [
                    {
                        "index": 0,
                        "finish_reason": "tool_calls",
                        "message": {
                            "role": "assistant",
                            "tool_calls": [
                                {
                                    "id": "call-now",
                                    "type": "function",
                                    "function": {"name": "lookup", "arguments": escaped},
                                }
                            ],
                        },
                    }
                ],
            },
        )
        client.flush()

        generation = exporter.requests[0].generations[0]
        prior = next(message for message in generation.input if message.role.value == "assistant")
        result = next(message for message in generation.input if message.role.value == "tool")
        tool_result = result.parts[0].tool_result
        copies = {
            "prior.input_json": _parse_wrapped_json(prior.parts[0].tool_call.input_json),
            **{f"result.content.{i}": json.loads(line) for i, line in enumerate(tool_result.content.splitlines())},
            "output.input_json": _parse_wrapped_json(generation.output[0].parts[0].tool_call.input_json),
        }
        assert len(tool_result.content.splitlines()) == (blocks or 1)
        if blocks:
            exported_blocks = json.loads(tool_result.content_json)
            assert len(exported_blocks) == blocks
            for i, block in enumerate(exported_blocks):
                assert block["type"] == "text"
                copies[f"result.content_json.{i}"] = json.loads(block["text"])
        else:
            copies["result.content_json"] = _parse_wrapped_json(tool_result.content_json)
        expected = _document("[REDACTED:grafana-cloud-token]")
        assert copies == {name: expected for name in copies}
    finally:
        client.shutdown()
        provider.shutdown()
