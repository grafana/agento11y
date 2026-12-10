"""Experimental decision spans.

A decision model answers structured questions about an input. Each answer is
a ``predicate`` (true or false), a ``choice`` (one declared option), or a
``score`` (one level on a declared scale). The SDK records one CLIENT span per
decision call, named ``decision {model}``, and low-cardinality metrics.

Decisions are experimental. Set ``AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true``
before :meth:`Client.start_decision` and :meth:`Client.record_decision_outcome`.
The wire contract is in ``conformance/decisions/README.md``; the Go SDK emits
the same attribute strings byte for byte.
"""

from __future__ import annotations

import asyncio
import json
import math
import re
import secrets
import threading
from collections.abc import Mapping, Sequence
from dataclasses import dataclass, field
from datetime import datetime
from decimal import Decimal
from enum import Enum
from typing import TYPE_CHECKING, Any

from opentelemetry import context as otel_context
from opentelemetry import trace
from opentelemetry.trace import Link, Span, SpanContext, SpanKind, Status, StatusCode

from .context import (
    agent_name_from_context,
    agent_version_from_context,
    content_capture_mode_from_context,
    conversation_id_from_context,
)
from .errors import ValidationError
from .experimental import FEATURE_DECISIONS, require_experimental
from .models import ContentCaptureMode, TokenUsage

if TYPE_CHECKING:
    from .client import Client


class DecisionValidationError(ValidationError):
    """Reports invalid decision or decision outcome input. The span is still recorded without the invalid parts."""


class DecisionQuestionType(str, Enum):
    """Answer type of one decision question."""

    PREDICATE = "predicate"
    CHOICE = "choice"
    SCORE = "score"


class DecisionQuestionRole(str, Enum):
    """How a question contributes to the decision. ``PRIMARY`` is the default."""

    PRIMARY = "primary"
    SHADOW = "shadow"
    AUXILIARY = "auxiliary"


class DecisionAnsweredBy(str, Enum):
    """What produced the final answers of a decision."""

    MODEL = "model"
    FALLBACK = "fallback"
    POLICY = "policy"
    CACHE = "cache"
    NONE = "none"


@dataclass(frozen=True)
class DecisionQuestion:
    """One question of a decision.

    Everything except ``prompt`` is metadata and is sent in every content
    capture mode. Labels end up in metric attributes and storage, so they must
    not hold user content.
    """

    key: str
    type: DecisionQuestionType | str
    role: DecisionQuestionRole | str = ""
    subject: str = ""
    options: Sequence[str] = ()
    levels: Sequence[str] = ()
    threshold: float | None = None
    optional: bool = False
    condition: str = ""
    prompt: str = ""

    def __post_init__(self) -> None:
        object.__setattr__(self, "options", tuple(self.options))
        object.__setattr__(self, "levels", tuple(self.levels))

    @classmethod
    def predicate(cls, key: str, **kwargs: Any) -> DecisionQuestion:
        """Builds a true or false question."""

        return cls(key=key, type=DecisionQuestionType.PREDICATE, **kwargs)

    @classmethod
    def choice(cls, key: str, options: Sequence[str], **kwargs: Any) -> DecisionQuestion:
        """Builds a question that picks one of 2 to 255 options."""

        return cls(key=key, type=DecisionQuestionType.CHOICE, options=tuple(options), **kwargs)

    @classmethod
    def score(cls, key: str, levels: Sequence[str] | int, **kwargs: Any) -> DecisionQuestion:
        """Builds a score question. An integer ``levels`` means the labels ``"1"`` to ``str(levels)``."""

        labels = tuple(str(i) for i in range(1, levels + 1)) if isinstance(levels, int) else tuple(levels)
        return cls(key=key, type=DecisionQuestionType.SCORE, levels=labels, **kwargs)


@dataclass(frozen=True)
class DecisionStart:
    """A decision call when it begins. ``name`` and ``provider`` are required."""

    name: str = ""
    provider: str = ""
    model: str = ""
    questions: Sequence[DecisionQuestion] = ()
    id: str = ""
    version: str = ""
    correlation_id: str = ""
    conversation_id: str = ""
    agent_name: str = ""
    agent_version: str = ""
    input: str = ""
    tags: Mapping[str, str] = field(default_factory=dict)
    content_capture: ContentCaptureMode = ContentCaptureMode.DEFAULT
    started_at: datetime | None = None

    def __post_init__(self) -> None:
        object.__setattr__(self, "questions", tuple(self.questions))
        object.__setattr__(self, "tags", dict(self.tags))


