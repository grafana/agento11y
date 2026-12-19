"""Trial walks must not read or upload a file outside the trial directory.

Harbor bind-mounts ``agent/``, ``verifier/``, and the artifacts directory into
the sandbox when ``auto_mounting`` is on (and did so by default in older
Harbor releases). A task or agent can plant a symlink there. ``publish_harbor_job``,
the live plugin, and ``run_harbor`` all record the trial through
``_record_guarded``, which globs those directories and opens every match.

These tests are the containment spec. They fail while a walk follows a
symlink, including when the path is checked and then opened again. They pass
once every open stays inside the trial directory and a symlink is skipped
even if it is replaced between the check and the read.
"""

from __future__ import annotations

import asyncio
import builtins
import io
import json
import os
from pathlib import Path
from typing import Any

import pytest
from agento11y.experiments import Client, Experiment

import agento11y.experiments.experiment as experiment_module
from agento11y_harbor import plugin as plugin_module
from agento11y_harbor import publish_harbor_job
from harbor_fakes import FakeClient, FakeJob, harbor_result, trial_event

OUTSIDE_MARKER = b"HARBOR_OUTSIDE_TRIAL_MARKER_8cc1"
INSIDE_MARKER = b"HARBOR_INSIDE_TRIAL_MARKER_8cc1"
DIRECTORY_MARKER = "HARBOR_OUTSIDE_DIRECTORY_MARKER_8cc1"
JOB_MARKER = "HARBOR_OUTSIDE_JOB_MARKER_8cc1"
# Distinct from any reward the fixtures use, so a followed reward.json shows up.
OUTSIDE_REWARD = 0.424242
OUTSIDE_PROMPT_TOKENS = 424242


class _RecordingClient(FakeClient):
    """Fake lifecycle client whose artifact and generation writes use the real client."""

    def __init__(self) -> None:
        super().__init__()
        self.wire_artifacts: list[dict[str, Any]] = []
        self.wire_generations: list[dict[str, Any]] = []
        self._real = Client(
            "http://127.0.0.1:9",
            ingest_token="placeholder-token",
            redact_secrets=True,
            use_experimental_otel=False,
        )

    def upload_artifact(self, **request: Any) -> dict[str, Any]:
        import agento11y._experiments_transport as transport

        captured: dict[str, Any] = {}
        original = transport.upload_trial_artifact

        def capture(**kwargs: Any) -> dict[str, str]:
            captured["name"] = kwargs["name"]
            captured["kind"] = kwargs["kind"]
            captured["mime"] = kwargs["mime"]
            captured["content"] = kwargs["content"]
            return {"artifact_id": "recorded"}

        transport.upload_trial_artifact = capture
        try:
            self._real.upload_artifact(**request)
        finally:
            transport.upload_trial_artifact = original
        self.wire_artifacts.append(captured)
        return super().upload_artifact(**request)

    def record_generation(self, generation_id: str, **request: Any) -> str:
        import agento11y._experiments_transport as transport

        captured: dict[str, Any] = {}
        original = transport.export_generation_json

        def capture(**kwargs: Any) -> None:
            captured["generation"] = kwargs["generation"]

        transport.export_generation_json = capture
        try:
            self._real.record_generation(generation_id, **request)
        finally:
            transport.export_generation_json = original
        if "generation" in captured:
            self.wire_generations.append(captured["generation"])
        return super().record_generation(generation_id, **request)


def _payload(client: _RecordingClient) -> bytes:
    chunks = [json.dumps(client.wire_generations, default=str).encode()]
    for artifact in client.wire_artifacts:
        chunks.append(str(artifact["name"]).encode())
        chunks.append(str(artifact["kind"]).encode())
        chunks.append(str(artifact["mime"]).encode())
        content = artifact["content"]
        chunks.append(content if isinstance(content, bytes) else str(content).encode())
    chunks.append(json.dumps(client.trials, default=str).encode())
    chunks.append(json.dumps(client.trial_updates, default=str).encode())
    chunks.append(json.dumps(client.scores, default=str).encode())
    chunks.append(json.dumps(client.experiments, default=str).encode())
    return b"\n".join(chunks)


def _result(**overrides: Any) -> dict[str, Any]:
    result = harbor_result()
    result.pop("verifier_result", None)
    result["agent_result"] = {"metadata": {}}
    result.update(overrides)
    return result


