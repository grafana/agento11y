"""Runtime configuration for the agento11y Python SDK."""

from __future__ import annotations

import base64
import dataclasses
import logging
import os
import re
import time
from collections.abc import Callable
from dataclasses import dataclass, field
from datetime import datetime, timedelta
from typing import Any

from opentelemetry.metrics import Meter, MeterProvider
from opentelemetry.trace import Tracer, TracerProvider

from .exporters.base import DEFAULT_EXPORT_TIMEOUT_SECONDS, GenerationExporter
from .models import ContentCaptureMode, Generation, utc_now

TENANT_HEADER = "X-Scope-OrgID"
AUTHORIZATION_HEADER = "Authorization"
GenerationSanitizer = Callable[[Generation], Generation]

# Schema-level defaults applied when neither user config nor env provides a value.
_DEFAULT_ENDPOINT = "localhost:4317"
_DEFAULT_PROTOCOL = "grpc"
_DEFAULT_INSECURE = False
_DEFAULT_AUTH_MODE = "none"
_VALID_AUTH_MODES = ("none", "tenant", "bearer", "basic")
_VALID_CONTENT_CAPTURE = ("full", "no_tool_content", "metadata_only", "full_with_metadata_spans")
# Per-request export deadline. This exact object doubles as the "caller did not
# set export_timeout" sentinel: resolve_config applies AGENTO11Y_EXPORT_TIMEOUT_MS
# only while GenerationExportConfig.export_timeout still holds it, so any value
# the caller assigns (even one equal to 30s) wins over the environment.
_DEFAULT_EXPORT_TIMEOUT = timedelta(seconds=DEFAULT_EXPORT_TIMEOUT_SECONDS)
# AGENTO11Y_EXPORT_TIMEOUT_MS accepts base-10 integer milliseconds in the
# inclusive int32 range; anything else is warned about and ignored.
_MIN_EXPORT_TIMEOUT_MS = 1
_MAX_EXPORT_TIMEOUT_MS = 2147483647
_INT_PATTERN = re.compile(r"[+-]?[0-9]+")


class _DefaultInt(int):
    """An int-valued sentinel that distinguishes untouched SDK defaults."""


_DEFAULT_MAX_RETRIES = _DefaultInt(5)
_DEFAULT_MAX_BACKOFF = timedelta(seconds=5)
_DEFAULT_QUEUE_SIZE = _DefaultInt(2000)
# Legacy SIGIL_* spellings still honoured for each AGENTO11Y_<suffix> name, in
# fallback order. Only names that shipped before the rename are listed; a suffix
# absent from this table is canonical-only, because no release ever read a
# SIGIL_ spelling for it.
_LEGACY_ENV_ALIASES: dict[str, tuple[str, ...]] = {
    "AGENT_NAME": ("SIGIL_AGENT_NAME",),
    "AGENT_VERSION": ("SIGIL_AGENT_VERSION",),
    "ATTEMPT": ("SIGIL_ATTEMPT",),
    "AUTH_MODE": ("SIGIL_AUTH_MODE",),
    "AUTH_TENANT_ID": ("SIGIL_AUTH_TENANT_ID", "SIGIL_TENANT_ID"),
    "AUTH_TOKEN": ("SIGIL_AUTH_TOKEN",),
    "CONTENT_CAPTURE_MODE": ("SIGIL_CONTENT_CAPTURE_MODE",),
    "DEBUG": ("SIGIL_DEBUG",),
    "ENDPOINT": ("SIGIL_ENDPOINT", "SIGIL_API_ENDPOINT"),
    "EXPERIMENT_ID": ("SIGIL_EXPERIMENT_ID",),
    "GRAFANA_URL": ("SIGIL_GRAFANA_URL",),
    "HEADERS": ("SIGIL_HEADERS",),
    "INGEST_ACTOR": ("SIGIL_INGEST_ACTOR",),
    "INSECURE": ("SIGIL_INSECURE",),
    "PROTOCOL": ("SIGIL_PROTOCOL",),
    "REDACT_INPUT_MESSAGES": ("SIGIL_REDACT_INPUT_MESSAGES",),
    "SUITE_ID": ("SIGIL_SUITE_ID",),
    "SUITE_VERSION": ("SIGIL_SUITE_VERSION",),
    "TAGS": ("SIGIL_TAGS",),
    "TEST_CASE_ID": ("SIGIL_TEST_CASE_ID",),
    "TRAJECTORY_ID": ("SIGIL_TRAJECTORY_ID",),
    "USE_EXPERIMENTAL_OTEL": ("SIGIL_USE_EXPERIMENTAL_OTEL",),
    "USER_ID": ("SIGIL_USER_ID",),
}
# SIGIL_ spellings of the canonical-only names. No release ever read them, so a
# value set under one is unused. _env warns once for it, because the name
# otherwise looks like it works.
_UNREAD_LEGACY_ENV: dict[str, str] = {
    "CONTROL_ENDPOINT": "SIGIL_CONTROL_ENDPOINT",
    "EXPORT_TIMEOUT_MS": "SIGIL_EXPORT_TIMEOUT_MS",
    "SERVICE_ACCOUNT_TOKEN": "SIGIL_SERVICE_ACCOUNT_TOKEN",
}
_WARNED_LEGACY_ENV: set[str] = set()