@dataclass(frozen=True)
class DecisionResult:
    """The answer to one question.

    ``value`` is a bool for a predicate, an option label for a choice, and the
    expected zero-based level index for a score. ``level`` is the zero-based
    most likely score level. Skipped and refused results carry no answer
    fields. ``refusal`` and ``reasoning`` are content.
    """

    key: str
    subject: str = ""
    value: bool | str | float | None = None
    level: int | None = None
    probability: float | None = None
    distribution: Mapping[str, float] = field(default_factory=dict)
    skipped: bool = False
    skip_reason: str = ""
    refused: bool = False
    refusal: str = ""
    reasoning: str = ""

    def __post_init__(self) -> None:
        object.__setattr__(self, "distribution", dict(self.distribution))

    @classmethod
    def predicate(cls, key: str, value: bool, **kwargs: Any) -> DecisionResult:
        """Builds a predicate answer. ``probability`` is p(true)."""

        return cls(key=key, value=value, **kwargs)

    @classmethod
    def choice(cls, key: str, value: str, **kwargs: Any) -> DecisionResult:
        """Builds a choice answer. ``probability`` is the probability of ``value``."""

        return cls(key=key, value=value, **kwargs)

    @classmethod
    def score(cls, key: str, level: int, **kwargs: Any) -> DecisionResult:
        """Builds a score answer. Pass the expected level index as ``value``."""

        return cls(key=key, level=level, **kwargs)


@dataclass(frozen=True)
class DecisionEnd:
    """The final answers of a decision.

    ``answered_by`` defaults to ``model`` when a valid result exists, else
    ``none``. ``model`` and ``fallback`` need at least one valid result;
    without one the decision is invalid. ``policy`` and ``cache`` may record
    only the outcome. ``none`` sets the span status to ``ERROR``.
    ``response_model`` is the model that answered; for a fallback answer, the
    fallback model.
    """

    results: Sequence[DecisionResult] = ()
    answered_by: DecisionAnsweredBy | str = ""
    outcome: str = ""
    reason_code: str = ""
    response_model: str = ""
    response_id: str = ""
    usage: TokenUsage | None = None
    completed_at: datetime | None = None

    def __post_init__(self) -> None:
        object.__setattr__(self, "results", tuple(self.results))


@dataclass(frozen=True)
class DecisionOutcome:
    """An outcome of a decision that is known later. ``decision_id``, ``name``, and ``outcome`` are required."""

    decision_id: str
    name: str
    outcome: str
    reason_code: str = ""
    correlation_id: str = ""
    value: float | None = None
    decision_span: SpanContext | None = None
    at: datetime | None = None


_ATTR_RECORD = "agento11y.record"
_ATTR_ID = "agento11y.decision.id"
_ATTR_NAME = "agento11y.decision.name"
_ATTR_VERSION = "agento11y.decision.version"
_ATTR_CORRELATION_ID = "agento11y.decision.correlation_id"
_ATTR_ANSWERED_BY = "agento11y.decision.answered_by"
_ATTR_OUTCOME = "agento11y.decision.outcome"
_ATTR_REASON_CODE = "agento11y.decision.reason_code"
_ATTR_QUESTIONS = "agento11y.decision.questions"
_ATTR_RESULTS = "agento11y.decision.results"
_ATTR_INPUT = "agento11y.decision.input"
_ATTR_TRUNCATED = "agento11y.decision.truncated"
_ATTR_TAGS = "agento11y.decision.tags"
_ATTR_OUTCOME_OF = "agento11y.decision.outcome_of"
_ATTR_OUTCOME_VALUE = "agento11y.decision.outcome.value"
_ATTR_LINK_TYPE = "agento11y.link.type"
_METRIC_ATTR_KEY = "agento11y.decision.question.key"
_METRIC_ATTR_TYPE = "agento11y.decision.question.type"
_METRIC_ATTR_ROLE = "agento11y.decision.question.role"
_METRIC_ATTR_ANSWER = "agento11y.decision.answer"

METRIC_DECISION_ANSWERS = "agento11y.decision.answers"
METRIC_DECISION_ANSWER_PROBABILITY = "agento11y.decision.answer.probability"
METRIC_DECISION_OUTCOMES = "agento11y.decision.outcomes"
DECISION_PROBABILITY_BUCKETS: tuple[float, ...] = (0.05, 0.1, 0.2, 0.3, 0.4, 0.5, 0.6, 0.7, 0.8, 0.9, 0.95, 0.99)

_OPERATION = "decision"
_MAX_QUESTIONS = 32
_MAX_LABELS = 255
_MAX_LABEL_CHARS = 64
_MAX_ID_LEN = 128
_MAX_SUBJECT = 128
_MAX_TAGS = 32
_MAX_JSON_BYTES = 32 << 10
_MAX_INPUT_BYTES = 64 << 10
_METRIC_MAX_LABEL = 32
_ERR_INVALID = "decision_invalid"
_ERR_TOO_LARGE = "decision_too_large"
_ERR_INCOMPLETE = "decision_incomplete"

_NAME_PATTERN = re.compile(r"[a-z0-9][a-z0-9_.:-]*")
_KEY_PATTERN = re.compile(r"[a-z0-9][a-z0-9_.-]{0,63}")
_ROLES = frozenset(r.value for r in DecisionQuestionRole)
_TYPES = frozenset(t.value for t in DecisionQuestionType)
_ANSWERED_BY = frozenset(a.value for a in DecisionAnsweredBy)
_PREDICATE_LABELS = ("true", "false")


