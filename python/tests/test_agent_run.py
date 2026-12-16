"""Tests for agent run spans against conformance/agent-runs/cases.json."""

from __future__ import annotations

import json
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest
from agento11y import (
    AgentRunStart,
    Client,
    ClientConfig,
    GenerationExportConfig,
    GenerationStart,
    ModelRef,
    ToolExecutionStart,
    with_agent_name,
    with_conversation_id,
)
from conftest import CapturingGenerationExporter
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.trace import SpanKind, StatusCode

_CASES = json.loads(
    (Path(__file__).resolve().parents[2] / "conformance" / "agent-runs" / "cases.json").read_text(encoding="utf-8")
)


class _Harness:
    def __init__(self, **config) -> None:
        self.span_exporter = InMemorySpanExporter()
        provider = TracerProvider()
        provider.add_span_processor(SimpleSpanProcessor(self.span_exporter))
        self.client = Client(
            ClientConfig(
                tracer=provider.get_tracer("agento11y-test"),
                generation_export=GenerationExportConfig(
                    batch_size=10,
                    flush_interval=timedelta(seconds=60),
                    queue_size=10,
                    max_retries=1,
                    initial_backoff=timedelta(milliseconds=1),
                    max_backoff=timedelta(milliseconds=1),
                ),
                generation_exporter=CapturingGenerationExporter(),
                **config,
            )
        )

    def close(self) -> None:
        self.client.shutdown()

    def spans(self):
        return self.span_exporter.get_finished_spans()


@pytest.fixture
def harness():
    created: list[_Harness] = []

    def make(**config) -> _Harness:
        h = _Harness(**config)
        created.append(h)
        return h

    yield make
    for h in created:
        h.close()


@pytest.mark.parametrize("case", _CASES["cases"], ids=lambda case: case["id"])
def test_agent_run_conformance(case, harness) -> None:
    h = harness()
    rec = h.client.start_agent_run(AgentRunStart(**case["start"]))
    if "error" in case:
        rec.set_call_error(RuntimeError(case["error"]))
    if "paused_seconds" in case:
        rec.set_paused_duration(case["paused_seconds"])
    rec.end()

    spans = h.spans()
    assert len(spans) == 1
    span = spans[0]
    assert span.name == case["span_name"]
    assert span.kind == SpanKind.INTERNAL
    expected_status = StatusCode.ERROR if case["status"] == "ERROR" else StatusCode.OK
    assert span.status.status_code == expected_status
    if expected_status == StatusCode.ERROR:
        assert span.status.description == case["status_description"]

    attributes = {key: str(value) for key, value in span.attributes.items()}
    assert attributes.pop("agento11y.sdk.name") == "sdk-python"
    assert attributes == case["attributes"]
    for key in _CASES["forbidden_attributes"]:
        assert key not in attributes
    if "error" in case:
        assert not span.events
        assert all(case["error"] not in value for value in attributes.values())


def test_agent_run_is_the_parent_of_its_generations_and_tools(harness) -> None:
    h = harness()
    with h.client.start_agent_run(
        AgentRunStart(agent_name="GDPAgent", agent_version="1.2.0", conversation_id="conv-1")
    ):
        with h.client.start_generation(GenerationStart(model=ModelRef(provider="openai", name="gpt-5"))):
            pass
        with h.client.start_tool_execution(ToolExecutionStart(tool_name="search")):
            pass

    by_operation = {span.attributes["gen_ai.operation.name"]: span for span in h.spans()}
    run = by_operation["invoke_agent"]
    for operation in ("generateText", "execute_tool"):
        child = by_operation[operation]
        assert child.parent is not None
        assert child.parent.span_id == run.context.span_id
        assert child.attributes["gen_ai.agent.name"] == "GDPAgent"
        assert child.attributes["gen_ai.agent.version"] == "1.2.0"
        assert child.attributes["gen_ai.conversation.id"] == "conv-1"