@dataclass(slots=True)
class AuthConfig:
    """Per-export auth configuration.

    ``mode`` is ``None`` when unset so the resolver can distinguish "user did not
    set this" from "user explicitly chose 'none'".
    """

    mode: str | None = None
    tenant_id: str = ""
    bearer_token: str = ""
    basic_user: str = ""
    basic_password: str = ""


@dataclass(slots=True)
class GenerationExportConfig:
    """Generation ingest export configuration.

    Transport fields default to ``None`` so the resolver can layer in env vars
    (``AGENTO11Y_ENDPOINT`` / ``AGENTO11Y_PROTOCOL`` / ``AGENTO11Y_INSECURE`` /
    ``AGENTO11Y_HEADERS``) before falling back to schema defaults.
    """

    protocol: str | None = None
    endpoint: str | None = None
    headers: dict[str, str] | None = None
    auth: AuthConfig = field(default_factory=AuthConfig)
    insecure: bool | None = None
    batch_size: int = 100
    flush_interval: timedelta = timedelta(seconds=1)
    # Deadline for a single export request (generations and workflow steps, HTTP
    # and gRPC). Left at the default, ``AGENTO11Y_EXPORT_TIMEOUT_MS`` applies;
    # any caller-set value wins over env. Non-positive values are clamped back
    # to the 30s default by ``resolve_config``.
    export_timeout: timedelta = _DEFAULT_EXPORT_TIMEOUT
    queue_size: int = _DEFAULT_QUEUE_SIZE
    max_retries: int = _DEFAULT_MAX_RETRIES
    initial_backoff: timedelta = timedelta(milliseconds=100)
    max_backoff: timedelta = _DEFAULT_MAX_BACKOFF
    payload_max_bytes: int = 16 << 20


@dataclass(slots=True)
class ApiConfig:
    """Agent Observability HTTP API settings used by non-ingest helper endpoints."""

    endpoint: str = "http://localhost:8080"


@dataclass(slots=True)
class EmbeddingCaptureConfig:
    """Embedding input capture settings for span attributes."""

    capture_input: bool = False
    max_input_items: int = 20
    max_text_length: int = 1024


@dataclass(slots=True)
class HooksConfig:
    """Synchronous hook evaluation configuration.

    Hooks are disabled by default; callers must opt in by setting
    ``enabled=True``. ``fail_open`` defaults to ``True`` so transport failures
    never block the LLM call unless the caller explicitly chooses fail-closed.
    """

    enabled: bool = False
    phases: list[str] = field(default_factory=lambda: ["preflight"])
    timeout_seconds: float = 15.0
    fail_open: bool = True


