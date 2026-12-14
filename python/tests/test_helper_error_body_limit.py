"""Oversized helper-API error bodies must not be buffered.

Successful responses on this transport are capped. An HTTP error, including one
the client retries, has to stay inside that same ceiling. These tests fail while
the error reader still accepts the peer's whole body.
"""

from __future__ import annotations

import gc
import os
import socket
import threading
import time
import tracemalloc
import urllib.parse
from collections.abc import Callable

import pytest
from agento11y import _experiments_transport as transport
from agento11y.client import Client
from agento11y.config import ClientConfig, GenerationExportConfig, resolve_config
from agento11y.experiments import Client as ExperimentClient
from agento11y.experiments.control import EvaluatorsClient
from agento11y.experiments.suites import TestSuitesClient
from agento11y.models import CreateExperimentRequest, ScoreItem, ScoreValue

# The attacker body is larger than several in-memory copies of a capped read.
# A client that buffers the body therefore exceeds the allowance even when only
# one copy is live; a client that stops at the success ceiling stays under it.
_BODY_FACTOR = 8
_COPY_FACTOR = 5
_SLACK_BYTES = 4 << 20
_PLACEHOLDER_TOKEN = "placeholder"


class OversizedErrorPeer:
    """Local HTTP peer that answers every request with a large 500 body."""

    def __init__(self, body_size: int, addresses: list[tuple[int, tuple]] | None = None) -> None:
        self.body_size = body_size
        self.attempts: list[int] = []
        self._lock = threading.Lock()
        self._inflight = 0
        self._chunk = b"e" * (64 << 10)
        self._closed = False
        self._listeners: list[socket.socket] = []
        self._threads: list[threading.Thread] = []
        if addresses is None:
            addresses = [(socket.AF_INET, ("127.0.0.1", 0))]
        for family, sockaddr in addresses:
            listener = socket.socket(family, socket.SOCK_STREAM)
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            if family == socket.AF_INET6:
                listener.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
            listener.bind(sockaddr)
            listener.listen(32)
            listener.settimeout(0.2)
            self._listeners.append(listener)
            thread = threading.Thread(target=self._accept_loop, args=(listener,), daemon=True)
            thread.start()
            self._threads.append(thread)
        bound = self._listeners[0].getsockname()
        self.host = bound[0]
        self.port = bound[1]

    @property
    def url(self) -> str:
        host = self.host
        if ":" in host:
            host = f"[{host}]"
        return f"http://{host}:{self.port}"

    def close(self) -> None:
        self._closed = True
        for listener in self._listeners:
            try:
                listener.close()
            except OSError:
                pass
        for thread in self._threads:
            thread.join(timeout=2)

    def wait_idle(self, timeout: float = 5) -> None:
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            with self._lock:
                if self._inflight == 0:
                    return
            time.sleep(0.02)
        with self._lock:
            if self._inflight == 0:
                return

    def _accept_loop(self, listener: socket.socket) -> None:
        while not self._closed:
            try:
                conn, _addr = listener.accept()
            except TimeoutError:
                continue
            except OSError:
                return
            with self._lock:
                self._inflight += 1
            try:
                sent = self._serve(conn)
            finally:
                try:
                    conn.close()
                except OSError:
                    pass
                with self._lock:
                    self.attempts.append(sent)
                    self._inflight -= 1

    def _serve(self, conn: socket.socket) -> int:
        conn.settimeout(5)
        try:
            conn.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)
        except OSError:
            pass
        self._read_request(conn)
        header = (
            "HTTP/1.1 500 Internal Server Error\r\n"
            "Content-Type: text/plain; charset=utf-8\r\n"
            f"Content-Length: {self.body_size}\r\n"
            "Connection: close\r\n"
            "\r\n"
        ).encode("ascii")
        sent_body = 0
        try:
            conn.sendall(header)
            while sent_body < self.body_size:
                take = min(len(self._chunk), self.body_size - sent_body)
                written = conn.send(self._chunk[:take])
                if written <= 0:
                    break
                sent_body += written
        except (TimeoutError, ConnectionError, OSError):
            pass
        return sent_body

    @staticmethod
    def _read_request(conn: socket.socket) -> None:
        buf = b""
        while b"\r\n\r\n" not in buf:
            part = conn.recv(4096)
            if not part:
                return
            buf += part
            if len(buf) > (1 << 20):
                return
        header, rest = buf.split(b"\r\n\r\n", 1)
        length = 0
        for line in header.split(b"\r\n")[1:]:
            if line.lower().startswith(b"content-length:"):
                length = int(line.split(b":", 1)[1].strip() or b"0")
        missing = length - len(rest)
        while missing > 0:
            part = conn.recv(min(4096, missing))
            if not part:
                return
            missing -= len(part)


