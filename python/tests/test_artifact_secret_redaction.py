"""Secret redaction must cover raw provider artifacts on every export path.

The built-in sanitizer rewrites normalized generation text. These tests record
through the provider wrappers with raw artifacts enabled, then read the HTTP
generation body and the OpenTelemetry raw-artifacts span attribute. A placeholder
that the sanitizer removes from the normalized fields must not be recoverable
from either export, including from base64 payload bytes and from a non-text
encoding of those bytes.
"""

from __future__ import annotations

import asyncio
import base64
import json
import sys
import threading
from collections.abc import Callable
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from typing import Any

import pytest
from agento11y import (
    Artifact,
    ArtifactKind,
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
    SecretRedactionOptions,
    create_secret_redaction_sanitizer,
)
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter

_REPO = Path(__file__).resolve().parents[2]
for _provider_root in (
    _REPO / "python-providers" / "openai",
    _REPO / "python-providers" / "anthropic",
    _REPO / "python-providers" / "gemini",
):
    _provider_path = str(_provider_root)
    if _provider_path not in sys.path:
        sys.path.insert(0, _provider_path)

from agento11y_anthropic import AnthropicOptions, AnthropicStreamSummary, messages  # noqa: E402
from agento11y_gemini import GeminiOptions, GeminiStreamSummary, models  # noqa: E402
from agento11y_openai import (  # noqa: E402
    ChatCompletionsStreamSummary,
    OpenAIOptions,
    ResponsesStreamSummary,
    chat,
    responses,
)

_Invoke = Callable[[Client, str], None]


def _placeholder() -> str:
    """Obvious placeholder shaped like a tier-1 token. Not a credential."""

    return "glc_" + ("x" * 24)


def _secret_encodings(secret: str) -> tuple[bytes, ...]:
    return (
        secret.encode("utf-8"),
        secret.encode("utf-16le"),
        secret.encode("utf-16be"),
    )


def _bytes_reveal(payload: bytes, secret: str) -> bool:
    if any(encoded in payload for encoded in _secret_encodings(secret)):
        return True
    for encoding in ("utf-8", "utf-16le", "utf-16be"):
        try:
            text = payload.decode(encoding)
        except UnicodeError:
            continue
        if secret in text:
            return True
    return False


def _reveals(value: Any, secret: str, *, _stack: list[Any] | None = None) -> bool:
    """True when a reader of an exported value can recover the placeholder.

    Container identity is tracked with live objects. Recording ``id()`` alone
    drops the object, and a later payload can reuse that id and be skipped.
    """

    stack = _stack if _stack is not None else []
    if isinstance(value, (dict, list, tuple)):
        if any(item is value for item in stack):
            return False
        stack.append(value)

    try:
        if isinstance(value, str):
            if secret in value:
                return True
            stripped = value.strip()
            if stripped[:1] in "[{":
                try:
                    parsed = json.loads(stripped)
                except (json.JSONDecodeError, ValueError):
                    parsed = None
                if parsed is not None and _reveals(parsed, secret, _stack=stack):
                    return True
            compact = "".join(stripped.split())
            try:
                decoded = base64.b64decode(compact, validate=True)
            except ValueError:
                return False
            return _bytes_reveal(decoded, secret) or _reveals_decoded_text(decoded, secret, stack)
        if isinstance(value, bytes):
            if _bytes_reveal(value, secret):
                return True
            try:
                parsed = json.loads(value.decode("utf-8"))
            except (UnicodeError, json.JSONDecodeError, ValueError):
                return False
            return _reveals(parsed, secret, _stack=stack)
        if isinstance(value, dict):
            return any(_reveals(item, secret, _stack=stack) for item in (*value.keys(), *value.values()))
        if isinstance(value, (list, tuple)):
            return any(_reveals(item, secret, _stack=stack) for item in value)
        return False
    finally:
        if isinstance(value, (dict, list, tuple)) and stack and stack[-1] is value:
            stack.pop()


