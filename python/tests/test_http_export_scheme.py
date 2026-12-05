"""Scheme selection for the Python HTTP generation exporter.

A schemeless endpoint must use https unless the resolved insecure flag is
true, matching ``_base_url_from_api_endpoint`` and the Go generation URL
helper. An explicit http or https scheme stays as written. These tests drive
``Client`` through ``urllib.request.urlopen`` and the stdlib HTTP connection
class that opener selects from the URL scheme, then stop before a socket
exists. They fail while a schemeless endpoint is still prefixed with http
when insecure is false.
"""

from __future__ import annotations

import base64
import http.client
from datetime import datetime, timedelta, timezone
from typing import Any
from urllib.parse import urlparse

import pytest
from agento11y import (
    AuthConfig,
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
    ToolResult,
    WorkflowStep,
)
from agento11y.client import _base_url_from_api_endpoint
from agento11y.exporters import http as http_exporter

_HOST = "generations.example:8443"
_PROMPT = "observed-user-prompt"
_TOOL_RESULT = "observed-tool-result"
_SYSTEM_PROMPT = "observed-system-prompt"
_WORKFLOW_INPUT = "observed-workflow-input"
_WORKFLOW_OUTPUT = "observed-workflow-output"
_PLACEHOLDER_TOKEN = "placeholder-token"
_PLACEHOLDER_USER = "placeholder-user"
_PLACEHOLDER_PASSWORD = "placeholder-password"
_GENERATION_PATH = "/api/v1/generations:export"
_WORKFLOW_PATH = "/api/v1/workflow-steps:export"
_STARTED = datetime(2026, 2, 11, 12, 0, tzinfo=timezone.utc)


class _Sink:
    """Records bytes ``HTTPConnection.send`` would write, without a socket."""

    def __init__(self) -> None:
        self.chunks: list[bytes] = []

    def sendall(self, data: bytes) -> None:
        self.chunks.append(bytes(data))

    def close(self) -> None:
        return

    def setsockopt(self, *_args: Any, **_kwargs: Any) -> None:
        return


class _Capture:
    def __init__(self) -> None:
        self.urls: list[str] = []
        self.attempts: list[dict[str, Any]] = []

    def install(self, monkeypatch: pytest.MonkeyPatch) -> None:
        for key in ("http_proxy", "https_proxy", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "all_proxy"):
            monkeypatch.delenv(key, raising=False)
        monkeypatch.setenv("NO_PROXY", "*")

        capture = self

        def connect_plain(self: http.client.HTTPConnection) -> None:
            sink = _Sink()
            self.sock = sink  # type: ignore[assignment]
            capture.attempts.append({"tls": False, "sink": sink, "host": self.host, "port": self.port})

        def connect_tls(self: http.client.HTTPSConnection) -> None:
            # urllib already selected HTTPSConnection from the URL scheme.
            # Its real connect() wraps the socket with TLS; stop before that
            # so the same HTTPConnection.send path can record the request.
            sink = _Sink()
            self.sock = sink  # type: ignore[assignment]
            capture.attempts.append({"tls": True, "sink": sink, "host": self.host, "port": self.port})

        monkeypatch.setattr(http.client.HTTPConnection, "connect", connect_plain)
        monkeypatch.setattr(http.client.HTTPSConnection, "connect", connect_tls)

        real_urlopen = http_exporter.urllib_request.urlopen

        def urlopen(req, timeout=http.client.socket._GLOBAL_DEFAULT_TIMEOUT):  # type: ignore[no-untyped-def]
            capture.urls.append(req.full_url)
            return real_urlopen(req, timeout=timeout)

        monkeypatch.setattr(http_exporter.urllib_request, "urlopen", urlopen)


def _authorization(mode: str) -> str:
    if mode == "bearer":
        return f"Bearer {_PLACEHOLDER_TOKEN}"
    raw = f"{_PLACEHOLDER_USER}:{_PLACEHOLDER_PASSWORD}".encode()
    return "Basic " + base64.b64encode(raw).decode("ascii")