def decision_link(decision_id: str, span_context: SpanContext) -> Link:
    """Returns a ``decided_by`` span link for work that starts because of a decision, also in another trace."""

    return Link(span_context, {_ATTR_LINK_TYPE: "decided_by", _ATTR_ID: (decision_id or "").strip()})


@dataclass
class _Question:
    key: str
    subject: str
    type: str
    role: str
    options: tuple[str, ...]
    levels: tuple[str, ...]
    threshold: float | None
    optional: bool
    condition: str
    prompt: str

    @property
    def labels(self) -> tuple[str, ...]:
        return self.levels if self.type == "score" else self.options


@dataclass
class _Answer:
    result: DecisionResult
    refused: bool
    question: int


@dataclass
class DecisionRecorder:
    """Records one decision span. Use :meth:`Client.start_decision`.

    Use it as a context manager to make the span current, so a fallback
    generation becomes a child span. Methods are thread safe, and ``end`` is
    idempotent.
    """

    _client: Client
    _span: Span
    _id: str
    _name: str
    _questions: list[_Question]
    _primary: int
    _seed: DecisionStart
    _started_at: datetime
    _redact: bool
    _truncated: bool
    _too_large: bool
    _start_error: DecisionValidationError | None

    _lock: threading.Lock = field(default_factory=threading.Lock, init=False, repr=False)
    _ended: bool = field(default=False, init=False)
    _call_error: BaseException | None = field(default=None, init=False)
    _end: DecisionEnd = field(default_factory=DecisionEnd, init=False)
    _has_result: bool = field(default=False, init=False)
    _final_error: DecisionValidationError | None = field(default=None, init=False)
    _context_tokens: list[object] = field(default_factory=list, init=False, repr=False)

    @property
    def id(self) -> str:
        """The decision id: the caller's id, or the generated UUIDv7."""

        return self._id

    @property
    def span_context(self) -> SpanContext:
        """The decision span context. Keep it with the id to link later work and outcomes."""

        return self._span.get_span_context()

    @property
    def error(self) -> DecisionValidationError | None:
        """The validation error after :meth:`end`. Call errors are not returned."""

        with self._lock:
            return self._final_error

    def link(self) -> Link:
        """Returns a ``decided_by`` link to this decision."""

        return decision_link(self._id, self.span_context)

    def __enter__(self) -> DecisionRecorder:
        token = otel_context.attach(trace.set_span_in_context(self._span))
        with self._lock:
            self._context_tokens.append(token)
        return self

    def __exit__(self, exc_type, exc, _tb) -> bool:
        with self._lock:
            token = self._context_tokens.pop() if self._context_tokens else None
        if token is not None:
            otel_context.detach(token)
        if exc is not None:
            with self._lock:
                has_error = self._call_error is not None
            if not has_error:
                self.set_call_error(exc)
        self.end()
        return False

    def set_call_error(self, error: BaseException | None) -> None:
        """Records the decision call error. The message never goes into attributes."""

        if error is None:
            return
        with self._lock:
            self._call_error = error

    def set_result(self, end: DecisionEnd | None = None, **kwargs: Any) -> None:
        """Stores the final answers. A later call replaces an earlier one."""

        payload = DecisionEnd(**kwargs) if end is None else end
        with self._lock:
            self._end = payload
            self._has_result = True

    def end(self) -> None:
        """Finishes the span and records metrics. Without a result or an error it records ``decision_incomplete``."""

        with self._lock:
            if self._ended:
                return
            self._ended = True
            call_error = self._call_error
            end = self._end
            has_result = self._has_result

        client = self._client
        completed_at = _utc(end.completed_at if end.completed_at is not None else client._now())
        errors: list[str] = []
        answers, result_errors, primary_invalid = self._validate_results(end.results)
        errors += result_errors

        answered_by = _enum_value(end.answered_by).strip()
        if has_result and answered_by and answered_by not in _ANSWERED_BY:
            errors.append(f"unknown answered_by {answered_by!r}")
            answered_by = ""
        if not has_result or not answered_by:
            answered_by = "model" if answers else "none"
        # A model or fallback answer must carry results; a successful
        # decision span without them is incomplete. Policy and cache answers may
        # record only the outcome.
        missing_results = not answers and answered_by in ("model", "fallback")
        if missing_results:
            errors.append(f"answered_by {answered_by} needs at least one valid result")
        outcome = _checked_low_name(end.outcome.strip(), "outcome", errors)
        reason_code = _checked_low_name(end.reason_code.strip(), "reason_code", errors)

        attrs: dict[str, Any] = {_ATTR_ANSWERED_BY: answered_by}
        too_large = self._too_large
        truncated = self._truncated
        if answers and not too_large:
            encoded = self._encode_results(answers, not self._redact)
            if len(encoded.encode()) > _MAX_JSON_BYTES and not self._redact:
                stripped = self._encode_results(answers, False)
                truncated = truncated or len(stripped) < len(encoded)
                encoded = stripped
            if len(encoded.encode()) > _MAX_JSON_BYTES:
                too_large = True
            else:
                attrs[_ATTR_RESULTS] = encoded
        if truncated:
            attrs[_ATTR_TRUNCATED] = True
        if outcome:
            attrs[_ATTR_OUTCOME] = outcome
        if reason_code:
            attrs[_ATTR_REASON_CODE] = reason_code
        if response_model := end.response_model.strip():
            attrs["gen_ai.response.model"] = response_model
        if response_id := end.response_id.strip():
            attrs["gen_ai.response.id"] = response_id
        usage = end.usage or TokenUsage()
        if usage.input_tokens:
            attrs["gen_ai.usage.input_tokens"] = usage.input_tokens
        if usage.output_tokens:
            attrs["gen_ai.usage.output_tokens"] = usage.output_tokens

        error_type = ""
        if too_large:
            error_type = _ERR_TOO_LARGE
            errors.append(f"questions or results exceed {_MAX_JSON_BYTES} bytes")
        elif self._start_error is not None or primary_invalid or missing_results:
            error_type = _ERR_INVALID
        elif answered_by == "none" and call_error is not None:
            error_type = _call_error_type(call_error)
        elif answered_by == "none":
            error_type = _ERR_INCOMPLETE
        if error_type:
            attrs["error.type"] = error_type
        self._span.set_attributes(attrs)
        if call_error is not None and not self._redact:
            self._span.record_exception(call_error)
        if error_type:
            self._span.set_status(Status(StatusCode.ERROR, error_type))

        self._record_metrics(answers, answered_by, outcome, reason_code, error_type, usage, completed_at)
        self._span.end(end_time=_ns(completed_at))

        final: DecisionValidationError | None = None
        if self._start_error is not None or errors:
            messages = [str(self._start_error)] if self._start_error is not None else []
            final = DecisionValidationError(
                "; ".join(messages + [f"agento11y: decision validation failed: {e}" for e in errors])
            )
        with self._lock:
            self._final_error = final

    def _validate_results(self, results: Sequence[DecisionResult]) -> tuple[list[_Answer], list[str], bool]:
        index = {(q.key, q.subject): i for i, q in enumerate(self._questions)}
        seen: set[tuple[str, str]] = set()
        answers: list[_Answer] = []
        errors: list[str] = []
        primary_valid = False
        for i, res in enumerate(results):
            ident = (res.key, res.subject)
            qi = index.get(ident)
            if qi is None:
                error: str | None = f"no question with key {res.key!r} and subject {res.subject!r}"
            elif ident in seen:
                error = f"duplicate result for key {res.key!r} and subject {res.subject!r}"
            else:
                error = _validate_result(self._questions[qi], res)
            if error is not None:
                errors.append(f"result {i}: {error}")
                continue
            seen.add(ident)
            if qi == self._primary:
                primary_valid = True
            answers.append(_Answer(result=res, refused=res.refused or res.refusal != "", question=qi))
        # An optional primary question may stay unanswered.
        primary = self._questions[self._primary] if self._questions else None
        primary_invalid = bool(results) and primary is not None and not primary_valid and not primary.optional
        if primary_invalid and primary is not None:
            errors.append(f"no valid result for primary question {primary.key!r} (subject {primary.subject!r})")
        return answers, errors, primary_invalid

    def _encode_results(self, answers: list[_Answer], content: bool) -> str:
        items = []
        for answer in answers:
            res = answer.result
            q = self._questions[answer.question]
            fields: list[tuple[str, Any]] = [("key", q.key)]
            if q.subject:
                fields.append(("subject", q.subject))
            fields.append(("type", q.type))
            if isinstance(res.value, bool):
                fields.append(("value", res.value))
            elif isinstance(res.value, str):
                if res.value:
                    fields.append(("value", res.value))
            elif res.value is not None:
                fields.append(("value", float(res.value)))
            if res.level is not None:
                fields.append(("level", int(res.level)))
            if res.probability is not None:
                fields.append(("probability", float(res.probability)))
            if res.distribution:
                labels = _PREDICATE_LABELS if q.type == "predicate" else q.labels
                dist = [(label, float(res.distribution[label])) for label in labels if label in res.distribution]
                fields.append(("distribution", dict(dist)))
            if res.skipped:
                fields.append(("skipped", True))
            if res.skip_reason:
                fields.append(("skip_reason", res.skip_reason))
            if answer.refused:
                fields.append(("refused", True))
                if not content:
                    fields.append(("refusal", ""))
                elif res.refusal:
                    fields.append(("refusal", res.refusal))
            if content and res.reasoning:
                fields.append(("reasoning", res.reasoning))
            items.append(_encode_object(fields))
        return "[" + ",".join(items) + "]"

    def _record_metrics(
        self,
        answers: list[_Answer],
        answered_by: str,
        outcome: str,
        reason_code: str,
        error_type: str,
        usage: TokenUsage,
        completed_at: datetime,
    ) -> None:
        from .client import _metric_identity_attributes

        client = self._client
        seed = self._seed
        identity = _metric_identity_attributes(seed.provider, seed.model, seed.agent_name, seed.agent_version)
        tags = client._client_tag_attributes()
        with trace.use_span(self._span, end_on_exit=False, record_exception=False, set_status_on_exception=False):
            client._operation_duration_histogram.record(
                max((completed_at - self._started_at).total_seconds(), 0.0),
                attributes={
                    "gen_ai.operation.name": _OPERATION,
                    **identity,
                    **tags,
                    _ATTR_NAME: self._name,
                    _ATTR_ANSWERED_BY: answered_by,
                    "error.type": error_type,
                },
            )
            for token_type, count in (("input", usage.input_tokens), ("output", usage.output_tokens)):
                if count:
                    client._token_usage_histogram.record(
                        count,
                        attributes={
                            "gen_ai.operation.name": _OPERATION,
                            **identity,
                            **tags,
                            "gen_ai.token.type": token_type,
                        },
                    )
            for answer in answers:
                q = self._questions[answer.question]
                attrs = {
                    _ATTR_NAME: self._name,
                    _METRIC_ATTR_KEY: q.key,
                    _METRIC_ATTR_TYPE: q.type,
                    _METRIC_ATTR_ROLE: q.role,
                    _ATTR_ANSWERED_BY: answered_by,
                    **tags,
                }
                client._decision_answers_counter.add(
                    1, attributes={**attrs, _METRIC_ATTR_ANSWER: _metric_answer(q, answer)}
                )
                if answer.result.probability is not None:
                    client._decision_probability_histogram.record(float(answer.result.probability), attributes=attrs)
            if outcome:
                _record_outcome_metric(client, self._name, outcome, reason_code)


