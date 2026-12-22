"""Tool-call and tool-result bytes must be redacted before experiment export.

``Client.export_generation`` and ``Client.record_generation`` default to secret
redaction. These tests post a generation to a local ingest stand-in and parse
the body with the protobuf JSON mapping the SDK uses. They fail while argument
and result byte fields are base64-encoded before redaction, and they pass once
those bytes are scanned as plain text.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest
from agento11y.experiments import Client as ExperimentClient
from agento11y.internal.gen.agento11y.v1 import generation_ingest_pb2
from agento11y.models import Message, MessageRole, ToolCall, ToolResult, tool_call_part, tool_result_part
from agento11y.redaction import redact_secret_text
from google.protobuf import json_format

# Obvious stand-ins. The recognizer matches the bearer form and the api_key
# and token fields; neither value is a credential.
_FIELD_VALUE = "PLACEHOLDER_FIELD_VALUE"
_BEARER_VALUE = "PLACEHOLDERPLACEHOLDER"
_BEARER = f"Bearer {_BEARER_VALUE}"


def _json_arguments() -> str:
    return json.dumps({"api_key": _FIELD_VALUE, "header": _BEARER})


def _raw_argument() -> str:
    return f"note {_BEARER}"


def _result_object() -> str:
    return json.dumps({"token": _FIELD_VALUE, "authorization": _BEARER})


def _messages() -> tuple[list[Message], list[Message]]:
    tool_input = [
        Message(
            role=MessageRole.ASSISTANT,
            parts=[
                tool_call_part(ToolCall(id="call-in", name="lookup", input_json=_raw_argument().encode("utf-8"))),
            ],
        ),
        Message(
            role=MessageRole.TOOL,
            parts=[
                tool_result_part(
                    ToolResult(
                        tool_call_id="call-in",
                        name="lookup",
                        content=f"tool said {_BEARER}",
                        content_json=_result_object().encode("utf-8"),
                    )
                )
            ],
        ),
    ]
    tool_output = [
        Message(
            role=MessageRole.ASSISTANT,
            parts=[
                tool_call_part(ToolCall(id="call-out", name="lookup", input_json=_json_arguments().encode("utf-8"))),
            ],
        ),
        Message(
            role=MessageRole.TOOL,
            parts=[
                tool_result_part(
                    ToolResult(
                        tool_call_id="call-out",
                        name="lookup",
                        content_json=_raw_argument().encode("utf-8"),
                    )
                )
            ],
        ),
    ]
    return tool_input, tool_output


class _Recorder:
    def __init__(self) -> None:
        self.requests: list[dict[str, object]] = []
        self._response = (200, {"results": [{"generation_id": "gen-1", "accepted": True}]})

    def take(self) -> tuple[int, object]:
        return self._response


def _make_handler(recorder: _Recorder):
    class _Handler(BaseHTTPRequestHandler):
        def _handle(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b""
            recorder.requests.append(
                {
                    "path": self.path,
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


def _assert_plain_text_is_recognizable() -> None:
    """The placeholders match the redactor when it sees them as plain text."""

    for text in (_json_arguments(), _raw_argument(), _result_object(), f"tool said {_BEARER}"):
        redacted = redact_secret_text(text)
        assert _FIELD_VALUE not in redacted
        assert _BEARER_VALUE not in redacted
        assert "[REDACTED:" in redacted


def _assert_redacted_text(value: str) -> None:
    assert _FIELD_VALUE not in value
    assert _BEARER_VALUE not in value
    assert "[REDACTED:" in value


def _posted_generation(method: str) -> generation_ingest_pb2.Generation:
    recorder = _Recorder()
    server = _serve(recorder)
    tool_input, tool_output = _messages()
    try:
        client = ExperimentClient(
            f"http://127.0.0.1:{server.server_address[1]}",
            ingest_token="placeholder-ingest-token",
        )
        kwargs = {
            "conversation_id": "conv-1",
            "input_messages": tool_input,
            "output_messages": tool_output,
        }
        if method == "record_generation":
            client.record_generation("gen-1", **kwargs)
        else:
            client.export_generation(generation_id="gen-1", **kwargs)

        assert recorder.requests[0]["path"] == "/api/v1/generations:export"
        payload = recorder.requests[0]["payload"]
        assert isinstance(payload, dict)
        posted = payload["generations"][0]
        parsed = generation_ingest_pb2.Generation()
        json_format.ParseDict(posted, parsed)
        return parsed
    finally:
        server.shutdown()
        server.server_close()


def _part(generation: generation_ingest_pb2.Generation, section: str, index: int):
    messages = generation.input if section == "input" else generation.output
    return messages[index].parts[0]


@pytest.mark.parametrize("method", ["export_generation", "record_generation"])
def test_experiment_generation_export_redacts_tool_byte_fields(method: str) -> None:
    _assert_plain_text_is_recognizable()
    generation = _posted_generation(method)

    input_call = _part(generation, "input", 0).tool_call
    input_result = _part(generation, "input", 1).tool_result
    output_call = _part(generation, "output", 0).tool_call
    output_result = _part(generation, "output", 1).tool_result

    _assert_redacted_text(input_call.input_json.decode("utf-8"))
    _assert_redacted_text(input_result.content)
    _assert_redacted_text(input_result.content_json.decode("utf-8"))
    _assert_redacted_text(output_call.input_json.decode("utf-8"))
    _assert_redacted_text(output_result.content_json.decode("utf-8"))