def _reveals_decoded_text(decoded: bytes, secret: str, stack: list[Any]) -> bool:
    for encoding in ("utf-8", "utf-16le", "utf-16be"):
        try:
            text = decoded.decode(encoding)
        except UnicodeError:
            continue
        if secret in text:
            return True
        stripped = text.strip()
        if stripped[:1] in "[{":
            try:
                parsed = json.loads(stripped)
            except (json.JSONDecodeError, ValueError):
                continue
            if _reveals(parsed, secret, _stack=stack):
                return True
    return False


def test_export_decoder_recovers_a_base64_payload() -> None:
    secret = _placeholder()
    encoded = base64.b64encode(json.dumps({"text": secret}).encode("utf-8")).decode("ascii")
    assert _reveals({"raw_artifacts": [{"payload": encoded}]}, secret)
    assert _reveals(secret.encode("utf-16le"), secret)
    assert not _reveals({"system_prompt": "[REDACTED]"}, secret)


class _Recorder(BaseHTTPRequestHandler):
    bodies: list[bytes] = []

    def do_POST(self) -> None:  # noqa: N802
        length = int(self.headers.get("Content-Length", "0"))
        raw = self.rfile.read(length)
        type(self).bodies.append(raw)
        try:
            payload = json.loads(raw)
        except json.JSONDecodeError:
            payload = {}
        results = [
            {"generation_id": generation.get("id", ""), "accepted": True}
            for generation in payload.get("generations", [])
            if isinstance(generation, dict)
        ]
        response = json.dumps({"results": results}).encode("utf-8")
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(response)))
        self.end_headers()
        self.wfile.write(response)

    def log_message(self, format: str, *args: Any) -> None:  # noqa: A003
        return


@pytest.fixture
def export_server():
    _Recorder.bodies = []
    server = ThreadingHTTPServer(("127.0.0.1", 0), _Recorder)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server, _Recorder.bodies
    finally:
        server.shutdown()
        thread.join(timeout=5)
        server.server_close()


def _http_client(server: ThreadingHTTPServer, *, redact_input_messages: bool | None = None) -> Client:
    options = None if redact_input_messages is None else SecretRedactionOptions(redact_input_messages=True)
    host, port = server.server_address[:2]
    return Client(
        ClientConfig(
            generation_export=GenerationExportConfig(
                protocol="http",
                endpoint=f"http://{host}:{port}",
                batch_size=1,
                flush_interval=timedelta(hours=1),
                max_retries=0,
                initial_backoff=timedelta(milliseconds=1),
                max_backoff=timedelta(milliseconds=1),
            ),
            generation_sanitizer=create_secret_redaction_sanitizer(options),
        )
    )


def _otel_client(*, redact_input_messages: bool | None = None) -> tuple[Client, InMemorySpanExporter, TracerProvider]:
    options = None if redact_input_messages is None else SecretRedactionOptions(redact_input_messages=True)
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    client = Client(
        ClientConfig(
            generation_export=GenerationExportConfig(protocol="otel"),
            tracer_provider=provider,
            generation_sanitizer=create_secret_redaction_sanitizer(options),
        )
    )
    return client, exporter, provider


def _assert_http_hides_secret(bodies: list[bytes], secret: str) -> None:
    assert bodies, "generation export did not send a request"
    payload = json.loads(bodies[-1])
    generations = payload.get("generations")
    assert isinstance(generations, list) and len(generations) == 1
    assert isinstance(generations[0], dict)
    assert generations[0].get("model", {}).get("name")
    assert not _reveals(payload, secret), "exported generation still exposes the placeholder the sanitizer removed"


def _assert_span_hides_secret(exporter: InMemorySpanExporter, secret: str) -> None:
    spans = exporter.get_finished_spans()
    assert spans, "OpenTelemetry export did not finish a span"
    for span in spans:
        assert not _reveals(json.loads(span.to_json()), secret), (
            "span export still exposes the placeholder the sanitizer removed"
        )
        assert not _reveals(dict(span.attributes), secret), (
            "span attributes still expose the placeholder the sanitizer removed"
        )


