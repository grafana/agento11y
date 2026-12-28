"""Secret redaction for Python experiment artifact uploads.

A default experiments client must not post recognized secrets inside a trial
artifact whose bytes are text. That includes files attached by path when the
inferred type is missing or is not a text type, and direct uploads whose kind
or MIME type would otherwise skip redaction.

Redaction stays opt-out: ``redact_secrets=False`` may post the original bytes.
Bytes that are not text are posted unchanged.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path

import pytest
from agento11y.experiments import Client, Trial, TrialRef

# Obvious placeholders. The redactor recognizes the assignment and the private-key
# armor; these are not credentials.
_ENV_PLACEHOLDER = "placeholder-env-value"
_PEM_PLACEHOLDER = "placeholder-pem-body"
_NOTE = "artifact-note"


def _textual_secret_fixture() -> bytes:
    return (
        f"{_NOTE}\n"
        f"API_KEY={_ENV_PLACEHOLDER}\n"
        "-----BEGIN PRIVATE KEY-----\n"
        f"{_PEM_PLACEHOLDER}\n"
        "-----END PRIVATE KEY-----\n"
    ).encode()


class _Recorder:
    def __init__(self) -> None:
        self.requests: list[dict[str, object]] = []
        self._lock = threading.Lock()

    def add(self, request: dict[str, object]) -> None:
        with self._lock:
            self.requests.append(request)


def _handler(recorder: _Recorder):
    class Handler(BaseHTTPRequestHandler):
        def do_POST(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b""
            recorder.add(
                {
                    "path": self.path,
                    "raw_payload": raw,
                }
            )
            body = json.dumps({"artifact_id": "art-1"}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        def log_message(self, _format: str, *_args: object) -> None:
            return

    return Handler


def _serve(recorder: _Recorder) -> HTTPServer:
    server = HTTPServer(("127.0.0.1", 0), _handler(recorder))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def _client(server: HTTPServer, **kwargs: object) -> Client:
    return Client(f"http://127.0.0.1:{server.server_address[1]}", ingest_token="placeholder-ingest-token", **kwargs)


def _posted(server: HTTPServer, recorder: _Recorder) -> bytes:
    assert recorder.requests, "artifact upload was not posted"
    request = recorder.requests[0]
    assert "/artifacts:upload" in str(request["path"])
    payload = request["raw_payload"]
    assert isinstance(payload, bytes)
    return payload


def _assert_textual_secrets_redacted(payload: bytes) -> None:
    assert payload, "artifact upload body was empty"
    assert _ENV_PLACEHOLDER.encode() not in payload
    assert _PEM_PLACEHOLDER.encode() not in payload
    assert _NOTE.encode() in payload


def _trial(client: Client) -> Trial:
    return Trial(client, TrialRef(experiment_id="run-1", test_case_id="case-1"))


@pytest.mark.parametrize(
    "filename",
    ["app.env", "id_placeholder.pem", "signing.key", "key.p8", "values.yaml", "secrets"],
)
def test_trial_artifact_redacts_textual_files_whose_type_is_not_text(tmp_path: Path, filename: str) -> None:
    path = tmp_path / filename
    original = _textual_secret_fixture()
    path.write_bytes(original)
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        assert client.redact_secrets is True
        _trial(client).artifact(filename, path=str(path))
        _assert_textual_secrets_redacted(_posted(server, recorder))
        assert path.read_bytes() == original
    finally:
        server.shutdown()
        server.server_close()


@pytest.mark.parametrize(
    ("kind", "mime"),
    [
        ("", "application/octet-stream"),
        ("", "application/pem-certificate-chain"),
        ("", "application/pgp-keys"),
        ("", "application/pkcs8"),
        ("", "application/yaml"),
        ("binary", ""),
        ("binary", "application/octet-stream"),
        ("pdf", "application/pdf"),
        ("image", "image/png"),
    ],
)
def test_trial_artifact_redacts_text_bytes_for_explicit_non_text_type(tmp_path: Path, kind: str, mime: str) -> None:
    path = tmp_path / "attached"
    original = _textual_secret_fixture()
    path.write_bytes(original)
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        _trial(client).artifact("attached", path=str(path), kind=kind, mime=mime)
        _assert_textual_secrets_redacted(_posted(server, recorder))
        assert path.read_bytes() == original
    finally:
        server.shutdown()
        server.server_close()


@pytest.mark.parametrize(
    ("kind", "mime"),
    [
        ("binary", "application/octet-stream"),
        ("binary", ""),
        ("binary", "application/pem-certificate-chain"),
        ("pdf", "application/pdf"),
        ("image", "image/png"),
        ("binary", "application/yaml"),
        ("binary", "application/pgp-keys"),
        ("binary", "application/pkcs8"),
    ],
)
def test_upload_artifact_redacts_text_bytes_when_kind_or_mime_is_not_text(kind: str, mime: str) -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        assert client.redact_secrets is True
        client.upload_artifact(
            experiment_id="run-1",
            parent_id="trial-1",
            name="attached",
            kind=kind,
            mime=mime,
            content=_textual_secret_fixture(),
        )
        _assert_textual_secrets_redacted(_posted(server, recorder))
    finally:
        server.shutdown()
        server.server_close()


def test_upload_artifact_posts_non_text_bytes_unchanged() -> None:
    content = b"\x89PNG\r\n\x1a\n\xff\xfe binary-artifact"
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        client.upload_artifact(
            experiment_id="run-1",
            parent_id="trial-1",
            name="picture",
            kind="image",
            mime="image/png",
            content=content,
        )
        assert _posted(server, recorder) == content
    finally:
        server.shutdown()
        server.server_close()


def test_upload_artifact_keeps_text_when_redaction_is_disabled() -> None:
    content = _textual_secret_fixture()
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server, redact_secrets=False)
        assert client.redact_secrets is False
        client.upload_artifact(
            experiment_id="run-1",
            parent_id="trial-1",
            name="attached",
            kind="binary",
            mime="application/octet-stream",
            content=content,
        )
        assert _posted(server, recorder) == content
    finally:
        server.shutdown()
        server.server_close()