def _start_decision(client: Client, start: DecisionStart) -> DecisionRecorder:
    from .client import (
        _call_content_capture_resolver,
        _resolve_content_capture_mode,
        _resolve_tool_content_capture_mode,
        _sdk_name,
    )

    require_experimental(FEATURE_DECISIONS)
    client._assert_open()
    config = client._config

    conversation_id = start.conversation_id.strip() or (conversation_id_from_context() or "").strip()
    agent_name = (
        start.agent_name.strip() or (agent_name_from_context() or "").strip() or (config.agent_name or "").strip()
    )
    agent_version = (
        start.agent_version.strip()
        or (agent_version_from_context() or "").strip()
        or (config.agent_version or "").strip()
    )
    seed = DecisionStart(
        name=start.name.strip(),
        provider=start.provider.strip(),
        model=start.model.strip(),
        questions=start.questions,
        id=start.id.strip(),
        version=start.version.strip(),
        correlation_id=start.correlation_id.strip(),
        conversation_id=conversation_id,
        agent_name=agent_name,
        agent_version=agent_version,
        input=start.input,
        tags=start.tags,
        content_capture=start.content_capture,
        started_at=start.started_at,
    )
    started_at = _utc(seed.started_at if seed.started_at is not None else client._now())

    errors: list[str] = []
    decision_id = seed.id
    if decision_id and not _valid_id(decision_id):
        errors.append(f"id must be 1 to {_MAX_ID_LEN} printable ASCII characters")
        decision_id = ""
    if not decision_id:
        decision_id = _new_uuid7(started_at)

    name = seed.name
    if not _valid_name(name):
        errors.append(f"invalid decision name {name!r}")
        name = ""
    if not seed.questions:
        errors.append("at least one question is required")
    questions: list[_Question] = []
    seen: set[tuple[str, str]] = set()
    for i, raw in enumerate(seed.questions):
        if len(questions) == _MAX_QUESTIONS:
            errors.append(f"at most {_MAX_QUESTIONS} questions are allowed")
            break
        question, error = _normalize_question(raw)
        if error is None and question is not None and (question.key, question.subject) in seen:
            error = f"duplicate key {question.key!r} and subject {question.subject!r}"
        if error is not None or question is None:
            errors.append(f"question {i}: {error}")
            continue
        seen.add((question.key, question.subject))
        questions.append(question)
    primary = next((i for i, q in enumerate(questions) if q.role == "primary"), 0)

    tags: dict[str, str] = {}
    trimmed = {k.strip(): (v or "").strip() for k, v in seed.tags.items() if k.strip()}
    keys = sorted(trimmed)
    if len(keys) > _MAX_TAGS:
        errors.append(f"at most {_MAX_TAGS} tags are allowed")
        keys = keys[:_MAX_TAGS]
    for k in keys:
        tags[k] = trimmed[k]
    if not seed.provider:
        errors.append("provider is required")

    # Same precedence as tool executions: the per-call mode, then the mode from
    # context (with_content_capture_mode or a parent generation), then the
    # resolver and the client default.
    resolver_mode = _call_content_capture_resolver(config.content_capture_resolver, {}, config.logger)
    client_default = _resolve_content_capture_mode(resolver_mode, config.content_capture)
    mode = client._resolve_otel_capture_mode(
        _resolve_tool_content_capture_mode(seed.content_capture, content_capture_mode_from_context(), client_default)
    )
    redact = mode in (ContentCaptureMode.METADATA_ONLY, ContentCaptureMode.FULL_WITH_METADATA_SPANS)

    truncated = False
    too_large = False
    questions_json = ""
    if questions:
        questions_json = _encode_questions(questions, not redact)
        if len(questions_json.encode()) > _MAX_JSON_BYTES and not redact:
            stripped = _encode_questions(questions, False)
            truncated = len(stripped) < len(questions_json)
            questions_json = stripped
        if len(questions_json.encode()) > _MAX_JSON_BYTES:
            too_large = True
            questions_json = ""
    start_error = (
        DecisionValidationError(f"agento11y: decision validation failed: {'; '.join(errors)}") if errors else None
    )
    if config.debug and questions and not any(q.role == "primary" for q in questions):
        if client._logger is not None:
            client._logger.debug(
                "agento11y: decision %r has no primary question; the first question is the headline answer", name
            )

    attrs: dict[str, Any] = {
        "gen_ai.operation.name": _OPERATION,
        _ATTR_RECORD: "true",
        "agento11y.sdk.name": _sdk_name,
        _ATTR_ID: decision_id,
    }
    for key, value in (
        (_ATTR_NAME, name),
        (_ATTR_VERSION, seed.version),
        (_ATTR_CORRELATION_ID, seed.correlation_id),
        ("gen_ai.provider.name", seed.provider),
        ("gen_ai.request.model", seed.model),
        ("gen_ai.conversation.id", seed.conversation_id),
        ("gen_ai.agent.name", seed.agent_name),
        ("gen_ai.agent.version", seed.agent_version),
        (_ATTR_QUESTIONS, questions_json),
    ):
        if value:
            attrs[key] = value
    if tags:
        attrs[_ATTR_TAGS] = _encode_object(list(tags.items()))
    if seed.input and not redact:
        cut = _truncate_utf8(seed.input, _MAX_INPUT_BYTES)
        truncated = truncated or len(cut) < len(seed.input)
        attrs[_ATTR_INPUT] = cut
    if truncated:
        attrs[_ATTR_TRUNCATED] = True
    if start_error is not None:
        attrs["error.type"] = _ERR_INVALID

    span_name = f"{_OPERATION} {seed.model}" if seed.model else (f"{_OPERATION} {name}" if name else _OPERATION)
    span = client._tracer.start_span(span_name, kind=SpanKind.CLIENT, start_time=_ns(started_at), attributes=attrs)
    client._set_client_tag_attributes(span)
    return DecisionRecorder(
        _client=client,
        _span=span,
        _id=decision_id,
        _name=name,
        _questions=questions,
        _primary=primary,
        _seed=seed,
        _started_at=started_at,
        _redact=redact,
        _truncated=truncated,
        _too_large=too_large,
        _start_error=start_error,
    )


