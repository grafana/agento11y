"""Tool definitions must be redacted before a generation leaves the process.

These tests exercise ``create_secret_redaction_sanitizer`` through
``GenerationRecorder.end`` and the HTTP export body (``generation_to_proto_json``),
plus the OTel ``gen_ai.tool.definitions`` attribute. They fail while tool
descriptions and input schemas are copied into that export unchanged.

A schema that is not valid JSON, or that is not valid JSON after redaction, must
be removed. Sending the original schema bytes is the failure. Unparseable schemas
are removed even when redaction would have produced valid JSON.
"""

from __future__ import annotations

import base64
import json
import threading
from dataclasses import replace
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import pytest
from agento11y import (
    Client,
    ClientConfig,
    ContentCaptureMode,
    Generation,
    GenerationExportConfig,
    GenerationStart,
    Message,
    MessageRole,
    ModelRef,
    Part,
    PartKind,
    SecretRedactionOptions,
    ToolDefinition,
    create_secret_redaction_sanitizer,
)
from agento11y.exporters.http import HTTPGenerationExporter
from opentelemetry.sdk.trace import SpanLimits, TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter

# Format placeholder. Repeated letters match the tier-1 cloud-token pattern
# without being a credential.
_TOKEN = "glc_" + "abcdefghijklmnopqrstuvwxyz1234"
_EMAIL = "tool-owner@example.com"
_REDACTED_TOKEN = "[REDACTED:grafana-cloud-token]"
_CAPTURE_MODES = (
    ContentCaptureMode.DEFAULT,
    ContentCaptureMode.FULL,
    ContentCaptureMode.NO_TOOL_CONTENT,
    ContentCaptureMode.FULL_WITH_METADATA_SPANS,
    ContentCaptureMode.METADATA_ONLY,
)


class _ExportHandler(BaseHTTPRequestHandler):
    def do_POST(self) -> None:
        length = int(self.headers.get("Content-Length", "0"))
        body = self.rfile.read(length)
        self.server.bodies.append((self.path, body))
        payload = b'{"results":[{"accepted":true}]}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def log_message(self, format: str, *args: object) -> None:
        return


@pytest.fixture(scope="module")
def export_server() -> ThreadingHTTPServer:
    server = ThreadingHTTPServer(("127.0.0.1", 0), _ExportHandler)
    server.bodies = []
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    yield server
    server.shutdown()


def _valid_schema() -> str:
    return json.dumps(
        {
            "type": "object",
            "properties": {
                _TOKEN: {"type": "string", "default": _TOKEN},
                "query": {"type": "string", "description": _TOKEN},
            },
            "required": [_TOKEN],
            "additionalProperties": False,
            "examples": [
                {
                    "password": "schema-secret",
                    "note": "DATABASE_PASSWORD=schema-env-secret",
                    "contact": _EMAIL,
                    "escaped": 'line one\n"quoted"\\path ' + _TOKEN,
                }
            ],
        },
        indent=2,
    )


def _tool_definitions() -> list[ToolDefinition]:
    description = f"Use {_TOKEN}. DATABASE_PASSWORD=description-secret contact {_EMAIL}"
    return [
        ToolDefinition(
            name="lookup",
            type="function",
            description=description,
            input_schema_json=_valid_schema().encode(),
        ),
        ToolDefinition(name="malformed_original", type="function", input_schema_json=b'{"type":'),
        ToolDefinition(
            name="unparseable_original",
            type="function",
            input_schema_json=(
                b'{"description":"-----BEGIN PRIVATE KEY-----"must-not-export"-----END PRIVATE KEY-----"}'
            ),
        ),
        ToolDefinition(
            name="malformed_after_redaction",
            type="function",
            input_schema_json=json.dumps({"password": 'broken-schema-prefix"broken-schema-suffix'}).encode(),
        ),
        ToolDefinition(name="without_content", type="function"),
        ToolDefinition(
            name="valid_after_invalid",
            type="function",
            description="Safe description",
            input_schema_json=b"{}",
        ),
    ]


def _redact_tool_text(value: str, *, redact_email: bool) -> str:
    redacted = (
        value.replace(_TOKEN, _REDACTED_TOKEN)
        .replace("description-secret", "[REDACTED:env-secret-value]")
        .replace("schema-secret", "[REDACTED:json-secret-field]")
        .replace("schema-env-secret", "[REDACTED:env-secret-value]")
    )
    if redact_email:
        redacted = redacted.replace(_EMAIL, "[REDACTED:email]")
    return redacted


