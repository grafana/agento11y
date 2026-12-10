"""Model tool JSON that uses unicode escapes must not be recoverable after export."""

from __future__ import annotations

import json
from datetime import timedelta

from agento11y import Client, ClientConfig, GenerationExportConfig, create_secret_redaction_sanitizer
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


def _payload(token: str) -> str:
    document = {"note": token, "extra": [token], "nested": {"value": token}}
    escaped = _escape_token_in_json(json.dumps(document, separators=(",", ":")), token)
    assert json.loads(escaped) == document
    assert token not in escaped
    return escaped


def _decoded_strings(value, found=None):
    if found is None:
        found = []
    if isinstance(value, str):
        found.append(value)
    elif isinstance(value, list):
        for entry in value:
            _decoded_strings(entry, found)
    elif isinstance(value, dict):
        for entry in value.values():
            _decoded_strings(entry, found)
    return found


def _assert_no_decoded_token(raw: str | bytes, token: str) -> None:
    text = raw.decode("utf-8") if isinstance(raw, bytes) else raw
    parsed = json.loads(text)
    for decoded in _decoded_strings(parsed):
        assert token not in decoded, decoded


def _assert_redacted(raw: str | bytes, token: str) -> None:
    text = raw.decode("utf-8") if isinstance(raw, bytes) else raw
    _assert_no_decoded_token(text, token)
    assert "[REDACTED:" in text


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


def test_openai_chat_export_redacts_unicode_escaped_tool_json() -> None:
    token = _placeholder_token()
    escaped = _payload(token)
    exporter = _CapturingExporter()
    provider = TracerProvider()
    client = Client(
        ClientConfig(
            tracer=provider.get_tracer("agento11y-openai-json-unicode"),
            generation_export=GenerationExportConfig(batch_size=1, flush_interval=timedelta(seconds=60)),
            generation_exporter=exporter,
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
                    {"role": "tool", "tool_call_id": "call-prior", "name": "lookup", "content": escaped},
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
        _assert_no_decoded_token(prior.parts[0].tool_call.input_json, token)
        _assert_redacted(result.parts[0].tool_result.content, token)
        _assert_no_decoded_token(generation.output[0].parts[0].tool_call.input_json, token)
    finally:
        client.shutdown()
        provider.shutdown()