def _auth_config(mode: str) -> AuthConfig:
    if mode == "bearer":
        return AuthConfig(mode="bearer", bearer_token=_PLACEHOLDER_TOKEN)
    return AuthConfig(
        mode="basic",
        basic_user=_PLACEHOLDER_USER,
        basic_password=_PLACEHOLDER_PASSWORD,
        tenant_id=_PLACEHOLDER_USER,
    )


def _export_config(endpoint: str, insecure: bool | None, mode: str) -> GenerationExportConfig:
    return GenerationExportConfig(
        protocol="http",
        endpoint=endpoint,
        insecure=insecure,
        auth=_auth_config(mode),
        batch_size=10,
        flush_interval=timedelta(hours=1),
        max_retries=0,
        initial_backoff=timedelta(milliseconds=1),
        max_backoff=timedelta(milliseconds=1),
    )


def _client(config: ClientConfig) -> Client:
    return Client(config)


def _queue_generation(client: Client) -> None:
    start = GenerationStart(
        id="gen-scheme-1",
        conversation_id="conv-scheme-1",
        model=ModelRef(provider="example", name="example-model"),
        system_prompt=_SYSTEM_PROMPT,
        started_at=_STARTED,
    )
    recorder = client.start_generation(start)
    recorder.set_result(
        Generation(
            id=start.id,
            conversation_id=start.conversation_id,
            model=start.model,
            system_prompt=_SYSTEM_PROMPT,
            input=[
                Message(
                    role=MessageRole.USER,
                    parts=[Part(kind=PartKind.TEXT, text=_PROMPT)],
                )
            ],
            output=[
                Message(
                    role=MessageRole.TOOL,
                    parts=[
                        Part(
                            kind=PartKind.TOOL_RESULT,
                            tool_result=ToolResult(
                                tool_call_id="call-1",
                                name="lookup",
                                content=_TOOL_RESULT,
                            ),
                        )
                    ],
                )
            ],
            started_at=_STARTED,
            completed_at=_STARTED + timedelta(seconds=1),
        )
    )
    recorder.end()


def _queue_workflow_step(client: Client) -> None:
    client.enqueue_workflow_step(
        WorkflowStep(
            id="step-scheme-1",
            conversation_id="conv-scheme-1",
            step_name="lookup",
            input_state={"query": _WORKFLOW_INPUT},
            output_state={"answer": _WORKFLOW_OUTPUT},
            started_at=_STARTED,
            completed_at=_STARTED + timedelta(seconds=1),
        )
    )


def _flush(client: Client, capture: _Capture) -> tuple[str, dict[str, Any], bytes]:
    with pytest.raises(RuntimeError):
        client.flush()
    assert capture.urls, "export did not reach urllib"
    assert capture.attempts, "urllib did not open an HTTP connection"
    assert len(capture.urls) == 1
    assert len(capture.attempts) == 1
    attempt = capture.attempts[0]
    raw = b"".join(attempt["sink"].chunks)
    assert raw, "connection recorded no request bytes"
    return capture.urls[0], attempt, raw


def _assert_request(
    endpoint: str,
    insecure: bool,
    mode: str,
    path: str,
    markers: list[str],
    url: str,
    attempt: dict[str, Any],
    raw: bytes,
    *,
    scheme: str,
) -> None:
    parsed = urlparse(url)
    # Schemeless endpoints follow the same scheme as conversation-rating URLs.
    # An explicit http:// or https:// scheme is kept, including its lowercase form.
    if endpoint.startswith("http://") or endpoint.startswith("https://") or "://" not in endpoint:
        expected = urlparse(_base_url_from_api_endpoint(endpoint, insecure))
        assert parsed.scheme == expected.scheme
        assert parsed.netloc == expected.netloc
    assert parsed.scheme == scheme
    assert parsed.netloc == "generations.example:8443"
    assert parsed.path == path
    assert attempt["tls"] is (scheme == "https")
    assert attempt["host"] == "generations.example"
    assert attempt["port"] == 8443
    text = raw.decode("utf-8")
    assert text.startswith(f"POST {path} HTTP/1.1\r\n")
    assert f"Authorization: {_authorization(mode)}\r\n" in text
    for marker in markers:
        assert marker in text