def _body_size() -> int:
    return transport._MAX_RESPONSE_BYTES * _BODY_FACTOR


def _allowance() -> int:
    allowance = transport._MAX_RESPONSE_BYTES * _COPY_FACTOR + _SLACK_BYTES
    if allowance >= _body_size():
        raise RuntimeError("error-body allowance must stay below the attacker body")
    return allowance


def _fast_retry() -> transport.RetryPolicy:
    """Transport default retry count, without sleeping between attempts."""

    defaults = transport.RetryPolicy()
    return transport.RetryPolicy(
        max_retries=defaults.max_retries,
        initial_backoff=0,
        max_backoff=0,
        timeout=10,
    )


def _clear_sdk_env(monkeypatch: pytest.MonkeyPatch) -> None:
    for key in list(os.environ):
        if key.startswith("AGENTO11Y_") or key.startswith("SIGIL_"):
            monkeypatch.delenv(key, raising=False)


def _peer_on_resolved_endpoint(url: str, body_size: int) -> OversizedErrorPeer:
    parsed = urllib.parse.urlparse(url)
    if parsed.scheme != "http" or parsed.hostname is None:
        raise AssertionError(f"helper endpoint is not an HTTP URL: {url}")
    port = parsed.port or 80
    infos = socket.getaddrinfo(parsed.hostname, port, type=socket.SOCK_STREAM)
    addresses: list[tuple[int, tuple]] = []
    seen: set[tuple[int, str, int]] = set()
    for family, _socktype, _proto, _canon, sockaddr in infos:
        key = (family, sockaddr[0], sockaddr[1])
        if key in seen:
            continue
        seen.add(key)
        addresses.append((family, sockaddr))
    if not addresses:
        raise AssertionError(f"helper endpoint {url} did not resolve")
    return OversizedErrorPeer(body_size, addresses)


def _assert_bounded(call: Callable[[], object], peer: OversizedErrorPeer) -> None:
    gc.collect()
    tracemalloc.start()
    try:
        raised = True
        try:
            call()
            raised = False
        except Exception:
            pass
        _current, peak = tracemalloc.get_traced_memory()
    finally:
        tracemalloc.stop()
    gc.collect()
    peer.wait_idle()
    allowance = _allowance()
    assert peer.attempts, "helper call never reached the peer"
    assert raised, "oversized HTTP 500 was treated as success"
    assert peak <= allowance, (
        f"buffered {peak} bytes of a {peer.body_size}-byte HTTP 500 "
        f"across {len(peer.attempts)} attempt(s); limit is {allowance} bytes"
    )


def _experiment_client(url: str) -> ExperimentClient:
    client = ExperimentClient(url, ingest_token=_PLACEHOLDER_TOKEN)
    client._retry = _fast_retry()
    return client


def _score() -> ScoreItem:
    return ScoreItem(
        score_id="score-1",
        evaluator_id="evaluator-1",
        evaluator_version="v1",
        score_key="reward",
        value=ScoreValue(number=1.0),
        generation_id="gen-1",
    )


