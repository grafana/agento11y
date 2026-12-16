"""agento11y client runtime and recorder lifecycle implementation."""

from __future__ import annotations

import copy
import json
import logging
import re
import secrets
import threading
import traceback
from collections.abc import Callable, Sequence
from dataclasses import dataclass, field, replace
from datetime import datetime, timezone
from typing import TYPE_CHECKING, Any
from urllib import error as urllib_error
from urllib import parse as urllib_parse
from urllib import request as urllib_request

from opentelemetry import metrics, trace
from opentelemetry.metrics import Histogram
from opentelemetry.trace import Span, SpanKind, Status, StatusCode, use_span

from . import _experiments_transport
from . import conversations as _conversations
from .config import ClientConfig, HooksConfig, resolve_config
from .context import (
    _pop_capture_mode,
    _push_capture_mode,
    agent_name_from_context,
    agent_version_from_context,
    content_capture_mode_from_context,
    conversation_id_from_context,
    conversation_title_from_context,
    user_id_from_context,
)
from .errors import (
    ClientShutdownError,
    EnqueueError,
    ExportFlushError,
    FlushNotVerifiableError,
    QueueFullError,
    RatingConflictError,
    RatingTransportError,
    ValidationError,
)
from .exporters import GRPCGenerationExporter, HTTPGenerationExporter, NoopGenerationExporter
from .hooks import HookEvaluateRequest, HookEvaluateResponse
from .hooks import evaluate_hook as _evaluate_hook
from .models import (
    AgentRunStart,
    ContentCaptureMode,
    ConversationRating,
    ConversationRatingInput,
    ConversationRatingSummary,
    ConversationRatingValue,
    EmbeddingResult,
    EmbeddingStart,
    ExecuteToolCallsOptions,
    ExportGenerationsRequest,
    ExportWorkflowStepsRequest,
    Generation,
    GenerationMode,
    GenerationStart,
    Message,
    MessageRole,
    ModelRef,
    PartKind,
    SubmitConversationRatingResponse,
    TokenInputSemantics,
    ToolCall,
    ToolExecutionEnd,
    ToolExecutionKind,
    ToolExecutionStart,
    ToolResult,
    WorkflowStep,
    _metadata_key_content_capture_mode,
    tool_call_part,
    tool_result_part,
)
from .proto_mapping import generation_to_proto, workflow_step_to_proto
from .validation import validate_embedding_result, validate_embedding_start, validate_generation

if TYPE_CHECKING:
    from opentelemetry.util.genai.invocation import InferenceInvocation

    from .agent_run import AgentRunRecorder
    from .decision import DecisionOutcome, DecisionRecorder, DecisionStart, DecisionValidationError

_span_attr_generation_id = "agento11y.generation.id"
_span_attr_sdk_name = "agento11y.sdk.name"
_span_attr_framework_run_id = "agento11y.framework.run_id"
_span_attr_framework_thread_id = "agento11y.framework.thread_id"
_span_attr_framework_parent_run_id = "agento11y.framework.parent_run_id"
_span_attr_framework_component_name = "agento11y.framework.component_name"
_span_attr_framework_run_type = "agento11y.framework.run_type"
_span_attr_framework_retry_attempt = "agento11y.framework.retry_attempt"
_span_attr_framework_langgraph_node = "agento11y.framework.langgraph.node"
_span_attr_framework_event_id = "agento11y.framework.event_id"
_span_attr_conversation_id = "gen_ai.conversation.id"
_span_attr_conversation_title = "agento11y.conversation.title"
_span_attr_user_id = "user.id"
_span_attr_agent_name = "gen_ai.agent.name"
_span_attr_agent_version = "gen_ai.agent.version"
_span_attr_error_type = "error.type"
_span_attr_error_category = "error.category"
_span_attr_operation_name = "gen_ai.operation.name"
_span_attr_provider_name = "gen_ai.provider.name"
_span_attr_request_model = "gen_ai.request.model"
_span_attr_request_max_tokens = "gen_ai.request.max_tokens"
_span_attr_request_temperature = "gen_ai.request.temperature"
_span_attr_request_top_p = "gen_ai.request.top_p"
_span_attr_request_tool_choice = "agento11y.gen_ai.request.tool_choice"
_span_attr_request_thinking_enabled = "agento11y.gen_ai.request.thinking.enabled"
_span_attr_request_thinking_budget = "agento11y.gen_ai.request.thinking.budget_tokens"
_span_attr_response_id = "gen_ai.response.id"
_span_attr_response_model = "gen_ai.response.model"
_span_attr_finish_reasons = "gen_ai.response.finish_reasons"
_span_attr_input_tokens = "gen_ai.usage.input_tokens"
_span_attr_output_tokens = "gen_ai.usage.output_tokens"
_span_attr_embedding_input_count = "gen_ai.embeddings.input_count"
_span_attr_embedding_input_texts = "gen_ai.embeddings.input_texts"
_span_attr_embedding_dim_count = "gen_ai.embeddings.dimension.count"
_span_attr_request_encoding_formats = "gen_ai.request.encoding_formats"
_span_attr_cache_read_tokens = "gen_ai.usage.cache_read_input_tokens"
_span_attr_cache_write_tokens = "gen_ai.usage.cache_write_input_tokens"
_span_attr_reasoning_tokens = "gen_ai.usage.reasoning_tokens"
_span_attr_tool_name = "gen_ai.tool.name"
_span_attr_tool_call_id = "gen_ai.tool.call.id"
_span_attr_tool_type = "gen_ai.tool.type"
_span_attr_tool_description = "gen_ai.tool.description"
_span_attr_tool_call_arguments = "gen_ai.tool.call.arguments"
_span_attr_tool_call_result = "gen_ai.tool.call.result"
_span_attr_parent_generation_ids = "agento11y.generation.parent_generation_ids"
_span_attr_tag_prefix = "agento11y.tag."
_max_rating_conversation_id_len = 255
_max_rating_id_len = 128
_max_rating_generation_id_len = 255
_max_rating_actor_id_len = 255
_max_rating_source_len = 64
_max_rating_comment_bytes = 4096
_max_rating_metadata_bytes = 16 * 1024

_metric_operation_duration = "gen_ai.client.operation.duration"
_metric_token_usage = "gen_ai.client.token.usage"
_metric_ttft = "gen_ai.client.time_to_first_token"
_metric_tool_calls_per_operation = "gen_ai.client.tool_calls_per_operation"
_metric_attr_token_type = "gen_ai.token.type"
_metric_token_type_input = "input"
_metric_token_type_output = "output"
# Marks token-usage telemetry (metric series and generation spans) whose input
# already follows the OTel GenAI contract: input_tokens includes both cache
# buckets. Absence means provider-raw or legacy telemetry.
_attr_token_semantics = "gen_ai.token.semantics"
_token_semantics_inclusive = "inclusive"
_metric_token_type_cache_read = "cache_read"
_metric_token_type_cache_write = "cache_write"
_metric_token_type_reasoning = "reasoning"

_DURATION_BUCKETS_SECONDS: tuple[float, ...] = (
    0.01,
    0.02,
    0.04,
    0.08,
    0.16,
    0.32,
    0.64,
    1.28,
    2.56,
    5.12,
    10.24,
    20.48,
    40.96,
    81.92,
)

_TOKEN_USAGE_BUCKETS: tuple[float, ...] = (
    1,
    4,
    16,
    64,
    256,
    1024,
    4096,
    16384,
    65536,
    262144,
    1048576,
    4194304,
    16777216,
    67108864,
)

_status_code_pattern = re.compile(r"\b([1-5][0-9][0-9])\b")
_instrumentation_name = "github.com/grafana/sigil/sdks/python"
_sdk_name = "sdk-python"

# Generation metadata keys for cache diagnostics.
CACHE_DIAGNOSTICS_MISS_REASON_KEY = "agento11y.cache_diagnostics.miss_reason"
CACHE_DIAGNOSTICS_MISSED_INPUT_TOKENS_KEY = "agento11y.cache_diagnostics.missed_input_tokens"
CACHE_DIAGNOSTICS_PREVIOUS_MESSAGE_ID_KEY = "agento11y.cache_diagnostics.previous_message_id"
_default_embedding_operation_name = "embeddings"
_metadata_user_id_key = "agento11y.user.id"
_metadata_legacy_user_id_key = "user.id"


def _resolve_content_capture_mode(override: ContentCaptureMode, fallback: ContentCaptureMode) -> ContentCaptureMode:
    """Returns the effective mode from an override and a fallback. DEFAULT falls through."""
    if override != ContentCaptureMode.DEFAULT:
        return override
    return fallback


def _resolve_client_content_capture_mode(mode: ContentCaptureMode) -> ContentCaptureMode:
    """Resolves client-level mode. DEFAULT → NO_TOOL_CONTENT for backward compat."""
    if mode == ContentCaptureMode.DEFAULT:
        return ContentCaptureMode.NO_TOOL_CONTENT
    return mode


def _call_content_capture_resolver(
    resolver: Callable | None,
    metadata: dict[str, Any] | None,
    logger: logging.Logger | None = None,
) -> ContentCaptureMode:
    """Invokes resolver callback safely. Returns DEFAULT when None. Exceptions → METADATA_ONLY."""
    if resolver is None:
        return ContentCaptureMode.DEFAULT
    try:
        result = resolver(metadata)
        if not isinstance(result, ContentCaptureMode):
            if logger is not None:
                logger.warning(
                    "agento11y: content capture resolver returned %s instead of ContentCaptureMode, "
                    "falling back to METADATA_ONLY",
                    type(result).__name__,
                )
            return ContentCaptureMode.METADATA_ONLY
        return result
    except Exception:  # noqa: BLE001
        if logger is not None:
            logger.warning("agento11y: content capture resolver failed, falling back to METADATA_ONLY", exc_info=True)
        return ContentCaptureMode.METADATA_ONLY


def _resolve_tool_content_capture_mode(
    tool_mode: ContentCaptureMode,
    ctx_mode: ContentCaptureMode | None,
    client_default: ContentCaptureMode,
) -> ContentCaptureMode:
    """Resolves the effective content capture mode for a tool execution."""
    resolved = _resolve_client_content_capture_mode(client_default)
    if ctx_mode is not None and ctx_mode != ContentCaptureMode.DEFAULT:
        resolved = ctx_mode
    if tool_mode != ContentCaptureMode.DEFAULT:
        resolved = tool_mode
    return resolved


def _sync_canonical_metadata_mirrors(generation: Generation) -> None:
    """Writes the metadata copies of ``conversation_title`` and ``call_error`` from the fields.

    The copies are written before the sanitizer runs, so after it they must
    follow the sanitized fields; a field the sanitizer cleared drops its copy.
    The Go, .NET and JS SDKs do the same.
    """
    if generation.metadata is None:
        return
    if (generation.conversation_title or "").strip():
        generation.metadata[_span_attr_conversation_title] = generation.conversation_title
    else:
        generation.metadata.pop(_span_attr_conversation_title, None)
    if (generation.call_error or "").strip():
        generation.metadata["call_error"] = generation.call_error
    else:
        generation.metadata.pop("call_error", None)


def _stamp_content_capture_metadata(generation: Generation, mode: ContentCaptureMode) -> None:
    """Sets the content capture mode marker on the generation."""
    generation.metadata[_metadata_key_content_capture_mode] = mode.value


def _strip_content(generation: Generation, error_category: str) -> None:
    """Strips sensitive content from a generation while preserving structure.

    Note: user-provided metadata and tags are NOT stripped. Callers are responsible
    for ensuring these dicts do not contain sensitive content when using MetadataOnly mode.
    """
    generation.system_prompt = ""
    generation.artifacts = []

    if generation.call_error != "":
        generation.call_error = error_category if error_category else "sdk_error"
    generation.metadata.pop("call_error", None)

    generation.conversation_title = ""
    generation.metadata.pop(_span_attr_conversation_title, None)

    for message in generation.input:
        _strip_message_content(message)
    for message in generation.output:
        _strip_message_content(message)
    for tool in generation.tools:
        tool.description = ""
        tool.input_schema_json = b""


def _strip_workflow_step_content(step: WorkflowStep) -> None:
    """Strips the content a workflow step carries under METADATA_ONLY.

    The input and output state hold application data, such as graph messages,
    and the error text can quote them. The error keeps its category so a failed
    step still reads as failed. IDs, links, timing, tags, and metadata stay.
    """
    step.input_state = {}
    step.output_state = {}
    if step.error != "":
        step.error = _error_category_from_exception(step.error, fallback_sdk=True)


def _strip_message_content(message: Message) -> None:
    """Strips all content from message parts (text, thinking, tool call input, tool result)."""
    for part in message.parts:
        part.text = ""
        part.thinking = ""
        if part.tool_call is not None:
            part.tool_call.input_json = b""
        if part.tool_result is not None:
            part.tool_result.content = ""
            part.tool_result.content_json = b""


def _serialize_tool_result_payload(value: Any) -> tuple[str, bytes]:
    if value is None:
        return "", b""
    if isinstance(value, str):
        return value, b""
    if isinstance(value, (bytes, bytearray)):
        b = bytes(value)
        return "", b if b else b""
    try:
        return "", json.dumps(value, default=str).encode("utf-8")
    except (TypeError, ValueError):
        return str(value), b""


def _build_tool_result_message(
    tool_name: str,
    tool_call_id: str,
    result: Any,
    *,
    is_error: bool,
    error_message: str = "",
) -> Message:
    if is_error:
        tr = ToolResult(
            tool_call_id=tool_call_id,
            name=tool_name,
            content=error_message,
            is_error=True,
        )
    else:
        content, content_json = _serialize_tool_result_payload(result)
        tr = ToolResult(
            tool_call_id=tool_call_id,
            name=tool_name,
            content=content,
            content_json=content_json,
        )
    return Message(role=MessageRole.TOOL, name=tool_name, parts=[tool_result_part(tr)])