@pytest.mark.parametrize("insecure", [None, False])
@pytest.mark.parametrize("auth_mode", ["bearer", "basic"])
@pytest.mark.parametrize(
    ("operation", "path", "markers"),
    [
        ("generations", _GENERATION_PATH, [_PROMPT, _TOOL_RESULT, _SYSTEM_PROMPT]),
        ("workflow_steps", _WORKFLOW_PATH, [_WORKFLOW_INPUT, _WORKFLOW_OUTPUT]),
    ],
)
def test_schemeless_endpoint_exports_over_tls_when_insecure_is_off(
    monkeypatch: pytest.MonkeyPatch,
    insecure: bool | None,
    auth_mode: str,
    operation: str,
    path: str,
    markers: list[str],
) -> None:
    """Host and port, protocol http, insecure left false: the POST is TLS."""
    client = _client(
        ClientConfig(
            content_capture=ContentCaptureMode.FULL,
            generation_export=_export_config(_HOST, insecure, auth_mode),
        )
    )
    try:
        if operation == "generations":
            _queue_generation(client)
        else:
            _queue_workflow_step(client)
        capture = _Capture()
        capture.install(monkeypatch)
        url, attempt, raw = _flush(client, capture)
        _assert_request(_HOST, False, auth_mode, path, markers, url, attempt, raw, scheme="https")
    finally:
        client.shutdown()