def _record_decision_outcome(client: Client, outcome: DecisionOutcome) -> DecisionValidationError | None:
    from .client import _sdk_name

    require_experimental(FEATURE_DECISIONS)
    client._assert_open()
    decision_id = (outcome.decision_id or "").strip()
    name = (outcome.name or "").strip()
    value = (outcome.outcome or "").strip()
    reason_code = (outcome.reason_code or "").strip()
    errors = []
    if not _valid_id(decision_id):
        errors.append(f"decision id must be 1 to {_MAX_ID_LEN} printable ASCII characters")
    if not _valid_name(name):
        errors.append(f"invalid decision name {name!r}")
    if not _valid_low_name(value):
        errors.append(f"invalid outcome {value!r}")
    if reason_code and not _valid_low_name(reason_code):
        errors.append(f"invalid reason_code {reason_code!r}")
    if outcome.value is not None and not _is_number(outcome.value):
        errors.append("outcome value must be finite")
    if errors:
        return DecisionValidationError(f"agento11y: decision validation failed: {'; '.join(errors)}")

    at = _utc(outcome.at if outcome.at is not None else client._now())
    attrs: dict[str, Any] = {
        _ATTR_RECORD: "true",
        "agento11y.sdk.name": _sdk_name,
        _ATTR_OUTCOME_OF: decision_id,
        _ATTR_NAME: name,
        _ATTR_OUTCOME: value,
    }
    if reason_code:
        attrs[_ATTR_REASON_CODE] = reason_code
    if correlation_id := (outcome.correlation_id or "").strip():
        attrs[_ATTR_CORRELATION_ID] = correlation_id
    if outcome.value is not None:
        attrs[_ATTR_OUTCOME_VALUE] = float(outcome.value)
    links = []
    if outcome.decision_span is not None and outcome.decision_span.is_valid:
        links.append(Link(outcome.decision_span, {_ATTR_LINK_TYPE: "outcome_of", _ATTR_ID: decision_id}))
    span = client._tracer.start_span(
        f"decision_outcome {name}", kind=SpanKind.INTERNAL, start_time=_ns(at), attributes=attrs, links=links
    )
    client._set_client_tag_attributes(span)
    with trace.use_span(span, end_on_exit=False, record_exception=False, set_status_on_exception=False):
        _record_outcome_metric(client, name, value, reason_code)
    span.end(end_time=_ns(at))
    return None


