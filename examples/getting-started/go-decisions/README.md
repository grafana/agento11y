# Decision spans: Go (experimental)

Records simulated decision calls as OpenTelemetry spans and metrics and exports them over OTLP.
The decision model is simulated, so the example needs no LLM provider account.

The example sends:

- a follow-up gate decision without a conversation: a primary `verdict` choice, a shadow `act` predicate, and an optional `basis` predicate that was skipped;
- a score decision inside the conversation `example-conversation-1`;
- a fallback decision in the same conversation, where a chat model answered and its call is a child generation span;
- an `agent.run` span in a new trace with a `decided_by` link to the follow-up gate;
- a `decision_outcome` span for the follow-up gate with an `outcome_of` link to the decision span.

Decision spans are experimental. Before you send them to Grafana Cloud, read the backend requirement in [Decisions](../../../docs/concepts/decisions.md).

## Run

Set the OTLP endpoint of your collector, Alloy, or Agent Observability stack.
The exporter reads the standard `OTEL_EXPORTER_OTLP_*` variables; the default protocol is `http/protobuf`.

```bash
cd examples/getting-started/go-decisions
OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318 go run .
```

Add `OTEL_EXPORTER_OTLP_HEADERS` when the endpoint needs authentication, or set `OTEL_EXPORTER_OTLP_PROTOCOL=grpc` for an OTLP gRPC endpoint.
To print the spans and metrics instead of exporting them, set both console exporters. This mode needs no endpoint:

```bash
OTEL_TRACES_EXPORTER=console OTEL_METRICS_EXPORTER=console go run .
```

The program prints `Done.` after it flushes the tracer and meter providers.