def _expected_tools(tools: list[ToolDefinition], *, redact_email: bool, stripped: bool) -> list[ToolDefinition]:
    expected: list[ToolDefinition] = []
    for index, tool in enumerate(tools):
        if stripped:
            expected.append(replace(tool, description="", input_schema_json=b""))
            continue
        if index == 0:
            expected.append(
                replace(
                    tool,
                    description=_redact_tool_text(tool.description, redact_email=redact_email),
                    input_schema_json=_redact_tool_text(
                        tool.input_schema_json.decode(),
                        redact_email=redact_email,
                    ).encode(),
                )
            )
        elif index < 4:
            expected.append(replace(tool, input_schema_json=b""))
        else:
            expected.append(replace(tool))
    return expected


def _wire_tools(body: bytes) -> tuple[dict, list[dict]]:
    payload = json.loads(body)
    generation = payload["generations"][0]
    return generation, generation["tools"]


def _schema_bytes(tool: dict) -> bytes:
    encoded = tool.get("input_schema_json") or ""
    if not encoded:
        return b""
    return base64.b64decode(encoded)


def _assert_exported_tools(
    body: bytes,
    expected: list[ToolDefinition],
    *,
    stripped: bool,
    redact_email: bool,
    redact_input: bool,
) -> None:
    generation, tools = _wire_tools(body)
    assert [tool["name"] for tool in tools] == [tool.name for tool in expected]
    leaked: list[str] = []
    for exported, want in zip(tools, expected, strict=True):
        assert exported.get("type", "") == want.type
        assert exported.get("description", "") == want.description
        assert _schema_bytes(exported) == want.input_schema_json
        leaked.append(exported.get("description", ""))
        leaked.append(_schema_bytes(exported).decode())
    exported_text = "\n".join(leaked)
    for marker in (
        _TOKEN,
        "description-secret",
        "schema-secret",
        "schema-env-secret",
        "broken-schema-prefix",
        "broken-schema-suffix",
        "must-not-export",
    ):
        assert marker not in exported_text
    if redact_email or stripped:
        assert _EMAIL not in exported_text
    else:
        assert _EMAIL in exported_text

    system_prompt = generation.get("system_prompt", "")
    user_text = json.dumps(generation.get("input", []))
    if stripped:
        assert system_prompt == ""
        assert _TOKEN not in user_text
    else:
        assert _TOKEN not in system_prompt
        assert _REDACTED_TOKEN in system_prompt
        if redact_input:
            assert _TOKEN not in user_text
            assert _REDACTED_TOKEN in user_text
        else:
            assert _TOKEN in user_text


def _record(
    client: Client,
    tools: list[ToolDefinition],
    *,
    source: str,
) -> None:
    overridden = [ToolDefinition(name="overridden", type="function", description=f"Use {_TOKEN}")]
    start = GenerationStart(
        model=ModelRef(provider="openai", name="gpt-5"),
        tools=tools if source == "start" else overridden,
    )
    result = Generation(
        system_prompt=f"system {_TOKEN}",
        input=[
            Message(
                role=MessageRole.USER,
                parts=[Part(kind=PartKind.TEXT, text=f"user {_TOKEN}")],
            )
        ],
        output=[
            Message(
                role=MessageRole.ASSISTANT,
                parts=[Part(kind=PartKind.TEXT, text="Done")],
            )
        ],
        tools=tools if source == "result" else [],
    )
    original_tools = json.dumps(
        [{"description": tool.description, "schema": tool.input_schema_json.decode()} for tool in tools]
    )
    recorder = client.start_generation(start)
    recorder.set_result(result)
    recorder.end()
    assert recorder.err() is None
    assert (
        json.dumps([{"description": tool.description, "schema": tool.input_schema_json.decode()} for tool in tools])
        == original_tools
    )
    if source == "start":
        assert start.tools[0].description == tools[0].description
    else:
        assert result.tools[0].input_schema_json == tools[0].input_schema_json


@pytest.mark.parametrize("redact_email", [True, False])
def test_secret_redaction_sanitizer_redacts_tool_definitions(redact_email: bool) -> None:
    tools = _tool_definitions()
    sanitizer = create_secret_redaction_sanitizer(SecretRedactionOptions(redact_email_addresses=redact_email))
    sanitized = sanitizer(
        Generation(
            model=ModelRef(provider="openai", name="gpt-5"),
            tools=tools,
            system_prompt=f"system {_TOKEN}",
        )
    )

    expected = _expected_tools(tools, redact_email=redact_email, stripped=False)
    assert sanitized.tools == expected
    assert _TOKEN not in sanitized.system_prompt


