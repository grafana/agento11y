"""Decision span conformance: conformance/decisions/cases.json and schemas/decision-*.v1.json.

The Go SDK runs the same cases and compares the same strings byte for byte, so
passing both suites means both SDKs emit identical attribute strings.
"""

from __future__ import annotations

import asyncio
import contextlib
import json
import re
import threading
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

import pytest
from agento11y import (
    Client,
    ClientConfig,
    ContentCaptureMode,
    DecisionEnd,
    DecisionOutcome,
    DecisionQuestion,
    DecisionResult,
    DecisionStart,
    DecisionValidationError,
    ExperimentalFeatureDisabledError,
    GenerationExportConfig,
    GenerationStart,
    ModelRef,
    TokenUsage,
    with_content_capture_mode,
)
from agento11y.decision import _new_uuid7
from agento11y.experimental import ENV_ENABLE_EXPERIMENTAL_FEATURES
from jsonschema import Draft202012Validator
from opentelemetry.sdk.metrics import MeterProvider
from opentelemetry.sdk.metrics.export import InMemoryMetricReader
from opentelemetry.sdk.trace import TracerProvider
from opentelemetry.sdk.trace.export import SimpleSpanProcessor
from opentelemetry.sdk.trace.export.in_memory_span_exporter import InMemorySpanExporter
from opentelemetry.trace import SpanContext, SpanKind, StatusCode, TraceFlags

_ROOT = Path(__file__).resolve().parents[2]
_SCHEMAS = {
    name: Draft202012Validator(json.loads((_ROOT / f"schemas/{name}.v1.json").read_text()))
    for name in ("decision-questions", "decision-results", "decision-outcome-attributes")
}
_UUID7 = re.compile(r"^[0-9a-f]{8}-[0-9a-f]{4}-7[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")


def _expand(value: Any) -> Any:
    """Replaces {"$repeat": s, "count": n, "prefix": p} with the string it stands for."""

    if isinstance(value, dict):
        if "$repeat" in value:
            return value.get("prefix", "") + value["$repeat"] * value["count"]
        return {k: _expand(v) for k, v in value.items()}
    if isinstance(value, list):
        return [_expand(v) for v in value]
    return value


_CASES = _expand(json.loads((_ROOT / "conformance/decisions/cases.json").read_text(encoding="utf-8")))["cases"]


def _client(mode: str = "no_tool_content", **config: Any):
    exporter = InMemorySpanExporter()
    provider = TracerProvider()
    provider.add_span_processor(SimpleSpanProcessor(exporter))
    reader = InMemoryMetricReader()
    meter_provider = MeterProvider(metric_readers=[reader])
    client = Client(
        ClientConfig(
            tracer_provider=provider,
            meter_provider=meter_provider,
            generation_export=GenerationExportConfig(protocol="none"),
            content_capture=ContentCaptureMode(mode),
            **config,
        )
    )
    return client, exporter, reader


def _time(value: str | None) -> datetime | None:
    return datetime.fromisoformat(value.replace("Z", "+00:00")) if value else None


def _call_error(name: str) -> BaseException:
    if name == "timeout":
        return TimeoutError()
    if name == "canceled":
        return asyncio.CancelledError()
    return RuntimeError(name)


def _input_schema_valid(case: dict[str, Any]) -> bool:
    """Validates the case input: questions and results, or the outcome attributes."""

    if "outcome" in case:
        o = case["outcome"]
        attrs: dict[str, Any] = {
            "agento11y.record": "true",
            "agento11y.decision.outcome_of": o["decision_id"],
            "agento11y.decision.name": o["name"],
            "agento11y.decision.outcome": o["outcome"],
        }
        for field, key in (
            ("reason_code", "agento11y.decision.reason_code"),
            ("correlation_id", "agento11y.decision.correlation_id"),
            ("value", "agento11y.decision.outcome.value"),
        ):
            if field in o:
                attrs[key] = o[field]
        return _SCHEMAS["decision-outcome-attributes"].is_valid(attrs)
    questions = case["start"]["questions"]
    types = {(q["key"], q.get("subject", "")): q["type"] for q in questions}
    results = [
        {**r, "type": types.get((r["key"], r.get("subject", "")), "predicate")}
        for r in case.get("end", {}).get("results", [])
    ]
    return _SCHEMAS["decision-questions"].is_valid(questions) and _SCHEMAS["decision-results"].is_valid(results)


def _run(client: Client, case: dict[str, Any]) -> Exception | None:
    if "outcome" in case:
        o = dict(case["outcome"])
        span = o.pop("decision_span", None)
        at = _time(o.pop("at", None))
        context = None
        if span is not None:
            context = SpanContext(
                int(span["trace_id"], 16), int(span["span_id"], 16), is_remote=True, trace_flags=TraceFlags(1)
            )
        return client.record_decision_outcome(DecisionOutcome(**o, decision_span=context, at=at))
    start = dict(case["start"])
    start["questions"] = [DecisionQuestion(**q) for q in start["questions"]]
    start["started_at"] = _time(start["started_at"])
    rec = client.start_decision(DecisionStart(**start))
    if "call_error" in case:
        rec.set_call_error(_call_error(case["call_error"]))
    if "end" in case:
        end = dict(case["end"])
        end["results"] = [DecisionResult(**r) for r in end.get("results", [])]
        end["completed_at"] = _time(end["completed_at"])
        if "usage" in end:
            end["usage"] = TokenUsage(**end["usage"])
        rec.set_result(DecisionEnd(**end))
    rec.end()
    rec.end()
    return rec.error


