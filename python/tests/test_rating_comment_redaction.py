"""Conversation ratings must not upload secrets the generation sanitizer removes.

The built-in secret sanitizer rewrites tool results before they are exported.
A rating comment is uploaded on every content-capture mode except metadata-only,
and the client default is no-tool-content. These tests submit a comment that
contains a shared redaction fixture and capture the helper API request the
client actually sends.
"""

from __future__ import annotations

import json
import threading
from datetime import timedelta
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from typing import Any

import pytest
from agento11y import (
    ApiConfig,
    Client,
    ClientConfig,
    ContentCaptureMode,
    ConversationRatingInput,
    ConversationRatingValue,
    Generation,
    GenerationExportConfig,
    Message,
    MessageRole,
    Part,
    PartKind,
    ToolResult,
    create_secret_redaction_sanitizer,
)

_FIXTURE_ID = "tier1-grafana-cloud-token-light"
_REPO_ROOT = Path(__file__).resolve().parents[2]


def _secret_fixture() -> str:
    cases = json.loads((_REPO_ROOT / "redaction" / "fixtures" / "strings.json").read_text(encoding="utf-8"))["cases"]
    match = next((case for case in cases if case["id"] == _FIXTURE_ID), None)
    if match is None:
        raise AssertionError(f"redaction fixture {_FIXTURE_ID} is missing")
    return match["input"]


def _comment_with_secret() -> str:
    """User-facing rating text with a tool result copied into the comment."""

    return f"copied from the tool result: {_secret_fixture()}"


def _sanitizer_removes_secret(text: str) -> None:
    """The same sanitizer the client is given strips this text from a tool result."""

    sanitizer = create_secret_redaction_sanitizer()
    sanitized = sanitizer(
        Generation(
            output=[
                Message(
                    role=MessageRole.TOOL,
                    parts=[
                        Part(
                            kind=PartKind.TOOL_RESULT,
                            tool_result=ToolResult(name="bash", content=text),
                        )
                    ],
                )
            ]
        )
    )
    redacted = sanitized.output[0].parts[0].tool_result.content
    secret = _secret_fixture()
    assert secret not in redacted
    assert redacted != text


class _RatingCapture:
    def __init__(self) -> None:
        self.body = b""
        self.path = ""

    def handler(self) -> type[BaseHTTPRequestHandler]:
        capture = self

        class _Handler(BaseHTTPRequestHandler):
            def do_POST(self):  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                capture.body = self.rfile.read(length)
                capture.path = self.path
                response = {
                    "rating": {
                        "rating_id": "rat-1",
                        "conversation_id": "conv-1",
                        "rating": "CONVERSATION_RATING_VALUE_BAD",
                        "created_at": "2026-02-13T12:00:00Z",
                    },
                    "summary": {
                        "total_count": 1,
                        "good_count": 0,
                        "bad_count": 1,
                        "latest_rating": "CONVERSATION_RATING_VALUE_BAD",
                        "latest_rated_at": "2026-02-13T12:00:00Z",
                        "has_bad_rating": True,
                    },
                }
                encoded = json.dumps(response).encode("utf-8")
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(encoded)))
                self.end_headers()
                self.wfile.write(encoded)

            def log_message(self, _format: str, *_args: Any) -> None:
                return

        return _Handler


@pytest.fixture
def rating_capture():
    capture = _RatingCapture()
    server = HTTPServer(("127.0.0.1", 0), capture.handler())
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        yield server, capture
    finally:
        server.shutdown()
        server.server_close()


@pytest.fixture(autouse=True)
def _clear_content_capture_env(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("AGENTO11Y_CONTENT_CAPTURE_MODE", raising=False)
    monkeypatch.delenv("SIGIL_CONTENT_CAPTURE_MODE", raising=False)


def _submit(
    server: HTTPServer,
    capture: _RatingCapture,
    *,
    content_capture: ContentCaptureMode | None,
    resolver=None,
) -> None:
    comment = _comment_with_secret()
    _sanitizer_removes_secret(comment)
    config = ClientConfig(
        generation_sanitizer=create_secret_redaction_sanitizer(),
        generation_export=GenerationExportConfig(
            protocol="none",
            batch_size=1,
            flush_interval=timedelta(seconds=60),
        ),
        api=ApiConfig(endpoint=f"http://127.0.0.1:{server.server_address[1]}"),
        content_capture_resolver=resolver,
    )
    if content_capture is not None:
        config.content_capture = content_capture
    client = Client(config)
    try:
        response = client.submit_conversation_rating(
            "conv-1",
            ConversationRatingInput(
                rating_id="rat-1",
                rating=ConversationRatingValue.BAD,
                comment=comment,
                metadata={"channel": "assistant-ui"},
                source="sdk-python",
            ),
        )
    finally:
        client.shutdown()

    assert response.rating.rating_id == "rat-1"
    assert capture.path.endswith("/api/v1/conversations/conv-1/ratings")
    assert b"rat-1" in capture.body
    # The credential in the comment must not leave the process on the rating request.
    assert _secret_fixture().encode("utf-8") not in capture.body


@pytest.mark.parametrize(
    "content_capture",
    [
        None,
        ContentCaptureMode.DEFAULT,
        ContentCaptureMode.NO_TOOL_CONTENT,
        ContentCaptureMode.FULL,
        ContentCaptureMode.FULL_WITH_METADATA_SPANS,
        ContentCaptureMode.METADATA_ONLY,
    ],
)
def test_rating_comment_does_not_upload_a_secret_the_sanitizer_removes(
    rating_capture,
    content_capture: ContentCaptureMode | None,
) -> None:
    server, capture = rating_capture
    _submit(server, capture, content_capture=content_capture)


def test_rating_comment_resolver_mode_does_not_upload_a_secret_the_sanitizer_removes(rating_capture) -> None:
    """A resolver that keeps the comment (over a metadata-only client) still redacts it."""

    server, capture = rating_capture

    def resolver(metadata: dict) -> ContentCaptureMode:
        if metadata.get("channel") == "assistant-ui":
            return ContentCaptureMode.FULL
        return ContentCaptureMode.METADATA_ONLY

    _submit(
        server,
        capture,
        content_capture=ContentCaptureMode.METADATA_ONLY,
        resolver=resolver,
    )
