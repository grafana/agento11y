"""HTTP export responses must not be buffered without a size bound.

A peer that accepts the export connection can answer HTTP 200 (or, for
conversation ratings, an error status) with a body as large as it wants.
The request timeout is a socket deadline, so a fast sender finishes inside
it. These tests fail while the client retains that body, and pass when the
flush or rating call no longer keeps memory proportional to it.

A normal small success body must still be accepted.
"""

from __future__ import annotations

import os
import threading
import tracemalloc
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest
from agento11y import (
    ApiConfig,
    Client,
    ClientConfig,
    ConversationRatingInput,
    ConversationRatingValue,
    GenerationExportConfig,
    GenerationStart,
    ModelRef,
    WorkflowStep,
)
from opentelemetry.sdk.trace import TracerProvider

# Larger than a generation-export or rating result, and large enough that a
# bounded read (including a decoded copy of a modest prefix) stays under it
# while buffering the whole body does not.
_BODY_BYTES = 64 * 1024 * 1024
_CHUNK = b"x" * (1024 * 1024)
_EXPORT_TIMEOUT = timedelta(seconds=5)


@pytest.fixture(autouse=True)
def _clear_export_env(monkeypatch: pytest.MonkeyPatch) -> None:
    for key in list(os.environ):
        if key.startswith("AGENTO11Y_") or key.startswith("SIGIL_"):
            monkeypatch.delenv(key, raising=False)


class _ReuseHTTPServer(HTTPServer):
    allow_reuse_address = True