@dataclass(slots=True)
class ClientConfig:
    """Top-level SDK runtime configuration.

    Fields default to ``None`` where the resolver can layer in canonical
    ``AGENTO11Y_*`` environment variables. After
    ``resolve_config`` runs, all fields are populated with concrete values.
    """

    generation_export: GenerationExportConfig = field(default_factory=GenerationExportConfig)
    api: ApiConfig = field(default_factory=ApiConfig)
    embedding_capture: EmbeddingCaptureConfig = field(default_factory=EmbeddingCaptureConfig)
    hooks: HooksConfig = field(default_factory=HooksConfig)
    content_capture: ContentCaptureMode | None = None
    content_capture_resolver: Callable[[dict[str, Any]], ContentCaptureMode] | None = None
    generation_sanitizer: GenerationSanitizer | None = None
    # Direct instruments override providers for ordinary spans and metrics.
    # OTel generation export uses providers, not these direct instruments.
    tracer: Tracer | None = None
    meter: Meter | None = None
    tracer_provider: TracerProvider | None = field(default=None, kw_only=True)
    meter_provider: MeterProvider | None = field(default=None, kw_only=True)
    logger: logging.Logger | None = None
    now: Callable[[], datetime] | None = None
    sleep: Callable[[float], None] | None = None
    generation_exporter: GenerationExporter | None = None
    use_experimental_otel: bool | None = None

    # Default identity / tags merged into each GenerationStart when the per-call
    # field is unset. Read from AGENTO11Y_AGENT_NAME / AGENTO11Y_AGENT_VERSION /
    # AGENTO11Y_USER_ID / AGENTO11Y_TAGS by ``resolve_config``.
    agent_name: str | None = None
    agent_version: str | None = None
    user_id: str | None = None
    tags: dict[str, str] | None = None

    ingest_actor: str | None = None

    # When True (and ``logger`` is not provided) the SDK constructs a default
    # logger at debug level. Read from ``AGENTO11Y_DEBUG`` by ``resolve_config``.
    debug: bool | None = None

    # Convenience aliases for simpler caller config wiring.
    generation_export_endpoint: str = ""

    @classmethod
    def from_env(cls, env: dict[str, str] | None = None) -> ClientConfig:
        """Returns a fully-resolved config built from canonical AGENTO11Y_* env
        vars.

        This is a debugging / advanced helper. The recommended path is to call
        ``Client()`` directly which performs the same resolution internally.
        """

        return resolve_config(None, env=env)


def default_config() -> ClientConfig:
    """Returns a fully-resolved baseline configuration with no env applied.

    All transport/auth/content fields are populated with concrete schema
    defaults. Use ``Client()`` for normal app code; this helper exists for
    tests and tools that need to inspect or copy a baseline config.
    """

    return resolve_config(ClientConfig(), env={})


def _env(env: dict[str, str] | None, suffix: str) -> tuple[str | None, str]:
    """Selects a nonblank ``AGENTO11Y_<suffix>`` value, then a legacy spelling.

    A nonblank canonical value always wins, even when it later fails validation,
    so stale legacy config cannot resurface behind it. Returns ``(value,
    selected_key)`` so validation messages can name the key the user actually
    set, or ``(None, "")`` when it is unset. Logs once per legacy name: either
    that name supplied the value, or it is the SIGIL_ spelling of a
    canonical-only name and nothing read it.
    """

    src = env if env is not None else os.environ
    canonical = "AGENTO11Y_" + suffix
    for key in (canonical, *_LEGACY_ENV_ALIASES.get(suffix, ())):
        raw = src.get(key)
        if raw is None:
            continue
        val = raw.strip()
        if not val:
            continue
        if key != canonical:
            _warn_legacy(key, "is deprecated", canonical)
        return val, key
    unread = _UNREAD_LEGACY_ENV.get(suffix)
    if unread is not None and (src.get(unread) or "").strip():
        _warn_legacy(unread, "is ignored", canonical)
    return None, ""


def _warn_legacy(legacy: str, verdict: str, replacement: str) -> None:
    """Warns once per process about one legacy SIGIL_* name.

    ``verdict`` is "is deprecated" when the name supplied the value, and "is
    ignored" when it is the SIGIL_ spelling of a canonical-only name.
    """

    if legacy in _WARNED_LEGACY_ENV:
        return
    _WARNED_LEGACY_ENV.add(legacy)
    logging.getLogger("agento11y").warning(
        "agento11y: %s %s; rename it to %s",
        legacy,
        verdict,
        replacement,
    )


def _parse_bool(raw: str) -> bool:
    return raw.strip().lower() in ("1", "true", "yes", "on")


def _parse_bounded_int(raw: str, *, minimum: int, maximum: int) -> int | None:
    """Parses a base-10 integer inside ``[minimum, maximum]``.

    Floats, other bases, digit separators, non-numeric text, and out-of-range
    values return ``None``, so the caller can warn and keep its current value
    instead of applying a bad deadline.
    """

    text = raw.strip()
    if not _INT_PATTERN.fullmatch(text):
        return None
    value = int(text, 10)
    if value < minimum or value > maximum:
        return None
    return value


