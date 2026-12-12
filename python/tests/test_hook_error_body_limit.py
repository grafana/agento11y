"""Error responses must stop at the same byte cap as successful responses.

A peer that can answer the helper URL chooses the error-body size. These tests
fail while the client reads that body without a limit, and pass once the read
stops at the existing cap before fail-open or the transport error returns.
"""

from __future__ import annotations

import logging
import socket
import threading
from collections.abc import Iterator
from contextlib import contextmanager
from datetime import timedelta

import pytest
from opentelemetry import trace

from agento11y import (
    ApiConfig,
    AuthConfig,
    Client,
    ClientConfig,
    GenerationExportConfig,
    HookContext,
    HookEvaluateRequest,
    HookInput,
    HookModel,
    HookPhase,
    HooksConfig,
    HookTransportError,
)
from agento11y._experiments_transport import (
    RetryPolicy,
    _MAX_RESPONSE_BYTES,
    get_experiment,
    upload_trial_artifact,
)
from agento11y.config import resolve_config
from agento11y.errors import ExperimentTransportError
from agento11y.hooks import _MAX_HOOK_RESPONSE_BYTES


@pytest.fixture(autouse=True)
def _quiet_error_body_log():
    """The uncapped reader copies the error body into a warning."""

    logger = logging.getLogger("agento11y")
    previous = logger.level
    logger.setLevel(logging.CRITICAL)
    yield
    logger.setLevel(previous)

# Larger than the kernel receive buffer on this host, so a client that stops at
# the cap cannot pull the rest of the body into the socket buffer.
_SLACK_BYTES = 1 << 20
_PLACEHOLDER_TOKEN = "placeholder-token"


class _Exchange:
    def __init__(self) -> None:
        self.sent = 0
        self.request_head = ""
        self.port = 0


def _oversized(cap: int) -> bytes:
    return b"Z" * (cap + _SLACK_BYTES + (64 << 10))


@contextmanager
def _error_peer(status: int, payload: bytes, *, chunked: bool) -> Iterator[_Exchange]:
    """Serves one HTTP error whose body is ``payload`` and records bytes pushed."""

    exchange = _Exchange()
    ready = threading.Event()
    finished = threading.Event()

    def _serve() -> None:
        server = socket.socket()
        server.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
        server.bind(("127.0.0.1", 0))
        server.listen(1)
        server.settimeout(5)
        exchange.port = server.getsockname()[1]
        ready.set()
        try:
            conn, _ = server.accept()
        except TimeoutError:
            server.close()
            finished.set()
            return
        conn.settimeout(5)
        try:
            _consume_request(conn, exchange)
            if chunked:
                _send_chunked(conn, status, payload, exchange)
            else:
                _send_content_length(conn, status, payload, exchange)
        except OSError:
            pass
        finally:
            conn.close()
            server.close()
            finished.set()

    thread = threading.Thread(target=_serve, daemon=True)
    thread.start()
    if not ready.wait(5):
        raise RuntimeError("error peer did not bind")
    try:
        yield exchange
    finally:
        finished.wait(5)
        thread.join(timeout=5)


def _consume_request(conn: socket.socket, exchange: _Exchange) -> None:
    buf = b""
    while b"\r\n\r\n" not in buf:
        chunk = conn.recv(65536)
        if not chunk:
            return
        buf += chunk
    head, _, rest = buf.partition(b"\r\n\r\n")
    exchange.request_head = head.decode("iso-8859-1", errors="replace")
    length = 0
    for line in exchange.request_head.split("\r\n"):
        if line.lower().startswith("content-length:"):
            length = int(line.split(":", 1)[1].strip())
    have = len(rest)
    while have < length:
        chunk = conn.recv(65536)
        if not chunk:
            return
        have += len(chunk)


def _send_content_length(conn: socket.socket, status: int, payload: bytes, exchange: _Exchange) -> None:
    header = (
        f"HTTP/1.1 {status} Error\r\n"
        "Content-Type: text/plain\r\n"
        f"Content-Length: {len(payload)}\r\n"
        "Connection: close\r\n"
        "\r\n"
    ).encode("ascii")
    conn.sendall(header)
    _push(conn, payload, exchange)


def _send_chunked(conn: socket.socket, status: int, payload: bytes, exchange: _Exchange) -> None:
    header = (
        f"HTTP/1.1 {status} Error\r\n"
        "Content-Type: text/plain\r\n"
        "Transfer-Encoding: chunked\r\n"
        "Connection: close\r\n"
        "\r\n"
    ).encode("ascii")
    conn.sendall(header)
    view = memoryview(payload)
    offset = 0
    step = 64 << 10
    while offset < len(view):
        block = view[offset : offset + step]
        frame = f"{len(block):x}\r\n".encode("ascii") + bytes(block) + b"\r\n"
        conn.sendall(frame)
        offset += len(block)
        exchange.sent = offset
    conn.sendall(b"0\r\n\r\n")


def _push(conn: socket.socket, payload: bytes, exchange: _Exchange) -> None:
    view = memoryview(payload)
    offset = 0
    step = 64 << 10
    while offset < len(view):
        sent = conn.send(view[offset : offset + step])
        if sent <= 0:
            return
        offset += sent
        exchange.sent = offset