class Client:
    """agento11y client that records generations, tool spans, and exports in background."""

    def __init__(self, config: ClientConfig | None = None) -> None:
        self._config = resolve_config(config)
        self._logger = self._config.logger
        self._now = self._config.now
        self._sleep = self._config.sleep

        self._pending_generations: list[Generation] = []
        self._pending_workflow_steps: list[WorkflowStep] = []
        self._pending_lock = threading.Lock()
        self._flush_lock = threading.Lock()
        self._unreported_export_error: Exception | None = None
        self._flush_thread_lock = threading.Lock()
        self._flush_thread: threading.Thread | None = None

        self._shutdown_lock = threading.Lock()
        self._shutting_down = False
        self._pre_flush_hooks: list[Callable[[], None]] = []
        self._pre_flush_hooks_lock = threading.Lock()
        self._closed = False

        self._otel_handler = None
        protocol = self._config.generation_export.protocol.strip().lower()
        self._generation_exporter = self._config.generation_exporter
        if protocol == "otel":
            if self._generation_exporter is not None:
                raise ValueError("agento11y: protocol='otel' conflicts with generation_exporter")
            from .otel_export import build_otel_handler

            self._otel_handler = build_otel_handler(self._config)
        elif self._generation_exporter is None:
            if protocol == "http":
                self._generation_exporter = HTTPGenerationExporter(
                    endpoint=self._config.generation_export.endpoint,
                    headers=self._config.generation_export.headers,
                    timeout=self._config.generation_export.export_timeout,
                )
            elif protocol == "grpc":
                self._generation_exporter = GRPCGenerationExporter(
                    endpoint=self._config.generation_export.endpoint,
                    headers=self._config.generation_export.headers,
                    insecure=self._config.generation_export.insecure,
                    timeout=self._config.generation_export.export_timeout,
                )
            elif protocol == "none":
                self._generation_exporter = NoopGenerationExporter()
            else:
                raise ValueError(f"unsupported generation export protocol {self._config.generation_export.protocol!r}")

        self._tracer = (
            self._config.tracer
            if self._config.tracer is not None
            else trace.get_tracer(_instrumentation_name, tracer_provider=self._config.tracer_provider)
        )
        if (
            (self._otel_handler is not None or self._config.meter is None)
            and self._config.meter_provider is None
            and _global_meter_provider_is_proxy()
        ):
            if self._otel_handler is not None:
                self._log_warn(
                    "OTel metrics are not configured: register a global MeterProvider or pass one to "
                    "ClientConfig(meter_provider=...). ClientConfig(meter=...) does not configure generation "
                    "metrics with protocol='otel'. Generation export can still work, but token usage, cost, "
                    "and latency metrics will be missing."
                )
            else:
                self._log_warn(
                    "OTel metrics are not configured: register a MeterProvider and pass its meter to "
                    "ClientConfig(meter=...). Generation export can still work, but token usage, cost, "
                    "and latency metrics will be missing."
                )
        self._meter = (
            self._config.meter
            if self._config.meter is not None
            else metrics.get_meter(_instrumentation_name, meter_provider=self._config.meter_provider)
        )

        self._operation_duration_histogram: Histogram = self._meter.create_histogram(
            _metric_operation_duration,
            description="GenAI operation duration.",
            unit="s",
            explicit_bucket_boundaries_advisory=_DURATION_BUCKETS_SECONDS,
        )
        self._token_usage_histogram: Histogram = self._meter.create_histogram(
            _metric_token_usage,
            description="Number of input and output tokens used.",
            unit="{token}",
            explicit_bucket_boundaries_advisory=_TOKEN_USAGE_BUCKETS,
        )
        self._ttft_histogram: Histogram = self._meter.create_histogram(
            _metric_ttft,
            unit="s",
            explicit_bucket_boundaries_advisory=_DURATION_BUCKETS_SECONDS,
        )
        self._tool_calls_histogram: Histogram = self._meter.create_histogram(
            _metric_tool_calls_per_operation, unit="count"
        )
        from .decision import (
            DECISION_PROBABILITY_BUCKETS,
            METRIC_DECISION_ANSWER_PROBABILITY,
            METRIC_DECISION_ANSWERS,
            METRIC_DECISION_OUTCOMES,
        )

        self._decision_answers_counter = self._meter.create_counter(
            METRIC_DECISION_ANSWERS,
            unit="{answer}",
            description="Decision answers by question and low-cardinality answer label.",
        )
        self._decision_probability_histogram: Histogram = self._meter.create_histogram(
            METRIC_DECISION_ANSWER_PROBABILITY,
            unit="1",
            description="Probability of each decision answer.",
            explicit_bucket_boundaries_advisory=DECISION_PROBABILITY_BUCKETS,
        )
        self._decision_outcomes_counter = self._meter.create_counter(
            METRIC_DECISION_OUTCOMES,
            unit="{outcome}",
            description="Decision outcomes, from decision spans and outcome spans.",
        )

        if self._otel_handler is not None:
            from .otel_export import SCHEMA_URL

            generation_meter = metrics.get_meter(
                _instrumentation_name,
                "",
                meter_provider=self._config.meter_provider,
                schema_url=SCHEMA_URL,
            )
            self._otel_token_usage_histogram = generation_meter.create_histogram(
                _metric_token_usage,
                description="Number of input and output tokens used by GenAI clients",
                unit="{token}",
                explicit_bucket_boundaries_advisory=_TOKEN_USAGE_BUCKETS,
            )
            self._otel_ttft_histogram = generation_meter.create_histogram(
                _metric_ttft,
                unit="s",
                explicit_bucket_boundaries_advisory=_DURATION_BUCKETS_SECONDS,
            )
            self._otel_tool_calls_histogram = generation_meter.create_histogram(
                _metric_tool_calls_per_operation, unit="count"
            )

        self._timer_stop = threading.Event()
        self._timer_thread: threading.Thread | None = None
        flush_interval_s = self._config.generation_export.flush_interval.total_seconds()
        if flush_interval_s > 0 and self._otel_handler is None:
            self._timer_thread = threading.Thread(target=self._run_flush_timer, daemon=True)
            self._timer_thread.start()

    def start_generation(self, start: GenerationStart) -> GenerationRecorder:
        """Starts a non-stream generation recorder."""

        return self._start_generation(start=start, default_mode=GenerationMode.SYNC)

    def start_streaming_generation(self, start: GenerationStart) -> GenerationRecorder:
        """Starts a stream generation recorder."""

        return self._start_generation(start=start, default_mode=GenerationMode.STREAM)

    def start_embedding(self, start: EmbeddingStart) -> EmbeddingRecorder:
        """Starts an embedding recorder."""

        self._assert_open()

        seed = copy.deepcopy(start)
        if seed.agent_name == "":
            agent_name = agent_name_from_context() or ""
            seed.agent_name = agent_name
        if seed.agent_name == "" and self._config.agent_name:
            seed.agent_name = self._config.agent_name
        if seed.agent_version == "":
            agent_version = agent_version_from_context() or ""
            seed.agent_version = agent_version
        if seed.agent_version == "" and self._config.agent_version:
            seed.agent_version = self._config.agent_version

        started_at = _to_utc(seed.started_at) if seed.started_at is not None else _to_utc(self._now())
        seed.started_at = started_at

        # Resolve the effective content capture mode so a per-call resolver
        # can hide ``gen_ai.embeddings.input_texts`` at the span layer.
        # Embeddings gate on client config + resolver only.
        # ``with_content_capture_mode`` is intentionally NOT consulted here:
        # embeddings have no per-call mode override in Go/Java/JS/.NET, and
        # Python keeps the same shape. Generations and tools still honor
        # ``with_content_capture_mode`` (see ``_start_generation`` and
        # ``start_tool_execution``).
        resolver_mode = _call_content_capture_resolver(
            self._config.content_capture_resolver, seed.metadata, self._config.logger
        )
        embedding_mode = _resolve_client_content_capture_mode(
            _resolve_content_capture_mode(resolver_mode, self._config.content_capture)
        )

        embedding_mode = self._resolve_otel_capture_mode(embedding_mode)
        span = self._tracer.start_span(
            _embedding_span_name(seed.model.name),
            kind=SpanKind.CLIENT,
            start_time=_datetime_to_ns(started_at),
        )
        _set_embedding_start_span_attributes(span, seed)
        self._set_client_tag_attributes(span)

        return EmbeddingRecorder(
            client=self,
            seed=seed,
            span=span,
            started_at=started_at,
            _content_capture_mode=embedding_mode,
        )

    def start_decision(self, start: DecisionStart) -> DecisionRecorder:
        """Starts an experimental decision span.

        Raises :class:`ExperimentalFeatureDisabledError` unless
        ``AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES`` is set. Invalid input never
        raises: the SDK drops the invalid part, records
        ``error.type=decision_invalid``, and reports the problem through
        ``DecisionRecorder.error`` after ``end()``. Use the recorder as a context
        manager so a fallback generation becomes a child span.
        """

        from .decision import _start_decision

        return _start_decision(self, start)

    def record_decision_outcome(self, outcome: DecisionOutcome) -> DecisionValidationError | None:
        """Records a zero-duration decision outcome span and counts the outcome.

        Returns a :class:`DecisionValidationError` and records nothing when the
        outcome is invalid. Raises :class:`ExperimentalFeatureDisabledError`
        unless experimental features are enabled.
        """

        from .decision import _record_decision_outcome

        return _record_decision_outcome(self, outcome)

    def start_agent_run(self, start: AgentRunStart | None = None) -> AgentRunRecorder:
        """Starts an ``invoke_agent`` span for one agent run.

        Use the recorder as a context manager, so the run's generations and tool executions are
        its children and inherit its agent name, agent version, and conversation ID. The span
        carries no provider, model, or content: Agent Observability does not store it as a
        generation, and records the run's duration as
        ``agento11y_agent_invocation_duration_seconds``. The span sets ``agento11y.record=true``,
        so Grafana Cloud forwards it to Agent Observability.
        """

        from .agent_run import _start_agent_run

        self._assert_open()
        return _start_agent_run(self, start if start is not None else AgentRunStart())

    def start_tool_execution(self, start: ToolExecutionStart) -> ToolExecutionRecorder:
        """Starts a tool execution recorder."""

        self._assert_open()

        seed = copy.deepcopy(start)
        seed.tool_name = seed.tool_name.strip()
        if seed.tool_name == "":
            return NoopToolExecutionRecorder()

        for name in (
            "tool_call_id",
            "tool_type",
            "skill_name",
            "skill_description",
            "skill_source_uri",
            "skill_resource_name",
            "process_executable_name",
            "process_executable_path",
        ):
            setattr(seed, name, getattr(seed, name).strip())
        seed.skill_source_uri = _sanitize_skill_source_uri(seed.skill_source_uri)

        seed.conversation_title = seed.conversation_title.strip()
        if seed.conversation_id == "":
            conversation_id = conversation_id_from_context() or ""
            seed.conversation_id = conversation_id
        if seed.conversation_title == "":
            conversation_title = conversation_title_from_context() or ""
            seed.conversation_title = conversation_title.strip()
        if seed.agent_name == "":
            agent_name = agent_name_from_context() or ""
            seed.agent_name = agent_name
        if seed.agent_name == "" and self._config.agent_name:
            seed.agent_name = self._config.agent_name
        if seed.agent_version == "":
            agent_version = agent_version_from_context() or ""
            seed.agent_version = agent_version
        if seed.agent_version == "" and self._config.agent_version:
            seed.agent_version = self._config.agent_version

        started_at = _to_utc(seed.started_at) if seed.started_at is not None else _to_utc(self._now())
        seed.started_at = started_at

        # Resolve content capture before the span starts so MetadataOnly never
        # attaches sensitive content to live span attributes.
        resolver_mode = _call_content_capture_resolver(self._config.content_capture_resolver, {}, self._config.logger)
        effective_client_default = _resolve_content_capture_mode(resolver_mode, self._config.content_capture)
        ctx_mode = content_capture_mode_from_context()
        tool_mode = self._resolve_otel_capture_mode(
            _resolve_tool_content_capture_mode(seed.content_capture, ctx_mode, effective_client_default)
        )

        if tool_mode in (
            ContentCaptureMode.METADATA_ONLY,
            ContentCaptureMode.FULL_WITH_METADATA_SPANS,
        ):
            # Tools have no separate gRPC export — FULL_WITH_METADATA_SPANS
            # behaves like METADATA_ONLY for tool spans. Drop every
            # content-bearing seed field before the span attributes pass.
            seed.conversation_title = ""
            seed.tool_description = ""
            include_content = False
        elif tool_mode == ContentCaptureMode.FULL:
            include_content = True
        else:
            # NO_TOOL_CONTENT / DEFAULT: honor legacy include_content opt-in.
            include_content = seed.include_content

        if seed.conversation_title and self._has_generation_sanitizer():
            # The sanitizer redacts this title on the generation, so the tool
            # span shows it redacted too.
            sanitized = self._sanitize_tool_span_text(seed, _ToolSpanText(title=seed.conversation_title))
            seed.conversation_title = sanitized.title if sanitized is not None else ""

        span = self._tracer.start_span(
            _tool_span_name(seed),
            kind=SpanKind.INTERNAL,
            start_time=_datetime_to_ns(started_at),
            attributes={
                _span_attr_operation_name: "execute_tool",
                _span_attr_tool_name: seed.tool_name,
                **{
                    key: value
                    for key, value in (
                        (_span_attr_tool_call_id, seed.tool_call_id),
                        (_span_attr_tool_type, seed.tool_type),
                    )
                    if value
                },
                **_tool_skill_process_attributes(seed),
            },
        )
        _set_tool_span_attributes(span, seed)
        if tool_mode not in (ContentCaptureMode.METADATA_ONLY, ContentCaptureMode.FULL_WITH_METADATA_SPANS):
            for key, value in _tool_skill_process_attributes(seed, private=True).items():
                span.set_attribute(key, value)
        self._set_client_tag_attributes(span)

        return ToolExecutionRecorder(
            client=self,
            seed=seed,
            span=span,
            started_at=started_at,
            include_content=include_content,
            _content_capture_mode=tool_mode,
        )

    def execute_tool_calls(
        self,
        messages: Sequence[Message],
        executor: Callable[[str, Any], Any],
        *,
        options: ExecuteToolCallsOptions | None = None,
    ) -> list[Message]:
        """Run each ``tool_call`` part under ``execute_tool`` spans and return tool messages.

        Walks *messages* (typically ``Generation.output``) and, for every
        :class:`~agento11y.models.Part` with ``kind=TOOL_CALL``, calls *executor*
        as ``executor(tool_name, arguments)`` where *arguments* is JSON decoded
        from ``ToolCall.input_json`` (or ``{}`` when empty).

        Returns ``tool`` role :class:`~agento11y.models.Message` values with
        ``tool_result`` parts suitable to append as the next model turn input.

        On executor failure, records :meth:`ToolExecutionRecorder.set_exec_error`
        and emits a ``tool_result`` with ``is_error=True``.

        ``ExecuteToolCallsOptions.tags`` is reserved for forward compatibility and
        is not applied to tool spans in this release.
        """

        self._assert_open()
        opts = options if options is not None else ExecuteToolCallsOptions()
        out: list[Message] = []

        for msg in messages or ():
            for part in getattr(msg, "parts", None) or ():
                if part.kind != PartKind.TOOL_CALL or part.tool_call is None:
                    continue
                tc = part.tool_call
                name = (tc.name or "").strip()
                if name == "":
                    continue
                call_id = (tc.id or "").strip()
                raw_args = tc.input_json or b""
                arguments: Any
                if not raw_args.strip():
                    arguments = {}
                else:
                    try:
                        arguments = json.loads(raw_args.decode("utf-8"))
                    except (json.JSONDecodeError, UnicodeDecodeError):
                        arguments = raw_args.decode("utf-8", errors="replace")

                rec = self.start_tool_execution(
                    ToolExecutionStart(
                        tool_name=name,
                        tool_call_id=call_id,
                        tool_type=opts.tool_type,
                        conversation_id=opts.conversation_id,
                        conversation_title=opts.conversation_title,
                        agent_name=opts.agent_name,
                        agent_version=opts.agent_version,
                        request_model=opts.request_model,
                        request_provider=opts.request_provider,
                        content_capture=opts.content_capture,
                    )
                )
                # Run the executor inside the execute_tool span's context so any spans the
                # executor creates (e.g. downstream RPCs) nest under it rather than becoming
                # flat siblings of it in the trace. NoopToolExecutionRecorder has no span, so
                # fall back to running without an active span in that case. The recorder
                # records the executor's error as the capture mode and the sanitizer allow,
                # so use_span must not record the raw exception and its stacktrace too.
                exec_span = getattr(rec, "span", None)
                try:
                    if exec_span is not None:
                        with use_span(
                            exec_span, end_on_exit=False, record_exception=False, set_status_on_exception=False
                        ):
                            result = executor(name, arguments)
                    else:
                        result = executor(name, arguments)
                    rec.set_result(arguments=arguments, result=result)
                    out.append(_build_tool_result_message(name, call_id, result, is_error=False))
                except Exception as exc:  # noqa: BLE001
                    rec.set_exec_error(exc)
                    out.append(_build_tool_result_message(name, call_id, None, is_error=True, error_message=str(exc)))
                finally:
                    rec.end()

        return out

    @property
    def hooks_config(self) -> HooksConfig:
        """Returns a copy of the resolved hook configuration.

        Adapters that call :meth:`evaluate_hook` behind their own timeout need
        to know the configured fail-open policy so a timeout on their side
        resolves the same way a transport failure does inside the SDK.
        """

        return copy.deepcopy(self._config.hooks)

    def evaluate_hook(
        self,
        request: HookEvaluateRequest,
        *,
        hooks: HooksConfig | None = None,
    ) -> HookEvaluateResponse:
        """Evaluates synchronous hook rules for the given request.

        Use this to enforce preflight (or postflight, when supported) guardrails
        on the LLM call's critical path. The server returns
        ``HookAction.DENY`` to block; callers typically translate that into a
        :class:`agento11y.errors.HookDeniedError`.

        When ``hooks.enabled`` is ``False`` (the default) this short-circuits
        to ``allow``. When ``hooks.fail_open`` is ``True`` (the default),
        transport/decode failures also resolve to ``allow`` so the LLM call
        proceeds; set ``hooks.fail_open=False`` to surface
        :class:`agento11y.errors.HookTransportError` instead.

        ``hooks`` replaces the resolved client configuration for this call only,
        field for field. It is not a partial override: the JS SDK's
        ``evaluateHook(request, hooksConfigOverride)`` merges the fields it is
        given over the client configuration, while this parameter substitutes
        the whole dataclass, so an omitted field falls back to the
        ``HooksConfig`` default rather than the client's value. Build the
        override from :attr:`hooks_config` with :func:`dataclasses.replace` to
        keep every field the caller does not mean to change.

        An adapter that reports the verdict to an external system passes
        ``fail_open=False`` here: an allow the SDK synthesized for a dead
        evaluator is otherwise indistinguishable from a server allow, so the
        adapter would file a failed evaluation as a completed check.
        """

        self._assert_open()
        return _evaluate_hook(
            api_endpoint=self._config.api.endpoint,
            insecure=self._config.generation_export.insecure,
            extra_headers=self._config.generation_export.headers,
            hooks=self._config.hooks if hooks is None else hooks,
            request=request,
        )

    def submit_conversation_rating(
        self,
        conversation_id: str,
        rating: ConversationRatingInput,
    ) -> SubmitConversationRatingResponse:
        """Submits a user-facing conversation rating through Agent Observability HTTP API."""

        self._assert_open()

        normalized_conversation_id = conversation_id.strip()
        if normalized_conversation_id == "":
            raise ValidationError("agento11y conversation rating validation failed: conversation_id is required")
        if len(normalized_conversation_id) > _max_rating_conversation_id_len:
            raise ValidationError("agento11y conversation rating validation failed: conversation_id is too long")

        resolver_mode = _call_content_capture_resolver(
            self._config.content_capture_resolver, rating.metadata, self._config.logger
        )
        effective_mode = _resolve_content_capture_mode(
            resolver_mode, _resolve_client_content_capture_mode(self._config.content_capture)
        )
        if effective_mode == ContentCaptureMode.METADATA_ONLY:
            rating = replace(rating, comment="")

        normalized_rating = _normalize_conversation_rating_input(rating)
        endpoint = _conversation_rating_endpoint(
            self._config.api.endpoint,
            self._config.generation_export.insecure,
            normalized_conversation_id,
        )

        payload = {
            "rating_id": normalized_rating.rating_id,
            "rating": normalized_rating.rating.value,
        }
        if normalized_rating.comment != "":
            payload["comment"] = normalized_rating.comment
        if normalized_rating.metadata:
            payload["metadata"] = normalized_rating.metadata
        if normalized_rating.generation_id != "":
            payload["generation_id"] = normalized_rating.generation_id
        if normalized_rating.rater_id != "":
            payload["rater_id"] = normalized_rating.rater_id
        if normalized_rating.source != "":
            payload["source"] = normalized_rating.source

        body = json.dumps(payload).encode("utf-8")
        req = urllib_request.Request(
            endpoint,
            data=body,
            method="POST",
            headers={
                "Content-Type": "application/json",
                **self._config.generation_export.headers,
            },
        )

        raw: bytes
        status: int
        try:
            with urllib_request.urlopen(req, timeout=10) as response:
                status = response.getcode()
                raw = response.read()
        except urllib_error.HTTPError as exc:
            raw_error = exc.read().decode("utf-8", errors="replace").strip()
            if exc.code == 400:
                raise ValidationError(
                    f"agento11y conversation rating validation failed: {_rating_error_text(raw_error, exc.code)}"
                ) from exc
            if exc.code == 409:
                raise RatingConflictError(
                    f"agento11y conversation rating conflict: {_rating_error_text(raw_error, exc.code)}"
                ) from exc
            msg = _rating_error_text(raw_error, exc.code)
            raise RatingTransportError(
                f"agento11y conversation rating transport failed: status {exc.code}: {msg}"
            ) from exc
        except Exception as exc:  # noqa: BLE001
            raise RatingTransportError(f"agento11y conversation rating transport failed: {exc}") from exc

        if status < 200 or status >= 300:
            decoded = raw.decode("utf-8", errors="replace").strip()
            raise RatingTransportError(
                f"agento11y conversation rating transport failed: "
                f"status {status}: {_rating_error_text(decoded, status)}"
            )

        try:
            parsed = json.loads(raw.decode("utf-8"))
        except Exception as exc:  # noqa: BLE001
            raise RatingTransportError(
                f"agento11y conversation rating transport failed: invalid JSON response: {exc}"
            ) from exc

        return _parse_submit_conversation_rating_response(parsed)

    def list_collection_members(self, collection_id: str) -> list[dict[str, Any]]:
        """Lists the saved conversations belonging to an eval collection.

        Uses the configured Agent Observability API endpoint and auth headers. Returns
        raw member dicts (``saved_id``, ``conversation_id``, ``name``, ...).
        """

        self._assert_open()
        return _conversations.list_collection_members(
            **self._api_args(),
            collection_id=collection_id,
            retry=self._api_retry_policy(),
        )

    def get_conversation(self, conversation_id: str) -> dict[str, Any]:
        """Fetches a single conversation (with its generations) by id.

        Uses the configured Agent Observability API endpoint and auth headers. Returns
        the raw conversation dict.
        """

        self._assert_open()
        return _conversations.get_conversation(
            **self._api_args(),
            conversation_id=conversation_id,
            retry=self._api_retry_policy(),
        )

    def _api_args(self, *, include_path_prefix: bool = True) -> dict[str, Any]:
        """Connection args for Agent Observability HTTP helper APIs."""

        headers = dict(self._config.generation_export.headers)
        actor = (self._config.ingest_actor or "").strip()
        if actor:
            headers[_experiments_transport.INGEST_ACTOR_HEADER] = actor
        args: dict[str, Any] = {
            "api_endpoint": self._config.api.endpoint,
            "insecure": bool(self._config.generation_export.insecure),
            "headers": headers,
        }
        if include_path_prefix:
            args["path_prefix"] = "/api/v1"
        return args

    def _api_retry_policy(self) -> _experiments_transport.RetryPolicy:
        export = self._config.generation_export
        return _experiments_transport.RetryPolicy(
            max_retries=max(export.max_retries, 0),
            initial_backoff=max(export.initial_backoff.total_seconds(), 0.0),
            max_backoff=max(export.max_backoff.total_seconds(), 0.0),
        )

    def flush(self) -> None:
        """Flushes queued generations and raises export failures since the last flush.

        With native export, a rejected generation or failed export raises
        ``ExportFlushError`` (or the exporter's error). A generation the server
        already stored, for example after a retry, is not a failure; rejected
        workflow steps are logged without failing the flush. A failure
        from a background flush is raised once by the next explicit flush as an
        ``ExportFlushError`` that says so, even though that batch already left
        the queue; a later successful flush does not restore lost records.

        OTel requires an explicit tracer_provider with force_flush() and flushes
        traces only. Success confirms local processor completion, not backend acceptance.
        """

        if self._shutting_down:
            raise ClientShutdownError("agento11y: client is shutting down")
        self._run_pre_flush_hooks()
        self._flush_internal(report_background_errors=True)

    def add_pre_flush_hook(self, hook: Callable[[], None]) -> None:
        """Registers a callable that :meth:`flush` and :meth:`shutdown` run first.

        For adapters whose framework records generations later, on its own
        threads or queues: the hook waits for that pending work, so a flush or
        shutdown straight after a call still exports its generation. The client
        stays open while hooks run. Registering the same hook twice has no
        effect, and a hook that raises is logged and skipped.
        """

        with self._pre_flush_hooks_lock:
            if hook not in self._pre_flush_hooks:
                self._pre_flush_hooks.append(hook)

    def _run_pre_flush_hooks(self) -> None:
        with self._pre_flush_hooks_lock:
            hooks = list(self._pre_flush_hooks)
        for hook in hooks:
            try:
                hook()
            except Exception as exc:  # noqa: BLE001
                self._log_warn("agento11y pre-flush hook failed", exc)

    def shutdown(self) -> None:
        """Flushes pending data and shuts down exporters with native export.

        Hooks from :meth:`add_pre_flush_hook` run before the client stops
        accepting generations. OTel attempts a trace flush and closes the SDK
        client without flushing metrics or shutting down application providers.
        """

        if not self._closed and not self._shutting_down:
            self._run_pre_flush_hooks()
        with self._shutdown_lock:
            if self._closed:
                return
            self._shutting_down = True

            self._timer_stop.set()
            if self._timer_thread is not None:
                self._timer_thread.join(timeout=2)

            try:
                self._flush_internal()
            except Exception as exc:  # noqa: BLE001
                self._log_warn("agento11y generation export flush on shutdown failed", exc)

            try:
                shutdown_fn = getattr(self._generation_exporter, "shutdown", None)
                if callable(shutdown_fn):
                    shutdown_fn()
            except Exception as exc:  # noqa: BLE001
                self._log_warn("agento11y generation exporter shutdown failed", exc)

            self._closed = True

    def _resolve_otel_capture_mode(self, mode: ContentCaptureMode) -> ContentCaptureMode:
        if self._otel_handler is not None and mode == ContentCaptureMode.FULL_WITH_METADATA_SPANS:
            return ContentCaptureMode.FULL
        return mode

    def _start_generation(self, start: GenerationStart, default_mode: GenerationMode) -> GenerationRecorder:
        self._assert_open()

        seed = copy.deepcopy(start)
        if seed.mode is None:
            seed.mode = default_mode
        if seed.operation_name == "":
            seed.operation_name = _default_operation_name(seed.mode)

        seed.conversation_title = seed.conversation_title.strip()
        seed.user_id = seed.user_id.strip()
        if seed.conversation_id == "":
            seed.conversation_id = conversation_id_from_context() or ""
        if seed.conversation_title == "":
            seed.conversation_title = (conversation_title_from_context() or "").strip()
        if seed.user_id == "":
            seed.user_id = (user_id_from_context() or "").strip()
        if seed.user_id == "" and self._config.user_id:
            seed.user_id = self._config.user_id
        if seed.agent_name == "":
            seed.agent_name = agent_name_from_context() or ""
        if seed.agent_name == "" and self._config.agent_name:
            seed.agent_name = self._config.agent_name
        if seed.agent_version == "":
            seed.agent_version = agent_version_from_context() or ""
        if seed.agent_version == "" and self._config.agent_version:
            seed.agent_version = self._config.agent_version
        if self._config.tags:
            merged: dict[str, str] = dict(self._config.tags)
            merged.update(seed.tags)
            seed.tags = merged

        started_at = _to_utc(seed.started_at) if seed.started_at is not None else _to_utc(self._now())
        seed.started_at = started_at

        # Resolve content capture mode before the span starts so MetadataOnly
        # never attaches sensitive content to live span attributes.
        resolver_mode = _call_content_capture_resolver(
            self._config.content_capture_resolver, seed.metadata, self._config.logger
        )
        client_mode = _resolve_client_content_capture_mode(
            _resolve_content_capture_mode(resolver_mode, self._config.content_capture)
        )
        ctx_mode = content_capture_mode_from_context()
        if ctx_mode is not None:
            client_mode = _resolve_content_capture_mode(ctx_mode, client_mode)
        cc_mode = _resolve_content_capture_mode(seed.content_capture, client_mode)
        # FULL_WITH_METADATA_SPANS keeps the proto export full but the OTel
        # span must omit ``agento11y.conversation.title``, so we zero the seed
        # title for the start-span attribute pass (proto payload is unaffected
        # — it is rebuilt from ``seed.conversation_title`` at end-time).
        span_title = (
            ""
            if cc_mode
            in (
                ContentCaptureMode.METADATA_ONLY,
                ContentCaptureMode.FULL_WITH_METADATA_SPANS,
            )
            else seed.conversation_title
        )

        otel_invocation = None
        if self._otel_handler is not None:
            from .otel_export import start_invocation

            otel_invocation = start_invocation(self._otel_handler, seed)
            recorder = GenerationRecorder(
                client=self,
                seed=seed,
                span=otel_invocation.span,
                started_at=started_at,
                _content_capture_mode=self._resolve_otel_capture_mode(cc_mode),
                _otel_invocation=otel_invocation,
            )
            # Keep shared capture context protocol-neutral for native clients.
            _push_capture_mode(id(recorder), cc_mode)
            return recorder

        span = self._tracer.start_span(
            _generation_span_name(seed.operation_name, seed.model.name),
            kind=SpanKind.CLIENT,
            start_time=_datetime_to_ns(started_at),
        )
        _set_generation_span_attributes(
            span,
            Generation(
                id=seed.id,
                conversation_id=seed.conversation_id,
                conversation_title=span_title,
                user_id=seed.user_id,
                agent_name=seed.agent_name,
                agent_version=seed.agent_version,
                mode=seed.mode,
                operation_name=seed.operation_name,
                model=copy.deepcopy(seed.model),
                max_tokens=seed.max_tokens,
                temperature=seed.temperature,
                top_p=seed.top_p,
                tool_choice=seed.tool_choice,
                thinking_enabled=seed.thinking_enabled,
                parent_generation_ids=list(seed.parent_generation_ids),
            ),
        )
        self._set_client_tag_attributes(span)

        recorder = GenerationRecorder(
            client=self,
            seed=seed,
            span=span,
            started_at=started_at,
            _content_capture_mode=cc_mode,
        )
        _push_capture_mode(id(recorder), cc_mode)
        return recorder

    def _check_generation_admission(self, generation: Generation) -> None:
        if self._shutting_down or self._closed:
            raise ClientShutdownError("agento11y: client is shutting down")

        max_payload_bytes = self._config.generation_export.payload_max_bytes
        if max_payload_bytes > 0:
            payload_size = generation_to_proto(generation).ByteSize()
            if payload_size > max_payload_bytes:
                raise EnqueueError(f"generation payload exceeds max bytes ({payload_size} > {max_payload_bytes})")

    def _enqueue_generation(self, generation: Generation) -> None:
        self._check_generation_admission(generation)
        should_trigger_flush = False
        with self._pending_lock:
            if len(self._pending_generations) >= self._config.generation_export.queue_size:
                raise QueueFullError("agento11y: generation queue is full")
            self._pending_generations.append(copy.deepcopy(generation))
            if len(self._pending_generations) >= self._config.generation_export.batch_size:
                should_trigger_flush = True

        if should_trigger_flush:
            self._trigger_async_flush()

    def enqueue_workflow_step(self, step: WorkflowStep) -> None:
        """Enqueues a workflow execution node for background export with native export.

        Raises EnqueueError on an open OTel client.

        The step is normalized the same way generations are: timestamps default
        to the client clock (UTC), client-level ``tags`` are merged in (the
        step's own tags win on conflict), and the step is validated before it is
        queued. This matches the Go and JS SDKs, so an identical input produces
        an identical exported step across languages.

        Under ``ContentCaptureMode.METADATA_ONLY`` the step is exported without
        its ``input_state`` and ``output_state``, and a non-empty ``error`` is
        replaced by its category.

        For framework-driven capture prefer a framework adapter (LangGraph,
        LangChain), which additionally handles step IDs, identity inheritance,
        and ``linked_generation_ids`` for nested generations.
        """
        if self._shutting_down or self._closed:
            raise ClientShutdownError("agento11y: client is shutting down")

        if self._otel_handler is not None:
            raise EnqueueError("agento11y: workflow step export is unsupported with protocol='otel'; use http/grpc")

        # Validate the raw input before defaulting timestamps, matching Go and
        # JS. The completed_at < started_at rule only fires when the caller
        # supplied both; defaulting started_at to now() first would spuriously
        # reject a step for which the caller only provided completed_at.
        normalized = copy.deepcopy(step)
        _validate_workflow_step(normalized)

        normalized.started_at = (
            _to_utc(normalized.started_at) if normalized.started_at is not None else _to_utc(self._now())
        )
        normalized.completed_at = (
            _to_utc(normalized.completed_at) if normalized.completed_at is not None else normalized.started_at
        )
        if self._config.tags:
            merged: dict[str, str] = dict(self._config.tags)
            merged.update(normalized.tags)
            normalized.tags = merged
        # Workflow steps gate on client config + resolver only, like
        # embeddings: Go's EnqueueWorkflowStep takes no context, so
        # ``with_content_capture_mode`` is not consulted here either.
        resolver_mode = _call_content_capture_resolver(
            self._config.content_capture_resolver, normalized.metadata, self._config.logger
        )
        step_mode = _resolve_client_content_capture_mode(
            _resolve_content_capture_mode(resolver_mode, self._config.content_capture)
        )
        if step_mode == ContentCaptureMode.METADATA_ONLY:
            _strip_workflow_step_content(normalized)

        max_payload_bytes = self._config.generation_export.payload_max_bytes
        if max_payload_bytes > 0:
            payload_size = workflow_step_to_proto(normalized).ByteSize()
            if payload_size > max_payload_bytes:
                raise EnqueueError(f"workflow step payload exceeds max bytes ({payload_size} > {max_payload_bytes})")

        should_trigger_flush = False
        with self._pending_lock:
            if len(self._pending_workflow_steps) >= self._config.generation_export.queue_size:
                raise QueueFullError("agento11y: workflow step queue is full")
            self._pending_workflow_steps.append(normalized)
            if len(self._pending_workflow_steps) >= self._config.generation_export.batch_size:
                should_trigger_flush = True
        if should_trigger_flush:
            self._trigger_async_flush()

    def _trigger_async_flush(self) -> None:
        with self._flush_thread_lock:
            if self._flush_thread is not None and self._flush_thread.is_alive():
                return
            self._flush_thread = threading.Thread(target=self._run_async_flush, daemon=True)
            self._flush_thread.start()

    def _run_async_flush(self) -> None:
        try:
            self._flush_internal()
        except Exception:  # noqa: BLE001
            pass

    def _has_generation_sanitizer(self) -> bool:
        return self._config.generation_sanitizer is not None

    def _should_redact_framework_span_errors(
        self, metadata: dict[str, Any], ctx_mode: ContentCaptureMode | None
    ) -> bool:
        """Reports whether a framework chain or retriever span must leave the error text off.

        The mode resolves the way the framework's generations resolve theirs:
        the resolver sees this run's metadata, then the client default
        applies, and ``ctx_mode`` is the ``with_content_capture_mode`` value
        seen when the run started. A generation sanitizer cannot redact a
        chain error, so with one configured the text stays off too.
        """
        resolver_mode = _call_content_capture_resolver(
            self._config.content_capture_resolver, metadata, self._config.logger
        )
        mode = _resolve_client_content_capture_mode(
            _resolve_content_capture_mode(resolver_mode, self._config.content_capture)
        )
        if ctx_mode is not None:
            mode = _resolve_content_capture_mode(ctx_mode, mode)
        mode = self._resolve_otel_capture_mode(mode)
        return (
            mode in (ContentCaptureMode.METADATA_ONLY, ContentCaptureMode.FULL_WITH_METADATA_SPANS)
            or self._has_generation_sanitizer()
        )

    def _sanitize_generation(self, generation: Generation) -> Generation:
        sanitizer = self._config.generation_sanitizer
        if sanitizer is None:
            return generation
        sanitized = sanitizer(copy.deepcopy(generation))
        if sanitized is None:
            raise ValueError("generation sanitizer must return a generation")
        return copy.deepcopy(sanitized)

    def _sanitize_tool_span_text(self, tool: ToolExecutionStart, text: _ToolSpanText) -> _ToolSpanText | None:
        """Runs the generation sanitizer over the text a tool span shows.

        The sanitizer takes a generation, so the text goes where a generation
        holds it: the title in ``conversation_title``, the error in
        ``call_error``, the arguments in a ``tool_call`` part, and the result
        in a ``tool_result`` part. Returns ``None`` when the sanitizer fails,
        so the caller leaves all of this text off the span.
        """
        now = _to_utc(self._now())
        try:
            output: list[Message] = []
            if text.arguments:
                # Raises on a lone surrogate, which fails closed like the rest.
                input_json = text.arguments.encode("utf-8")
                tool_call = ToolCall(name=tool.tool_name, id=tool.tool_call_id, input_json=input_json)
                output.append(Message(role=MessageRole.ASSISTANT, parts=[tool_call_part(tool_call)]))
            if text.result:
                tool_result = ToolResult(tool_call_id=tool.tool_call_id, name=tool.tool_name, content=text.result)
                output.append(Message(role=MessageRole.TOOL, parts=[tool_result_part(tool_result)]))
            sanitized = self._sanitize_generation(
                Generation(
                    id=tool.tool_call_id,
                    conversation_id=tool.conversation_id,
                    conversation_title=text.title,
                    call_error=text.error,
                    agent_name=tool.agent_name,
                    agent_version=tool.agent_version,
                    mode=GenerationMode.SYNC,
                    operation_name="execute_tool",
                    model=ModelRef(provider=tool.request_provider, name=tool.request_model),
                    output=output,
                    started_at=now,
                    completed_at=now,
                )
            )
            arguments: Any = None
            result: Any = None
            for message in sanitized.output:
                for part in message.parts:
                    if part.kind == PartKind.TOOL_CALL:
                        arguments = part.tool_call.input_json if arguments is None else arguments
                    elif part.kind == PartKind.TOOL_RESULT:
                        result = part.tool_result.content if result is None else result
            # Only the fields passed in come back.
            return _ToolSpanText(
                title=_tool_span_text_value(sanitized.conversation_title) if text.title else "",
                arguments=_tool_span_text_value(arguments) if text.arguments else "",
                result=_tool_span_text_value(result) if text.result else "",
                error=_tool_span_text_value(sanitized.call_error) if text.error else "",
            )
        except Exception:  # noqa: BLE001
            if self._config.logger is not None:
                self._config.logger.warning(
                    "agento11y: tool span sanitization failed, leaving its text off the span",
                    exc_info=True,
                )
            return None

    def _flush_internal(self, *, report_background_errors: bool = False) -> None:
        if self._otel_handler is not None:
            provider = self._config.tracer_provider
            force_flush = getattr(provider, "force_flush", None)
            if not callable(force_flush):
                raise FlushNotVerifiableError(
                    "agento11y: OTel flush requires an explicit tracer_provider with force_flush"
                )
            if force_flush() is not True:
                raise ExportFlushError("agento11y: OTel tracer provider did not complete force_flush")
            return
        first_error: Exception | None = None
        prior_error: Exception | None = None
        with self._flush_lock:
            if report_background_errors:
                prior_error = self._unreported_export_error
                self._unreported_export_error = None
            while True:
                with self._pending_lock:
                    has_gens = bool(self._pending_generations)
                    has_wfs = bool(self._pending_workflow_steps)
                    if not has_gens and not has_wfs:
                        break
                    batch_size = self._config.generation_export.batch_size

                    gen_batch: list[Generation] = []
                    if has_gens:
                        gen_batch = self._pending_generations[:batch_size]
                        del self._pending_generations[:batch_size]

                    wf_batch: list[WorkflowStep] = []
                    if has_wfs:
                        wf_batch = self._pending_workflow_steps[:batch_size]
                        del self._pending_workflow_steps[:batch_size]

                if gen_batch:
                    gen_request = ExportGenerationsRequest(generations=gen_batch)
                    try:
                        response = self._export_with_retry(
                            lambda req=gen_request: self._generation_exporter.export_generations(req)
                        )
                        for result in response.results:
                            if not result.accepted and not _is_duplicate_generation_result(result):
                                message = (
                                    f"agento11y generation rejected id={result.generation_id} error={result.error}"
                                )
                                self._log_warn(message)
                                first_error = first_error or ExportFlushError(message)
                    except Exception as exc:  # noqa: BLE001
                        self._log_warn("agento11y generation export failed", exc)
                        first_error = first_error or exc

                if wf_batch:
                    wf_request = ExportWorkflowStepsRequest(workflow_steps=wf_batch)
                    try:
                        wf_response = self._export_with_retry(
                            lambda req=wf_request: self._generation_exporter.export_workflow_steps(req)
                        )
                        for result in wf_response.results:
                            if not result.accepted:
                                # Logged only: grading doesn't read workflow steps, and the server reports
                                # a retried step that already landed as an opaque internal error.
                                self._log_warn(
                                    f"agento11y workflow step rejected id={result.step_id} error={result.error}"
                                )
                    except Exception as exc:  # noqa: BLE001
                        self._log_warn("agento11y workflow step export failed", exc)
                        first_error = first_error or exc

                if first_error is not None:
                    break
            if first_error is not None and not report_background_errors:
                self._unreported_export_error = self._unreported_export_error or first_error

        if prior_error is not None:
            prior_error = _earlier_background_flush_error(prior_error)
        if first_error is not None:
            if prior_error is not None:
                # Chain it so the earlier loss is shown with this failure instead of dropped.
                first_error.__context__ = prior_error
            raise first_error
        if prior_error is not None:
            raise prior_error

    def _export_with_retry(self, send: Callable[[], Any]):
        """Run an export call with the configured exponential backoff retry.

        ``send`` must be a zero-arg callable that performs the exporter call
        and returns the response. Re-raised on the final attempt."""
        attempts = self._config.generation_export.max_retries + 1
        backoff = self._config.generation_export.initial_backoff.total_seconds()
        max_backoff = self._config.generation_export.max_backoff.total_seconds()
        if backoff <= 0:
            backoff = 0.1

        last_error: Exception | None = None
        for attempt in range(attempts):
            try:
                return send()
            except Exception as exc:  # noqa: BLE001
                last_error = exc
                if attempt == attempts - 1:
                    break
                self._sleep(backoff)
                if backoff < max_backoff:
                    backoff *= 2
                    if backoff > max_backoff:
                        backoff = max_backoff

        assert last_error is not None
        raise last_error

    def _run_flush_timer(self) -> None:
        interval = self._config.generation_export.flush_interval.total_seconds()
        while not self._timer_stop.wait(interval):
            self._trigger_async_flush()

    def _assert_open(self) -> None:
        if self._closed:
            raise ClientShutdownError("agento11y: client is shutting down")

    def _log_warn(self, message: str, error: Exception | None = None) -> None:
        if self._logger is None:
            return
        if error is None:
            self._logger.warning(message)
            return
        self._logger.warning("%s: %s", message, error)

    def _client_tag_attributes(self) -> dict[str, str]:
        return _tag_attributes(self._config.tags)

    def _set_client_tag_attributes(self, span: Span) -> None:
        tag_attrs = self._client_tag_attributes()
        if tag_attrs:
            span.set_attributes(tag_attrs)

    def _record_generation_metrics(
        self,
        generation: Generation,
        error_type: str,
        error_category: str,
        first_token_at: datetime | None,
        otel_invocation: InferenceInvocation | None = None,
    ) -> None:
        if otel_invocation is not None:
            attrs = dict(otel_invocation.metric_attributes)
            if generation.response_model:
                attrs[_span_attr_response_model] = generation.response_model
            if error_type:
                attrs[_span_attr_error_type] = error_type
            context = otel_invocation.context
            usage = generation.usage
            for token_type, count in (
                (_metric_token_type_cache_read, usage.cache_read_input_tokens),
                (_metric_token_type_cache_write, usage.cache_write_input_tokens),
                (_metric_token_type_reasoning, usage.reasoning_tokens),
            ):
                if count != 0:
                    self._otel_token_usage_histogram.record(
                        count, attributes={**attrs, _metric_attr_token_type: token_type}, context=context
                    )
            self._otel_tool_calls_histogram.record(
                _count_tool_call_parts(generation.output), attributes=attrs, context=context
            )
            if generation.mode == GenerationMode.STREAM and first_token_at is not None and generation.started_at:
                seconds = (first_token_at - generation.started_at).total_seconds()
                if seconds >= 0:
                    self._otel_ttft_histogram.record(seconds, attributes=attrs, context=context)
            return

        started_at = generation.started_at
        completed_at = generation.completed_at
        if started_at is None or completed_at is None:
            return

        duration_seconds = max((completed_at - started_at).total_seconds(), 0.0)
        identity_attributes = _metric_identity_attributes(
            generation.model.provider,
            generation.model.name,
            generation.agent_name,
            generation.agent_version,
        )
        tag_attributes = self._client_tag_attributes()
        self._operation_duration_histogram.record(
            duration_seconds,
            attributes={
                _span_attr_operation_name: generation.operation_name,
                **identity_attributes,
                **tag_attributes,
                _span_attr_error_type: error_type,
                _span_attr_error_category: error_category,
            },
        )

        usage = generation.usage
        self._record_token_usage(generation, _metric_token_type_input, usage.input_tokens)
        self._record_token_usage(generation, _metric_token_type_output, usage.output_tokens)
        self._record_token_usage(generation, _metric_token_type_cache_read, usage.cache_read_input_tokens)
        self._record_token_usage(generation, _metric_token_type_cache_write, usage.cache_write_input_tokens)
        self._record_token_usage(generation, _metric_token_type_reasoning, usage.reasoning_tokens)

        self._tool_calls_histogram.record(
            _count_tool_call_parts(generation.output),
            attributes={
                **identity_attributes,
                **tag_attributes,
            },
        )

        if generation.operation_name == _default_operation_name(GenerationMode.STREAM) and first_token_at is not None:
            ttft_seconds = (first_token_at - started_at).total_seconds()
            if ttft_seconds >= 0:
                self._ttft_histogram.record(
                    ttft_seconds,
                    attributes={
                        **identity_attributes,
                        **tag_attributes,
                    },
                )

    def _record_embedding_metrics(
        self,
        seed: EmbeddingStart,
        result: EmbeddingResult,
        started_at: datetime,
        completed_at: datetime,
        error_type: str,
        error_category: str,
    ) -> None:
        duration_seconds = max((completed_at - started_at).total_seconds(), 0.0)
        identity_attributes = _metric_identity_attributes(
            seed.model.provider,
            seed.model.name,
            seed.agent_name,
            seed.agent_version,
        )
        tag_attributes = self._client_tag_attributes()
        self._operation_duration_histogram.record(
            duration_seconds,
            attributes={
                _span_attr_operation_name: _default_embedding_operation_name,
                **identity_attributes,
                **tag_attributes,
                _span_attr_error_type: error_type,
                _span_attr_error_category: error_category,
            },
        )

        if result.input_tokens != 0:
            self._token_usage_histogram.record(
                result.input_tokens,
                attributes={
                    _span_attr_operation_name: _default_embedding_operation_name,
                    **identity_attributes,
                    **tag_attributes,
                    _metric_attr_token_type: _metric_token_type_input,
                },
            )

    def _record_token_usage(self, generation: Generation, token_type: str, value: int) -> None:
        if value == 0:
            return
        attributes = {
            _span_attr_operation_name: generation.operation_name,
            **_metric_identity_attributes(
                generation.model.provider,
                generation.model.name,
                generation.agent_name,
                generation.agent_version,
            ),
            **self._client_tag_attributes(),
            _metric_attr_token_type: token_type,
        }
        if generation.usage.input_semantics == TokenInputSemantics.INCLUSIVE:
            attributes[_attr_token_semantics] = _token_semantics_inclusive
        self._token_usage_histogram.record(value, attributes=attributes)

    def _record_tool_execution_metrics(
        self,
        seed: ToolExecutionStart,
        started_at: datetime,
        completed_at: datetime,
        final_error: Exception | None,
    ) -> None:
        duration_seconds = max((completed_at - started_at).total_seconds(), 0.0)
        error_type = ""
        error_category = ""
        if final_error is not None:
            error_type = "tool_execution_error"
            error_category = _error_category_from_exception(final_error, fallback_sdk=True)

        tool_attributes = {}
        if seed.execution_kind in (
            ToolExecutionKind.LOAD_SKILL,
            ToolExecutionKind.READ_SKILL_RESOURCE,
            ToolExecutionKind.COMMAND,
        ):
            tool_attributes["agento11y.tool.execution.kind"] = ToolExecutionKind(seed.execution_kind).value
            if skill_name := seed.skill_name.strip():
                tool_attributes["gen_ai.skill.name"] = skill_name

        self._operation_duration_histogram.record(
            duration_seconds,
            attributes={
                _span_attr_operation_name: "execute_tool",
                _span_attr_tool_name: seed.tool_name.strip(),
                **tool_attributes,
                **_metric_identity_attributes(
                    seed.request_provider,
                    seed.request_model,
                    seed.agent_name,
                    seed.agent_version,
                ),
                **self._client_tag_attributes(),
                _span_attr_error_type: error_type,
                _span_attr_error_category: error_category,
            },
        )


