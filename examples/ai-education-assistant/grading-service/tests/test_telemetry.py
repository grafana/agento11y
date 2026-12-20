import asyncio
import logging
import os
import subprocess
import sys
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from threading import Thread

import httpx
import pytest
from opentelemetry import logs, metrics, trace
from opentelemetry.proto.collector.logs.v1.logs_service_pb2 import ExportLogsServiceRequest
from opentelemetry.proto.collector.metrics.v1.metrics_service_pb2 import ExportMetricsServiceRequest
from opentelemetry.proto.collector.trace.v1.trace_service_pb2 import ExportTraceServiceRequest


async def exercise_service(scenario: str) -> None:
    logging.basicConfig()
    if scenario == "no-endpoint":
        providers = (trace.get_tracer_provider(), metrics.get_meter_provider(), logs.get_logger_provider())
    elif scenario == "missing-bridge":
        sys.modules["opentelemetry.instrumentation.logging.handler"] = None

    from app.main import app

    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://test") as client:
        if scenario == "no-endpoint":
            response = await client.get("/health")
            assert response.status_code == 200 and response.json() == {"status": "ok"}
            assert providers == (trace.get_tracer_provider(), metrics.get_meter_provider(), logs.get_logger_provider())
            return
        assert (await client.get("/api/assignments")).status_code == 200

    logging.getLogger("grading-test").info("assignments received")
    assert trace.get_tracer_provider().force_flush()
    assert metrics.get_meter_provider().force_flush()
    if scenario == "all-signals":
        assert logs.get_logger_provider().force_flush()


@pytest.mark.parametrize("scenario", ["no-endpoint", "all-signals", "missing-bridge"])
def test_telemetry_startup(scenario: str) -> None:
    exports: dict[str, list[bytes]] = {}

    class Capture(BaseHTTPRequestHandler):
        def do_POST(self) -> None:
            exports.setdefault(self.path, []).append(self.rfile.read(int(self.headers["Content-Length"])))
            self.send_response(200)
            self.end_headers()

    with HTTPServer(("127.0.0.1", 0), Capture) as server:
        thread = Thread(target=server.serve_forever)
        thread.start()
        try:
            runtime_keys = ("PATH", "SystemRoot", "LD_LIBRARY_PATH", "DYLD_LIBRARY_PATH")
            env = {key: os.environ[key] for key in runtime_keys if key in os.environ}
            env.update(PYTHON_DOTENV_DISABLED="1", OTEL_SERVICE_NAME="grading-test", PYTHONPATH=".")
            if scenario != "no-endpoint":
                env["OTEL_EXPORTER_OTLP_ENDPOINT"] = f"http://127.0.0.1:{server.server_port}"
            result = subprocess.run(
                [sys.executable, "-W", "error::DeprecationWarning", __file__, scenario],
                cwd=Path(__file__).resolve().parents[1],
                env=env,
                capture_output=True,
                text=True,
                timeout=30,
            )
        finally:
            server.shutdown()
            thread.join()

    assert result.returncode == 0, result.stdout + result.stderr
    if scenario == "no-endpoint":
        assert not exports
        return

    def is_grading_service(resource) -> bool:
        return any(a.key == "service.name" and a.value.string_value == "grading-test" for a in resource.attributes)

    assert any(
        span.name == "GET /api/assignments"
        for body in exports["/v1/traces"]
        for batch in ExportTraceServiceRequest.FromString(body).resource_spans
        if is_grading_service(batch.resource)
        for scope in batch.scope_spans
        for span in scope.spans
    )
    assert any(
        metric.name == "education.grading.requests" and any(point.as_int == 1 for point in metric.sum.data_points)
        for body in exports["/v1/metrics"]
        for batch in ExportMetricsServiceRequest.FromString(body).resource_metrics
        if is_grading_service(batch.resource)
        for scope in batch.scope_metrics
        for metric in scope.metrics
    )
    if scenario == "missing-bridge":
        assert result.stderr.count("WARNING:app.main:OTLP log export unavailable") == 1
        assert "/v1/logs" not in exports
        return
    assert any(
        record.body.string_value == "assignments received"
        for body in exports["/v1/logs"]
        for batch in ExportLogsServiceRequest.FromString(body).resource_logs
        if is_grading_service(batch.resource)
        for scope in batch.scope_logs
        for record in scope.log_records
    )


if __name__ == "__main__":
    asyncio.run(exercise_service(sys.argv[1]))
