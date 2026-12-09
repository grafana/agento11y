"""Secret redaction on experiment run text.

Secret redaction defaults to on, and the experiments client already redacts
scores, generations, and text artifacts before they are posted. These tests
require the same treatment for the other experiment writes that store caller
text on the run record: the run upsert (name, description, tags, metadata, and
candidate), the trial upsert (metadata and the test-case snapshot), the trial
status patch (error), and run finalization (error).

Each test speaks to a local HTTP server through the real client and transport.
The tests fail while those bodies still contain the original placeholder, and
they pass once that text is replaced with the same redaction the score helpers
produce. ``redact_secrets=False`` keeps the placeholder.

Not covered here: metadata keys (the shared value helper leaves keys unchanged),
OpenTelemetry span attributes (a separate exporter, and only when experimental
OTel is enabled), and suite publication on the control-plane client. The Go and
JavaScript experiment clients have the same run-upsert gap and are not exercised
by this file.
"""

from __future__ import annotations

import json
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer
from typing import Any

from agento11y.experiments import Client, Experiment, TestCase
from agento11y.models import CreateExperimentRequest
from agento11y.redaction import redact_secret_text, redact_secret_value

# Synthetic stand-in. It matches the grafana-cloud-token tier-1 pattern and is
# not a credential.
_SECRET = "glc_" + ("a" * 26)
_MARKER = "[REDACTED:grafana-cloud-token]"


class _Recorder:
    def __init__(self) -> None:
        self.requests: list[dict[str, Any]] = []
        self._lock = threading.Lock()

    def add(self, method: str, path: str, payload: Any) -> None:
        with self._lock:
            self.requests.append({"method": method, "path": path, "payload": payload})


def _serve(recorder: _Recorder) -> HTTPServer:
    class _Handler(BaseHTTPRequestHandler):
        def _handle(self) -> None:
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b""
            payload = json.loads(raw.decode("utf-8")) if raw else None
            recorder.add(self.command, self.path, payload)
            body = json.dumps({"experiment_id": "run-1", "name": "run-1", "status": "running"}).encode()
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)

        do_POST = _handle
        do_PATCH = _handle

        def log_message(self, _format: str, *_args: object) -> None:
            return

    server = HTTPServer(("127.0.0.1", 0), _Handler)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    return server


def _client(server: HTTPServer, *, redact_secrets: bool = True) -> Client:
    return Client(
        f"http://127.0.0.1:{server.server_address[1]}",
        ingest_token="ingest-placeholder",
        redact_secrets=redact_secrets,
    )


def _run_fields() -> dict[str, Any]:
    secret = _SECRET
    return {
        "name": f"nightly {secret}",
        "description": f"note {secret} end",
        "tags": [f"env-{secret}", "plain"],
        "metadata": {
            "note": f"see {secret}",
            "nested": {"items": [f"prefix {secret} suffix", 7, None]},
            "count": 3,
        },
        "candidate": {"prompt_version": f"prompt {secret}", "model_name": "kept-model"},
    }


def _assert_run_payload_redacted(
    payload: dict[str, Any],
    fields: dict[str, Any],
    *,
    metadata: dict[str, Any] | None = None,
) -> None:
    expected_metadata = fields["metadata"] if metadata is None else metadata
    assert _SECRET not in json.dumps(payload)
    assert payload["name"] == redact_secret_text(fields["name"])
    assert payload["description"] == redact_secret_text(fields["description"])
    assert payload["tags"] == [redact_secret_text(tag) for tag in fields["tags"]]
    assert payload["metadata"] == redact_secret_value(expected_metadata)
    assert payload["candidate"] == redact_secret_value(fields["candidate"])
    assert _MARKER in payload["description"]
    assert payload["metadata"]["count"] == 3
    assert payload["metadata"]["nested"]["items"][1] == 7
    assert payload["candidate"]["model_name"] == "kept-model"
    assert payload["tags"][1] == "plain"


def _case() -> TestCase:
    secret = _SECRET
    return TestCase(
        test_case_id="case-1",
        name=f"case {secret}",
        description=f"case note {secret}",
        tags=[f"tag-{secret}", "kept-tag"],
        category=f"cat {secret}",
        input={"prompt": f"ask {secret}", "n": 1},
        expected={"answer": f"reply {secret}"},
        metadata={"trace": f"meta {secret}", "kept": True},
    )


def _assert_trial_payload_redacted(payload: dict[str, Any]) -> None:
    assert _SECRET not in json.dumps(payload)
    snapshot = payload["test_case"]
    case = _case()
    assert snapshot["name"] == redact_secret_text(case.name)
    assert snapshot["description"] == redact_secret_text(case.description)
    assert snapshot["tags"] == [redact_secret_text(tag) for tag in case.tags]
    assert snapshot["category"] == redact_secret_text(case.category)
    assert snapshot["input"] == redact_secret_value(case.input)
    assert snapshot["expected"] == redact_secret_value(case.expected)
    assert snapshot["metadata"]["trace"] == redact_secret_text(str(case.metadata["trace"]))
    assert snapshot["metadata"]["kept"] is True
    assert payload["metadata"]["caller"] == redact_secret_text(f"caller {_SECRET}")
    assert payload["metadata"]["kept"] == "yes"
    assert snapshot["test_case_id"] == "case-1"
    assert _MARKER in snapshot["description"]


