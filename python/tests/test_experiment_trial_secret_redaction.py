"""Trial uploads must run the experiments secret redactor before they leave the process.

Secret redaction is on by default. Scores, explanations, generation text, and text
artifacts already go through it. Creating a trial, patching a trial error, and
finalizing a run send the same kind of caller text. These tests capture the bytes
on those requests and require the recognized placeholder to be replaced with the
redactor's marker, while the caller's own objects stay unchanged.

The placeholder is the obvious grafana-cloud-token shape already used by the
experiment transport tests. It is not a credential.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import pytest
from agento11y.experiments import Client as ExperimentClient
from agento11y.experiments import Experiment, TestCase, TestSuite

# Obvious placeholder. The redactor's grafana-cloud-token pattern matches it.
_SECRET = "glc_abcdefghijklmnopqrstuvwxyz"
_MARKER = "[REDACTED:grafana-cloud-token]"


class _Recorder:
    def __init__(self) -> None:
        self.requests: list[dict[str, object]] = []
        self._lock = threading.Lock()


def _serve(recorder: _Recorder) -> HTTPServer:
    class _Handler(BaseHTTPRequestHandler):
        def _handle(self) -> None:
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b""
            payload: object
            if raw and self.headers.get("Content-Type", "").startswith("application/json"):
                payload = json.loads(raw.decode("utf-8"))
            else:
                payload = raw
            with recorder._lock:
                recorder.requests.append(
                    {
                        "method": self.command,
                        "path": self.path,
                        "raw": raw,
                        "payload": payload,
                    }
                )
            encoded = b"{}"
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(encoded)))
            self.end_headers()
            self.wfile.write(encoded)

        do_POST = _handle
        do_PATCH = _handle
        do_GET = _handle

        def log_message(self, _format: str, *_args: object) -> None:
            return

    server = HTTPServer(("127.0.0.1", 0), _Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def _client(server: HTTPServer, *, redact_secrets: bool = True) -> ExperimentClient:
    return ExperimentClient(
        f"http://127.0.0.1:{server.server_address[1]}",
        ingest_token="token",
        redact_secrets=redact_secrets,
    )


def _raw(request: dict[str, object]) -> str:
    raw = request["raw"]
    assert isinstance(raw, bytes)
    return raw.decode("utf-8")


def _payload(request: dict[str, object]) -> dict[str, object]:
    payload = request["payload"]
    assert isinstance(payload, dict)
    return payload


def _one(recorder: _Recorder, method: str, path_suffix: str = "") -> dict[str, object]:
    matches = [
        request
        for request in recorder.requests
        if request["method"] == method and str(request["path"]).endswith(path_suffix)
    ]
    assert len(matches) == 1, [(request["method"], request["path"]) for request in recorder.requests]
    return matches[0]


def _nested_snapshot() -> dict[str, object]:
    return {
        "test_case_id": "case-1",
        "suite_id": "suite-1",
        "suite_version": "v1",
        "name": f"name {_SECRET}",
        "description": f"desc {_SECRET}",
        "tags": ["keep-me"],
        "category": "math",
        "input": {"prompt": f"ask {_SECRET}", "context": [f"note {_SECRET}", 1]},
        "expected": {"answer": f"expect {_SECRET}", "score": 1},
        "metadata": {"owner": f"meta {_SECRET}", "nested": {"token": _SECRET}},
    }


def _assert_snapshot_redacted(snapshot: object) -> None:
    assert isinstance(snapshot, dict)
    assert snapshot["test_case_id"] == "case-1"
    assert snapshot["name"] == f"name {_MARKER}"
    assert snapshot["description"] == f"desc {_MARKER}"
    assert snapshot["tags"] == ["keep-me"]
    assert snapshot["category"] == "math"
    assert snapshot["input"] == {"prompt": f"ask {_MARKER}", "context": [f"note {_MARKER}", 1]}
    assert snapshot["expected"] == {"answer": f"expect {_MARKER}", "score": 1}
    assert snapshot["metadata"] == {"owner": f"meta {_MARKER}", "nested": {"token": _MARKER}}


def test_upsert_trial_redacts_case_snapshot_and_metadata_on_the_wire() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    snapshot = _nested_snapshot()
    metadata = {"note": f"trial {_SECRET}", "items": [_SECRET, {"inner": _SECRET}]}
    try:
        client = _client(server)
        client.upsert_trial(
            "run-1",
            trial_id="trial-1",
            test_case_id="case-1",
            test_case=snapshot,
            metadata=metadata,
        )
    finally:
        server.shutdown()
        server.server_close()

    request = _one(recorder, "POST", "/trials")
    body = _raw(request)
    assert _SECRET not in body
    payload = _payload(request)
    _assert_snapshot_redacted(payload["test_case"])
    assert payload["metadata"] == {"note": f"trial {_MARKER}", "items": [_MARKER, {"inner": _MARKER}]}
    assert snapshot["name"] == f"name {_SECRET}"
    assert snapshot["input"] == {"prompt": f"ask {_SECRET}", "context": [f"note {_SECRET}", 1]}
    assert snapshot["metadata"] == {"owner": f"meta {_SECRET}", "nested": {"token": _SECRET}}
    assert metadata == {"note": f"trial {_SECRET}", "items": [_SECRET, {"inner": _SECRET}]}


def test_upsert_trial_keeps_case_text_when_redaction_is_disabled() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    snapshot = {"test_case_id": "case-1", "name": f"name {_SECRET}", "input": {"prompt": _SECRET}}
    try:
        client = _client(server, redact_secrets=False)
        client.upsert_trial(
            "run-1",
            trial_id="trial-1",
            test_case_id="case-1",
            test_case=snapshot,
            metadata={"note": _SECRET},
        )
    finally:
        server.shutdown()
        server.server_close()

    payload = _payload(_one(recorder, "POST", "/trials"))
    assert payload["test_case"] == snapshot
    assert payload["metadata"] == {"note": _SECRET}


def test_update_trial_and_finalize_redact_error_text_on_the_wire() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    try:
        client = _client(server)
        client.update_trial("run-1", "trial-1", status="failed", error=f"agent failed {_SECRET}")
        client.finalize("run-1", "failed", error=f"run failed {_SECRET}")
    finally:
        server.shutdown()
        server.server_close()

    update = _payload(_one(recorder, "PATCH", "/trials/trial-1"))
    finalize = _payload(_one(recorder, "POST", ":finalize"))
    assert _SECRET not in _raw(_one(recorder, "PATCH", "/trials/trial-1"))
    assert _SECRET not in _raw(_one(recorder, "POST", ":finalize"))
    assert update["error"] == f"agent failed {_MARKER}"
    assert update["status"] == "failed"
    assert finalize["error"] == f"run failed {_MARKER}"
    assert finalize["status"] == "failed"


def test_starting_a_trial_redacts_the_case_snapshot_metadata_and_later_errors() -> None:
    """The evaluation-harness path: Experiment.trial uploads the case, then close and finalize."""

    recorder = _Recorder()
    server = _serve(recorder)
    case = TestCase(
        test_case_id="case-1",
        name=f"name {_SECRET}",
        description=f"desc {_SECRET}",
        tags=["keep-me"],
        category="math",
        input=f"prompt {_SECRET} end",
        expected=f"answer {_SECRET}",
        metadata={"owner": f"meta {_SECRET}", "nested": {"token": _SECRET}},
    )
    suite = TestSuite(suite_id="suite-1", name="Suite", version="v1", test_cases=[case])
    try:
        client = _client(server)
        with pytest.raises(RuntimeError, match="agent failed"):
            with Experiment(client, experiment_id="run-1", name="redaction run", suite=suite) as exp:
                with exp.trial(case, metadata={"note": f"trial {_SECRET}", "items": [_SECRET]}):
                    raise RuntimeError(f"agent failed {_SECRET}")
    finally:
        server.shutdown()
        server.server_close()

    created = _payload(_one(recorder, "POST", "/trials"))
    snapshot = created["test_case"]
    assert isinstance(snapshot, dict)
    assert _SECRET not in _raw(_one(recorder, "POST", "/trials"))
    assert snapshot["test_case_id"] == "case-1"
    assert snapshot["name"] == f"name {_MARKER}"
    assert snapshot["description"] == f"desc {_MARKER}"
    assert snapshot["tags"] == ["keep-me"]
    assert snapshot["input"] == {"value": f"prompt {_MARKER} end"}
    assert snapshot["expected"] == {"value": f"answer {_MARKER}"}
    metadata = snapshot["metadata"]
    assert isinstance(metadata, dict)
    assert metadata["owner"] == f"meta {_MARKER}"
    assert metadata["nested"] == {"token": _MARKER}
    trial_metadata = created["metadata"]
    assert isinstance(trial_metadata, dict)
    assert trial_metadata["note"] == f"trial {_MARKER}"
    assert trial_metadata["items"] == [_MARKER]
    assert trial_metadata["test_case_name"] == f"name {_MARKER}"

    update = _payload(_one(recorder, "PATCH"))
    finalize = _payload(_one(recorder, "POST", ":finalize"))
    assert update["error"] == f"agent failed {_MARKER}"
    assert finalize["error"] == f"agent failed {_MARKER}"
    assert case.name == f"name {_SECRET}"
    assert case.input == f"prompt {_SECRET} end"
    assert case.metadata["nested"]["token"] == _SECRET
