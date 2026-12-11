"""Secret redaction for experiment trial and run error text.

Score explanations, generations, and text artifacts are redacted before they
leave the process. Trial updates and run finalization send the failure text
as stored status. These tests run that upload through the real experiments
client and fail until those error strings pass through the same redactor
whenever secret redaction is enabled.

The local server only records the JSON the SDK posts and echoes an ``error``
field back. It does not rewrite that field. Placeholders below are synthetic
strings that match the shared secret patterns; they are not credentials.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest
from agento11y.errors import ScoreExportError, ValidationError
from agento11y.experiments import Client, Evaluator, Experiment

# Synthetic placeholders. Long enough to match the shared tier-1 patterns.
_PLACEHOLDER_TOKEN = "glc_" + ("placeholder" * 2)
_PLACEHOLDER_DSN = "postgres://placeholder:placeholder@localhost/placeholder"
_FAILURE_TEXT = f"provider rejected token {_PLACEHOLDER_TOKEN} via {_PLACEHOLDER_DSN}"
_REDACTED_FAILURE = "provider rejected token [REDACTED:grafana-cloud-token] via [REDACTED:connection-string]"


class _Recorder:
    def __init__(self, *, reject_score_error: str = "", fail_trial_update: bool = False) -> None:
        self.requests: list[dict[str, object]] = []
        self.reject_score_error = reject_score_error
        self.fail_trial_update = fail_trial_update
        self.lock = threading.Lock()


def _make_handler(recorder: _Recorder):
    class _Handler(BaseHTTPRequestHandler):
        def _handle(self) -> None:  # noqa: N802
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b""
            payload: object = {}
            if raw and self.headers.get("Content-Type", "").startswith("application/json"):
                payload = json.loads(raw.decode("utf-8"))
            with recorder.lock:
                recorder.requests.append(
                    {
                        "method": self.command,
                        "path": self.path,
                        "raw_payload": raw,
                        "payload": payload,
                    }
                )
            if self.path.endswith("/scores:export") and recorder.reject_score_error:
                body: dict[str, object] = {
                    "results": [
                        {
                            "score_id": "score-1",
                            "accepted": False,
                            "status": "rejected",
                            "error": recorder.reject_score_error,
                        }
                    ],
                    "accepted": 0,
                    "rejected": 1,
                }
            elif self.path.endswith("/scores:export"):
                body = {
                    "results": [{"score_id": "score-1", "accepted": True, "status": "accepted"}],
                    "accepted": 1,
                }
            elif recorder.fail_trial_update and self.command == "PATCH":
                # A rejected trial update includes the response body in the
                # exception the runner copies onto the run record.
                encoded_error = _FAILURE_TEXT.encode("utf-8")
                self.send_response(400)
                self.send_header("Content-Type", "text/plain; charset=utf-8")
                self.send_header("Content-Length", str(len(encoded_error)))
                self.end_headers()
                self.wfile.write(encoded_error)
                return
            else:
                error = payload.get("error", "") if isinstance(payload, dict) else ""
                body = {
                    "run": {
                        "experiment_id": "run",
                        "name": "run",
                        "status": "running",
                        "error": error,
                    }
                }
            encoded = json.dumps(body).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(encoded)))
            self.end_headers()
            self.wfile.write(encoded)

        do_POST = _handle
        do_PATCH = _handle
        do_GET = _handle

        def log_message(self, _format, *_args):  # noqa: A003
            return

    return _Handler


def _serve(recorder: _Recorder) -> HTTPServer:
    server = HTTPServer(("127.0.0.1", 0), _make_handler(recorder))
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def _client(server: HTTPServer, *, redact_secrets: bool = True) -> Client:
    return Client(
        f"http://127.0.0.1:{server.server_address[1]}",
        ingest_token="ingest-token",
        redact_secrets=redact_secrets,
    )


def _evaluator() -> Evaluator:
    return Evaluator(evaluator_id="exact", version="1", kind="deterministic")


def _posted_errors(recorder: _Recorder) -> list[str]:
    errors: list[str] = []
    for request in recorder.requests:
        payload = request["payload"]
        if isinstance(payload, dict) and isinstance(payload.get("error"), str):
            errors.append(payload["error"])
    return errors


def _assert_no_placeholder_uploaded(recorder: _Recorder) -> None:
    """The placeholder must not appear in any request the SDK sends."""

    for request in recorder.requests:
        raw = request["raw_payload"]
        assert isinstance(raw, bytes)
        assert _PLACEHOLDER_TOKEN.encode() not in raw
        assert _PLACEHOLDER_DSN.encode() not in raw


def _assert_redacted_status(text: str) -> None:
    assert text == _REDACTED_FAILURE or _REDACTED_FAILURE in text
    assert _PLACEHOLDER_TOKEN not in text
    assert _PLACEHOLDER_DSN not in text


def test_trial_exception_redacts_trial_update_and_run_finalize() -> None:
    """A raised provider error is stored on the trial and on the run."""

    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        with pytest.raises(RuntimeError):
            with Experiment(client, experiment_id="run-trial-exc", name="trial exc") as exp:
                with exp.trial("case-a") as trial:
                    trial.final_score(0.0, passed=False, explanation=_FAILURE_TEXT, evaluator=_evaluator())
                    raise RuntimeError(_FAILURE_TEXT)

        errors = _posted_errors(recorder)
        assert len(errors) >= 2
        for error in errors:
            _assert_redacted_status(error)
        _assert_no_placeholder_uploaded(recorder)
        score_requests = [item for item in recorder.requests if str(item["path"]).endswith("/scores:export")]
        assert score_requests
        assert b"[REDACTED:grafana-cloud-token]" in score_requests[0]["raw_payload"]
    finally:
        server.shutdown()
        server.server_close()


def test_mark_errored_redacts_trial_error() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        with Experiment(client, experiment_id="run-mark-errored", name="mark errored") as exp:
            with exp.trial("case-a") as trial:
                trial.mark_errored(_FAILURE_TEXT)

        errors = _posted_errors(recorder)
        assert errors
        for error in errors:
            _assert_redacted_status(error)
        _assert_no_placeholder_uploaded(recorder)
    finally:
        server.shutdown()
        server.server_close()


def test_trial_fail_redacts_trial_error() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        with Experiment(client, experiment_id="run-trial-fail", name="trial fail") as exp:
            with exp.trial("case-a") as trial:
                trial.fail(_FAILURE_TEXT)

        errors = _posted_errors(recorder)
        assert errors
        for error in errors:
            _assert_redacted_status(error)
        _assert_no_placeholder_uploaded(recorder)
    finally:
        server.shutdown()
        server.server_close()


def test_run_exception_redacts_finalize_error() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        with pytest.raises(RuntimeError):
            with Experiment(client, experiment_id="run-exc", name="run exc"):
                raise RuntimeError(_FAILURE_TEXT)

        errors = _posted_errors(recorder)
        assert errors == [_REDACTED_FAILURE]
        _assert_no_placeholder_uploaded(recorder)
    finally:
        server.shutdown()
        server.server_close()


def test_score_export_failure_redacts_trial_and_close_summary() -> None:
    """A flush failure's text is copied into the trial error and the run error."""

    recorder = _Recorder(reject_score_error=_FAILURE_TEXT)
    server = _serve(recorder)
    try:
        client = _client(server)
        with pytest.raises(ScoreExportError):
            with Experiment(client, experiment_id="run-flush", name="flush") as exp:
                with exp.trial("case-a") as trial:
                    trial.final_score(False, evaluator=_evaluator())

        errors = _posted_errors(recorder)
        assert len(errors) >= 2
        for error in errors:
            assert "trial export failed" in error or "score export rejected" in error
            _assert_redacted_status(error)
        _assert_no_placeholder_uploaded(recorder)
    finally:
        server.shutdown()
        server.server_close()


