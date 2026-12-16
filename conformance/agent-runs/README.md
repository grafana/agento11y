# Agent run cases

`cases.json` defines the agent run span for the five client SDKs.
An agent run is the work an agent does for one input: from its first model call to its final answer, with the tool calls between.
The span follows the OpenTelemetry GenAI `invoke_agent` span for an in-process agent.

Agent Observability uses this span only to measure the run.
The span names no provider or model and carries no content, so the backend stores no generation for it.
It skips the span as `agent_span_without_model` and records its duration in `agento11y_agent_invocation_duration_seconds`.
`agento11y.record=true` makes Grafana Cloud forward the span to Agent Observability.

## Schema (version 1)

- `forbidden_attributes`: keys that no agent run span may carry, in any case.
- `cases`: independent runs, each producing exactly one INTERNAL span.
- `id`: unique test name.
- `start`: snake-case public start fields (`agent_name`, `agent_version`, `conversation_id`). Adapters map names to each language's API. Each case sets every field it lists explicitly, so no case depends on client configuration or context.
- `paused_seconds`: optional time the run was paused waiting for a person. Adapters pass it to each language's paused-duration API, and the span carries it as `agento11y.agent_run.paused_duration` in seconds.
- `error`: optional run error. The message is content, so it must not appear on the span: not as an attribute, an event, or the status description.
- `span_name`: exact finished name.
- `status`: `OK` for a run without an error, `ERROR` otherwise.
- `status_description`: exact status description, when the status is `ERROR`.
- `attributes`: exact attributes on the finished span, except `agento11y.sdk.name`, which each SDK sets to its own name, and `agento11y.tag.*` attributes from client and context tags. No case sets tags.

Blank start fields are trimmed and omitted, as for generation and tool spans.
An error is classified with the SDK's existing error category rules.
The generic error in `failed` classifies as `sdk_error` in every SDK.

## Runtime checks

Each SDK also tests, outside this fixture:

- A generation and a tool execution started inside the run are children of the run span and inherit its agent name, agent version, and conversation ID when they set none.
- Without an explicit start field, the run reads the agent name, agent version, and conversation ID from the context, then from the client configuration, like a generation.
- Ending a run twice records one span.
- A paused duration of zero or less records no `agento11y.agent_run.paused_duration`, a later paused duration replaces an earlier one, and an explicit start time is the span's start.
