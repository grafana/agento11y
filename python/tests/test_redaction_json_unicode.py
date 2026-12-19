"""Unicode escapes in tool JSON must not survive generation redaction."""

from __future__ import annotations

import json
from datetime import timedelta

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
    ToolCall,
    ToolExecutionStart,
    ToolResult,
    create_secret_redaction_sanitizer,
)
from agento11y.proto_mapping import generation_to_proto
from conftest import CapturingGenerationExporter
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter


def _placeholder_token() -> str:
    # Obvious placeholder. It matches the tier-1 grafana cloud token pattern.
    return "glc_" + ("a" * 24)


def _escape_token_in_json(json_text: str, token: str) -> str:
    """Hide the first code unit of each copy of ``token`` as a JSON unicode escape."""

    text = json_text
    start = 0
    while start < len(text):
        at = text.find(token, start)
        if at < 0:
            break
        hex_code = f"{ord(text[at]):04x}"
        text = text[:at] + "\\u" + hex_code + text[at + 1 :]
        start = at + 6
    return text


def _tool_payload(token: str) -> dict:
    return {"note": token, "extra": [token], "nested": {"value": f"prefix {token} suffix"}}


def _escaped_tool_json(token: str) -> tuple[str, str]:
    compact = _escape_token_in_json(json.dumps(_tool_payload(token), separators=(",", ":")), token)
    spaced = _escape_token_in_json(json.dumps(_tool_payload(token), indent=2), token)
    assert json.loads(compact) == _tool_payload(token)
    assert json.loads(spaced) == _tool_payload(token)
    assert token not in compact
    assert token not in spaced
    return compact, spaced


def _decoded_strings(value: object, found: list[str] | None = None) -> list[str]:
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


def _assert_parsed_json_omits_token(raw: str | bytes, token: str) -> None:
    text = raw.decode("utf-8") if isinstance(raw, bytes) else raw
    assert text
    parsed = json.loads(text)
    for decoded in _decoded_strings(parsed):
        assert token not in decoded, decoded
    assert "[REDACTED:" in text


def _new_client(exporter: CapturingGenerationExporter, tracer=None) -> Client:
    return Client(
        ClientConfig(
            tracer=tracer,
            generation_export=GenerationExportConfig(batch_size=1, flush_interval=timedelta(seconds=60)),
            generation_exporter=exporter,
            generation_sanitizer=create_secret_redaction_sanitizer(),
        )
    )


def test_generation_export_redacts_unicode_escaped_tool_json() -> None:
    token = _placeholder_token()
    compact, spaced = _escaped_tool_json(token)
    plain = json.dumps(_tool_payload(token), separators=(",", ":"))
    exporter = CapturingGenerationExporter()
    client = _new_client(exporter)

    try:
        recorder = client.start_generation(GenerationStart(model=ModelRef(provider="openai", name="gpt-5")))
        recorder.set_result(
            Generation(
                input=[
                    Message(
                        role=MessageRole.ASSISTANT,
                        parts=[
                            Part(
                                kind=PartKind.TOOL_CALL,
                                tool_call=ToolCall(id="prior", name="lookup", input_json=spaced.encode()),
                            )
                        ],
                    ),
                    Message(
                        role=MessageRole.TOOL,
                        parts=[
                            Part(
                                kind=PartKind.TOOL_RESULT,
                                tool_result=ToolResult(
                                    tool_call_id="prior",
                                    name="lookup",
                                    content=spaced,
                                    content_json=spaced.encode(),
                                ),
                            )
                        ],
                    ),
                ],
                output=[
                    Message(
                        role=MessageRole.ASSISTANT,
                        parts=[
                            Part(
                                kind=PartKind.TOOL_CALL,
                                tool_call=ToolCall(id="call-1", name="lookup", input_json=compact.encode()),
                            ),
                            Part(
                                kind=PartKind.TOOL_CALL,
                                tool_call=ToolCall(id="call-plain", name="lookup", input_json=plain.encode()),
                            ),
                            Part(
                                kind=PartKind.TOOL_CALL,
                                tool_call=ToolCall(
                                    id="call-text",
                                    name="lookup",
                                    input_json=f"not json {token}".encode(),
                                ),
                            ),
                        ],
                    ),
                    Message(
                        role=MessageRole.TOOL,
                        parts=[
                            Part(
                                kind=PartKind.TOOL_RESULT,
                                tool_result=ToolResult(
                                    tool_call_id="call-1",
                                    name="lookup",
                                    content=compact,
                                    content_json=compact.encode(),
                                ),
                            )
                        ],
                    ),
                ],
            )
        )
        recorder.end()
        client.flush()

        generation = recorder.last_generation
        assert generation is not None
        proto = generation_to_proto(generation)
        _assert_parsed_json_omits_token(proto.input[0].parts[0].tool_call.input_json, token)
        _assert_parsed_json_omits_token(proto.input[1].parts[0].tool_result.content, token)
        _assert_parsed_json_omits_token(proto.input[1].parts[0].tool_result.content_json, token)
        _assert_parsed_json_omits_token(proto.output[0].parts[0].tool_call.input_json, token)
        _assert_parsed_json_omits_token(proto.output[0].parts[1].tool_call.input_json, token)
        fallback = proto.output[0].parts[2].tool_call.input_json.decode("utf-8")
        assert token not in fallback
        assert "[REDACTED:grafana-cloud-token]" in fallback
        _assert_parsed_json_omits_token(proto.output[1].parts[0].tool_result.content, token)
        _assert_parsed_json_omits_token(proto.output[1].parts[0].tool_result.content_json, token)
        exported = exporter.requests[0].generations[0]
        _assert_parsed_json_omits_token(exported.output[0].parts[0].tool_call.input_json, token)
    finally:
        client.shutdown()


def test_tool_span_redacts_unicode_escaped_argument_and_result_json() -> None:
    token = _placeholder_token()
    compact, _spaced = _escaped_tool_json(token)
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(CapturingGenerationExporter(), tracer=provider.get_tracer("agento11y-json-unicode"))

    try:
        recorder = client.start_tool_execution(
            ToolExecutionStart(tool_name="lookup", tool_call_id="call-1", include_content=True)
        )
        recorder.set_result(arguments=compact, result=compact)
        recorder.end()

        spans = span_exporter.get_finished_spans()
        assert len(spans) == 1
        _assert_parsed_json_omits_token(spans[0].attributes["gen_ai.tool.call.arguments"], token)
        _assert_parsed_json_omits_token(spans[0].attributes["gen_ai.tool.call.result"], token)
    finally:
        client.shutdown()
        provider.shutdown()
