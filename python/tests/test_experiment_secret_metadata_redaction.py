"""Secret redaction on the Python experiments export path.

Score metadata and generation metadata and tags are JSON objects. A credential
that is not a known token shape, stored under a sensitive key, must not appear
in the body posted to Agent Observability. Ordinary text stays, and known
token shapes in ordinary strings are still redacted.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

from agento11y.experiments import Client as ExperimentClient
from agento11y.models import ScoreItem, ScoreValue

# Obvious placeholders. They are not token shapes, so text-only patterns do not
# match them unless the sensitive key is still visible to the redactor.
_PASSWORD = "placeholder-password"
_CLIENT_SECRET = "placeholder-client-secret"
_AUTHORIZATION = "placeholder-authorization"
_COOKIE = "placeholder-cookie"
_API_KEY = "placeholder-api-key"
_SECRET = "placeholder-secret"
_TOKEN = "placeholder-token"
_NESTED_PASSWORD = "placeholder-nested-password"
_LIST_PASSWORD = "placeholder-list-password"
_ORDINARY = "visible-label"
_TOKEN_SHAPED = "glc_" + ("a" * 24)

_SENSITIVE_VALUES = (
    _PASSWORD,
    _CLIENT_SECRET,
    _AUTHORIZATION,
    _COOKIE,
    _API_KEY,
    _SECRET,
    _TOKEN,
    _NESTED_PASSWORD,
    _LIST_PASSWORD,
)


class _Recorder:
    def __init__(self) -> None:
        self.requests: list[dict[str, object]] = []
        self._responses: list[tuple[int, object]] = []
        self._lock = threading.Lock()

    def push(self, status: int, body: object) -> None:
        self._responses.append((status, body))

    def take(self) -> tuple[int, object]:
        with self._lock:
            if len(self._responses) == 1:
                return self._responses[0]
            return self._responses.pop(0)


def _make_handler(recorder: _Recorder):
    class _Handler(BaseHTTPRequestHandler):
        def _handle(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b""
            recorder.requests.append(
                {
                    "method": self.command,
                    "path": self.path,
                    "raw_payload": raw,
                    "payload": json.loads(raw.decode("utf-8")) if raw else None,
                }
            )
            status, body = recorder.take()
            encoded = json.dumps(body).encode("utf-8")
            self.send_response(status)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(encoded)))
            self.end_headers()
            self.wfile.write(encoded)

        do_POST = _handle

        def log_message(self, _format, *_args):  # noqa: A003
            return

    return _Handler


def _serve(recorder: _Recorder) -> HTTPServer:
    server = HTTPServer(("127.0.0.1", 0), _make_handler(recorder))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def _client(server: HTTPServer) -> ExperimentClient:
    # Default redact_secrets stays on. The ingest token is not one of the
    # placeholders asserted below.
    return ExperimentClient(
        f"http://127.0.0.1:{server.server_address[1]}",
        ingest_token="ingest-token",
    )


def _uploaded(recorder: _Recorder) -> bytes:
    parts: list[bytes] = []
    for request in recorder.requests:
        raw = request["raw_payload"]
        if isinstance(raw, bytes):
            parts.append(raw)
    return b"\n".join(parts)


def _assert_credentials_withheld(body: bytes) -> None:
    decoded = body.decode("utf-8")
    for credential in _SENSITIVE_VALUES:
        assert credential not in decoded
    assert _TOKEN_SHAPED not in decoded
    assert _ORDINARY in decoded


def test_score_export_withholds_credentials_stored_under_sensitive_metadata_keys() -> None:
    recorder = _Recorder()
    recorder.push(200, {"results": [{"score_id": "score-1", "accepted": True}]})
    server = _serve(recorder)
    try:
        client = _client(server)
        assert client.redact_secrets is True
        client.export_scores(
            [
                ScoreItem(
                    score_id="score-1",
                    trial_id="trial-1",
                    evaluator_id="judge",
                    evaluator_version="1",
                    score_key="final",
                    value=ScoreValue(number=1),
                    metadata={
                        "password": _PASSWORD,
                        "client_secret": _CLIENT_SECRET,
                        "authorization": _AUTHORIZATION,
                        "cookie": _COOKIE,
                        "api_key": _API_KEY,
                        "token": _TOKEN,
                        "nested": {"secret": _SECRET, "password": _NESTED_PASSWORD},
                        "attempts": [{"password": _LIST_PASSWORD}],
                        "note": _ORDINARY,
                        "trace": f"saw {_TOKEN_SHAPED}",
                    },
                )
            ]
        )

        assert recorder.requests
        assert recorder.requests[0]["path"] == "/api/v1/scores:export"
        _assert_credentials_withheld(_uploaded(recorder))
    finally:
        server.shutdown()
        server.server_close()


def test_generation_export_withholds_credentials_stored_under_sensitive_metadata_and_tag_keys() -> None:
    recorder = _Recorder()
    recorder.push(200, {"results": [{"generation_id": "gen-1", "accepted": True}]})
    server = _serve(recorder)
    try:
        client = _client(server)
        assert client.redact_secrets is True
        client.record_generation(
            "gen-1",
            conversation_id="conv-1",
            output_text="done",
            tags={
                "password": _PASSWORD,
                "client_secret": _CLIENT_SECRET,
                "authorization": _AUTHORIZATION,
                "cookie": _COOKIE,
            },
            metadata={
                "api_key": _API_KEY,
                "secret": _SECRET,
                "token": _TOKEN,
                "nested": {"password": _NESTED_PASSWORD},
                "attempts": [{"password": _LIST_PASSWORD}],
                "note": _ORDINARY,
                "trace": f"saw {_TOKEN_SHAPED}",
            },
        )

        assert recorder.requests
        assert recorder.requests[0]["path"] == "/api/v1/generations:export"
        _assert_credentials_withheld(_uploaded(recorder))
    finally:
        server.shutdown()
        server.server_close()