@dataclass(slots=True)
class GenerationRecorder:
    """Recorder for one generation lifecycle."""

    client: Client
    seed: GenerationStart
    span: Span
    started_at: datetime

    _content_capture_mode: ContentCaptureMode = ContentCaptureMode.NO_TOOL_CONTENT
    _otel_invocation: InferenceInvocation | None = field(default=None, repr=False)
    _otel_finished: bool = field(default=False, init=False, repr=False)
    _lock: threading.Lock = field(default_factory=threading.Lock, init=False, repr=False)
    _ended: bool = False
    _call_error: Exception | None = None
    _mapping_error: Exception | None = None
    _result: Generation | None = None
    _last_generation: Generation | None = None
    _final_error: Exception | None = None
    _first_token_at: datetime | None = None
    _extra_metadata: dict[str, Any] | None = field(default=None, repr=False)

    def __enter__(self) -> GenerationRecorder:
        return self

    def __exit__(self, exc_type, exc, _tb) -> bool:
        if exc is not None and self._call_error is None:
            self.set_call_error(exc)
        self.end()
        return False

    def set_call_error(self, error: Exception) -> None:
        """Records provider/runtime call error on this generation."""

        if error is None:
            return
        with self._lock:
            self._call_error = error

    def set_result(
        self, generation: Generation | None = None, mapping_error: Exception | None = None, **kwargs: Any
    ) -> None:
        """Stores mapped generation result and optional mapping error."""

        if generation is None:
            generation = Generation(**kwargs)
        elif kwargs:
            raise ValueError("set_result accepts either a generation object or keyword fields")

        with self._lock:
            self._result = copy.deepcopy(generation)
            if mapping_error is not None:
                self._mapping_error = mapping_error

    def set_first_token_at(self, first_token_at: datetime) -> None:
        """Records when the first streaming token/chunk arrived."""

        if first_token_at is None:
            return
        with self._lock:
            self._first_token_at = _to_utc(first_token_at)

    def set_cache_diagnostics(
        self,
        miss_reason: str,
        *,
        missed_input_tokens: int | None = None,
        previous_message_id: str | None = None,
    ) -> None:
        """Attach Anthropic-style cache diagnostic metadata before ``end()``."""

        miss_reason = (miss_reason or "").strip()
        if not miss_reason:
            return
        with self._lock:
            if self._ended:
                return
            if self._extra_metadata is None:
                self._extra_metadata = {}
            self._extra_metadata.pop(CACHE_DIAGNOSTICS_MISSED_INPUT_TOKENS_KEY, None)
            self._extra_metadata.pop(CACHE_DIAGNOSTICS_PREVIOUS_MESSAGE_ID_KEY, None)
            self._extra_metadata[CACHE_DIAGNOSTICS_MISS_REASON_KEY] = miss_reason
            if missed_input_tokens is not None:
                self._extra_metadata[CACHE_DIAGNOSTICS_MISSED_INPUT_TOKENS_KEY] = str(int(missed_input_tokens))
            prev = (previous_message_id or "").strip()
            if prev:
                self._extra_metadata[CACHE_DIAGNOSTICS_PREVIOUS_MESSAGE_ID_KEY] = prev

    def end(self) -> None:
        """Finalizes the span and queues generation export with native export.

        OTel completes the invocation without a native queue. Safe to call multiple times.
        """

        with self._lock:
            if self._ended:
                return
            self._ended = True
            call_error = self._call_error
            mapping_error = self._mapping_error
            result = copy.deepcopy(self._result) if self._result is not None else Generation()
            first_token_at = self._first_token_at
            extra_metadata = copy.deepcopy(self._extra_metadata) if self._extra_metadata else None

        try:
            completed_at = _to_utc(self.client._now())
            generation = self._normalize_generation(result, completed_at, call_error, extra_metadata)
            _apply_trace_context_from_span(self.span, generation)

            call_failed = call_error is not None or generation.call_error != ""
            call_category = ""
            if self._otel_invocation is not None and call_failed:
                call_category = _error_category_from_exception(
                    call_error if call_error is not None else generation.call_error, fallback_sdk=True
                )

            effective_content_capture_mode = self._content_capture_mode
            sanitized = False
            _stamp_content_capture_metadata(generation, self._content_capture_mode)
            validation_target = copy.deepcopy(generation)
            if self._content_capture_mode == ContentCaptureMode.METADATA_ONLY:
                error_cat = call_category
                if self._otel_invocation is None:
                    error_cat = _error_category_from_exception(call_error, fallback_sdk=True) if call_error else ""
                _strip_content(generation, error_cat)
            elif self.client._has_generation_sanitizer():
                try:
                    generation = self.client._sanitize_generation(generation)
                    # The metadata copies were written before the sanitizer
                    # ran, so a secret it redacted would still go out in them.
                    _sync_canonical_metadata_mirrors(generation)
                    validation_target = copy.deepcopy(generation)
                    sanitized = True
                except Exception:  # noqa: BLE001
                    effective_content_capture_mode = ContentCaptureMode.METADATA_ONLY
                    error_cat = call_category
                    if self._otel_invocation is None:
                        error_cat = _error_category_from_exception(call_error, fallback_sdk=True) if call_error else ""
                    _strip_content(generation, error_cat)
                    _stamp_content_capture_metadata(generation, effective_content_capture_mode)
                    if self.client._config.logger is not None:
                        self.client._config.logger.warning(
                            "agento11y: generation sanitization failed, falling back to metadata_only",
                            exc_info=True,
                        )

            if self._otel_invocation is not None:
                self._end_otel_generation(
                    generation,
                    validation_target,
                    call_failed,
                    call_category,
                    mapping_error,
                    first_token_at,
                    effective_content_capture_mode,
                )
                return

            self.span.update_name(_generation_span_name(generation.operation_name, generation.model.name))
            # FULL_WITH_METADATA_SPANS: proto export keeps full content, but
            # the span path must drop ``agento11y.conversation.title``. Pass a
            # shallow copy with the title zeroed only for the span emission
            # so the in-memory ``generation`` (the proto payload) stays
            # untouched.
            span_generation = generation
            if self._content_capture_mode == ContentCaptureMode.FULL_WITH_METADATA_SPANS:
                span_generation = replace(generation, conversation_title="")
            _set_generation_span_attributes(self.span, span_generation)
            if (
                effective_content_capture_mode == ContentCaptureMode.METADATA_ONLY
                and self._content_capture_mode
                not in (
                    ContentCaptureMode.METADATA_ONLY,
                    ContentCaptureMode.FULL_WITH_METADATA_SPANS,
                )
            ):
                # Sanitizer fallback path overwrote the title at start time;
                # explicitly clear the span attribute now. Skipped under
                # FULL_WITH_METADATA_SPANS so the start-span omission isn't
                # re-emitted as an empty value (the start span already left
                # the attribute absent).
                self.span.set_attribute(_span_attr_conversation_title, "")
            if (
                sanitized
                and self._content_capture_mode != ContentCaptureMode.FULL_WITH_METADATA_SPANS
                and self.seed.conversation_title.strip()
                and not (generation.conversation_title or "").strip()
            ):
                # The start span published the seed title. A sanitizer that
                # cleared the title must not leave that value on the span.
                self.span.set_attribute(_span_attr_conversation_title, "")

            local_error: Exception | None = None
            try:
                validate_generation(validation_target)
            except Exception as exc:  # noqa: BLE001
                local_error = ValidationError(f"agento11y: generation validation failed: {exc}")

            if local_error is None:
                try:
                    self.client._enqueue_generation(generation)
                except QueueFullError as exc:
                    local_error = exc
                except ClientShutdownError as exc:
                    local_error = exc
                except Exception as exc:  # noqa: BLE001
                    local_error = EnqueueError(f"agento11y: generation enqueue failed: {exc}")

            # Redact span-side error text under both stripped modes. Proto
            # export under FULL_WITH_METADATA_SPANS still gets the raw
            # generation.call_error (set in normalize, untouched by
            # _strip_content which only runs under METADATA_ONLY).
            redact_span_errors = effective_content_capture_mode in (
                ContentCaptureMode.METADATA_ONLY,
                ContentCaptureMode.FULL_WITH_METADATA_SPANS,
            )
            # After a sanitizer the span takes its text, so it cannot show what
            # the sanitizer redacted. A sanitizer that cleared the error leaves
            # the category, so the span still reads as an error.
            span_call_error = str(call_error) if call_error is not None else ""
            if sanitized and call_error is not None:
                if (generation.call_error or "").strip():
                    span_call_error = generation.call_error
                else:
                    span_call_error = _error_category_from_exception(call_error, fallback_sdk=True)

            if not redact_span_errors:
                if call_error is not None and sanitized:
                    # The default stacktrace ends with the raw message and holds
                    # the messages of chained exceptions, which the sanitizer
                    # never saw. Keep the type and the frames only.
                    self.span.record_exception(
                        call_error,
                        attributes={
                            "exception.message": span_call_error,
                            "exception.stacktrace": "".join(traceback.format_tb(call_error.__traceback__)),
                        },
                    )
                elif call_error is not None:
                    self.span.record_exception(call_error)
                if mapping_error is not None:
                    self.span.record_exception(mapping_error)
            # SDK-internal errors (validation/enqueue) contain no user content — always record.
            if local_error is not None:
                self.span.record_exception(local_error)

            error_type = ""
            error_category = ""
            if call_error is not None:
                error_type = "provider_call_error"
                error_category = _error_category_from_exception(call_error, fallback_sdk=True)
                self.span.set_attribute(_span_attr_error_type, error_type)
                self.span.set_attribute(_span_attr_error_category, error_category)
                self.span.set_status(
                    Status(StatusCode.ERROR, error_category if redact_span_errors else span_call_error)
                )
            elif mapping_error is not None:
                error_type = "mapping_error"
                error_category = "sdk_error"
                self.span.set_attribute(_span_attr_error_type, error_type)
                self.span.set_attribute(_span_attr_error_category, error_category)
                self.span.set_status(
                    Status(StatusCode.ERROR, error_category if redact_span_errors else str(mapping_error))
                )
            elif local_error is not None:
                error_type = "validation_error" if isinstance(local_error, ValidationError) else "enqueue_error"
                error_category = "sdk_error"
                self.span.set_attribute(_span_attr_error_type, error_type)
                self.span.set_attribute(_span_attr_error_category, error_category)
                self.span.set_status(
                    Status(StatusCode.ERROR, error_category if redact_span_errors else str(local_error))
                )
            else:
                self.span.set_status(Status(StatusCode.OK))

            with use_span(self.span, end_on_exit=False):
                self.client._record_generation_metrics(generation, error_type, error_category, first_token_at)

            self.span.end(end_time=_datetime_to_ns(generation.completed_at or completed_at))

            with self._lock:
                self._last_generation = copy.deepcopy(generation)
                self._final_error = local_error
        except Exception as exc:  # noqa: BLE001
            if self._otel_invocation is None:
                raise
            local_error = ValidationError("agento11y: generation normalization failed")
            local_error.__cause__ = exc
            self._reject_otel_generation(local_error)
            with self._lock:
                self._final_error = local_error
        finally:
            _pop_capture_mode(id(self))

    def discard(self) -> None:
        """Ends the recorder without recording a generation.

        For a call that turned out not to be one, such as a model request a framework skipped:
        no generation is exported or validated and no metric is recorded. The span ends with OK
        status; with OTel export it carries ``agento11y.record`` ``false``. Safe to call multiple
        times, and `end()` does nothing after it.
        """

        with self._lock:
            if self._ended:
                return
            self._ended = True

        try:
            if self._otel_invocation is not None:
                # InferenceInvocation.stop() would record the duration metric for a call
                # that did not happen. util-genai started this span on the SDK clock, not client._now().
                self._otel_finished = True
                self.span.set_attribute("agento11y.record", "false")
                self.span.set_status(Status(StatusCode.OK))
                self.span.end()
            else:
                self.span.set_status(Status(StatusCode.OK))
                self.span.end(end_time=_datetime_to_ns(_to_utc(self.client._now())))
        finally:
            _pop_capture_mode(id(self))

    def _finish_otel_invocation(self, error_type: str = "", message: str = "") -> None:
        if self._otel_finished:
            return
        self._otel_finished = True
        try:
            if error_type:
                from opentelemetry.util.genai.invocation import Error

                self._otel_invocation.fail(Error(type=error_type, message=message))
            else:
                self._otel_invocation.stop()
        except Exception:  # noqa: BLE001
            # Utility completion ends the span even when telemetry extensions raise;
            # an already published record cannot become a local rejection.
            self.client._logger.warning("agento11y: OTel invocation completion failed; span may already be exported")

    def _reject_otel_generation(self, error: Exception) -> None:
        invocation = self._otel_invocation
        invocation.attributes.clear()
        invocation.attributes.update(
            {
                "agento11y.record": "false",
                _span_attr_operation_name: "agento11y.invalid_generation",
                _span_attr_error_category: "sdk_error",
                "agento11y.export.error": type(error).__name__,
            }
        )
        invocation.metric_attributes[_span_attr_operation_name] = "agento11y.invalid_generation"
        invocation.metric_attributes[_span_attr_error_category] = "sdk_error"
        self.span.update_name("agento11y.invalid_generation")
        self._finish_otel_invocation("sdk_export_error", "sdk_error")

    def _end_otel_generation(
        self,
        generation: Generation,
        validation_target: Generation,
        call_failed: bool,
        category: str,
        mapping_error: Exception | None,
        first_token_at: datetime | None,
        capture_mode: ContentCaptureMode,
    ) -> None:
        from .otel_export import generation_attributes, metric_attributes, operation_name, provider_name

        local_error: Exception | None = None
        attrs = None
        try:
            if mapping_error is not None:
                raise mapping_error
            validate_generation(validation_target)
            attrs = generation_attributes(generation, capture_mode, self.client._config.tags)
        except Exception as exc:  # noqa: BLE001
            local_error = ValidationError("agento11y: OTel generation validation or encoding failed")
            local_error.__cause__ = exc
        if local_error is None:
            try:
                self.client._check_generation_admission(generation)
            except ClientShutdownError as exc:
                local_error = exc
            except Exception as exc:  # noqa: BLE001
                local_error = EnqueueError("agento11y: generation admission failed")
                local_error.__cause__ = exc

        if local_error is not None:
            self._reject_otel_generation(local_error)
        else:
            invocation = self._otel_invocation
            operation = operation_name(generation.operation_name)
            provider = provider_name(generation.model.provider)
            invocation.attributes.update(attrs)
            invocation.metric_attributes.update(
                {
                    _span_attr_operation_name: operation,
                    _span_attr_provider_name: provider,
                    _span_attr_request_model: generation.model.name,
                    **metric_attributes(generation, self.client._config.tags, error_category=category),
                }
            )
            invocation.conversation_id = generation.conversation_id or None
            invocation.response_model_name = generation.response_model or None
            invocation.response_id = generation.response_id or None
            invocation.finish_reasons = [generation.stop_reason] if generation.stop_reason else None
            invocation.input_tokens = generation.usage.input_tokens or None
            invocation.output_tokens = generation.usage.output_tokens or None
            invocation.thinking_tokens = generation.usage.reasoning_tokens or None
            invocation.cache_read_input_tokens = generation.usage.cache_read_input_tokens or None
            invocation.cache_write_input_tokens = generation.usage.cache_write_input_tokens or None
            invocation.temperature = generation.temperature
            invocation.top_p = generation.top_p
            invocation.max_tokens = generation.max_tokens
            if category:
                invocation.attributes[_span_attr_error_category] = category
            self.span.update_name(f"{operation} {generation.model.name}" if generation.model.name else operation)
            self.client._record_generation_metrics(
                generation,
                "provider_call_error" if call_failed else "",
                category,
                first_token_at,
                otel_invocation=invocation,
            )
            message = (
                (generation.call_error or category) if capture_mode != ContentCaptureMode.METADATA_ONLY else category
            )
            self._finish_otel_invocation("provider_call_error" if call_failed else "", message)

        with self._lock:
            self._last_generation = copy.deepcopy(generation)
            self._final_error = local_error

    def err(self) -> Exception | None:
        """Returns local validation/enqueue error after `end()`."""

        with self._lock:
            return self._final_error

    @property
    def last_generation(self) -> Generation | None:
        """Returns the normalized generation payload after end for tests/debug."""

        with self._lock:
            return copy.deepcopy(self._last_generation)

    def _normalize_generation(
        self,
        raw: Generation,
        completed_at: datetime,
        call_error: Exception | None,
        extra_metadata: dict[str, Any] | None = None,
    ) -> Generation:
        generation = copy.deepcopy(raw)

        if generation.id == "":
            generation.id = self.seed.id
        if generation.id == "":
            generation.id = _new_random_id("gen")

        if generation.conversation_id == "":
            generation.conversation_id = self.seed.conversation_id
        if generation.conversation_title == "":
            generation.conversation_title = self.seed.conversation_title
        if generation.user_id == "":
            generation.user_id = self.seed.user_id
        if generation.agent_name == "":
            generation.agent_name = self.seed.agent_name
        if generation.agent_version == "":
            generation.agent_version = self.seed.agent_version

        if generation.mode is None:
            generation.mode = self.seed.mode
        if generation.mode is None:
            generation.mode = GenerationMode.SYNC

        if generation.operation_name == "":
            generation.operation_name = self.seed.operation_name
        if generation.operation_name == "":
            generation.operation_name = _default_operation_name(generation.mode)

        if generation.model.provider == "":
            generation.model.provider = self.seed.model.provider
        if generation.model.name == "":
            generation.model.name = self.seed.model.name

        if generation.system_prompt == "":
            generation.system_prompt = self.seed.system_prompt

        if generation.max_tokens is None:
            generation.max_tokens = self.seed.max_tokens
        if generation.temperature is None:
            generation.temperature = self.seed.temperature
        if generation.top_p is None:
            generation.top_p = self.seed.top_p
        if generation.tool_choice is None:
            generation.tool_choice = self.seed.tool_choice
        if generation.thinking_enabled is None:
            generation.thinking_enabled = self.seed.thinking_enabled

        if len(generation.tools) == 0:
            generation.tools = copy.deepcopy(self.seed.tools)

        if len(generation.parent_generation_ids) == 0:
            generation.parent_generation_ids = list(self.seed.parent_generation_ids)

        if not generation.effective_version.strip():
            generation.effective_version = self.seed.effective_version

        merged_tags = dict(self.seed.tags)
        merged_tags.update(generation.tags)
        generation.tags = merged_tags

        merged_metadata: dict[str, Any] = dict(self.seed.metadata)
        merged_metadata.update(generation.metadata)
        if extra_metadata:
            merged_metadata.update(extra_metadata)
        generation.metadata = merged_metadata

        conversation_title = generation.conversation_title.strip()
        if conversation_title == "":
            conversation_title = _metadata_string_value(generation.metadata, _span_attr_conversation_title) or ""
        generation.conversation_title = conversation_title
        if conversation_title != "":
            generation.metadata[_span_attr_conversation_title] = conversation_title

        user_id = generation.user_id.strip()
        if user_id == "":
            user_id = _metadata_string_value(generation.metadata, _metadata_user_id_key) or ""
        if user_id == "":
            user_id = _metadata_string_value(generation.metadata, _metadata_legacy_user_id_key) or ""
        generation.user_id = user_id
        if user_id != "":
            generation.metadata[_metadata_user_id_key] = user_id

        generation.started_at = _to_utc(generation.started_at) if generation.started_at is not None else self.started_at
        generation.completed_at = (
            _to_utc(generation.completed_at) if generation.completed_at is not None else completed_at
        )

        if call_error is not None:
            if generation.call_error == "":
                generation.call_error = str(call_error)
            generation.metadata["call_error"] = str(call_error)

        generation.metadata[_span_attr_sdk_name] = _sdk_name
        generation.usage = generation.usage.normalize()
        return generation