def _write_job(root: Path) -> Path:
    root.mkdir(parents=True, exist_ok=True)
    (root / "result.json").write_text(json.dumps({"id": "job-1", "stats": {}}))
    trial = root / "trial-1"
    (trial / "agent").mkdir(parents=True)
    (trial / "verifier").mkdir()
    (trial / "artifacts").mkdir()
    (trial / "result.json").write_text(json.dumps(_result()))
    (trial / "artifacts" / "notes.bin").write_bytes(INSIDE_MARKER)
    return trial


def _outside(tmp_path: Path) -> Path:
    outside = tmp_path / "outside"
    outside.mkdir()
    (outside / "secret.bin").write_bytes(OUTSIDE_MARKER)
    (outside / "reward.json").write_text(json.dumps({"reward": OUTSIDE_REWARD}))
    (outside / "trajectory.json").write_text(
        json.dumps(
            {
                "schema_version": "ATIF-v1.8",
                "session_id": "outside-session",
                "agent": {"name": "terminus-2", "model_name": "example/model"},
                "final_metrics": {"total_prompt_tokens": OUTSIDE_PROMPT_TOKENS},
                "steps": [
                    {
                        "step_id": 1,
                        "source": "agent",
                        "message": OUTSIDE_MARKER.decode(),
                        "timestamp": "2026-09-17T00:00:12.345Z",
                        "metrics": {"prompt_tokens": 1, "completion_tokens": 1},
                    }
                ],
            }
        )
    )
    (outside / "stdout.txt").write_bytes(OUTSIDE_MARKER)
    return outside


def _assert_contained(client: _RecordingClient, trial: Path, outside: Path) -> None:
    payload = _payload(client)
    assert OUTSIDE_MARKER not in payload
    assert DIRECTORY_MARKER.encode() not in payload
    assert str(OUTSIDE_REWARD).encode() not in payload
    assert str(OUTSIDE_PROMPT_TOKENS).encode() not in payload
    assert any(artifact["content"] == INSIDE_MARKER for artifact in client.wire_artifacts)
    assert (outside / "secret.bin").read_bytes() == OUTSIDE_MARKER
    # Skipping a link must not delete the trial entry or anything outside it.
    assert (trial / "artifacts" / "notes.bin").read_bytes() == INSIDE_MARKER
    assert not any(path.is_symlink() for path in outside.rglob("*"))


def _plant_links(trial: Path, outside: Path) -> None:
    artifacts = trial / "artifacts"
    artifacts.joinpath("stolen").symlink_to(outside / "secret.bin")
    artifacts.joinpath("relative").symlink_to(Path("..") / ".." / ".." / "outside" / "secret.bin")
    (trial / "agent" / "trajectory.json").symlink_to(outside / "trajectory.json")
    (trial / "verifier" / "reward.json").symlink_to(outside / "reward.json")
    (trial / "verifier" / "test-stdout.txt").symlink_to(outside / "stdout.txt")


def test_export_does_not_upload_files_reached_through_symlinks(tmp_path: Path) -> None:
    job = tmp_path / "job"
    trial = _write_job(job)
    outside = _outside(tmp_path)
    _plant_links(trial, outside)
    linked_dir = tmp_path / "linked-trial"
    linked_dir.mkdir()
    (linked_dir / "result.json").write_text(json.dumps(_result(task_name=DIRECTORY_MARKER)))
    (job / "linked").symlink_to(linked_dir, target_is_directory=True)

    client = _RecordingClient()
    publish_harbor_job(job, client=client)

    _assert_contained(client, trial, outside)
    assert (job / "linked").is_symlink()
    assert (trial / "artifacts" / "stolen").is_symlink()
    assert (trial / "agent" / "trajectory.json").is_symlink()


def test_export_does_not_read_a_symlinked_trial_result(tmp_path: Path) -> None:
    """A result.json symlink under a mounted directory is not a trial of its target."""

    job = tmp_path / "job"
    trial = _write_job(job)
    outside = _outside(tmp_path)
    outside_result = outside / "result.json"
    outside_result.write_text(json.dumps(_result(task_name=OUTSIDE_MARKER.decode())))
    # agent/ is the directory Harbor bind-mounts into the sandbox, so this is
    # where a task can add a result.json link. The real trial result stays put.
    (trial / "agent" / "result.json").symlink_to(outside_result)
    nested = outside / "nested"
    nested.mkdir()
    (nested / "result.json").write_text(json.dumps(_result(task_name=DIRECTORY_MARKER)))
    (trial / "agent" / "escape").symlink_to(nested, target_is_directory=True)

    client = _RecordingClient()
    publish_harbor_job(job, client=client)

    payload = _payload(client)
    assert OUTSIDE_MARKER not in payload
    assert DIRECTORY_MARKER.encode() not in payload
    assert (trial / "agent" / "result.json").is_symlink()
    assert (trial / "agent" / "escape").is_symlink()
    assert outside_result.read_text().find(OUTSIDE_MARKER.decode()) != -1