def _points(reader: InMemoryMetricReader) -> dict[str, list[Any]]:
    out: dict[str, list[Any]] = {}
    data = reader.get_metrics_data()
    for resource in data.resource_metrics if data else []:
        for scope in resource.scope_metrics:
            for metric in scope.metrics:
                out.setdefault(metric.name, []).extend(metric.data.data_points)
    return out


def _point_keys(points: list[Any], field: str) -> list[str]:
    return sorted(json.dumps([dict(sorted(p.attributes.items())), getattr(p, field)]) for p in points)


def _want_keys(points: list[dict[str, Any]], field: str) -> list[str]:
    return sorted(json.dumps([dict(sorted(p["attributes"].items())), p[field]]) for p in points)


@pytest.mark.parametrize("case", _CASES, ids=lambda case: case["id"])
def test_conformance_decisions(case: dict[str, Any], monkeypatch) -> None:
    expect = case["expect"]
    assert _input_schema_valid(case) == expect["input_schema_valid"]

    if not case.get("gate", True):
        monkeypatch.delenv(ENV_ENABLE_EXPERIMENTAL_FEATURES, raising=False)
    client, exporter, reader = _client(case.get("capture_mode", "no_tool_content"))
    try:
        if expect["error"] == "experimental_disabled":
            with pytest.raises(ExperimentalFeatureDisabledError):
                _run(client, case)
        else:
            error = _run(client, case)
            if expect["error"] is None:
                assert error is None
            else:
                assert isinstance(error, DecisionValidationError)

        spans = exporter.get_finished_spans()
        want = expect["span"]
        if want is None:
            assert spans == ()
        else:
            assert len(spans) == 1
            span = spans[0]
            kind = {"client": SpanKind.CLIENT, "internal": SpanKind.INTERNAL}[want["kind"]]
            status = {"unset": StatusCode.UNSET, "error": StatusCode.ERROR}[want["status"]]
            assert (span.name, span.kind, span.status.status_code) == (want["name"], kind, status)
            attrs = dict(span.attributes)
            assert attrs.pop("agento11y.sdk.name") == "sdk-python"
            if want["attributes"].get("agento11y.decision.id") == "{uuidv7}":
                assert _UUID7.match(attrs["agento11y.decision.id"])
                attrs["agento11y.decision.id"] = "{uuidv7}"
            assert attrs == want["attributes"]
            links = [
                {
                    "trace_id": f"{link.context.trace_id:032x}",
                    "span_id": f"{link.context.span_id:016x}",
                    "attributes": dict(link.attributes),
                }
                for link in span.links
            ]
            assert links == want["links"]
            for key, schema in (
                ("agento11y.decision.questions", "decision-questions"),
                ("agento11y.decision.results", "decision-results"),
            ):
                if key in attrs:
                    _SCHEMAS[schema].validate(json.loads(attrs[key]))
            if "agento11y.decision.outcome_of" in attrs:
                _SCHEMAS["decision-outcome-attributes"].validate(attrs)

        points = _points(reader)
        metrics = expect["metrics"]
        if "duration" in metrics:
            (duration,) = points["gen_ai.client.operation.duration"]
            assert {k: duration.attributes.get(k) for k in metrics["duration"]} == metrics["duration"]
        for name, key, field in (
            ("agento11y.decision.answers", "answers", "value"),
            ("agento11y.decision.answer.probability", "answer_probability", "count"),
            ("agento11y.decision.outcomes", "outcomes", "value"),
        ):
            if key in metrics:
                assert _point_keys(points.get(name, []), field) == _want_keys(metrics[key], field), key
    finally:
        client.shutdown()


def test_decision_recorder_lifecycle() -> None:
    """Covers what the fixture cannot express: parenting, links, threads, and constructors."""

    client, exporter, _ = _client()
    try:
        start = DecisionStart(
            name="agent.followup_gate",
            provider="example-decider",
            questions=[DecisionQuestion.score("quality", 5), DecisionQuestion.predicate("act", role="shadow")],
        )
        with client.start_decision(start) as rec:
            client.start_generation(GenerationStart(model=ModelRef(provider="example", name="chat-small-1"))).end()
            threads = [
                threading.Thread(
                    target=rec.set_result,
                    args=(DecisionEnd(results=[DecisionResult.score("quality", 4, value=3.5)], answered_by="cache"),),
                )
                for _ in range(8)
            ]
            for thread in threads:
                thread.start()
            for thread in threads:
                thread.join()
        rec.end()
        assert rec.error is None
        assert _UUID7.match(rec.id)

        link = rec.link()
        assert link.context == rec.span_context
        assert dict(link.attributes) == {"agento11y.link.type": "decided_by", "agento11y.decision.id": rec.id}

        decision = next(s for s in exporter.get_finished_spans() if s.name.startswith("decision"))
        generation = next(s for s in exporter.get_finished_spans() if not s.name.startswith("decision"))
        assert generation.parent.span_id == decision.context.span_id
        assert json.loads(decision.attributes["agento11y.decision.questions"])[0]["levels"] == ["1", "2", "3", "4", "5"]

        with pytest.raises(RuntimeError), client.start_decision(start):
            raise RuntimeError("boom")
        failed = exporter.get_finished_spans()[-1]
        assert failed.attributes["error.type"] == "sdk_error"
    finally:
        client.shutdown()