@dataclass(slots=True)
class EmbeddingRecorder:
    """Recorder for one embedding lifecycle."""

    client: Client
    seed: EmbeddingStart
    span: Span
    started_at: datetime
    _content_capture_mode: ContentCaptureMode = ContentCaptureMode.DEFAULT

    _lock: threading.Lock = field(default_factory=threading.Lock, init=False, repr=False)
    _ended: bool = False
    _call_error: Exception | None = None
    _result: EmbeddingResult = field(default_factory=EmbeddingResult)
    _has_result: bool = False
    _final_error: Exception | None = None

    def __enter__(self) -> EmbeddingRecorder:
        return self

    def __exit__(self, exc_type, exc, _tb) -> bool:
        if exc is not None and self._call_error is None:
            self.set_call_error(exc)
        self.end()
        return False

    def set_call_error(self, error: Exception) -> None:
        """Records provider/runtime call error on this embedding lifecycle."""

        if error is None:
            return
        with self._lock:
            self._call_error = error

    def set_result(self, result: EmbeddingResult | None = None, **kwargs: Any) -> None:
        """Stores mapped embedding result payload."""

        payload = EmbeddingResult(**kwargs) if result is None else result
        with self._lock:
            self._result = copy.deepcopy(payload)
            self._has_result = True

    def end(self) -> None:
        """Finalizes embedding span lifecycle. Safe to call multiple times."""

        with self._lock:
            if self._ended:
                return
            self._ended = True
            call_error = self._call_error
            result = copy.deepcopy(self._result)
            has_result = self._has_result

        completed_at = _to_utc(self.client._now())
        self.span.update_name(_embedding_span_name(self.seed.model.name))
        _set_embedding_end_span_attributes(
            self.span,
            result,
            has_result,
            self.client._config.embedding_capture,
            self._content_capture_mode,
        )

        local_error: Exception | None = None
        try:
            validate_embedding_start(self.seed)
        except Exception as exc:  # noqa: BLE001
            local_error = ValidationError(f"agento11y: embedding validation failed: {exc}")

        if local_error is None:
            try:
                validate_embedding_result(result)
            except Exception as exc:  # noqa: BLE001
                local_error = ValidationError(f"agento11y: embedding validation failed: {exc}")

        # Redact span-side error text under both stripped modes. Embeddings
        # have no proto export, so the raw provider error never escapes the
        # span path; matches the generation FULL_WITH_METADATA_SPANS contract.
        redact_span_errors = self._content_capture_mode in (
            ContentCaptureMode.METADATA_ONLY,
            ContentCaptureMode.FULL_WITH_METADATA_SPANS,
        )

        if not redact_span_errors:
            if call_error is not None:
                self.span.record_exception(call_error)
            if local_error is not None:
                self.span.record_exception(local_error)

        error_type = ""
        error_category = ""
        if call_error is not None:
            error_type = "provider_call_error"
            error_category = _error_category_from_exception(call_error, fallback_sdk=True)
            self.span.set_status(Status(StatusCode.ERROR, error_category if redact_span_errors else str(call_error)))
        elif local_error is not None:
            error_type = "validation_error"
            error_category = "sdk_error"
            self.span.set_status(Status(StatusCode.ERROR, error_category if redact_span_errors else str(local_error)))
        else:
            self.span.set_status(Status(StatusCode.OK))

        if error_type != "":
            self.span.set_attribute(_span_attr_error_type, error_type)
            self.span.set_attribute(_span_attr_error_category, error_category)

        with use_span(self.span, end_on_exit=False):
            self.client._record_embedding_metrics(
                self.seed,
                result,
                self.started_at,
                completed_at,
                error_type,
                error_category,
            )
        self.span.end(end_time=_datetime_to_ns(completed_at))

        with self._lock:
            self._final_error = local_error

    def err(self) -> Exception | None:
        """Returns local validation error after `end()`."""

        with self._lock:
            return self._final_error