def _resolve_integer_env(
    env: dict[str, str] | None,
    suffix: str,
    *,
    minimum: int,
    maximum: int,
) -> int | None:
    raw, key = _env(env, suffix)
    if raw is None:
        return None
    value = _parse_bounded_int(raw, minimum=minimum, maximum=maximum)
    if value is None:
        logging.getLogger("agento11y").warning(
            "agento11y: ignoring invalid %s %r; expected an integer from %d through %d",
            key,
            raw,
            minimum,
            maximum,
        )
    return value


def _parse_csv_kv(raw: str) -> dict[str, str]:
    out: dict[str, str] = {}
    for part in raw.split(","):
        part = part.strip()
        if not part:
            continue
        if "=" not in part:
            continue
        k, v = part.split("=", 1)
        k = k.strip()
        v = v.strip()
        if k:
            out[k] = v
    return out


def resolve_config(
    config: ClientConfig | None,
    *,
    env: dict[str, str] | None = None,
) -> ClientConfig:
    """Resolves caller config against canonical env vars and defaults.

    Resolution order: explicit user-provided fields > ``AGENTO11Y_*`` env vars
    (then their legacy ``SIGIL_*`` spellings) > SDK config struct defaults.
    """

    # Clone so resolve_config never mutates the caller's config. Some fields
    # (logger, tracer, exporter) hold non-picklable resources, so we shallow-
    # clone the dataclass tree rather than deepcopying.
    out = _clone_config(config) if config is not None else ClientConfig()

    log = logging.getLogger("agento11y")

    # Transport
    env_endpoint, _ = _env(env, "ENDPOINT")
    if out.generation_export.endpoint is None:
        out.generation_export.endpoint = env_endpoint or _DEFAULT_ENDPOINT
    if out.generation_export.protocol is None:
        ev, _ = _env(env, "PROTOCOL")
        out.generation_export.protocol = ev or _DEFAULT_PROTOCOL
    if out.generation_export.insecure is None:
        ev, _ = _env(env, "INSECURE")
        out.generation_export.insecure = _parse_bool(ev) if ev is not None else _DEFAULT_INSECURE
    if out.generation_export.headers is None:
        ev, _ = _env(env, "HEADERS")
        out.generation_export.headers = _parse_csv_kv(ev) if ev is not None else {}
    # Export request deadline. AGENTO11Y_EXPORT_TIMEOUT_MS postdates the rename,
    # so this SDK reads no SIGIL_ spelling for it. An invalid value logs a
    # warning and keeps the 30s default, so the other env vars resolved in the
    # same call still apply.
    if out.generation_export.export_timeout is _DEFAULT_EXPORT_TIMEOUT:
        ev, timeout_key = _env(env, "EXPORT_TIMEOUT_MS")
        if ev is not None:
            timeout_ms = _parse_bounded_int(ev, minimum=_MIN_EXPORT_TIMEOUT_MS, maximum=_MAX_EXPORT_TIMEOUT_MS)
            if timeout_ms is None:
                log.warning(
                    "agento11y: ignoring invalid %s %r; expected an integer from %d through %d",
                    timeout_key,
                    ev,
                    _MIN_EXPORT_TIMEOUT_MS,
                    _MAX_EXPORT_TIMEOUT_MS,
                )
            else:
                out.generation_export.export_timeout = timedelta(milliseconds=timeout_ms)
    if out.generation_export.max_retries is _DEFAULT_MAX_RETRIES:
        max_retries = _resolve_integer_env(
            env,
            "MAX_RETRIES",
            minimum=1,
            maximum=_MAX_EXPORT_TIMEOUT_MS,
        )
        if max_retries is not None:
            out.generation_export.max_retries = max_retries
    if out.generation_export.max_backoff is _DEFAULT_MAX_BACKOFF:
        max_backoff_ms = _resolve_integer_env(
            env,
            "MAX_BACKOFF_MS",
            minimum=1,
            maximum=_MAX_EXPORT_TIMEOUT_MS,
        )
        if max_backoff_ms is not None:
            out.generation_export.max_backoff = timedelta(milliseconds=max_backoff_ms)
    if out.generation_export.queue_size is _DEFAULT_QUEUE_SIZE:
        queue_size = _resolve_integer_env(
            env,
            "QUEUE_SIZE",
            minimum=1,
            maximum=_MAX_EXPORT_TIMEOUT_MS,
        )
        if queue_size is not None:
            out.generation_export.queue_size = queue_size

    # Auth. Invalid mode strings are warned and skipped so other valid env
    # vars still apply.
    auth = out.generation_export.auth
    if auth.mode is None:
        env_mode, mode_key = _env(env, "AUTH_MODE")
        if env_mode is None:
            auth.mode = _DEFAULT_AUTH_MODE
        else:
            normalized = env_mode.lower()
            if normalized in _VALID_AUTH_MODES:
                auth.mode = normalized
            else:
                log.warning("agento11y: ignoring invalid %s %r", mode_key, env_mode)
                auth.mode = _DEFAULT_AUTH_MODE
    if not auth.tenant_id:
        ev, _ = _env(env, "AUTH_TENANT_ID")
        auth.tenant_id = ev or ""
    # Set both fields; _resolve_export_headers uses only the one matching the
    # final mode. Lets env's token fill a caller-supplied mode without an
    # env-provided auth mode.
    env_token, _ = _env(env, "AUTH_TOKEN")
    if env_token:
        if not auth.bearer_token:
            auth.bearer_token = env_token
        if not auth.basic_password:
            auth.basic_password = env_token
    if auth.mode == "basic" and not auth.basic_user and auth.tenant_id:
        auth.basic_user = auth.tenant_id

    # Agent / user / tags defaults
    if out.agent_name is None:
        ev, _ = _env(env, "AGENT_NAME")
        out.agent_name = ev or ""
    if out.agent_version is None:
        ev, _ = _env(env, "AGENT_VERSION")
        out.agent_version = ev or ""
    if out.user_id is None:
        ev, _ = _env(env, "USER_ID")
        out.user_id = ev or ""
    if out.ingest_actor is None:
        ev, _ = _env(env, "INGEST_ACTOR")
        out.ingest_actor = ev or ""
    # Merge env-derived tags as a base layer; caller tags win on key collision.
    # Matches Go and JS SDK behavior. The two env spellings are never merged;
    # the selected value is used whole.
    ev, _ = _env(env, "TAGS")
    env_tags = _parse_csv_kv(ev) if ev is not None else {}
    caller_tags = out.tags or {}
    out.tags = {**env_tags, **caller_tags}

    # Content capture.
    if out.content_capture is None:
        ev, capture_key = _env(env, "CONTENT_CAPTURE_MODE")
        if ev is None:
            out.content_capture = ContentCaptureMode.DEFAULT
        else:
            normalized = ev.strip().lower()
            if normalized in _VALID_CONTENT_CAPTURE:
                out.content_capture = _content_capture_from_str(normalized)
            else:
                log.warning("agento11y: ignoring invalid %s %r", capture_key, ev)
                out.content_capture = ContentCaptureMode.DEFAULT

    # Debug
    if out.debug is None:
        ev, _ = _env(env, "DEBUG")
        out.debug = _parse_bool(ev) if ev is not None else False
    if out.use_experimental_otel is None:
        ev, _ = _env(env, "USE_EXPERIMENTAL_OTEL")
        out.use_experimental_otel = _parse_bool(ev) if ev is not None else False

    if out.generation_export_endpoint:
        out.generation_export.endpoint = out.generation_export_endpoint
    if out.api.endpoint.strip() == "":
        out.api.endpoint = env_endpoint or "http://localhost:8080"
    elif env_endpoint and out.api.endpoint == ApiConfig().endpoint:
        out.api.endpoint = env_endpoint

    out.generation_export.headers = _resolve_export_headers(
        out.generation_export.headers,
        out.generation_export.auth,
        "generation export",
    )
    # Defensive copies so later mutations to the caller's dicts don't reach the
    # client. _resolve_export_headers already returns a fresh dict, but env-derived
    # tags shares no aliasing while user-supplied dicts do — copy anyway
    # to keep behaviour uniform.
    if out.tags is not None:
        out.tags = dict(out.tags)

    if out.logger is None:
        # Don't mutate the global logger's level based on cfg.debug — getLogger
        # returns a process-wide singleton, so setLevel would leak into every
        # subsequent client. Applications own their logging configuration; the
        # debug flag is documented as a downstream signal only.
        out.logger = logging.getLogger("agento11y")
    if out.now is None:
        out.now = utc_now
    if out.sleep is None:
        out.sleep = time.sleep

    if out.generation_export.batch_size <= 0:
        out.generation_export.batch_size = 1
    if out.generation_export.queue_size <= 0:
        out.generation_export.queue_size = 1
    if out.generation_export.flush_interval.total_seconds() <= 0:
        out.generation_export.flush_interval = timedelta(milliseconds=1)
    if out.generation_export.export_timeout.total_seconds() <= 0:
        out.generation_export.export_timeout = _DEFAULT_EXPORT_TIMEOUT
    if out.generation_export.max_retries < 0:
        out.generation_export.max_retries = 0
    if out.generation_export.initial_backoff.total_seconds() <= 0:
        out.generation_export.initial_backoff = timedelta(milliseconds=100)
    if out.generation_export.max_backoff.total_seconds() <= 0:
        out.generation_export.max_backoff = timedelta(milliseconds=100)

    if out.embedding_capture.max_input_items <= 0:
        out.embedding_capture.max_input_items = 20
    if out.embedding_capture.max_text_length <= 0:
        out.embedding_capture.max_text_length = 1024

    if out.hooks.timeout_seconds <= 0:
        out.hooks.timeout_seconds = 15.0
    if not out.hooks.phases:
        out.hooks.phases = ["preflight"]

    return out