def test_trial_close_failure_is_redacted_on_run_finalize() -> None:
    """An exception while closing a trial is copied into the run error."""

    recorder = _Recorder(fail_trial_update=True)
    server = _serve(recorder)
    try:
        client = _client(server)
        with pytest.raises(ValidationError):
            with Experiment(client, experiment_id="run-close", name="close") as exp:
                exp.trial("case-a").__enter__()

        finalize = [item for item in recorder.requests if str(item["path"]).endswith(":finalize")]
        assert len(finalize) == 1
        payload = finalize[0]["payload"]
        assert isinstance(payload, dict)
        error = payload["error"]
        assert isinstance(error, str)
        assert "trial close failed:" in error
        _assert_redacted_status(error)
        _assert_no_placeholder_uploaded(recorder)
    finally:
        server.shutdown()
        server.server_close()


def test_client_update_and_finalize_redact_error_and_echo_the_stored_field() -> None:
    """The upload methods themselves redact, and the echoed record matches."""

    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        updated = client.update_trial("run-direct", "trial-1", status="failed", error=_FAILURE_TEXT)
        finalized = client.finalize("run-direct", "failed", error=_FAILURE_TEXT)

        assert updated["run"]["error"] == _REDACTED_FAILURE
        assert finalized.error == _REDACTED_FAILURE
        assert _posted_errors(recorder) == [_REDACTED_FAILURE, _REDACTED_FAILURE]
        _assert_no_placeholder_uploaded(recorder)
    finally:
        server.shutdown()
        server.server_close()


def test_disabled_redaction_keeps_status_error_text() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server, redact_secrets=False)
        with pytest.raises(RuntimeError):
            with Experiment(client, experiment_id="run-opt-out", name="opt out") as exp:
                with exp.trial("case-a"):
                    raise RuntimeError(_FAILURE_TEXT)

        errors = _posted_errors(recorder)
        assert errors
        for error in errors:
            assert error == _FAILURE_TEXT
    finally:
        server.shutdown()
        server.server_close()