def _record_outcome_metric(client: Client, name: str, outcome: str, reason_code: str) -> None:
    client._decision_outcomes_counter.add(
        1,
        attributes={
            _ATTR_NAME: name,
            _ATTR_OUTCOME: outcome,
            _ATTR_REASON_CODE: reason_code,
            **client._client_tag_attributes(),
        },
    )


def _normalize_question(raw: DecisionQuestion) -> tuple[_Question | None, str | None]:
    key = raw.key
    if not isinstance(key, str) or not _KEY_PATTERN.fullmatch(key):
        return None, f"invalid key {key!r}"
    subject = raw.subject or ""
    if subject and len(subject) > _MAX_SUBJECT:
        return None, f"subject longer than {_MAX_SUBJECT} characters"
    role = _enum_value(raw.role) or "primary"
    if role not in _ROLES:
        return None, f"unknown role {role!r}"
    qtype = _enum_value(raw.type)
    if qtype not in _TYPES:
        return None, f"unknown type {qtype!r}"
    options, levels = tuple(raw.options), tuple(raw.levels)
    threshold = raw.threshold
    if qtype == "predicate":
        if options or levels:
            return None, "a predicate has no options or levels"
        if threshold is not None and not _is_probability(threshold):
            return None, "threshold must be from 0 to 1"
    else:
        labels, other = (levels, options) if qtype == "score" else (options, levels)
        if other or threshold is not None:
            return None, f"a {qtype} question has only its own labels"
        if not (2 <= len(labels) <= _MAX_LABELS):
            return None, f"2 to {_MAX_LABELS} labels are required, got {len(labels)}"
        if any(not isinstance(label, str) or not (1 <= len(label) <= _MAX_LABEL_CHARS) for label in labels):
            return None, f"labels must be 1 to {_MAX_LABEL_CHARS} characters"
        if len(set(labels)) != len(labels):
            return None, "duplicate label"
    condition = raw.condition or ""
    if condition and not _valid_low_name(condition):
        return None, f"invalid condition {condition!r}"
    question = _Question(
        key=key,
        subject=subject,
        type=qtype,
        role=role,
        options=options,
        levels=levels,
        threshold=None if threshold is None else float(threshold),
        optional=bool(raw.optional),
        condition=condition,
        prompt=raw.prompt or "",
    )
    return question, None