@dataclass(slots=True)
class ToolExecutionRecorder:
    """Recorder for one tool execution lifecycle."""

    client: Client
    seed: ToolExecutionStart
    span: Span
    started_at: datetime
    include_content: bool
    _content_capture_mode: ContentCaptureMode = ContentCaptureMode.DEFAULT

    _lock: threading.Lock = field(default_factory=threading.Lock, init=False, repr=False)
    _ended: bool = False
    _exec_error: Exception | None = None
    _result: ToolExecutionEnd = field(default_factory=ToolExecutionEnd)
    _has_result: bool = False
    _final_error: Exception | None = None

    def __enter__(self) -> ToolExecutionRecorder:
        return self

    def __exit__(self, exc_type, exc, _tb) -> bool:
        if exc is not None and self._exec_error is None:
            self.set_exec_error(exc)
        self.end()
        return False

    def set_exec_error(self, error: Exception) -> None:
        """Records a tool execution error."""

        if error is None:
            return
        with self._lock:
            self._exec_error = error

    def set_result(self, end: ToolExecutionEnd | None = None, **kwargs: Any) -> None:
        """Stores tool arguments/result payload."""

        payload = copy.deepcopy(ToolExecutionEnd(**kwargs) if end is None else end)
        # Dataclasses are mutable: validate again at the recorder boundary.
        if payload.process_exit_code is not None and (
            isinstance(payload.process_exit_code, bool) or not isinstance(payload.process_exit_code, int)
        ):
            raise ValueError("process_exit_code must be an int or None")
        with self._lock:
            self._result = payload
            self._has_result = True

    def end(self) -> None:
        """Finalizes the execute_tool span. Safe to call multiple times."""

        with self._lock:
            if self._ended:
                return
            self._ended = True
            exec_error = self._exec_error
            result = copy.deepcopy(self._result)

        completed_at = _to_utc(result.completed_at) if result.completed_at is not None else _to_utc(self.client._now())

        self.span.update_name(_tool_span_name(self.seed))
        _set_tool_span_attributes(self.span, self.seed)
        if self.seed.execution_kind == ToolExecutionKind.COMMAND and result.process_exit_code is not None:
            self.span.set_attribute("process.exit.code", result.process_exit_code)

        content_error: Exception | None = None
        arguments = ""
        tool_result = ""
        if self.include_content:
            try:
                arguments = _serialize_tool_content(result.arguments)
            except Exception as exc:  # noqa: BLE001
                content_error = RuntimeError(f"serialize tool arguments: {exc}")

            try:
                tool_result = _serialize_tool_content(result.result)
            except Exception as exc:  # noqa: BLE001
                if content_error is None:
                    content_error = RuntimeError(f"serialize tool result: {exc}")

        final_error: Exception | None = None
        if exec_error is not None and content_error is not None:
            final_error = RuntimeError(f"{exec_error}; {content_error}")
        elif exec_error is not None:
            final_error = exec_error
        elif content_error is not None:
            final_error = content_error

        # Tools have no proto export; under both stripped modes the span
        # must not echo raw provider exception text via record_exception
        # events or the status description.
        redact_span_errors = self._content_capture_mode in (
            ContentCaptureMode.METADATA_ONLY,
            ContentCaptureMode.FULL_WITH_METADATA_SPANS,
        )
        # The sanitizer redacts this text on the generation, so the tool span
        # shows it redacted too. If it fails, the span keeps none of it.
        sanitizing = not redact_span_errors and self.client._has_generation_sanitizer()
        error_text = str(final_error) if final_error is not None else ""
        if sanitizing and (arguments or tool_result or error_text):
            sanitized = self.client._sanitize_tool_span_text(
                self.seed, _ToolSpanText(arguments=arguments, result=tool_result, error=error_text)
            )
            if sanitized is None:
                arguments = tool_result = error_text = ""
                redact_span_errors = True
            else:
                arguments, tool_result, error_text = sanitized.arguments, sanitized.result, sanitized.error

        if arguments != "":
            self.span.set_attribute(_span_attr_tool_call_arguments, arguments)
        if tool_result != "":
            self.span.set_attribute(_span_attr_tool_call_result, tool_result)

        if final_error is not None:
            error_category = _error_category_from_exception(final_error, fallback_sdk=True)
            if redact_span_errors:
                description = error_category
            elif sanitizing:
                # A sanitizer that cleared the error leaves the category, so
                # the span still reads as an error.
                description = error_text or error_category
                # The default stacktrace ends with the raw message and holds
                # the messages of chained exceptions, which the sanitizer
                # never saw. Keep the type and the frames only.
                self.span.record_exception(
                    final_error,
                    attributes={
                        "exception.message": description,
                        "exception.stacktrace": "".join(traceback.format_tb(final_error.__traceback__)),
                    },
                )
            else:
                description = str(final_error)
                self.span.record_exception(final_error)
            self.span.set_attribute(_span_attr_error_type, "tool_execution_error")
            self.span.set_attribute(_span_attr_error_category, error_category)
            self.span.set_status(Status(StatusCode.ERROR, description))
        else:
            self.span.set_status(Status(StatusCode.OK))

        with use_span(self.span, end_on_exit=False):
            self.client._record_tool_execution_metrics(self.seed, self.started_at, completed_at, final_error)

        self.span.end(end_time=_datetime_to_ns(completed_at))

        with self._lock:
            self._final_error = final_error

    def discard(self) -> None:
        """Ends the execute_tool span without recording the execution.

        For a tool call that did not run to a result, such as one a framework skipped or deferred:
        no arguments, result, error, or metric is recorded. The span ends with OK status. Safe to
        call multiple times, and `end()` does nothing after it.
        """

        with self._lock:
            if self._ended:
                return
            self._ended = True

        self.span.set_status(Status(StatusCode.OK))
        self.span.end(end_time=_datetime_to_ns(_to_utc(self.client._now())))

    def err(self) -> Exception | None:
        """Returns execute_tool finalization error after `end()`."""

        with self._lock:
            return self._final_error