def _server(handler: type[BaseHTTPRequestHandler], port: int = 0) -> HTTPServer:
    server = _ReuseHTTPServer(("127.0.0.1", port), handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    server.serve_thread = thread  # type: ignore[attr-defined]
    thread.start()
    return server


def _stop(server: HTTPServer, client: Client | None) -> None:
    if client is not None:
        client.shutdown()
    server.shutdown()
    server.server_close()
    thread = getattr(server, "serve_thread", None)
    if thread is not None:
        thread.join(timeout=5)


def _client(
    *,
    endpoint: str | None,
    api_endpoint: str | None = None,
    protocol: str = "http",
) -> Client:
    export = GenerationExportConfig(
        protocol=protocol,
        batch_size=100,
        flush_interval=timedelta(hours=1),
        max_retries=0,
        initial_backoff=timedelta(milliseconds=1),
        max_backoff=timedelta(milliseconds=1),
        export_timeout=_EXPORT_TIMEOUT,
    )
    if endpoint is not None:
        export.endpoint = endpoint
    config = ClientConfig(
        generation_export=export,
        tracer=TracerProvider().get_tracer("agento11y-export-bound-test"),
    )
    if api_endpoint is not None:
        config.api = ApiConfig(endpoint=api_endpoint)
    return Client(config)


def _peak_during(call) -> tuple[int, Exception | None]:
    tracemalloc.start()
    caught: Exception | None = None
    try:
        call()
    except Exception as exc:  # noqa: BLE001
        caught = exc
    finally:
        _current, peak = tracemalloc.get_traced_memory()
        tracemalloc.stop()
    return peak, caught


def _assert_body_not_retained(peak: int, caught: Exception | None, *, what: str) -> None:
    # A socket timeout that cuts the read short must not look like a pass.
    # The body is delivered immediately, so a size bound has to be what stops it.
    assert caught is None or "timed out" not in str(caught).lower(), (
        f"{what} hit the socket timeout before the body was fully offered: {caught}"
    )
    assert peak < _BODY_BYTES, (
        f"{what} retained {peak} bytes from a {_BODY_BYTES}-byte HTTP body that arrived inside the socket timeout"
    )


class _HugeBodyHandler(BaseHTTPRequestHandler):
    """Speaks a success or error status whose body is far larger than a result."""

    status = 200

    def do_POST(self) -> None:  # noqa: N802
        length = int(self.headers.get("Content-Length", "0") or "0")
        if length:
            self.rfile.read(length)
        self.server.paths.append(self.path.split("?", 1)[0])  # type: ignore[attr-defined]
        try:
            self.send_response(self.status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(_BODY_BYTES))
            self.end_headers()
            remaining = _BODY_BYTES
            while remaining:
                size = min(len(_CHUNK), remaining)
                self.wfile.write(_CHUNK[:size])
                remaining -= size
        except (BrokenPipeError, ConnectionResetError, ConnectionAbortedError):
            return

    def log_message(self, _format: str, *_args) -> None:  # noqa: A003
        return


class _SmallResultHandler(BaseHTTPRequestHandler):
    def do_POST(self) -> None:  # noqa: N802
        length = int(self.headers.get("Content-Length", "0") or "0")
        if length:
            self.rfile.read(length)
        self.server.paths.append(self.path.split("?", 1)[0])  # type: ignore[attr-defined]
        if self.path.split("?", 1)[0].endswith("/ratings"):
            body = (
                b'{"rating":{"rating_id":"rat-1","conversation_id":"conv-1",'
                b'"rating":"CONVERSATION_RATING_VALUE_GOOD","created_at":"2026-02-13T12:00:00Z"},'
                b'"summary":{"total_count":1,"good_count":1,"bad_count":0,'
                b'"latest_rating":"CONVERSATION_RATING_VALUE_GOOD",'
                b'"latest_rated_at":"2026-02-13T12:00:00Z","has_bad_rating":false}}'
            )
        else:
            body = b'{"results":[]}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, _format: str, *_args) -> None:  # noqa: A003
        return


def _listen(handler: type[BaseHTTPRequestHandler], port: int = 0) -> HTTPServer:
    server = _server(handler, port)
    server.paths = []  # type: ignore[attr-defined]
    return server


def _enqueue_generation(client: Client) -> None:
    recorder = client.start_generation(
        GenerationStart(
            model=ModelRef(provider="test", name="model"),
            id="gen-bound",
            conversation_id="conv-bound",
        )
    )
    recorder.end()


def _enqueue_workflow_step(client: Client) -> None:
    client.enqueue_workflow_step(WorkflowStep(id="wfs-bound", conversation_id="conv-bound", step_name="route"))


def _flush_oversized(client: Client, *, what: str) -> None:
    peak, caught = _peak_during(client.flush)
    _assert_body_not_retained(peak, caught, what=what)


def test_schemeless_http_generation_flush_bounds_success_body() -> None:
    server = _listen(_HugeBodyHandler)
    port = server.server_address[1]
    client = _client(endpoint=f"127.0.0.1:{port}")
    try:
        _enqueue_generation(client)
        _flush_oversized(client, what="generation flush")
        assert server.paths == ["/api/v1/generations:export"]  # type: ignore[attr-defined]
    finally:
        _stop(server, client)


def test_schemeless_http_workflow_step_flush_bounds_success_body() -> None:
    server = _listen(_HugeBodyHandler)
    port = server.server_address[1]
    client = _client(endpoint=f"127.0.0.1:{port}")
    try:
        _enqueue_workflow_step(client)
        _flush_oversized(client, what="workflow-step flush")
        assert server.paths == ["/api/v1/workflow-steps:export"]  # type: ignore[attr-defined]
    finally:
        _stop(server, client)


def test_unset_http_endpoint_flushes_to_localhost_and_bounds_success_bodies() -> None:
    """Protocol http with no endpoint exports to localhost:4317 over cleartext HTTP."""
    server = _listen(_HugeBodyHandler, 4317)
    # Endpoint left unset: resolve_config falls back to localhost:4317, and a
    # schemeless host is requested as http://localhost:4317.
    client = _client(endpoint=None)
    try:
        _enqueue_generation(client)
        generation_peak, _generation_error = _peak_during(client.flush)
        _enqueue_workflow_step(client)
        workflow_peak, _workflow_error = _peak_during(client.flush)
        assert server.paths == [  # type: ignore[attr-defined]
            "/api/v1/generations:export",
            "/api/v1/workflow-steps:export",
        ]
        _assert_body_not_retained(generation_peak, _generation_error, what="default-endpoint generation flush")
        _assert_body_not_retained(workflow_peak, _workflow_error, what="default-endpoint workflow-step flush")
    finally:
        _stop(server, client)


def test_conversation_rating_bounds_success_body() -> None:
    server = _listen(_HugeBodyHandler)
    port = server.server_address[1]
    client = _client(
        endpoint="127.0.0.1:9",
        api_endpoint=f"http://127.0.0.1:{port}",
        protocol="none",
    )
    try:
        peak, caught = _peak_during(
            lambda: client.submit_conversation_rating(
                "conv-1",
                ConversationRatingInput(rating_id="rat-1", rating=ConversationRatingValue.GOOD),
            )
        )
        _assert_body_not_retained(peak, caught, what="conversation rating")
        assert server.paths == ["/api/v1/conversations/conv-1/ratings"]  # type: ignore[attr-defined]
    finally:
        _stop(server, client)


def test_conversation_rating_bounds_error_body() -> None:
    class _ErrorHandler(_HugeBodyHandler):
        status = 500

    server = _listen(_ErrorHandler)
    port = server.server_address[1]
    client = _client(
        endpoint="127.0.0.1:9",
        api_endpoint=f"http://127.0.0.1:{port}",
        protocol="none",
    )
    try:
        peak, caught = _peak_during(
            lambda: client.submit_conversation_rating(
                "conv-1",
                ConversationRatingInput(rating_id="rat-1", rating=ConversationRatingValue.GOOD),
            )
        )
        _assert_body_not_retained(peak, caught, what="conversation rating error")
        assert server.paths == ["/api/v1/conversations/conv-1/ratings"]  # type: ignore[attr-defined]
    finally:
        _stop(server, client)


def test_small_http_success_bodies_are_still_accepted() -> None:
    server = _listen(_SmallResultHandler)
    port = server.server_address[1]
    client = _client(endpoint=f"127.0.0.1:{port}", api_endpoint=f"http://127.0.0.1:{port}")
    try:
        _enqueue_generation(client)
        client.flush()
        _enqueue_workflow_step(client)
        client.flush()
        client.submit_conversation_rating(
            "conv-1",
            ConversationRatingInput(rating_id="rat-1", rating=ConversationRatingValue.GOOD),
        )
        assert server.paths == [  # type: ignore[attr-defined]
            "/api/v1/generations:export",
            "/api/v1/workflow-steps:export",
            "/api/v1/conversations/conv-1/ratings",
        ]
    finally:
        _stop(server, client)
