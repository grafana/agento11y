"""Helper HTTP responses must stop at the existing response cap.

Hook success bodies stop at 4 MiB (``python/agento11y/hooks.py``) and experiment
calls stop at 8 MiB (``python/agento11y/_experiments_transport.py``). The
conversation-rating client, hook HTTP errors, and experiment HTTP errors read
the peer's entire body into memory. These tests fail while that is true and
pass once each of those reads stops at the larger of the two caps and drops
the rest.

The generation HTTP exporter's success reads (``python/agento11y/exporters/http.py``)
share the unbounded read and are covered here too. ``experiments/experiment.py``
reads a caller-supplied local file, not a helper response, and is not covered.
"""

from __future__ import annotations

import socket
import threading
from collections.abc import Callable, Iterator
from contextlib import contextmanager
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, HTTPServer

from agento11y import (
    ApiConfig,
    Client,
    ClientConfig,
    ConversationRatingInput,
    ConversationRatingValue,
    GenerationExportConfig,
    HookContext,
    HookEvaluateRequest,
    HookInput,
    HooksConfig,
)
from agento11y.experiments.client import Client as ExperimentClient
from agento11y.exporters.http import HTTPGenerationExporter
from agento11y.models import ExportGenerationsRequest, ExportWorkflowStepsRequest, Generation, WorkflowStep
from opentelemetry import trace

# Larger of _MAX_HOOK_RESPONSE_BYTES (4 MiB) and _MAX_RESPONSE_BYTES (8 MiB).
# A fix may use either cap. Buffering more than this is the bug.
_CAP_BYTES = 8 << 20
_OVERSHOOT_BYTES = 256 << 10
# Room for the status line, response headers, and one buffered-reader fill
# past a capped read. Far smaller than the overshoot, so an uncapped read fails.
_READ_SLACK_BYTES = 32 << 10
_OVERSIZED_BODY = b"A" * (_CAP_BYTES + _OVERSHOOT_BYTES)


def test_rating_success_body_is_capped() -> None:
    """A 2xx rating body past the cap must not be buffered."""

    _assert_capped(200, lambda base: _submit_rating(base))


def test_rating_http_error_body_is_capped() -> None:
    """An HTTP error rating body past the cap must not be buffered or kept on the error."""

    _assert_capped(500, lambda base: _submit_rating(base))


def test_rating_validation_error_body_is_capped() -> None:
    """The 400 rating path uses the same uncapped HTTPError read."""

    _assert_capped(400, lambda base: _submit_rating(base))


def test_hook_http_error_body_is_capped() -> None:
    """Hook evaluation already caps success bodies. HTTP error bodies are uncapped."""

    def call(base: str) -> None:
        client = _core_client(base)
        try:
            client.evaluate_hook(
                HookEvaluateRequest(phase="preflight", context=HookContext(), input=HookInput()),
                hooks=HooksConfig(enabled=True, fail_open=False, timeout_seconds=10),
            )
        finally:
            client.shutdown()

    _assert_capped(500, call)


def test_collection_members_http_error_body_is_capped() -> None:
    """Conversation helper reads share the uncapped experiment error-body read."""

    def call(base: str) -> None:
        client = _core_client(base)
        try:
            client.list_collection_members("collection-1")
        finally:
            client.shutdown()

    _assert_capped(400, call)


def test_conversation_get_http_error_body_is_capped() -> None:
    """get_conversation uses the same uncapped error-body read as other JSON helper calls."""

    def call(base: str) -> None:
        client = _core_client(base)
        try:
            client.get_conversation("conversation-1")
        finally:
            client.shutdown()

    _assert_capped(400, call)


def test_experiment_upsert_http_error_body_is_capped() -> None:
    """Experiment lifecycle calls cap success bodies and leave HTTP error bodies uncapped."""

    def call(base: str) -> None:
        from agento11y import CreateExperimentRequest

        client = ExperimentClient(base, ingest_token="placeholder-token", timeout=10)
        client.upsert_experiment(CreateExperimentRequest(name="run-1"))

    _assert_capped(400, call)


def test_trial_artifact_upload_http_error_body_is_capped() -> None:
    """Artifact upload uses the byte request path, which shares the uncapped error read."""

    def call(base: str) -> None:
        client = ExperimentClient(base, ingest_token="placeholder-token", timeout=10)
        client.upload_artifact(
            parent_id="trial-1",
            experiment_id="experiment-1",
            name="blob",
            kind="binary",
            content=b"placeholder",
            mime="application/octet-stream",
        )

    _assert_capped(400, call)