class NoopToolExecutionRecorder:
    """No-op tool recorder returned for empty tool names."""

    def __enter__(self) -> NoopToolExecutionRecorder:
        return self

    def __exit__(self, exc_type, exc, tb) -> bool:  # noqa: ARG002
        return False

    def set_exec_error(self, error: Exception) -> None:  # noqa: ARG002
        return

    def set_result(self, end: ToolExecutionEnd | None = None, **kwargs: Any) -> None:  # noqa: ARG002
        return

    def end(self) -> None:
        return

    def discard(self) -> None:
        return

    def err(self) -> Exception | None:
        return None


def _is_duplicate_generation_result(result: Any) -> bool:
    """An idempotent re-export of a stored generation (for example, after a retry) is not a loss."""

    error = (result.error or "").strip().lower()
    return "generation already exists" in error or "duplicate entry" in error


def _earlier_background_flush_error(error: Exception) -> ExportFlushError:
    wrapped = ExportFlushError(
        f"agento11y: an earlier background flush failed and its records were not exported: "
        f"{type(error).__name__}: {error}"
    )
    wrapped.__cause__ = error
    return wrapped


def _apply_trace_context_from_span(span: Span, generation: Generation) -> None:
    context = span.get_span_context()
    if context is None:
        return

    if context.trace_id:
        generation.trace_id = f"{context.trace_id:032x}"
    if context.span_id:
        generation.span_id = f"{context.span_id:016x}"