def _clone_config(cfg: ClientConfig) -> ClientConfig:
    """Returns a shallow-cloned ClientConfig with fresh nested dataclasses.

    Loggers, instruments, providers, and exporters stay shared by reference.
    Mutable containers get fresh copies so resolve_config can populate them
    without aliasing the caller's input.
    """

    out = dataclasses.replace(cfg)
    out.generation_export = dataclasses.replace(cfg.generation_export)
    out.generation_export.auth = dataclasses.replace(cfg.generation_export.auth)
    if cfg.generation_export.headers is not None:
        out.generation_export.headers = dict(cfg.generation_export.headers)
    out.api = dataclasses.replace(cfg.api)
    out.embedding_capture = dataclasses.replace(cfg.embedding_capture)
    out.hooks = dataclasses.replace(cfg.hooks, phases=list(cfg.hooks.phases))
    if cfg.tags is not None:
        out.tags = dict(cfg.tags)
    return out


def _content_capture_from_str(value: str) -> ContentCaptureMode:
    if value == "full":
        return ContentCaptureMode.FULL
    if value == "no_tool_content":
        return ContentCaptureMode.NO_TOOL_CONTENT
    if value == "metadata_only":
        return ContentCaptureMode.METADATA_ONLY
    if value == "full_with_metadata_spans":
        return ContentCaptureMode.FULL_WITH_METADATA_SPANS
    return ContentCaptureMode.DEFAULT