def test_experiment_context_redacts_run_fields_before_upsert() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    fields = _run_fields()
    try:
        client = _client(server)
        assert client.redact_secrets is True
        with Experiment(
            client,
            experiment_id="run-1",
            name=fields["name"],
            description=fields["description"],
            tags=fields["tags"],
            metadata=fields["metadata"],
            candidate=fields["candidate"],
        ):
            pass
    finally:
        server.shutdown()
        server.server_close()

    upserts = [item for item in recorder.requests if item["path"] == "/api/v1/experiment-runs:upsert"]
    assert len(upserts) == 1
    assert upserts[0]["method"] == "POST"
    # Entering the experiment copies candidate fields into run metadata as well as the candidate object.
    _assert_run_payload_redacted(
        upserts[0]["payload"],
        fields,
        metadata={**fields["metadata"], **fields["candidate"]},
    )


def test_client_upsert_experiment_redacts_run_fields() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    fields = _run_fields()
    try:
        client = _client(server)
        client.upsert_experiment(
            CreateExperimentRequest(
                experiment_id="run-1",
                name=fields["name"],
                source="external",
                description=fields["description"],
                tags=list(fields["tags"]),
                candidate=dict(fields["candidate"]),
                metadata=dict(fields["metadata"]),
            )
        )
    finally:
        server.shutdown()
        server.server_close()

    assert recorder.requests[0]["path"] == "/api/v1/experiment-runs:upsert"
    _assert_run_payload_redacted(recorder.requests[0]["payload"], fields)


def test_experiment_trial_redacts_case_metadata_and_errors() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    case = _case()
    try:
        client = _client(server)
        try:
            with Experiment(client, experiment_id="run-1", name="plain-run") as exp:
                with exp.trial(case, metadata={"caller": f"caller {_SECRET}", "kept": "yes"}):
                    raise RuntimeError(f"trial blew up {_SECRET}")
        except RuntimeError:
            pass
    finally:
        server.shutdown()
        server.server_close()

    by_path = {item["path"]: item for item in recorder.requests}
    trial_create = by_path["/api/v1/experiment-runs/run-1/trials"]
    assert trial_create["method"] == "POST"
    _assert_trial_payload_redacted(trial_create["payload"])

    trial_patch = next(item for item in recorder.requests if item["method"] == "PATCH")
    assert trial_patch["path"].startswith("/api/v1/experiment-runs/run-1/trials/")
    assert _SECRET not in json.dumps(trial_patch["payload"])
    assert trial_patch["payload"]["error"] == redact_secret_text(f"trial blew up {_SECRET}")

    finalize = next(item for item in recorder.requests if item["path"].endswith(":finalize"))
    assert finalize["method"] == "POST"
    assert _SECRET not in json.dumps(finalize["payload"])
    assert finalize["payload"]["error"] == redact_secret_text(f"trial blew up {_SECRET}")


def test_client_upsert_trial_redacts_case_and_metadata() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    case = _case()
    try:
        client = _client(server)
        client.upsert_trial(
            "run-1",
            trial_id="trial-1",
            test_case_id=case.test_case_id,
            test_case={
                "test_case_id": case.test_case_id,
                "name": case.name,
                "description": case.description,
                "tags": list(case.tags),
                "category": case.category,
                "input": dict(case.input),
                "expected": dict(case.expected),
                "metadata": dict(case.metadata),
            },
            metadata={"caller": f"caller {_SECRET}", "kept": "yes"},
        )
    finally:
        server.shutdown()
        server.server_close()

    request = recorder.requests[0]
    assert request["method"] == "POST"
    assert request["path"] == "/api/v1/experiment-runs/run-1/trials"
    _assert_trial_payload_redacted(request["payload"])


def test_client_update_trial_and_finalize_redact_errors() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    error = f"finalize note {_SECRET}"
    try:
        client = _client(server)
        client.update_trial("run-1", "trial-1", status="failed", error=error)
        client.finalize("run-1", "failed", error=error)
    finally:
        server.shutdown()
        server.server_close()

    patch, finalize = recorder.requests
    assert patch["method"] == "PATCH"
    assert patch["payload"]["error"] == redact_secret_text(error)
    assert _SECRET not in json.dumps(patch["payload"])
    assert finalize["path"] == "/api/v1/experiment-runs/run-1:finalize"
    assert finalize["payload"]["error"] == redact_secret_text(error)
    assert finalize["payload"]["status"] == "failed"
    assert _SECRET not in json.dumps(finalize["payload"])


def test_redaction_disabled_keeps_run_description_tag_and_metadata() -> None:
    recorder = _Recorder()
    server = _serve(recorder)
    fields = _run_fields()
    try:
        client = _client(server, redact_secrets=False)
        with Experiment(
            client,
            experiment_id="run-1",
            name=fields["name"],
            description=fields["description"],
            tags=fields["tags"],
            metadata=fields["metadata"],
            candidate=fields["candidate"],
        ):
            pass
    finally:
        server.shutdown()
        server.server_close()

    payload = recorder.requests[0]["payload"]
    assert payload["description"] == fields["description"]
    assert payload["tags"] == fields["tags"]
    assert payload["metadata"]["note"] == fields["metadata"]["note"]
    assert payload["candidate"]["prompt_version"] == fields["candidate"]["prompt_version"]
    assert _SECRET in json.dumps(payload)
