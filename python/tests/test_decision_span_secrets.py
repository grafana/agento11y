"""Decision spans must not export unsanitized secrets when a generation sanitizer is set.

Content capture stays at the client default (``default``, which resolves to
``no_tool_content``). The placeholder stands in for a secret an application
would put in decision input, a question prompt, a refusal, or model reasoning.
"""

from __future__ import annotations

from dataclasses import fields, is_dataclass
from enum import Enum
from typing import Any

import pytest
from agento11y import (
    Client,
    ClientConfig,
    ContentCaptureMode,
    DecisionEnd,
    DecisionQuestion,
    DecisionResult,
    DecisionStart,
    Generation,
    GenerationExportConfig,
)
from agento11y.experimental import ENV_ENABLE_EXPERIMENTAL_FEATURES
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import InMemoryMetricReader
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter

# Obvious stand-in. Not a credential.
_SECRET = "PLACEHOLDER_SECRET"


def _scrub(value: Any) -> Any:
    """Removes the placeholder from every string the sanitizer is shown."""

    if isinstance(value, Enum):
        return value
    if isinstance(value, str):
        return value.replace(_SECRET, "[redacted]")
    if isinstance(value, bytes):
        return value.replace(_SECRET.encode(), b"[redacted]")
    if isinstance(value, dict):
        return {key: _scrub(child) for key, child in value.items()}
    if isinstance(value, (list, tuple)):
        scrubbed = [_scrub(child) for child in value]
        return type(value)(scrubbed)
    if is_dataclass(value) and not isinstance(value, type):
        for field in fields(value):
            setattr(value, field.name, _scrub(getattr(value, field.name)))
        return value
    return value


def _redacting_sanitizer(generation: Generation) -> Generation:
    return _scrub(generation)


def _failing_sanitizer(_generation: Generation) -> Generation:
    raise RuntimeError("sanitizer failed")


def _client(sanitizer):
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    meter_provider = MeterProvider(metric_readers=[InMemoryMetricReader()])
    client = Client(
        ClientConfig(
            tracer_provider=provider,
            meter_provider=meter_provider,
            generation_export=GenerationExportConfig(protocol="none"),
            # Leave capture at DEFAULT so the client resolves no_tool_content.
            content_capture=ContentCaptureMode.DEFAULT,
            generation_sanitizer=sanitizer,
        )
    )
    return client, exporter, provider


def _record_decision(client: Client) -> None:
    start = DecisionStart(
        name="followup",
        provider="example",
        model="decider-1",
        input=f"decide using {_SECRET}",
        questions=[
            DecisionQuestion.predicate(
                "act",
                prompt=f"should the agent use {_SECRET}",
            )
        ],
    )
    recorder = client.start_decision(start)
    recorder.set_result(
        DecisionEnd(
            results=[
                DecisionResult(
                    key="act",
                    refused=True,
                    refusal=f"refused because of {_SECRET}",
                    reasoning=f"the model mentioned {_SECRET}",
                )
            ]
        )
    )
    recorder.end()


def _exported_text(span) -> str:
    chunks = [span.name or "", span.status.description or ""]

    def add(value: Any) -> None:
        if isinstance(value, str):
            chunks.append(value)
        elif isinstance(value, bytes):
            chunks.append(value.decode("utf-8", errors="replace"))
        elif isinstance(value, dict):
            for child in value.values():
                add(child)
        elif isinstance(value, (list, tuple)):
            for child in value:
                add(child)

    add(dict(span.attributes))
    for event in span.events:
        chunks.append(event.name)
        add(dict(event.attributes))
    return "\n".join(chunks)


def _finished_decision_span(exporter: InMemorySpanExporter, provider: TracerProvider):
    provider.force_flush()
    spans = [
        span
        for span in exporter.get_finished_spans()
        if (span.attributes or {}).get("gen_ai.operation.name") == "decision"
    ]
    assert len(spans) == 1
    span = spans[0]
    assert span.attributes.get("agento11y.record") == "true"
    return span


@pytest.mark.parametrize("sanitizer", [_redacting_sanitizer, _failing_sanitizer])
def test_generation_sanitizer_keeps_decision_secrets_off_the_exported_span(sanitizer, monkeypatch) -> None:
    monkeypatch.setenv(ENV_ENABLE_EXPERIMENTAL_FEATURES, "true")
    client, exporter, provider = _client(sanitizer)
    try:
        _record_decision(client)
        span = _finished_decision_span(exporter, provider)
        exported = _exported_text(span)
        assert _SECRET not in exported
    finally:
        client.shutdown()
        provider.shutdown()