def _resolve_export_headers(headers: dict[str, str], auth: AuthConfig, label: str) -> dict[str, str]:
    """Builds the auth headers for the given mode.

    Mode-irrelevant fields (e.g. tenant_id when mode=bearer) are silently ignored.
    """

    mode = (auth.mode or "none").strip().lower()
    tenant_id = auth.tenant_id.strip()
    bearer_token = auth.bearer_token.strip()
    out = dict(headers)

    if mode == "none":
        return out
    if mode == "tenant":
        if not tenant_id:
            raise ValueError(f"{label} auth mode 'tenant' requires tenant_id")
        if not _has_header(out, TENANT_HEADER):
            out[TENANT_HEADER] = tenant_id
        return out
    if mode == "bearer":
        if not bearer_token:
            raise ValueError(f"{label} auth mode 'bearer' requires bearer_token")
        if not _has_header(out, AUTHORIZATION_HEADER):
            out[AUTHORIZATION_HEADER] = _format_bearer_token(bearer_token)
        return out
    if mode == "basic":
        password = auth.basic_password.strip()
        if not password:
            raise ValueError(f"{label} auth mode 'basic' requires basic_password")
        user = auth.basic_user.strip()
        if not user:
            user = tenant_id
        if not user:
            raise ValueError(f"{label} auth mode 'basic' requires basic_user or tenant_id")
        if not _has_header(out, AUTHORIZATION_HEADER):
            creds = base64.b64encode(f"{user}:{password}".encode()).decode()
            out[AUTHORIZATION_HEADER] = f"Basic {creds}"
        if tenant_id and not _has_header(out, TENANT_HEADER):
            out[TENANT_HEADER] = tenant_id
        return out

    raise ValueError(f"unsupported {label} auth mode {auth.mode!r}")


def _has_header(headers: dict[str, str], key: str) -> bool:
    target = key.lower()
    return any(existing.lower() == target for existing in headers.keys())


def _format_bearer_token(token: str) -> str:
    value = token.strip()
    if value.lower().startswith("bearer "):
        value = value[7:].strip()
    return f"Bearer {value}"
