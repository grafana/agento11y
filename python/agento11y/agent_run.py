"""Agent run spans: one invoke_agent span per agent run."""

from __future__ import annotations

import contextvars
import threading
from datetime import timedelta
from typing import TYPE_CHECKING

from opentelemetry import context as otel_context
from opentelemetry import trace
from opentelemetry.trace import Span, SpanKind, Status, StatusCode

from . import context as agento11y_context
from .models import AgentRunStart

if TYPE_CHECKING:
    from .client import Client

_agent_run_operation = "invoke_agent"
# The error message is never recorded: it can carry the user's input or the model's answer.
_agent_run_error_type = "agent_run_error"
_span_attr_record = "agento11y.record"
# The time, in seconds, a run was paused waiting for a person. Agent Observability leaves it out
# of the run's active duration.
_span_attr_paused_duration = "agento11y.agent_run.paused_duration"


class AgentRunRecorder:
    """Recorder for one agent run.

    Use it as a context manager: inside the ``with`` block the run span is current, so generations
    and tool executions are its children, and they inherit the run's agent name, agent version, and
    conversation ID. An exception raised in the block marks the run failed.
    """

    def __init__(self, client: Client, span: Span, seed: AgentRunStart) -> None:
        self._client = client
        self._span = span
        self._seed = seed
        self._lock = threading.Lock()
        self._ended = False
        self._error: BaseException | None = None
        self._paused_seconds = 0.0
        self._tokens: list[tuple[object, list[tuple[contextvars.ContextVar[str | None], contextvars.Token]]]] = []

    def __enter__(self) -> AgentRunRecorder:
        otel_token = otel_context.attach(trace.set_span_in_context(self._span))
        identity_tokens = []
        for variable, value in (
            (agento11y_context._agent_name, self._seed.agent_name),
            (agento11y_context._agent_version, self._seed.agent_version),
            (agento11y_context._conversation_id, self._seed.conversation_id),
        ):
            if value:
                identity_tokens.append((variable, variable.set(value)))
        with self._lock:
            self._tokens.append((otel_token, identity_tokens))
        return self

    def __exit__(self, exc_type, exc, _tb) -> bool:
        with self._lock:
            tokens = self._tokens.pop() if self._tokens else None
        if tokens is not None:
            otel_token, identity_tokens = tokens
            for variable, token in reversed(identity_tokens):
                variable.reset(token)
            otel_context.detach(otel_token)
        if exc is not None:
            with self._lock:
                has_error = self._error is not None
            if not has_error:
                self.set_call_error(exc)
        self.end()
        return False

    def set_call_error(self, error: BaseException | None) -> None:
        """Records that the run failed. Only the error's category reaches the span."""

        if error is None:
            return
        with self._lock:
            self._error = error

    def set_paused_duration(self, duration: timedelta | float) -> None:
        """Records how long the run was paused waiting for a person, such as for a tool approval.

        ``duration`` is a ``timedelta`` or a number of seconds. The span keeps the run's real start
        and end, and ``agento11y_agent_invocation_duration_seconds`` the whole run;
        ``agento11y_agent_invocation_active_duration_seconds`` leaves the pause out, so it is the time
        the agent worked. A later call replaces the earlier value; zero or less records nothing.
        """

        seconds = duration.total_seconds() if isinstance(duration, timedelta) else float(duration)
        with self._lock:
            self._paused_seconds = seconds

    def end(self) -> None:
        """Ends the run span. Safe to call multiple times."""

        with self._lock:
            if self._ended:
                return
            self._ended = True
            error = self._error
            paused_seconds = self._paused_seconds

        from .client import _datetime_to_ns, _error_category_from_exception, _span_attr_error_category, _to_utc

        if paused_seconds > 0:
            self._span.set_attribute(_span_attr_paused_duration, paused_seconds)
        if error is not None:
            category = _error_category_from_exception(error, fallback_sdk=True)
            self._span.set_attribute("error.type", _agent_run_error_type)
            self._span.set_attribute(_span_attr_error_category, category)
            self._span.set_status(Status(StatusCode.ERROR, category))
        else:
            self._span.set_status(Status(StatusCode.OK))
        self._span.end(end_time=_datetime_to_ns(_to_utc(self._client._now())))


def _agent_run_span_name(agent_name: str) -> str:
    return f"{_agent_run_operation} {agent_name}" if agent_name else _agent_run_operation


def _start_agent_run(client: Client, start: AgentRunStart) -> AgentRunRecorder:
    from .client import (
        _datetime_to_ns,
        _instrumentation_name,
        _sdk_name,
        _span_attr_agent_name,
        _span_attr_agent_version,
        _span_attr_conversation_id,
        _span_attr_operation_name,
        _span_attr_sdk_name,
        _to_utc,
    )

    seed = AgentRunStart(
        agent_name=start.agent_name.strip(),
        agent_version=start.agent_version.strip(),
        conversation_id=start.conversation_id.strip(),
        started_at=start.started_at,
    )
    if seed.agent_name == "":
        seed.agent_name = (agento11y_context.agent_name_from_context() or "").strip()
    if seed.agent_name == "":
        seed.agent_name = (client._config.agent_name or "").strip()
    if seed.agent_version == "":
        seed.agent_version = (agento11y_context.agent_version_from_context() or "").strip()
    if seed.agent_version == "":
        seed.agent_version = (client._config.agent_version or "").strip()
    if seed.conversation_id == "":
        seed.conversation_id = (agento11y_context.conversation_id_from_context() or "").strip()

    started_at = _to_utc(seed.started_at) if seed.started_at is not None else _to_utc(client._now())
    seed.started_at = started_at

    attributes: dict[str, str] = {
        _span_attr_operation_name: _agent_run_operation,
        _span_attr_record: "true",
        _span_attr_sdk_name: _sdk_name,
    }
    if seed.agent_name:
        attributes[_span_attr_agent_name] = seed.agent_name
    if seed.agent_version:
        attributes[_span_attr_agent_version] = seed.agent_version
    if seed.conversation_id:
        attributes[_span_attr_conversation_id] = seed.conversation_id

    # In otel export mode the run goes where the generation spans go, the export to Agent
    # Observability, so it reaches the same tenant as its generations.
    tracer = (
        trace.get_tracer(_instrumentation_name, tracer_provider=client._config.tracer_provider)
        if client._otel_handler is not None
        else client._tracer
    )
    span = tracer.start_span(
        _agent_run_span_name(seed.agent_name),
        kind=SpanKind.INTERNAL,
        start_time=_datetime_to_ns(started_at),
        attributes=attributes,
    )
    client._set_client_tag_attributes(span)
    return AgentRunRecorder(client, span, seed)