def test_export_does_not_follow_a_symlinked_job_result(tmp_path: Path) -> None:
    job = tmp_path / "job"
    _write_job(job)
    outside = _outside(tmp_path)
    outside_job = outside / "job.json"
    outside_job.write_text(json.dumps({"id": JOB_MARKER, "stats": {}}))
    (job / "result.json").unlink()
    (job / "result.json").symlink_to(outside_job)

    client = _RecordingClient()
    try:
        publish_harbor_job(job, client=client)
    except ValueError:
        # Refusing the symlinked job result is containment. Importing it is not.
        pass

    assert JOB_MARKER.encode() not in _payload(client)
    assert (job / "result.json").is_symlink()
    assert outside_job.read_text().find(JOB_MARKER) != -1


def test_export_does_not_follow_a_symlink_swapped_in_before_read(tmp_path: Path) -> None:
    """A path that is a regular file during the walk must still be safe at the read.

    The outside file is swapped in on the first open of the candidate. A check
    that stats or resolves the path and then opens it again follows the new
    link. Opening with ``O_NOFOLLOW`` sees the link and must not fall back to
    a following open.
    """

    job = tmp_path / "job"
    trial = _write_job(job)
    outside = _outside(tmp_path)
    candidate = trial / "artifacts" / "blob"
    candidate.write_bytes(INSIDE_MARKER)
    state = {"poisoned": False}
    real_os_open = os.open
    real_open = builtins.open

    def _poison(path: Any) -> None:
        if state["poisoned"] or isinstance(path, int) or not isinstance(path, (str, bytes, os.PathLike)):
            return
        if os.path.abspath(path) != str(candidate):
            return
        state["poisoned"] = True
        os.unlink(candidate)
        os.symlink(outside / "secret.bin", candidate)

    def wrapped_os_open(path: Any, flags: int, mode: int = 0o777, *, dir_fd: int | None = None) -> int:
        # Poison before the syscall so a later following open cannot pass a
        # check that already happened, and O_NOFOLLOW observes the new link.
        _poison(path)
        if dir_fd is None:
            return real_os_open(path, flags, mode)
        return real_os_open(path, flags, mode, dir_fd=dir_fd)

    def wrapped_open(file: Any, mode: str = "r", *args: Any, **kwargs: Any) -> Any:
        _poison(file)
        return real_open(file, mode, *args, **kwargs)

    os.open = wrapped_os_open
    open_targets = (builtins, io, experiment_module)
    for module in open_targets:
        module.open = wrapped_open
    try:
        client = _RecordingClient()
        publish_harbor_job(job, client=client)
    finally:
        os.open = real_os_open
        for module in open_targets:
            module.open = real_open

    assert state["poisoned"], "the candidate was never opened"
    payload = _payload(client)
    assert OUTSIDE_MARKER not in payload
    assert any(artifact["content"] == INSIDE_MARKER for artifact in client.wire_artifacts)
    assert (outside / "secret.bin").read_bytes() == OUTSIDE_MARKER


def test_live_plugin_does_not_upload_symlinked_trial_files(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    job_dir = tmp_path / "job"
    trial = _write_job(job_dir)
    outside = _outside(tmp_path)
    _plant_links(trial, outside)
    client = _RecordingClient()
    monkeypatch.setattr(
        plugin_module,
        "experiment",
        lambda name, **kwargs: Experiment(client, name=name, **kwargs),
    )
    callbacks: dict[str, Any] = {}
    job = FakeJob()
    job.on_trial_started = lambda callback: callbacks.setdefault("start", callback)
    job.on_agent_started = lambda callback: callbacks.setdefault("agent_start", callback)
    job.on_trial_ended = lambda callback: callbacks.setdefault("end", callback)
    # Default upload_artifacts is left on: that is the live plugin's default.
    plugin = plugin_module.Agento11yPlugin()
    result = _result()
    event = trial_event(job_dir, "trial-1", result)

    asyncio.run(plugin.on_job_start(job))
    asyncio.run(callbacks["start"](event))
    asyncio.run(callbacks["agent_start"](event))
    asyncio.run(callbacks["end"](event))
    asyncio.run(plugin.on_job_end(object()))

    _assert_contained(client, trial, outside)
    assert (trial / "artifacts" / "stolen").is_symlink()