@pytest.mark.parametrize("content_capture", _CAPTURE_MODES)
@pytest.mark.parametrize("redact_input", [False, True])
@pytest.mark.parametrize("redact_email", [True, False])
@pytest.mark.parametrize("source", ["start", "result"])
def test_generation_export_redacts_tool_definitions(
    export_server: ThreadingHTTPServer,
    content_capture: ContentCaptureMode,
    redact_input: bool,
    redact_email: bool,
    source: str,
) -> None:
    export_server.bodies.clear()
    host, port = export_server.server_address
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider(span_limits=SpanLimits(max_span_attribute_length=None))
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    tools = _tool_definitions()
    client = Client(
        ClientConfig(
            tracer=provider.get_tracer("tool-definition-redaction"),
            generation_export=GenerationExportConfig(
                batch_size=10,
                flush_interval=timedelta(hours=1),
                queue_size=10,
                max_retries=1,
                initial_backoff=timedelta(milliseconds=1),
                max_backoff=timedelta(milliseconds=1),
            ),
            generation_exporter=HTTPGenerationExporter(endpoint=f"http://{host}:{port}"),
            content_capture=content_capture,
            generation_sanitizer=create_secret_redaction_sanitizer(
                SecretRedactionOptions(
                    redact_input_messages=redact_input,
                    redact_email_addresses=redact_email,
                )
            ),
        )
    )
    try:
        _record(client, tools, source=source)
        client.flush()
    finally:
        client.shutdown()
        provider.shutdown()

    assert len(export_server.bodies) == 1
    path, body = export_server.bodies[0]
    assert path == "/api/v1/generations:export"
    stripped = content_capture == ContentCaptureMode.METADATA_ONLY
    _assert_exported_tools(
        body,
        _expected_tools(tools, redact_email=redact_email, stripped=stripped),
        stripped=stripped,
        redact_email=redact_email,
        redact_input=redact_input,
    )
    spans = span_exporter.get_finished_spans()
    assert len(spans) == 1
    assert "gen_ai.tool.definitions" not in spans[0].attributes
    span_text = json.dumps(
        {
            "attributes": dict(spans[0].attributes),
            "events": [event.attributes for event in spans[0].events],
            "status": spans[0].status.status_code.name,
        },
        default=str,
    )
    assert _TOKEN not in span_text
    assert "must-not-export" not in span_text
    assert "broken-schema-prefix" not in span_text


def _otel_tool_text(attribute: str) -> str:
    chunks = [attribute]
    for tool in json.loads(attribute):
        if isinstance(tool.get("parameters"), (dict, list)):
            chunks.append(json.dumps(tool["parameters"]))
        encoded = tool.get("agento11y.input_schema_b64")
        if isinstance(encoded, str) and encoded:
            chunks.append(base64.b64decode(encoded).decode())
        description = tool.get("description")
        if isinstance(description, str):
            chunks.append(description)
    return "\n".join(chunks)


def test_otel_generation_export_redacts_tool_definitions() -> None:
    pytest.importorskip("opentelemetry.util.genai")
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider(span_limits=SpanLimits(max_span_attribute_length=None))
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    tools = _tool_definitions()
    client = Client(
        ClientConfig(
            tracer_provider=provider,
            generation_export=GenerationExportConfig(protocol="otel"),
            content_capture=ContentCaptureMode.FULL,
            generation_sanitizer=create_secret_redaction_sanitizer(),
        )
    )
    try:
        recorder = client.start_generation(GenerationStart(model=ModelRef(provider="openai", name="gpt-5")))
        recorder.set_result(
            Generation(
                system_prompt=f"system {_TOKEN}",
                tools=tools,
                output=[Message(role=MessageRole.ASSISTANT, parts=[Part(kind=PartKind.TEXT, text="Done")])],
            )
        )
        recorder.end()
        assert recorder.err() is None
        client.flush()
    finally:
        client.shutdown()
        provider.shutdown()

    spans = span_exporter.get_finished_spans()
    assert len(spans) == 1
    attribute = spans[0].attributes["gen_ai.tool.definitions"]
    exported = _otel_tool_text(attribute)
    for marker in (
        _TOKEN,
        "description-secret",
        "schema-secret",
        "schema-env-secret",
        "broken-schema-prefix",
        "broken-schema-suffix",
        "must-not-export",
        _EMAIL,
    ):
        assert marker not in exported
    definitions = json.loads(attribute)
    lookup = next(tool for tool in definitions if tool["name"] == "lookup")
    assert lookup["description"] == _redact_tool_text(tools[0].description, redact_email=True)
    dropped = {"malformed_original", "unparseable_original", "malformed_after_redaction"}
    malformed = [tool for tool in definitions if tool["name"] in dropped]
    assert len(malformed) == 3
    for tool in malformed:
        assert "parameters" not in tool
        assert "agento11y.input_schema_b64" not in tool