def _assert_capped(exchange: _Exchange, cap: int) -> None:
    assert exchange.sent <= cap + _SLACK_BYTES, (
        f"error body accepted {exchange.sent} bytes, past the {cap} byte cap"
    )


def _hook_client(base_url: str, *, fail_open: bool) -> Client:
    return Client(
        ClientConfig(
            generation_export=GenerationExportConfig(
                protocol="http",
                endpoint=f"{base_url}/api/v1/generations:export",
                auth=AuthConfig(mode="bearer", bearer_token=_PLACEHOLDER_TOKEN),
                insecure=True,
                batch_size=1,
                flush_interval=timedelta(seconds=1),
                max_retries=0,
                initial_backoff=timedelta(milliseconds=1),
                max_backoff=timedelta(milliseconds=1),
            ),
            api=ApiConfig(endpoint=base_url),
            hooks=HooksConfig(enabled=True, fail_open=fail_open, timeout_seconds=5),
            tracer=trace.get_tracer("agento11y-hook-error-body"),
        )
    )


def _preflight() -> HookEvaluateRequest:
    return HookEvaluateRequest(
        phase=HookPhase.PREFLIGHT.value,
        context=HookContext(model=HookModel(provider="openai", name="gpt-4o")),
        input=HookInput(),
    )


def _assert_hook_request(exchange: _Exchange) -> None:
    head = exchange.request_head.lower()
    assert "post /api/v1/hooks:evaluate " in head
    assert "authorization: bearer placeholder-token" in head


def test_default_helper_url_is_local_and_hooks_fail_open() -> None:
    """The attack reaches the helper when hooks are enabled and no endpoint is set."""

    resolved = resolve_config(ClientConfig(hooks=HooksConfig(enabled=True)))
    assert resolved.api.endpoint == "http://localhost:8080"
    assert resolved.hooks.enabled is True
    assert resolved.hooks.fail_open is True


def test_hook_error_body_is_capped_before_fail_open() -> None:
    payload = _oversized(_MAX_HOOK_RESPONSE_BYTES)
    with _error_peer(500, payload, chunked=False) as exchange:
        client = _hook_client(f"http://127.0.0.1:{exchange.port}", fail_open=True)
        try:
            response = client.evaluate_hook(_preflight())
        finally:
            client.shutdown()
        assert response.action == "allow"
    _assert_hook_request(exchange)
    _assert_capped(exchange, _MAX_HOOK_RESPONSE_BYTES)


def test_hook_error_body_is_capped_before_fail_closed() -> None:
    payload = _oversized(_MAX_HOOK_RESPONSE_BYTES)
    with _error_peer(500, payload, chunked=False) as exchange:
        client = _hook_client(f"http://127.0.0.1:{exchange.port}", fail_open=False)
        try:
            with pytest.raises(HookTransportError):
                client.evaluate_hook(_preflight())
        finally:
            client.shutdown()
    _assert_hook_request(exchange)
    _assert_capped(exchange, _MAX_HOOK_RESPONSE_BYTES)


def test_chunked_hook_error_body_is_capped_before_fail_open() -> None:
    payload = _oversized(_MAX_HOOK_RESPONSE_BYTES)
    with _error_peer(500, payload, chunked=True) as exchange:
        client = _hook_client(f"http://127.0.0.1:{exchange.port}", fail_open=True)
        try:
            response = client.evaluate_hook(_preflight())
        finally:
            client.shutdown()
        assert response.action == "allow"
    _assert_hook_request(exchange)
    _assert_capped(exchange, _MAX_HOOK_RESPONSE_BYTES)


def test_experiment_json_error_body_is_capped() -> None:
    payload = _oversized(_MAX_RESPONSE_BYTES)
    policy = RetryPolicy(max_retries=0, initial_backoff=0, max_backoff=0, timeout=5)
    with _error_peer(500, payload, chunked=False) as exchange:
        with pytest.raises(ExperimentTransportError):
            get_experiment(
                api_endpoint=f"http://127.0.0.1:{exchange.port}",
                insecure=True,
                headers={"Authorization": f"Bearer {_PLACEHOLDER_TOKEN}"},
                experiment_id="exp-1",
                retry=policy,
            )
    assert "authorization: bearer placeholder-token" in exchange.request_head.lower()
    _assert_capped(exchange, _MAX_RESPONSE_BYTES)


def test_experiment_bytes_error_body_is_capped() -> None:
    payload = _oversized(_MAX_RESPONSE_BYTES)
    policy = RetryPolicy(max_retries=0, initial_backoff=0, max_backoff=0, timeout=5)
    with _error_peer(500, payload, chunked=False) as exchange:
        with pytest.raises(ExperimentTransportError):
            upload_trial_artifact(
                api_endpoint=f"http://127.0.0.1:{exchange.port}",
                insecure=True,
                headers={"Authorization": f"Bearer {_PLACEHOLDER_TOKEN}"},
                experiment_id="exp-1",
                trial_id="trial-1",
                name="note",
                kind="text",
                content=b"note",
                retry=policy,
            )
    _assert_capped(exchange, _MAX_RESPONSE_BYTES)