def _openai_chat(client: Client, secret: str) -> None:
    chat.completions.create(
        client,
        {
            "model": "gpt-5",
            "messages": [
                {"role": "system", "content": secret},
                {"role": "user", "content": "hello"},
                {"role": "tool", "tool_call_id": "call-1", "name": "lookup", "content": secret},
            ],
        },
        lambda _request: {
            "id": "resp-1",
            "model": "gpt-5",
            "choices": [
                {
                    "index": 0,
                    "finish_reason": "stop",
                    "message": {"role": "assistant", "content": secret},
                }
            ],
        },
        OpenAIOptions(raw_artifacts=True),
    )


def _openai_chat_async(client: Client, secret: str) -> None:
    async def _respond(_request: object) -> dict[str, object]:
        return {
            "id": "resp-async",
            "model": "gpt-5",
            "choices": [{"message": {"role": "assistant", "content": secret}}],
        }

    asyncio.run(
        chat.completions.create_async(
            client,
            {
                "model": "gpt-5",
                "messages": [
                    {"role": "system", "content": secret},
                    {"role": "user", "content": "hello"},
                ],
            },
            _respond,
            OpenAIOptions(raw_artifacts=True),
        )
    )


def _openai_chat_stream(client: Client, secret: str) -> None:
    chat.completions.stream(
        client,
        {
            "model": "gpt-5",
            "messages": [
                {"role": "system", "content": secret},
                {"role": "user", "content": "hello"},
            ],
        },
        lambda _request: ChatCompletionsStreamSummary(
            output_text=secret,
            events=[{"choices": [{"delta": {"content": secret}}]}],
        ),
        OpenAIOptions(raw_artifacts=True),
    )


def _openai_responses(client: Client, secret: str) -> None:
    responses.create(
        client,
        {
            "model": "gpt-5",
            "instructions": secret,
            "input": "hello",
        },
        lambda _request: {
            "id": "resp-1",
            "model": "gpt-5",
            "output": [{"type": "message", "role": "assistant", "content": [{"type": "output_text", "text": secret}]}],
        },
        OpenAIOptions(raw_artifacts=True),
    )


def _openai_responses_stream(client: Client, secret: str) -> None:
    responses.stream(
        client,
        {
            "model": "gpt-5",
            "instructions": secret,
            "input": "hello",
        },
        lambda _request: ResponsesStreamSummary(
            output_text=secret,
            events=[{"type": "response.output_text.delta", "delta": secret}],
        ),
        OpenAIOptions(raw_artifacts=True),
    )


def _anthropic_messages(client: Client, secret: str) -> None:
    messages.create(
        client,
        {
            "model": "claude",
            "system": secret,
            "messages": [{"role": "user", "content": "hello"}],
        },
        lambda _request: {"model": "claude", "content": [{"type": "text", "text": secret}]},
        AnthropicOptions(raw_artifacts=True),
    )


def _anthropic_stream(client: Client, secret: str) -> None:
    messages.stream(
        client,
        {
            "model": "claude",
            "system": secret,
            "messages": [{"role": "user", "content": "hello"}],
        },
        lambda _request: AnthropicStreamSummary(
            output_text=secret,
            events=[{"type": "content_block_delta", "delta": {"type": "text_delta", "text": secret}}],
        ),
        AnthropicOptions(raw_artifacts=True),
    )


def _gemini_generate(client: Client, secret: str) -> None:
    models.generate_content(
        client,
        "gemini",
        [{"role": "user", "parts": [{"text": "hello"}]}],
        {"system_instruction": {"parts": [{"text": secret}]}},
        lambda _model, _contents, _config: {
            "candidates": [{"content": {"role": "model", "parts": [{"text": secret}]}}]
        },
        GeminiOptions(raw_artifacts=True),
    )


def _gemini_stream(client: Client, secret: str) -> None:
    models.generate_content_stream(
        client,
        "gemini",
        [{"role": "user", "parts": [{"text": "hello"}]}],
        {"system_instruction": {"parts": [{"text": secret}]}},
        lambda _model, _contents, _config: GeminiStreamSummary(
            output_text=secret,
            responses=[{"candidates": [{"content": {"role": "model", "parts": [{"text": secret}]}}]}],
        ),
        GeminiOptions(raw_artifacts=True),
    )