_MD = ContentCaptureMode.METADATA_ONLY
_FULL = ContentCaptureMode.FULL


def test_decision_client_tags() -> None:
    """Client tags reach the decision span, the outcome span, and every decision metric."""

    client, exporter, reader = _client(tags={"team": "core"})
    try:
        start = DecisionStart(
            name="agent.followup_gate", provider="example-decider", questions=[DecisionQuestion.predicate("act")]
        )
        with client.start_decision(start) as rec:
            rec.set_result(
                DecisionEnd(results=[DecisionResult.predicate("act", True, probability=0.8)], outcome="acted")
            )
        assert (
            client.record_decision_outcome(
                DecisionOutcome(decision_id=rec.id, name="agent.followup_gate", outcome="acted")
            )
            is None
        )
        spans = exporter.get_finished_spans()
        assert len(spans) == 2
        for span in spans:
            assert span.attributes.get("agento11y.tag.team") == "core", span.name
        points = _points(reader)
        for name in (
            "gen_ai.client.operation.duration",
            "agento11y.decision.answers",
            "agento11y.decision.answer.probability",
            "agento11y.decision.outcomes",
        ):
            assert points.get(name), name
            for point in points[name]:
                assert point.attributes.get("agento11y.tag.team") == "core", name
    finally:
        client.shutdown()


@pytest.mark.parametrize(
    ("client_mode", "resolver", "context_mode", "call_mode", "want_content"),
    [
        pytest.param("no_tool_content", None, None, ContentCaptureMode.DEFAULT, True, id="client_default"),
        pytest.param("metadata_only", None, None, ContentCaptureMode.DEFAULT, False, id="client_metadata_only"),
        pytest.param("no_tool_content", _MD, None, ContentCaptureMode.DEFAULT, False, id="resolver_metadata_only"),
        pytest.param("no_tool_content", None, _MD, ContentCaptureMode.DEFAULT, False, id="context_metadata_only"),
        pytest.param("metadata_only", None, _FULL, ContentCaptureMode.DEFAULT, True, id="context_over_client"),
        pytest.param("no_tool_content", None, None, _MD, False, id="call_metadata_only"),
        pytest.param("no_tool_content", None, _MD, _FULL, True, id="call_over_context"),
    ],
)
def test_decision_content_capture_precedence(client_mode, resolver, context_mode, call_mode, want_content) -> None:
    """Every content field follows the mode resolved per call, then from context, then from the client."""

    secret = "secret-content"
    config = {} if resolver is None else {"content_capture_resolver": lambda _metadata: resolver}
    client, exporter, _ = _client(client_mode, **config)
    try:
        scope = contextlib.nullcontext() if context_mode is None else with_content_capture_mode(context_mode)
        with scope:
            rec = client.start_decision(
                DecisionStart(
                    name="agent.followup_gate",
                    provider="example-decider",
                    questions=[DecisionQuestion.choice("verdict", ["now", "later"], prompt=secret)],
                    input=secret,
                    content_capture=call_mode,
                )
            )
        rec.set_call_error(RuntimeError(secret))
        rec.set_result(
            DecisionEnd(
                results=[DecisionResult(key="verdict", refused=True, refusal=secret, reasoning=secret)],
                answered_by="fallback",
            )
        )
        rec.end()
        assert rec.error is None
        (span,) = exporter.get_finished_spans()
        dump = json.dumps(
            [dict(span.attributes), [(e.name, dict(e.attributes or {})) for e in span.events], span.status.description],
            default=str,
        )
        # Input, prompt, refusal, reasoning, and the exception event.
        assert dump.count(secret) >= 5 if want_content else secret not in dump
    finally:
        client.shutdown()


@pytest.mark.parametrize(
    ("at", "want_ms"),
    [
        (datetime(1960, 1, 1, tzinfo=timezone.utc), 0),
        (datetime(1970, 1, 1, tzinfo=timezone.utc), 0),
        (datetime(2026, 1, 1, tzinfo=timezone.utc), 1_767_225_600_000),
        (datetime(9999, 12, 31, tzinfo=timezone.utc), 253_402_214_400_000),
    ],
)
def test_decision_uuid7_timestamp(at: datetime, want_ms: int) -> None:
    """A generated id is a UUIDv7 whose 48-bit timestamp is the start time, clamped at the Unix epoch."""

    value = _new_uuid7(at)
    assert _UUID7.match(value)
    assert int(value.replace("-", "")[:12], 16) == want_ms