_OPERATIONS: list[tuple[str, Callable[[str], object]]] = [
    (
        "experiments.upsert_experiment",
        lambda url: _experiment_client(url).upsert_experiment(CreateExperimentRequest(name="run-1")),
    ),
    (
        "experiments.get_experiment",
        lambda url: transport.get_experiment(
            api_endpoint=url,
            insecure=False,
            headers={},
            experiment_id="exp-1",
            retry=_fast_retry(),
        ),
    ),
    (
        "experiments.finalize",
        lambda url: _experiment_client(url).finalize("exp-1", status="completed"),
    ),
    (
        "experiments.export_scores",
        lambda url: _experiment_client(url).export_scores([_score()]),
    ),
    (
        "experiments.export_generation",
        lambda url: _experiment_client(url).export_generation(
            generation_id="gen-1",
            conversation_id="conv-1",
            input_text="hello",
            output_text="world",
        ),
    ),
    (
        "experiments.upsert_trial",
        lambda url: _experiment_client(url).upsert_trial("exp-1", trial_id="trial-1", test_case_id="case-1"),
    ),
    (
        "experiments.update_trial",
        lambda url: _experiment_client(url).update_trial("exp-1", "trial-1", status="completed"),
    ),
    (
        "experiments.trigger_trial_evaluation",
        lambda url: _experiment_client(url).trigger_trial_evaluation("exp-1", "trial-1", evaluator_id="evaluator-1"),
    ),
    (
        "experiments.get_trial_evaluation",
        lambda url: _experiment_client(url).get_trial_evaluation("exp-1", "trial-1", "evaluation-1"),
    ),
    (
        "experiments.upload_artifact",
        lambda url: _experiment_client(url).upload_artifact(
            parent_id="trial-1",
            name="note.txt",
            kind="text",
            content=b"note",
            experiment_id="exp-1",
        ),
    ),
    (
        "experiments.list_scores",
        lambda url: _experiment_client(url).list_scores("exp-1"),
    ),
    (
        "experiments.get_report",
        lambda url: _experiment_client(url).get_report("exp-1"),
    ),
    (
        "suites.get_suite",
        lambda url: TestSuitesClient(control_endpoint=url, service_account_token=_PLACEHOLDER_TOKEN).get_suite(
            "suite-1"
        ),
    ),
    (
        "evaluators.get",
        lambda url: EvaluatorsClient(control_endpoint=url, service_account_token=_PLACEHOLDER_TOKEN).get(
            "evaluator-1"
        ),
    ),
]


@pytest.mark.parametrize("operation", _OPERATIONS, ids=[name for name, _invoke in _OPERATIONS])
def test_helper_operation_bounds_oversized_error_body(operation: tuple[str, Callable[[str], object]]) -> None:
    _name, invoke = operation
    peer = OversizedErrorPeer(_body_size())
    try:
        _assert_bounded(lambda: invoke(peer.url), peer)
    finally:
        peer.close()


def test_default_loopback_conversation_lookup_bounds_oversized_error_body(monkeypatch: pytest.MonkeyPatch) -> None:
    """Unset endpoint: conversation lookup uses the default loopback helper."""

    _clear_sdk_env(monkeypatch)
    resolved = resolve_config(ClientConfig(), env={})
    parsed = urllib.parse.urlparse(resolved.api.endpoint)
    assert parsed.scheme == "http"
    assert parsed.hostname in {"localhost", "127.0.0.1", "::1"}
    peer = _peer_on_resolved_endpoint(resolved.api.endpoint, _body_size())
    client = Client(ClientConfig(generation_export=GenerationExportConfig(protocol="none")))
    try:
        _assert_bounded(lambda: client.get_conversation("conv-1"), peer)
    finally:
        client.shutdown()
        peer.close()


def test_default_loopback_collection_members_bounds_oversized_error_body(monkeypatch: pytest.MonkeyPatch) -> None:
    """Unset endpoint: collection member list uses the default loopback helper."""

    _clear_sdk_env(monkeypatch)
    resolved = resolve_config(ClientConfig(), env={})
    peer = _peer_on_resolved_endpoint(resolved.api.endpoint, _body_size())
    client = Client(ClientConfig(generation_export=GenerationExportConfig(protocol="none")))
    try:
        _assert_bounded(lambda: client.list_collection_members("col-1"), peer)
    finally:
        client.shutdown()
        peer.close()