def _opaque_artifacts(client: Client, secret: str) -> None:
    recorder = client.start_generation(GenerationStart(model=ModelRef(provider="openai", name="gpt-5")))
    recorder.set_result(
        Generation(
            model=ModelRef(provider="openai", name="gpt-5"),
            system_prompt=secret,
            output=[Message(role=MessageRole.ASSISTANT, parts=[Part(kind=PartKind.TEXT, text=secret)])],
            artifacts=[
                Artifact(
                    kind=ArtifactKind.RESPONSE,
                    name="opaque.response",
                    content_type="application/octet-stream",
                    payload=b"\xff" + secret.encode("utf-8") + b"\xff",
                ),
                Artifact(
                    kind=ArtifactKind.REQUEST,
                    name="utf16.request",
                    content_type="text/plain;charset=utf-16le",
                    payload=secret.encode("utf-16le"),
                ),
            ],
        )
    )
    recorder.end()
    assert recorder.err() is None


def _user_prompt(client: Client, secret: str) -> None:
    chat.completions.create(
        client,
        {
            "model": "gpt-5",
            "messages": [
                {"role": "system", "content": "be brief"},
                {"role": "user", "content": secret},
            ],
        },
        lambda _request: {
            "id": "resp-user",
            "model": "gpt-5",
            "choices": [{"message": {"role": "assistant", "content": "ok"}}],
        },
        OpenAIOptions(raw_artifacts=True),
    )


_PROVIDER_CALLS: list[tuple[str, _Invoke]] = [
    ("openai-chat", _openai_chat),
    ("openai-chat-async", _openai_chat_async),
    ("openai-chat-stream", _openai_chat_stream),
    ("openai-responses", _openai_responses),
    ("openai-responses-stream", _openai_responses_stream),
    ("anthropic-messages", _anthropic_messages),
    ("anthropic-stream", _anthropic_stream),
    ("gemini-generate", _gemini_generate),
    ("gemini-stream", _gemini_stream),
    ("opaque-artifact", _opaque_artifacts),
]


@pytest.mark.parametrize(("name", "invoke"), _PROVIDER_CALLS, ids=[name for name, _ in _PROVIDER_CALLS])
def test_http_export_does_not_reveal_redacted_secret(export_server, name: str, invoke: _Invoke) -> None:
    del name
    server, bodies = export_server
    secret = _placeholder()
    client = _http_client(server)
    try:
        invoke(client, secret)
        client.flush()
    finally:
        client.shutdown()
    _assert_http_hides_secret(bodies, secret)


@pytest.mark.parametrize(("name", "invoke"), _PROVIDER_CALLS, ids=[name for name, _ in _PROVIDER_CALLS])
def test_otel_raw_artifacts_do_not_reveal_redacted_secret(name: str, invoke: _Invoke) -> None:
    pytest.importorskip("opentelemetry.util.genai", reason="requires agento11y[otel]")
    del name
    secret = _placeholder()
    client, exporter, provider = _otel_client()
    try:
        invoke(client, secret)
        client.flush()
    finally:
        client.shutdown()
        provider.shutdown()
    _assert_span_hides_secret(exporter, secret)


def test_http_export_hides_a_user_prompt_secret_when_input_redaction_is_enabled(export_server) -> None:
    server, bodies = export_server
    secret = _placeholder()
    client = _http_client(server, redact_input_messages=True)
    try:
        _user_prompt(client, secret)
        client.flush()
    finally:
        client.shutdown()
    _assert_http_hides_secret(bodies, secret)


def test_otel_hides_a_user_prompt_secret_when_input_redaction_is_enabled() -> None:
    pytest.importorskip("opentelemetry.util.genai", reason="requires agento11y[otel]")
    secret = _placeholder()
    client, exporter, provider = _otel_client(redact_input_messages=True)
    try:
        _user_prompt(client, secret)
        client.flush()
    finally:
        client.shutdown()
        provider.shutdown()
    _assert_span_hides_secret(exporter, secret)
