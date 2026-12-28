"""Embedding spans must not export text the generation sanitizer is configured to remove.

The generation secret sanitizer already runs on prompts and on tool-span text.
These tests record embeddings through ``Client.start_embedding`` and read the
span the OpenTelemetry exporter receives. They fail while that recorder still
copies provider errors and captured input texts onto the span without running
the sanitizer.
"""

from __future__ import annotations

from datetime import timedelta

import pytest
from agento11y import (
    Client,
    ClientConfig,
    ContentCaptureMode,
    EmbeddingCaptureConfig,
    EmbeddingResult,
    EmbeddingStart,
    GenerationExportConfig,
    ModelRef,
    create_secret_redaction_sanitizer,
)
from conftest import CapturingGenerationExporter
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.trace import StatusCode

# Obvious placeholder. Its shape matches a tier-1 secret pattern so the built-in
# sanitizer treats it as a secret. It is not a credential.
_PLACEHOLDER_SECRET = "sk-proj-" + ("placeholder" * 4)
_FAILURE_MARKER = "embedding-capture-marker"

_LEAKING_MODES = (
    ContentCaptureMode.DEFAULT,
    ContentCaptureMode.NO_TOOL_CONTENT,
    ContentCaptureMode.FULL,
)


def _provider_error(text: str) -> RuntimeError:
    """A raised provider error whose cause repeats the same text, as a wrapped client error does."""

    try:
        try:
            raise ValueError(text)
        except ValueError as cause:
            raise RuntimeError(text) from cause
    except RuntimeError as error:
        return error


def _new_client(
    *,
    tracer,
    content_capture: ContentCaptureMode,
    generation_sanitizer,
    capture_input: bool,
) -> Client:
    return Client(
        ClientConfig(
            tracer=tracer,
            generation_export=GenerationExportConfig(
                batch_size=10,
                flush_interval=timedelta(seconds=60),
                queue_size=10,
                max_retries=1,
                initial_backoff=timedelta(milliseconds=1),
                max_backoff=timedelta(milliseconds=1),
            ),
            generation_exporter=CapturingGenerationExporter(),
            content_capture=content_capture,
            generation_sanitizer=generation_sanitizer,
            embedding_capture=EmbeddingCaptureConfig(capture_input=capture_input),
        )
    )


def _record_embedding(client: Client, *, error: BaseException | None, input_texts: list[str]) -> None:
    recorder = client.start_embedding(
        EmbeddingStart(model=ModelRef(provider="openai", name="text-embedding-3-small"))
    )
    if input_texts:
        recorder.set_result(EmbeddingResult(input_count=len(input_texts), input_texts=list(input_texts)))
    if error is not None:
        recorder.set_call_error(error)
    recorder.end()


def _finished_span(exporter: InMemorySpanExporter):
    spans = exporter.get_finished_spans()
    assert len(spans) == 1
    return spans[0]


def _assert_placeholder_absent(span) -> None:
    exported = span.to_json()
    assert _PLACEHOLDER_SECRET not in exported
    assert span.attributes.get("gen_ai.operation.name") == "embeddings"


@pytest.mark.parametrize("mode", _LEAKING_MODES)
def test_secret_redaction_sanitizer_keeps_provider_error_text_off_the_embedding_span(mode: ContentCaptureMode) -> None:
    """Default and full capture still export span errors. The configured sanitizer must remove the secret."""

    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(
        tracer=provider.get_tracer("agento11y-test"),
        content_capture=mode,
        generation_sanitizer=create_secret_redaction_sanitizer(),
        capture_input=False,
    )
    try:
        _record_embedding(
            client,
            error=_provider_error(f"provider rejected the embedding request: {_PLACEHOLDER_SECRET}"),
            input_texts=[],
        )

        span = _finished_span(span_exporter)
        _assert_placeholder_absent(span)
        assert span.status.status_code == StatusCode.ERROR
        assert span.attributes.get("error.type") == "provider_call_error"
        assert span.attributes.get("error.category")
        assert _PLACEHOLDER_SECRET not in str(span.attributes.get("error.category"))
    finally:
        client.shutdown()
        provider.shutdown()


@pytest.mark.parametrize("mode", _LEAKING_MODES)
def test_secret_redaction_sanitizer_keeps_captured_input_text_off_the_embedding_span(mode: ContentCaptureMode) -> None:
    """Input capture is opt-in. Once it is on, the sanitizer must remove secrets from the exported texts."""

    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(
        tracer=provider.get_tracer("agento11y-test"),
        content_capture=mode,
        generation_sanitizer=create_secret_redaction_sanitizer(),
        capture_input=True,
    )
    try:
        _record_embedding(
            client,
            error=None,
            input_texts=[
                f"document to embed {_PLACEHOLDER_SECRET}",
                "ordinary document",
            ],
        )

        span = _finished_span(span_exporter)
        _assert_placeholder_absent(span)
        assert span.status.status_code == StatusCode.OK
        assert span.attributes.get("gen_ai.embeddings.input_count") == 2
    finally:
        client.shutdown()
        provider.shutdown()


def test_secret_redaction_sanitizer_keeps_both_input_and_provider_error_off_one_embedding_span() -> None:
    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(
        tracer=provider.get_tracer("agento11y-test"),
        content_capture=ContentCaptureMode.DEFAULT,
        generation_sanitizer=create_secret_redaction_sanitizer(),
        capture_input=True,
    )
    try:
        _record_embedding(
            client,
            error=_provider_error(f"provider echoed {_PLACEHOLDER_SECRET}"),
            input_texts=[f"document to embed {_PLACEHOLDER_SECRET}"],
        )

        span = _finished_span(span_exporter)
        _assert_placeholder_absent(span)
        assert span.status.status_code == StatusCode.ERROR
        assert span.attributes.get("error.type") == "provider_call_error"
        assert span.attributes.get("gen_ai.embeddings.input_count") == 1
    finally:
        client.shutdown()
        provider.shutdown()


@pytest.mark.parametrize("capture_input", [False, True])
def test_failing_generation_sanitizer_omits_embedding_text(capture_input: bool) -> None:
    """When the sanitizer fails, the span keeps the error category and drops the raw text."""

    def _fail(_generation):
        raise RuntimeError("sanitizer unavailable")

    span_exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(span_exporter))
    client = _new_client(
        tracer=provider.get_tracer("agento11y-test"),
        content_capture=ContentCaptureMode.DEFAULT,
        generation_sanitizer=_fail,
        capture_input=capture_input,
    )
    try:
        texts = [f"document {_FAILURE_MARKER}"] if capture_input else []
        _record_embedding(
            client,
            error=_provider_error(f"provider rejected {_FAILURE_MARKER}"),
            input_texts=texts,
        )

        span = _finished_span(span_exporter)
        exported = span.to_json()
        assert _FAILURE_MARKER not in exported
        assert span.status.status_code == StatusCode.ERROR
        assert span.attributes.get("error.type") == "provider_call_error"
        assert span.attributes.get("error.category")
        assert _FAILURE_MARKER not in str(span.attributes.get("error.category"))
        if capture_input:
            assert span.attributes.get("gen_ai.embeddings.input_count") == 1
    finally:
        client.shutdown()
        provider.shutdown()