def test_agent_run_reads_identity_from_context_then_client(harness) -> None:
    h = harness(agent_name="client-agent", agent_version="client-version")
    with with_agent_name("context-agent"), with_conversation_id("conv-ctx"):
        h.client.start_agent_run().end()
    h.client.start_agent_run().end()

    first, second = (span.attributes for span in h.spans())
    assert first["gen_ai.agent.name"] == "context-agent"
    assert first["gen_ai.agent.version"] == "client-version"
    assert first["gen_ai.conversation.id"] == "conv-ctx"
    assert second["gen_ai.agent.name"] == "client-agent"
    assert "gen_ai.conversation.id" not in second


def test_agent_run_context_manager_records_an_exception_and_restores_context(harness) -> None:
    h = harness(tags={"team": "obs"})
    with pytest.raises(ValueError):
        with h.client.start_agent_run(AgentRunStart(agent_name="planner", conversation_id="conv-3")):
            raise ValueError("private model output")

    (span,) = h.spans()
    assert span.status.status_code == StatusCode.ERROR
    assert span.attributes["error.type"] == "agent_run_error"
    assert span.attributes["agento11y.tag.team"] == "obs"
    assert not span.events

    with h.client.start_generation(GenerationStart(model=ModelRef(provider="openai", name="gpt-5"))):
        pass
    generation = h.spans()[-1]
    assert generation.parent is None
    assert "gen_ai.agent.name" not in generation.attributes
    assert "gen_ai.conversation.id" not in generation.attributes


def test_agent_run_uses_the_generation_provider_in_otel_mode() -> None:
    # In otel export mode the generation spans are the export to Agent Observability, so the run
    # must take the same provider to reach the same tenant.
    pytest.importorskip("opentelemetry.util.genai", reason="requires agento11y[otel]")
    generations = InMemorySpanExporter()
    generation_provider = TracerProvider()
    generation_provider.add_span_processor(SimpleSpanProcessor(generations))
    companion = InMemorySpanExporter()
    companion_provider = TracerProvider()
    companion_provider.add_span_processor(SimpleSpanProcessor(companion))
    client = Client(
        ClientConfig(
            generation_export=GenerationExportConfig(protocol="otel"),
            tracer_provider=generation_provider,
            tracer=companion_provider.get_tracer("companion"),
        )
    )
    try:
        with client.start_agent_run(AgentRunStart(agent_name="GDPAgent")):
            with client.start_generation(GenerationStart(model=ModelRef(provider="openai", name="gpt-5"))):
                pass
    finally:
        client.shutdown()

    assert not companion.get_finished_spans()
    by_operation = {span.attributes.get("gen_ai.operation.name"): span for span in generations.get_finished_spans()}
    run = by_operation.pop("invoke_agent")
    (generation,) = by_operation.values()
    assert generation.parent is not None
    assert generation.parent.span_id == run.context.span_id


def test_agent_run_end_is_idempotent(harness) -> None:
    h = harness()
    rec = h.client.start_agent_run(AgentRunStart(agent_name="planner"))
    rec.end()
    rec.end()
    assert len(h.spans()) == 1


@pytest.mark.parametrize(
    ("paused", "expected"),
    [
        (None, None),
        (0, None),
        (-1.0, None),
        (timedelta(minutes=1, seconds=30), 90.0),
    ],
)
def test_agent_run_paused_duration(paused, expected, harness) -> None:
    h = harness()
    started_at = datetime(2026, 1, 2, 3, 4, 5, tzinfo=timezone.utc)
    rec = h.client.start_agent_run(AgentRunStart(agent_name="planner", started_at=started_at))
    if paused is not None:
        rec.set_paused_duration(paused)
    rec.end()

    span = h.spans()[0]
    assert span.start_time == int(started_at.timestamp() * 1_000_000_000)
    assert span.attributes.get("agento11y.agent_run.paused_duration") == expected