def test_generation_export_success_body_is_capped() -> None:
    """HTTP generation export reads the success body with no cap."""

    def call(base: str) -> None:
        exporter = HTTPGenerationExporter(endpoint=base, timeout=10)
        exporter.export_generations(ExportGenerationsRequest(generations=[Generation(id="gen-1")]))

    _assert_capped(200, call)


def test_workflow_step_export_success_body_is_capped() -> None:
    """HTTP workflow-step export reads the success body with no cap."""

    def call(base: str) -> None:
        exporter = HTTPGenerationExporter(endpoint=base, timeout=10)
        exporter.export_workflow_steps(
            ExportWorkflowStepsRequest(workflow_steps=[WorkflowStep(id="step-1", step_name="answer")])
        )

    _assert_capped(200, call)


def _assert_capped(status: int, call: Callable[[str], None]) -> None:
    server, thread = _start_server(status)
    host, port = server.server_address
    base = f"http://{host}:{port}"
    try:
        with _count_bytes_from_peer(port) as received:
            try:
                call(base)
            except Exception as exc:
                message_len = len(str(exc))
            else:
                raise AssertionError("oversized helper response was accepted")
        if message_len > _CAP_BYTES + 512:
            raise AssertionError(
                f"error kept {message_len} bytes from a helper body of {len(_OVERSIZED_BODY)}"
            )
        total = received()
        if total > _CAP_BYTES + 1 + _READ_SLACK_BYTES:
            raise AssertionError(
                f"read {total} bytes from a {len(_OVERSIZED_BODY)}-byte helper body; cap is {_CAP_BYTES}"
            )
    finally:
        server.shutdown()
        server.server_close()
        thread.join(timeout=5)


def _submit_rating(base: str) -> None:
    client = _core_client(base)
    try:
        client.submit_conversation_rating(
            "conversation-1",
            ConversationRatingInput(rating_id="rating-1", rating=ConversationRatingValue.GOOD),
        )
    finally:
        client.shutdown()


def _core_client(base: str) -> Client:
    return Client(
        ClientConfig(
            api=ApiConfig(endpoint=base),
            generation_export=GenerationExportConfig(
                protocol="none",
                endpoint=base,
                max_retries=0,
                initial_backoff=timedelta(milliseconds=1),
                max_backoff=timedelta(milliseconds=1),
            ),
            tracer=trace.get_tracer("agento11y-helper-response-limit-test"),
        )
    )


def _start_server(status: int) -> tuple[HTTPServer, threading.Thread]:
    class _Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def do_GET(self) -> None:  # noqa: N802
            self._respond()

        def do_POST(self) -> None:  # noqa: N802
            self._respond()

        def do_PATCH(self) -> None:  # noqa: N802
            self._respond()

        def _respond(self) -> None:
            length = int(self.headers.get("Content-Length", "0") or "0")
            if length:
                self.rfile.read(length)
            try:
                self.send_response(status)
                self.send_header("Content-Type", "application/octet-stream")
                self.send_header("Content-Length", str(len(_OVERSIZED_BODY)))
                self.send_header("Connection", "close")
                self.end_headers()
                view = memoryview(_OVERSIZED_BODY)
                sent = 0
                while sent < len(view):
                    written = self.wfile.write(view[sent : sent + 65536])
                    if not written:
                        break
                    sent += written
                    self.wfile.flush()
            except (BrokenPipeError, ConnectionResetError, ConnectionAbortedError):
                return

        def log_message(self, _format: str, *_args: object) -> None:
            return

    server = HTTPServer(("127.0.0.1", 0), _Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server, thread


@contextmanager
def _count_bytes_from_peer(peer_port: int) -> Iterator[Callable[[], int]]:
    """Count bytes this process reads from a socket whose peer is ``peer_port``.

    The read still goes through the real socket. The count is how much of the
    helper body the SDK pulled into the process.
    """

    received = 0
    original_recv = socket.socket.recv
    original_recv_into = socket.socket.recv_into

    def _counts(sock: socket.socket) -> bool:
        try:
            return sock.getpeername()[1] == peer_port
        except OSError:
            return False

    def recv(self: socket.socket, bufsize: int, flags: int = 0) -> bytes:
        nonlocal received
        data = original_recv(self, bufsize, flags)
        if _counts(self):
            received += len(data)
        return data

    def recv_into(self: socket.socket, buffer: object, nbytes: int = 0, flags: int = 0) -> int:
        nonlocal received
        count = original_recv_into(self, buffer, nbytes, flags)
        if _counts(self) and count:
            received += count
        return count

    socket.socket.recv = recv  # type: ignore[method-assign]
    socket.socket.recv_into = recv_into  # type: ignore[method-assign]
    try:
        yield lambda: received
    finally:
        socket.socket.recv = original_recv  # type: ignore[method-assign]
        socket.socket.recv_into = original_recv_into  # type: ignore[method-assign]