def _validate_result(q: _Question, res: DecisionResult) -> str | None:
    refused = res.refused or res.refusal != ""
    value = res.value
    has_answer = (
        (value is not None and value != "")
        or res.level is not None
        or res.probability is not None
        or bool(res.distribution)
    )
    if res.skipped or refused:
        if res.skipped and refused:
            return "a result cannot be both skipped and refused"
        if has_answer:
            return "a skipped or refused result has no answer fields"
        if res.skip_reason and (not res.skipped or not _valid_low_name(res.skip_reason)):
            return f"invalid skip_reason {res.skip_reason!r}"
        return None
    if res.skip_reason:
        return "skip_reason requires skipped"
    if q.type == "predicate":
        if not isinstance(value, bool) or res.level is not None:
            return "a predicate result needs a bool value only"
    elif q.type == "choice":
        if not isinstance(value, str) or value == "" or res.level is not None:
            return "a choice result needs a label value only"
        if value not in q.options:
            return f"choice {value!r} is not a declared option"
    else:
        last = len(q.levels) - 1
        if not isinstance(res.level, int) or isinstance(res.level, bool):
            return "a score result needs level"
        if isinstance(value, (bool, str)):
            return "a score value is the expected level index"
        if not 0 <= res.level <= last:
            return f"level {res.level} is outside 0 to {last}"
        if value is not None and (not _is_number(value) or not 0 <= value <= last):
            return f"score must be from 0 to {last}"
    if res.probability is not None and not _is_probability(res.probability):
        return "probability must be from 0 to 1"
    if res.distribution:
        labels = _PREDICATE_LABELS if q.type == "predicate" else q.labels
        for label in res.distribution:
            if label not in labels:
                return f"distribution label {label!r} is not declared"
        # Sum in declared order so every SDK gets the same float result.
        total = 0.0
        for label in labels:
            if label in res.distribution:
                p = res.distribution[label]
                if not _is_probability(p):
                    return "distribution values must be from 0 to 1"
                total += float(p)
        if total < 0.98 or total > 1.02:
            return f"distribution sums to {total}, not 0.98 to 1.02"
    return None


def _metric_answer(q: _Question, answer: _Answer) -> str:
    res = answer.result
    if res.skipped:
        return "_skipped"
    if answer.refused:
        return "_refused"
    if q.type == "predicate":
        return "true" if res.value else "false"
    index = q.options.index(res.value) if q.type == "choice" else int(res.level or 0)
    if index >= _METRIC_MAX_LABEL:
        return "_other"
    return q.labels[index]