def _generation_span_name(operation_name: str, model_name: str) -> str:
    operation = operation_name.strip()
    if operation == "":
        operation = _default_operation_name(GenerationMode.SYNC)

    model = model_name.strip()
    if model == "":
        return operation
    return f"{operation} {model}"


def _embedding_span_name(model_name: str) -> str:
    model = model_name.strip()
    if model == "":
        return _default_embedding_operation_name
    return f"{_default_embedding_operation_name} {model}"


def _tool_span_name(start: ToolExecutionStart) -> str:
    name = f"execute_tool {start.tool_name.strip() or 'unknown'}"
    suffix = ""
    if start.execution_kind == ToolExecutionKind.LOAD_SKILL:
        suffix = start.skill_name
    elif start.execution_kind in (ToolExecutionKind.READ_SKILL_RESOURCE, ToolExecutionKind.COMMAND):
        if start.skill_resource_name:
            suffix = " ".join(part for part in (start.skill_name, start.skill_resource_name) if part)
        elif start.execution_kind == ToolExecutionKind.COMMAND:
            suffix = start.process_executable_name
    return f"{name} {suffix}" if suffix else name


def _sanitize_skill_source_uri(value: str) -> str:
    # Validate before parsing or scrubbing can hide malformed input.
    if (
        not value
        or "\\" in value
        or any(char.isspace() or ord(char) < 32 or 127 <= ord(char) <= 159 for char in value)
        or re.search(r"%(?![0-9A-Fa-f]{2})", value)
    ):
        return ""
    try:
        uri = urllib_parse.urlsplit(value)
        if not uri.scheme or uri.netloc.endswith(":") or uri.netloc.count("@") > 1:
            return ""
        if uri.netloc and not uri.hostname:
            return ""
        authority = uri.netloc.rsplit("@", 1)[-1]
        host = urllib_parse.unquote(uri.hostname or "")
        if re.search(r"[/\\?#@\[\]\s\x00-\x1f\x7f-\x9f]", host) or (":" in host and not authority.startswith("[")):
            return ""
        if uri.scheme == "file":
            if not uri.path.startswith("/"):
                return ""
        elif not uri.hostname:
            return ""
        # Accessing port validates malformed/non-numeric ports too.
        _ = uri.port
        return urllib_parse.urlunsplit((uri.scheme, authority, uri.path, "", ""))
    except ValueError:
        return ""


def _tool_skill_process_attributes(start: ToolExecutionStart, *, private: bool = False) -> dict[str, str]:
    if start.execution_kind not in (
        ToolExecutionKind.LOAD_SKILL,
        ToolExecutionKind.READ_SKILL_RESOURCE,
        ToolExecutionKind.COMMAND,
    ):
        return {}
    attrs = (
        {"gen_ai.skill.description": start.skill_description, "gen_ai.skill.source.uri": start.skill_source_uri}
        if private
        else {"gen_ai.skill.name": start.skill_name}
    )
    if not private and start.execution_kind != ToolExecutionKind.LOAD_SKILL:
        attrs["gen_ai.skill.resource.name"] = start.skill_resource_name
    if start.execution_kind == ToolExecutionKind.COMMAND:
        if private:
            attrs["process.executable.path"] = start.process_executable_path
        else:
            attrs["process.executable.name"] = start.process_executable_name
    return {key: value for key, value in attrs.items() if value}


def _set_generation_span_attributes(span: Span, generation: Generation) -> None:
    span.set_attribute(_span_attr_operation_name, generation.operation_name or _default_operation_name(generation.mode))
    span.set_attribute(_span_attr_sdk_name, _sdk_name)

    if generation.id:
        span.set_attribute(_span_attr_generation_id, generation.id)
    if generation.conversation_id:
        span.set_attribute(_span_attr_conversation_id, generation.conversation_id)
    if generation.conversation_title:
        span.set_attribute(_span_attr_conversation_title, generation.conversation_title)
    if generation.user_id:
        span.set_attribute(_span_attr_user_id, generation.user_id)
    if generation.agent_name:
        span.set_attribute(_span_attr_agent_name, generation.agent_name)
    if generation.agent_version:
        span.set_attribute(_span_attr_agent_version, generation.agent_version)
    if generation.model.provider:
        span.set_attribute(_span_attr_provider_name, generation.model.provider)
    if generation.model.name:
        span.set_attribute(_span_attr_request_model, generation.model.name)
    if generation.max_tokens is not None:
        span.set_attribute(_span_attr_request_max_tokens, generation.max_tokens)
    if generation.temperature is not None:
        span.set_attribute(_span_attr_request_temperature, generation.temperature)
    if generation.top_p is not None:
        span.set_attribute(_span_attr_request_top_p, generation.top_p)
    if generation.tool_choice is not None:
        tool_choice = generation.tool_choice.strip()
        if tool_choice != "":
            span.set_attribute(_span_attr_request_tool_choice, tool_choice)
    if generation.thinking_enabled is not None:
        span.set_attribute(_span_attr_request_thinking_enabled, generation.thinking_enabled)
    thinking_budget = _thinking_budget_from_metadata(generation.metadata)
    if thinking_budget is not None:
        span.set_attribute(_span_attr_request_thinking_budget, thinking_budget)
    framework_run_id = _metadata_string_value(generation.metadata, _span_attr_framework_run_id)
    if framework_run_id is not None:
        span.set_attribute(_span_attr_framework_run_id, framework_run_id)
    framework_thread_id = _metadata_string_value(generation.metadata, _span_attr_framework_thread_id)
    if framework_thread_id is not None:
        span.set_attribute(_span_attr_framework_thread_id, framework_thread_id)
    framework_parent_run_id = _metadata_string_value(generation.metadata, _span_attr_framework_parent_run_id)
    if framework_parent_run_id is not None:
        span.set_attribute(_span_attr_framework_parent_run_id, framework_parent_run_id)
    framework_component_name = _metadata_string_value(generation.metadata, _span_attr_framework_component_name)
    if framework_component_name is not None:
        span.set_attribute(_span_attr_framework_component_name, framework_component_name)
    framework_run_type = _metadata_string_value(generation.metadata, _span_attr_framework_run_type)
    if framework_run_type is not None:
        span.set_attribute(_span_attr_framework_run_type, framework_run_type)
    framework_retry_attempt = _metadata_int_value(generation.metadata, _span_attr_framework_retry_attempt)
    if framework_retry_attempt is not None:
        span.set_attribute(_span_attr_framework_retry_attempt, framework_retry_attempt)
    framework_langgraph_node = _metadata_string_value(generation.metadata, _span_attr_framework_langgraph_node)
    if framework_langgraph_node is not None:
        span.set_attribute(_span_attr_framework_langgraph_node, framework_langgraph_node)
    framework_event_id = _metadata_string_value(generation.metadata, _span_attr_framework_event_id)
    if framework_event_id is not None:
        span.set_attribute(_span_attr_framework_event_id, framework_event_id)
    if generation.parent_generation_ids:
        span.set_attribute(_span_attr_parent_generation_ids, list(generation.parent_generation_ids))
    if generation.response_id:
        span.set_attribute(_span_attr_response_id, generation.response_id)
    if generation.response_model:
        span.set_attribute(_span_attr_response_model, generation.response_model)
    if generation.stop_reason:
        span.set_attribute(_span_attr_finish_reasons, [generation.stop_reason])

    usage = generation.usage
    if usage.input_tokens:
        span.set_attribute(_span_attr_input_tokens, usage.input_tokens)
    if usage.output_tokens:
        span.set_attribute(_span_attr_output_tokens, usage.output_tokens)
    if usage.cache_read_input_tokens:
        span.set_attribute(_span_attr_cache_read_tokens, usage.cache_read_input_tokens)
    if usage.cache_write_input_tokens:
        span.set_attribute(_span_attr_cache_write_tokens, usage.cache_write_input_tokens)
    if usage.reasoning_tokens:
        span.set_attribute(_span_attr_reasoning_tokens, usage.reasoning_tokens)
    if usage.input_semantics == TokenInputSemantics.INCLUSIVE:
        span.set_attribute(_attr_token_semantics, _token_semantics_inclusive)


def _set_embedding_start_span_attributes(span: Span, start: EmbeddingStart) -> None:
    span.set_attribute(_span_attr_operation_name, _default_embedding_operation_name)
    span.set_attribute(_span_attr_sdk_name, _sdk_name)

    if start.model.provider:
        span.set_attribute(_span_attr_provider_name, start.model.provider)
    if start.model.name:
        span.set_attribute(_span_attr_request_model, start.model.name)
    if start.agent_name:
        span.set_attribute(_span_attr_agent_name, start.agent_name)
    if start.agent_version:
        span.set_attribute(_span_attr_agent_version, start.agent_version)
    if start.dimensions is not None:
        span.set_attribute(_span_attr_embedding_dim_count, start.dimensions)
    if start.encoding_format.strip() != "":
        span.set_attribute(_span_attr_request_encoding_formats, [start.encoding_format.strip()])


def _set_embedding_end_span_attributes(
    span: Span,
    result: EmbeddingResult,
    has_result: bool,
    capture_config,
    mode: ContentCaptureMode = ContentCaptureMode.DEFAULT,
) -> None:
    if has_result:
        span.set_attribute(_span_attr_embedding_input_count, result.input_count)
    if result.input_tokens != 0:
        span.set_attribute(_span_attr_input_tokens, result.input_tokens)
    if result.response_model:
        span.set_attribute(_span_attr_response_model, result.response_model)
    if result.dimensions is not None:
        span.set_attribute(_span_attr_embedding_dim_count, result.dimensions)
    # Embeddings have no proto export; FULL_WITH_METADATA_SPANS matches
    # METADATA_ONLY for input-text span attributes.
    omit_input_texts = mode in (
        ContentCaptureMode.METADATA_ONLY,
        ContentCaptureMode.FULL_WITH_METADATA_SPANS,
    )
    if capture_config.capture_input and result.input_texts and not omit_input_texts:
        texts = _capture_embedding_input_texts(
            result.input_texts,
            capture_config.max_input_items,
            capture_config.max_text_length,
        )
        if texts:
            span.set_attribute(_span_attr_embedding_input_texts, texts)


@dataclass(slots=True)
class _ToolSpanText:
    """Text a tool span shows. An empty field stays off the span."""

    title: str = ""
    arguments: str = ""
    result: str = ""
    error: str = ""


def _tool_span_text_value(value: Any) -> str:
    """Returns a sanitized value as span text, or ``""`` when it is not text."""

    if isinstance(value, bytes):
        value = value.decode("utf-8", errors="replace")
    return value if isinstance(value, str) and value.strip() != "" else ""


def _set_tool_span_attributes(span: Span, start: ToolExecutionStart) -> None:
    span.set_attribute(_span_attr_operation_name, "execute_tool")
    span.set_attribute(_span_attr_tool_name, start.tool_name)
    span.set_attribute(_span_attr_sdk_name, _sdk_name)
    for key, value in _tool_skill_process_attributes(start).items():
        span.set_attribute(key, value)

    if start.tool_call_id:
        span.set_attribute(_span_attr_tool_call_id, start.tool_call_id)
    if start.tool_type:
        span.set_attribute(_span_attr_tool_type, start.tool_type)
    if start.tool_description:
        span.set_attribute(_span_attr_tool_description, start.tool_description)
    if start.conversation_id:
        span.set_attribute(_span_attr_conversation_id, start.conversation_id)
    if start.conversation_title:
        span.set_attribute(_span_attr_conversation_title, start.conversation_title)
    if start.agent_name:
        span.set_attribute(_span_attr_agent_name, start.agent_name)
    if start.agent_version:
        span.set_attribute(_span_attr_agent_version, start.agent_version)
    if start.request_provider:
        span.set_attribute(_span_attr_provider_name, start.request_provider)
    if start.request_model:
        span.set_attribute(_span_attr_request_model, start.request_model)