def test_default_capture_still_sends_prompt_and_tool_result_on_schemeless_export(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    """The default capture mode still puts the prompt and tool result on the export."""
    client = _client(
        ClientConfig(
            generation_export=_export_config(_HOST, None, "bearer"),
        )
    )
    try:
        _queue_generation(client)
        capture = _Capture()
        capture.install(monkeypatch)
        url, attempt, raw = _flush(client, capture)
        _assert_request(
            _HOST,
            False,
            "bearer",
            _GENERATION_PATH,
            [_PROMPT, _TOOL_RESULT, _SYSTEM_PROMPT],
            url,
            attempt,
            raw,
            scheme="https",
        )
    finally:
        client.shutdown()


@pytest.mark.parametrize("operation", ["generations", "workflow_steps"])
def test_schemeless_endpoint_from_env_exports_over_tls_when_insecure_is_unset(
    monkeypatch: pytest.MonkeyPatch,
    operation: str,
) -> None:
    """AGENTO11Y_ENDPOINT host:port and AGENTO11Y_PROTOCOL=http, insecure unset."""
    monkeypatch.setenv("AGENTO11Y_PROTOCOL", "http")
    monkeypatch.setenv("AGENTO11Y_ENDPOINT", _HOST)
    monkeypatch.setenv("AGENTO11Y_AUTH_MODE", "bearer")
    monkeypatch.setenv("AGENTO11Y_AUTH_TOKEN", _PLACEHOLDER_TOKEN)
    client = _client(
        ClientConfig(
            content_capture=ContentCaptureMode.FULL,
            generation_export=GenerationExportConfig(
                batch_size=10,
                flush_interval=timedelta(hours=1),
                max_retries=0,
                initial_backoff=timedelta(milliseconds=1),
                max_backoff=timedelta(milliseconds=1),
            ),
        )
    )
    try:
        if operation == "generations":
            _queue_generation(client)
            path = _GENERATION_PATH
            markers = [_PROMPT, _TOOL_RESULT, _SYSTEM_PROMPT]
        else:
            _queue_workflow_step(client)
            path = _WORKFLOW_PATH
            markers = [_WORKFLOW_INPUT, _WORKFLOW_OUTPUT]
        capture = _Capture()
        capture.install(monkeypatch)
        url, attempt, raw = _flush(client, capture)
        _assert_request(_HOST, False, "bearer", path, markers, url, attempt, raw, scheme="https")
    finally:
        client.shutdown()


def test_schemeless_endpoint_with_export_path_uses_tls(monkeypatch: pytest.MonkeyPatch) -> None:
    """A schemeless endpoint that already names the export path still uses https."""
    endpoint = f"{_HOST}{_GENERATION_PATH}"
    client = _client(
        ClientConfig(
            content_capture=ContentCaptureMode.FULL,
            generation_export=_export_config(endpoint, False, "bearer"),
        )
    )
    try:
        _queue_generation(client)
        capture = _Capture()
        capture.install(monkeypatch)
        url, attempt, raw = _flush(client, capture)
        _assert_request(
            endpoint, False, "bearer", _GENERATION_PATH, [_PROMPT, _TOOL_RESULT], url, attempt, raw, scheme="https"
        )
        _queue_workflow_step(client)
        capture = _Capture()
        capture.install(monkeypatch)
        url, attempt, raw = _flush(client, capture)
        _assert_request(
            endpoint,
            False,
            "bearer",
            _WORKFLOW_PATH,
            [_WORKFLOW_INPUT, _WORKFLOW_OUTPUT],
            url,
            attempt,
            raw,
            scheme="https",
        )
    finally:
        client.shutdown()


@pytest.mark.parametrize("operation", ["generations", "workflow_steps"])
def test_schemeless_endpoint_stays_cleartext_when_insecure_is_true(
    monkeypatch: pytest.MonkeyPatch,
    operation: str,
) -> None:
    """insecure true is the only schemeless case that stays on cleartext HTTP."""
    client = _client(
        ClientConfig(
            content_capture=ContentCaptureMode.FULL,
            generation_export=_export_config(_HOST, True, "bearer"),
        )
    )
    try:
        if operation == "generations":
            _queue_generation(client)
            path = _GENERATION_PATH
            markers = [_PROMPT, _TOOL_RESULT]
        else:
            _queue_workflow_step(client)
            path = _WORKFLOW_PATH
            markers = [_WORKFLOW_INPUT, _WORKFLOW_OUTPUT]
        capture = _Capture()
        capture.install(monkeypatch)
        url, attempt, raw = _flush(client, capture)
        _assert_request(_HOST, True, "bearer", path, markers, url, attempt, raw, scheme="http")
        assert urlparse(url).scheme == "http"
        assert attempt["tls"] is False
    finally:
        client.shutdown()


@pytest.mark.parametrize(
    ("endpoint", "insecure", "scheme"),
    [
        (f"http://{_HOST}", False, "http"),
        (f"http://{_HOST}", True, "http"),
        (f"https://{_HOST}", False, "https"),
        (f"https://{_HOST}", True, "https"),
        (f"HTTPS://{_HOST}", False, "https"),
    ],
)
def test_explicit_scheme_is_unchanged(
    monkeypatch: pytest.MonkeyPatch,
    endpoint: str,
    insecure: bool,
    scheme: str,
) -> None:
    """An endpoint that already has a scheme is not rewritten from the insecure flag."""
    client = _client(
        ClientConfig(
            content_capture=ContentCaptureMode.FULL,
            generation_export=_export_config(endpoint, insecure, "basic"),
        )
    )
    try:
        _queue_generation(client)
        capture = _Capture()
        capture.install(monkeypatch)
        url, attempt, raw = _flush(client, capture)
        _assert_request(
            endpoint, insecure, "basic", _GENERATION_PATH, [_PROMPT, _TOOL_RESULT], url, attempt, raw, scheme=scheme
        )
        assert urlparse(url).scheme == scheme
        assert attempt["tls"] is (scheme == "https")
    finally:
        client.shutdown()