def _call_error_type(error: BaseException) -> str:
    from .client import _error_category_from_exception

    if isinstance(error, TimeoutError):
        return "timeout"
    if isinstance(error, asyncio.CancelledError):
        return "canceled"
    if not isinstance(error, Exception):
        return "sdk_error"
    return _error_category_from_exception(error, fallback_sdk=True)


def _encode_questions(questions: list[_Question], content: bool) -> str:
    items = []
    for q in questions:
        fields: list[tuple[str, Any]] = [("key", q.key)]
        if q.subject:
            fields.append(("subject", q.subject))
        fields += [("type", q.type), ("role", q.role)]
        if q.options:
            fields.append(("options", list(q.options)))
        if q.levels:
            fields.append(("levels", list(q.levels)))
        if q.threshold is not None:
            fields.append(("threshold", q.threshold))
        if q.optional:
            fields.append(("optional", True))
        if q.condition:
            fields.append(("condition", q.condition))
        if content and q.prompt:
            fields.append(("prompt", q.prompt))
        items.append(_encode_object(fields))
    return "[" + ",".join(items) + "]"


def _encode_object(fields: list[tuple[str, Any]]) -> str:
    return "{" + ",".join(f"{_encode_value(k)}:{_encode_value(v)}" for k, v in fields) + "}"


def _encode_value(value: Any) -> str:
    """Encodes one JSON value exactly as Go ``encoding/json`` does with HTML escaping off."""

    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, int):
        return str(value)
    if isinstance(value, float):
        return _format_number(value)
    if isinstance(value, str):
        return json.dumps(value, ensure_ascii=False).replace("\u2028", "\\u2028").replace("\u2029", "\\u2029")
    if isinstance(value, list):
        return "[" + ",".join(_encode_value(v) for v in value) + "]"
    if isinstance(value, dict):
        return _encode_object(list(value.items()))
    raise TypeError(f"cannot encode {type(value).__name__}")


def _format_number(value: float) -> str:
    """Formats a float like Go ``encoding/json``: shortest round trip, exponent below 1e-6 or from 1e21."""

    if value == 0:
        return "-0" if math.copysign(1.0, value) < 0 else "0"
    magnitude = abs(value)
    if magnitude < 1e-6 or magnitude >= 1e21:
        mantissa, exponent = repr(value).split("e")
        if exponent.startswith("-0"):
            exponent = "-" + exponent[2:]
        return f"{mantissa}e{exponent}"
    return format(Decimal(repr(value)).normalize(), "f")


def _truncate_utf8(text: str, limit: int) -> str:
    data = text.encode("utf-8")
    if len(data) <= limit:
        return text
    return data[:limit].decode("utf-8", errors="ignore")


def _new_uuid7(at: datetime) -> str:
    # The timestamp field holds 48 bits of Unix milliseconds.
    ms = min(max(int(at.timestamp() * 1000), 0), (1 << 48) - 1)
    raw = bytearray(ms.to_bytes(6, "big") + secrets.token_bytes(10))
    raw[6] = (raw[6] & 0x0F) | 0x70
    raw[8] = (raw[8] & 0x3F) | 0x80
    h = raw.hex()
    return f"{h[:8]}-{h[8:12]}-{h[12:16]}-{h[16:20]}-{h[20:]}"


def _valid_id(value: str) -> bool:
    return 0 < len(value) <= _MAX_ID_LEN and all(0x21 <= ord(c) <= 0x7E for c in value)


def _valid_name(value: str) -> bool:
    return len(value) <= _MAX_ID_LEN and _NAME_PATTERN.fullmatch(value) is not None


def _valid_low_name(value: str) -> bool:
    return len(value) <= _MAX_LABEL_CHARS and _NAME_PATTERN.fullmatch(value) is not None


def _checked_low_name(value: str, name: str, errors: list[str]) -> str:
    if not value or _valid_low_name(value):
        return value
    errors.append(f"invalid {name} {value!r}")
    return ""


def _is_number(value: Any) -> bool:
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def _is_probability(value: Any) -> bool:
    return _is_number(value) and 0 <= value <= 1


def _enum_value(value: Any) -> str:
    if isinstance(value, Enum):
        return str(value.value)
    return str(value or "")


def _utc(value: datetime) -> datetime:
    from .client import _to_utc

    return _to_utc(value)


def _ns(value: datetime) -> int:
    return int(value.timestamp() * 1_000_000_000)


__all__ = [
    "DECISION_PROBABILITY_BUCKETS",
    "DecisionAnsweredBy",
    "DecisionEnd",
    "DecisionOutcome",
    "DecisionQuestion",
    "DecisionQuestionRole",
    "DecisionQuestionType",
    "DecisionRecorder",
    "DecisionResult",
    "DecisionStart",
    "DecisionValidationError",
    "METRIC_DECISION_ANSWERS",
    "METRIC_DECISION_ANSWER_PROBABILITY",
    "METRIC_DECISION_OUTCOMES",
    "decision_link",
]