def _thinking_budget_from_metadata(metadata: dict[str, Any]) -> int | None:
    if not metadata:
        return None

    raw = metadata.get(_span_attr_request_thinking_budget)
    if raw is None or isinstance(raw, bool):
        return None

    if isinstance(raw, int):
        return raw

    if isinstance(raw, float):
        integer = int(raw)
        if float(integer) == raw:
            return integer
        return None

    if isinstance(raw, str):
        text = raw.strip()
        if text == "":
            return None
        try:
            return int(text)
        except ValueError:
            return None

    return None


def _metadata_string_value(metadata: dict[str, Any], key: str) -> str | None:
    if not metadata:
        return None

    raw = metadata.get(key)
    if not isinstance(raw, str):
        return None

    text = raw.strip()
    return text if text != "" else None


def _metadata_int_value(metadata: dict[str, Any], key: str) -> int | None:
    if not metadata:
        return None

    raw = metadata.get(key)
    if raw is None or isinstance(raw, bool):
        return None

    if isinstance(raw, int):
        return raw

    if isinstance(raw, float):
        integer = int(raw)
        if float(integer) == raw:
            return integer
        return None

    if isinstance(raw, str):
        text = raw.strip()
        if text == "":
            return None
        try:
            return int(text)
        except ValueError:
            return None

    return None


def _default_operation_name(mode: GenerationMode | None) -> str:
    if mode == GenerationMode.STREAM:
        return "streamText"
    return "generateText"


def _tag_attributes(tags: dict[str, str] | None) -> dict[str, str]:
    if not tags:
        return {}
    pairs: list[tuple[str, str]] = []
    for k, v in tags.items():
        key = k.strip()
        if not key:
            continue
        pairs.append((key, (v or "").strip()))
    pairs.sort()
    return {f"{_span_attr_tag_prefix}{key}": value for key, value in pairs}


def _metric_identity_attributes(
    provider: str | None,
    model: str | None,
    agent_name: str | None,
    agent_version: str | None,
) -> dict[str, str]:
    attrs = {
        _span_attr_provider_name: provider.strip() if provider else "",
        _span_attr_request_model: model.strip() if model else "",
        _span_attr_agent_name: agent_name.strip() if agent_name else "",
    }
    if agent_version and agent_version.strip():
        attrs[_span_attr_agent_version] = agent_version.strip()
    return attrs


def _new_random_id(prefix: str) -> str:
    return f"{prefix}_{secrets.token_hex(8)}"


def _to_utc(value: datetime) -> datetime:
    if value.tzinfo is None:
        return value.replace(tzinfo=timezone.utc)
    return value.astimezone(timezone.utc)


def _validate_workflow_step(step: WorkflowStep) -> None:
    if not step.id.strip():
        raise ValidationError("agento11y workflow step validation failed: id is required")
    if not step.conversation_id.strip():
        raise ValidationError("agento11y workflow step validation failed: conversation_id is required")
    if not step.step_name.strip():
        raise ValidationError("agento11y workflow step validation failed: step_name is required")
    if step.started_at is not None and step.completed_at is not None and step.completed_at < step.started_at:
        raise ValidationError(
            "agento11y workflow step validation failed: completed_at must not be earlier than started_at"
        )


def _datetime_to_ns(value: datetime) -> int:
    return int(_to_utc(value).timestamp() * 1_000_000_000)


def _serialize_tool_content(value: Any) -> str:
    if value is None:
        return ""
    if isinstance(value, str):
        trimmed = value.strip()
        if trimmed == "":
            return ""
        try:
            json.loads(trimmed)
            return trimmed
        except Exception:  # noqa: BLE001
            return json.dumps(trimmed)
    if isinstance(value, bytes):
        trimmed = value.decode("utf-8", errors="replace").strip()
        if trimmed == "":
            return ""
        try:
            json.loads(trimmed)
            return trimmed
        except Exception:  # noqa: BLE001
            return json.dumps(trimmed)
    return json.dumps(value)


def _capture_embedding_input_texts(input_texts: list[str], max_input_items: int, max_text_length: int) -> list[str]:
    if not input_texts:
        return []

    item_limit = max_input_items if max_input_items > 0 else 20
    text_limit = max_text_length if max_text_length > 0 else 1024

    out: list[str] = []
    for raw_text in input_texts[:item_limit]:
        text = raw_text if isinstance(raw_text, str) else str(raw_text)
        out.append(_truncate_embedding_text(text, text_limit))
    return out


def _truncate_embedding_text(text: str, max_text_length: int) -> str:
    if len(text) <= max_text_length:
        return text
    if max_text_length <= 3:
        return text[:max_text_length]
    return text[: max_text_length - 3] + "..."


def _count_tool_call_parts(messages: list[Message]) -> int:
    total = 0
    for message in messages:
        for part in message.parts:
            if part.kind == PartKind.TOOL_CALL:
                total += 1
    return total


def _error_category_from_exception(error: Exception | str | None, fallback_sdk: bool) -> str:
    if error is None:
        return "sdk_error" if fallback_sdk else ""
    if isinstance(error, str):
        return _classify_error_category(_extract_status_code_from_message(error), error, fallback_sdk)

    status_code = _extract_status_code_from_exception(error)
    message = str(error)
    if isinstance(error, TimeoutError):
        return "timeout"
    return _classify_error_category(status_code, message, fallback_sdk)


def _classify_error_category(status_code: int | None, message: str, fallback_sdk: bool) -> str:
    message_lower = message.lower()
    if "timeout" in message_lower or "deadline exceeded" in message_lower:
        return "timeout"
    if status_code == 429:
        return "rate_limit"
    if status_code in (401, 403):
        return "auth_error"
    if status_code == 408:
        return "timeout"
    if status_code is not None and 500 <= status_code <= 599:
        return "server_error"
    if status_code is not None and 400 <= status_code <= 499:
        return "client_error"
    if fallback_sdk:
        return "sdk_error"
    return ""


def _extract_status_code_from_exception(error: Exception) -> int | None:
    for attr in ("status", "status_code", "Status", "StatusCode"):
        parsed = _as_status_code(getattr(error, attr, None))
        if parsed is not None:
            return parsed

    response = getattr(error, "response", None)
    if response is not None:
        for attr in ("status", "status_code", "Status", "StatusCode"):
            parsed = _as_status_code(getattr(response, attr, None))
            if parsed is not None:
                return parsed

    inner_error = getattr(error, "error", None)
    if inner_error is not None:
        for field in ("status", "status_code", "Status", "StatusCode"):
            parsed = _as_status_code(getattr(inner_error, field, None))
            if parsed is not None:
                return parsed

    return _extract_status_code_from_message(str(error))


def _extract_status_code_from_message(message: str) -> int | None:
    matches = _status_code_pattern.findall(message)
    for match in matches:
        parsed = _as_status_code(match)
        if parsed is not None:
            return parsed
    return None


def _as_status_code(value: Any) -> int | None:
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        parsed = value
    elif isinstance(value, str):
        stripped = value.strip()
        if stripped == "":
            return None
        try:
            parsed = int(stripped)
        except ValueError:
            return None
    else:
        return None
    if 100 <= parsed <= 599:
        return parsed
    return None


def _normalize_conversation_rating_input(input_value: ConversationRatingInput) -> ConversationRatingInput:
    rating_id = input_value.rating_id.strip()
    if rating_id == "":
        raise ValidationError("agento11y conversation rating validation failed: rating_id is required")
    if len(rating_id) > _max_rating_id_len:
        raise ValidationError("agento11y conversation rating validation failed: rating_id is too long")

    rating_value = (
        input_value.rating.value if isinstance(input_value.rating, ConversationRatingValue) else str(input_value.rating)
    ).strip()
    if rating_value not in {
        ConversationRatingValue.GOOD.value,
        ConversationRatingValue.BAD.value,
    }:
        raise ValidationError(
            "agento11y conversation rating validation failed:"
            " rating must be CONVERSATION_RATING_VALUE_GOOD or CONVERSATION_RATING_VALUE_BAD"
        )

    comment = input_value.comment.strip()
    if len(comment.encode("utf-8")) > _max_rating_comment_bytes:
        raise ValidationError("agento11y conversation rating validation failed: comment is too long")

    generation_id = input_value.generation_id.strip()
    if len(generation_id) > _max_rating_generation_id_len:
        raise ValidationError("agento11y conversation rating validation failed: generation_id is too long")

    rater_id = input_value.rater_id.strip()
    if len(rater_id) > _max_rating_actor_id_len:
        raise ValidationError("agento11y conversation rating validation failed: rater_id is too long")

    source = input_value.source.strip()
    if len(source) > _max_rating_source_len:
        raise ValidationError("agento11y conversation rating validation failed: source is too long")

    metadata = dict(input_value.metadata or {})
    if metadata:
        encoded = json.dumps(metadata)
        if len(encoded.encode("utf-8")) > _max_rating_metadata_bytes:
            raise ValidationError("agento11y conversation rating validation failed: metadata is too large")

    return ConversationRatingInput(
        rating_id=rating_id,
        rating=ConversationRatingValue(rating_value),
        comment=comment,
        metadata=metadata,
        generation_id=generation_id,
        rater_id=rater_id,
        source=source,
    )


def _conversation_rating_endpoint(endpoint: str, insecure: bool, conversation_id: str) -> str:
    base_url = _base_url_from_api_endpoint(endpoint, insecure)
    return f"{base_url}/api/v1/conversations/{urllib_parse.quote(conversation_id, safe='')}/ratings"


def _base_url_from_api_endpoint(endpoint: str, insecure: bool) -> str:
    trimmed = endpoint.strip()
    if trimmed == "":
        raise RatingTransportError("agento11y conversation rating transport failed: api endpoint is required")

    if trimmed.startswith("http://") or trimmed.startswith("https://"):
        parsed = urllib_parse.urlparse(trimmed)
        if parsed.scheme == "" or parsed.netloc == "":
            raise RatingTransportError("agento11y conversation rating transport failed: api endpoint host is required")
        return f"{parsed.scheme}://{parsed.netloc}"

    without_scheme = trimmed[7:] if trimmed.startswith("grpc://") else trimmed
    host = without_scheme.split("/", 1)[0].strip()
    if host == "":
        raise RatingTransportError("agento11y conversation rating transport failed: api endpoint host is required")
    scheme = "http" if insecure else "https"
    return f"{scheme}://{host}"


def _parse_submit_conversation_rating_response(payload: Any) -> SubmitConversationRatingResponse:
    if not isinstance(payload, dict):
        raise RatingTransportError("agento11y conversation rating transport failed: invalid response payload")

    rating_payload = payload.get("rating")
    summary_payload = payload.get("summary")
    if not isinstance(rating_payload, dict) or not isinstance(summary_payload, dict):
        raise RatingTransportError("agento11y conversation rating transport failed: invalid response payload")

    return SubmitConversationRatingResponse(
        rating=_parse_conversation_rating(rating_payload),
        summary=_parse_conversation_rating_summary(summary_payload),
    )


def _parse_conversation_rating(payload: dict[str, Any]) -> ConversationRating:
    rating_id = _require_string(payload, "rating_id")
    conversation_id = _require_string(payload, "conversation_id")
    try:
        rating = ConversationRatingValue(_require_string(payload, "rating"))
    except ValueError as exc:
        raise RatingTransportError("agento11y conversation rating transport failed: invalid rating payload") from exc
    created_at = _parse_utc_timestamp(_require_string(payload, "created_at"))

    metadata = payload.get("metadata", {})
    if metadata is None:
        metadata = {}
    if not isinstance(metadata, dict):
        raise RatingTransportError("agento11y conversation rating transport failed: invalid rating payload")

    generation_id = payload.get("generation_id", "")
    rater_id = payload.get("rater_id", "")
    source = payload.get("source", "")
    comment = payload.get("comment", "")
    if (
        not isinstance(generation_id, str)
        or not isinstance(rater_id, str)
        or not isinstance(source, str)
        or not isinstance(comment, str)
    ):
        raise RatingTransportError("agento11y conversation rating transport failed: invalid rating payload")

    return ConversationRating(
        rating_id=rating_id,
        conversation_id=conversation_id,
        rating=rating,
        created_at=created_at,
        comment=comment,
        metadata=metadata,
        generation_id=generation_id,
        rater_id=rater_id,
        source=source,
    )


def _parse_conversation_rating_summary(payload: dict[str, Any]) -> ConversationRatingSummary:
    total_count = _require_int(payload, "total_count")
    good_count = _require_int(payload, "good_count")
    bad_count = _require_int(payload, "bad_count")
    latest_rated_at = _parse_utc_timestamp(_require_string(payload, "latest_rated_at"))
    has_bad_rating = _require_bool(payload, "has_bad_rating")

    latest_rating_raw = payload.get("latest_rating")
    latest_rating: ConversationRatingValue | None = None
    if latest_rating_raw is not None:
        if not isinstance(latest_rating_raw, str) or latest_rating_raw.strip() == "":
            raise RatingTransportError("agento11y conversation rating transport failed: invalid rating summary payload")
        try:
            latest_rating = ConversationRatingValue(latest_rating_raw)
        except ValueError as exc:
            raise RatingTransportError(
                "agento11y conversation rating transport failed: invalid rating summary payload"
            ) from exc

    latest_bad_at_raw = payload.get("latest_bad_at")
    latest_bad_at: datetime | None = None
    if latest_bad_at_raw is not None:
        if not isinstance(latest_bad_at_raw, str) or latest_bad_at_raw.strip() == "":
            raise RatingTransportError("agento11y conversation rating transport failed: invalid rating summary payload")
        latest_bad_at = _parse_utc_timestamp(latest_bad_at_raw)

    return ConversationRatingSummary(
        total_count=total_count,
        good_count=good_count,
        bad_count=bad_count,
        latest_rated_at=latest_rated_at,
        has_bad_rating=has_bad_rating,
        latest_rating=latest_rating,
        latest_bad_at=latest_bad_at,
    )


def _parse_utc_timestamp(value: str) -> datetime:
    normalized = value.strip()
    if normalized.endswith("Z"):
        normalized = normalized[:-1] + "+00:00"
    try:
        return _to_utc(datetime.fromisoformat(normalized))
    except ValueError as exc:
        raise RatingTransportError(
            "agento11y conversation rating transport failed: invalid timestamp in response payload"
        ) from exc


def _require_string(payload: dict[str, Any], key: str) -> str:
    value = payload.get(key)
    if not isinstance(value, str) or value.strip() == "":
        raise RatingTransportError("agento11y conversation rating transport failed: invalid response payload")
    return value


def _require_int(payload: dict[str, Any], key: str) -> int:
    value = payload.get(key)
    if not isinstance(value, int):
        raise RatingTransportError("agento11y conversation rating transport failed: invalid response payload")
    return value


def _require_bool(payload: dict[str, Any], key: str) -> bool:
    value = payload.get(key)
    if not isinstance(value, bool):
        raise RatingTransportError("agento11y conversation rating transport failed: invalid response payload")
    return value


def _global_meter_provider_is_proxy() -> bool:
    """Returns whether OpenTelemetry is still using its no-op meter proxy."""

    # Avoid importing OpenTelemetry's private implementation type. The public
    # API intentionally exposes the provider but not the proxy class.
    return metrics.get_meter_provider().__class__.__name__ == "ProxyMeterProvider"


def _rating_error_text(body: str, status: int) -> str:
    if body != "":
        return body
    return f"HTTP {status}"
