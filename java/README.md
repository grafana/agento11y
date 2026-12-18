# Grafana Agent Observability Java SDK (Core)

The Java SDK adds normalized generation recording to your OpenTelemetry setup.

Already emitting OpenTelemetry GenAI spans? Agent Observability can ingest compatible spans, including conversation content, without this SDK. Refer to [Choose an instrumentation path](../docs/concepts/otel-setup.md#choose-an-instrumentation-path). The SDK setup below describes direct generation export and companion telemetry.

The Java SDK records normalized generation payloads, correlates them with traces, and exports generations through transport-aware clients.

## Requirements

- Java 17+
- OpenTelemetry SDK already in your app (optional but recommended)

For a Grafana Cloud setup walkthrough (where to find the endpoint URL, instance ID, and API token), refer to the [Grafana Cloud setup guide](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/get-started/grafana-cloud/).

## Modules

- `:core`: runtime client, models, validation, generation exporters
- `:providers:openai`: OpenAI wrapper + mapper helpers
- `:providers:anthropic`: Anthropic wrapper + mapper helpers
- `:providers:gemini`: Gemini wrapper + mapper helpers
- `:frameworks:google-adk`: Google ADK framework lifecycle adapter
- `:benchmarks`: JMH benchmark suite

## Core Model

- `Generation` is the canonical record.
- `GenerationMode` is explicit: `SYNC` or `STREAM`.
- Operation defaults are mode-aware:
  - `SYNC` -> `generateText`
  - `STREAM` -> `streamText`
- `ModelRef` is `provider + model`.
- `Message` has typed `MessagePart` variants: `text`, `thinking`, `tool_call`, `tool_result`.
- Raw provider artifacts are optional and default OFF.

## Recording API

- `startGeneration(start)`
- `startStreamingGeneration(start)`
- `withGeneration(start, fn)`
- `withStreamingGeneration(start, fn)`
- `startToolExecution(start)` — see [Tool Calls vs Tool Executions](../docs/concepts/tool-call-vs-tool-execution.md)
- `withToolExecution(start, fn)`
- `flush()` and `shutdown()`

`GenerationRecorder#error()` reports local SDK failures only (validation/enqueue/shutdown), not provider call exceptions.

- Generation/tool spans always include:
  - `agento11y.sdk.name=sdk-java`
- Normalized generation metadata always includes the same key.
- If caller metadata provides a conflicting value for this key, the SDK overwrites it.

## Quick Start (sync)

The snippet below configures the SDK explicitly. As an alternative, set `AGENTO11Y_*` environment variables and call `new Agento11yClient()` with no arguments — refer to the [Grafana Cloud setup guide](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/get-started/grafana-cloud/) for the variable names.

```java
Agento11yClient client = new Agento11yClient(new Agento11yClientConfig()
    .setApi(new ApiConfig()
        .setEndpoint("https://agento11y-prod-<region>.grafana.net"))
    .setGenerationExport(new GenerationExportConfig()
        .setProtocol(GenerationExportProtocol.HTTP)
        .setEndpoint("https://agento11y-prod-<region>.grafana.net")
        .setExportTimeout(Duration.ofSeconds(30))
        .setAuth(new AuthConfig()
            .setMode(AuthMode.BASIC)
            .setTenantId(System.getenv("AGENTO11Y_AUTH_TENANT_ID"))
            .setBasicPassword(System.getenv("AGENTO11Y_AUTH_TOKEN")))));

try {
    client.withGeneration(
        new GenerationStart()
            .setConversationId("conv-1")
            .setModel(new ModelRef().setProvider("openai").setName("gpt-5")),
        recorder -> {
            recorder.setResult(new GenerationResult()
                .setOutput(java.util.List.of(
                    new Message().setRole(MessageRole.ASSISTANT)
                        .setParts(java.util.List.of(MessagePart.text("Hello from Agent Observability"))))));
            return null;
        }
    );
} finally {
    client.shutdown();
}
```

`GenerationExportConfig.exportTimeout` bounds each HTTP or gRPC generation export request. It defaults to 30 seconds. Set `AGENTO11Y_EXPORT_TIMEOUT_MS` to a base-10 integer from `1` through `2147483647` to override the default. Retry and buffering can likewise be configured with `AGENTO11Y_MAX_RETRIES`, `AGENTO11Y_MAX_BACKOFF_MS`, and `AGENTO11Y_QUEUE_SIZE`. Explicit caller values win over environment variables. The HTTP request uses the export timeout, while HTTP connection setup keeps its separate 10-second timeout.

Configure OTEL exporters (traces/metrics) in your application OTEL SDK setup. You can optionally inject `Tracer` and `Meter` via `Agento11yClientConfig`.

Quick OTEL setup pattern before creating the agento11y client:

```java
import io.opentelemetry.sdk.autoconfigure.AutoConfiguredOpenTelemetrySdk;

AutoConfiguredOpenTelemetrySdk.initialize();
```

## Streaming Pattern

Use `startStreamingGeneration(...)` or `withStreamingGeneration(...)`. The SDK sets mode to `STREAM` and keeps operation naming consistent.

## Agent Runs

Wrap each agent run (the model calls and tool executions for one input) in an `invoke_agent` span. Agent Observability turns it into the agent latency metric `agento11y_agent_invocation_duration_seconds` and stores no generation for it.

```java
String answer = client.withAgentRun(
        new AgentRunStart().setAgentName("support-agent").setConversationId(conversationId),
        run -> agent.answer(question)); // generations and tool executions here are children of the run
```

If the run waits for a person, such as for an approval, record the wait with `run.setPausedDuration(duration)`; Agent Observability then also reports the run without the wait. With `startAgentRun`, open `run.makeCurrent()` in try-with-resources and close it before `run.end()`. See [agent runs](../docs/concepts/agent-runs.md).

## Tool Execution Observability

Use `startToolExecution(...)` / `withToolExecution(...)` to instrument your tool handler code. This is distinct from **tool calls** (what the LLM requests) which are captured automatically by provider wrappers as part of generation output.

```java
// Instrument your tool handler
try (ToolExecutionRecorder rec = client.startToolExecution(
        new ToolExecutionStart()
            .setToolName("weather")
            .setToolCallId("call_abc123"))) {  // Optional: links to LLM's tool_call
    
    String result = weatherService.getWeather("Paris");
    rec.setResult(result);
}
```

Tool executions create OTel spans (`execute_tool <name>`) and appear in the Agent Observability Tools tab with timing metrics.

For RAG retrieval or other preprocessing steps, use tool execution even though there's no corresponding LLM tool call:

```java
try (ToolExecutionRecorder rec = client.startToolExecution(
        new ToolExecutionStart()
            .setToolName("document_retriever")
            .setContentCapture(ContentCaptureMode.FULL))) {
    
    rec.setArguments(Map.of("query", searchQuery, "limit", 5));
    List<Document> docs = vectorStore.similaritySearch(searchQuery, 5);
    rec.setResult(Map.of("count", docs.size()));
}
```

See [Tool Calls vs Tool Executions](../docs/concepts/tool-call-vs-tool-execution.md) for the full conceptual guide, and [Content Capture Modes](../docs/concepts/content-capture-modes.md) for the modes and defaults.

### Tracing skill loads, resource reads, and commands

Set `ToolExecutionStart.setExecutionKind(...)` explicitly with `ToolExecutionKind`.
The SDK does not detect the execution kind from tool names, paths, or arguments.
These additions follow [merged GenAI #498](https://github.com/open-telemetry/semantic-conventions-genai/pull/498), which remains in development.

| Execution kind | Meaning | Applicable start setters |
| --- | --- | --- |
| `ToolExecutionKind.LOAD_SKILL` (`load_skill`) | Load skill instructions | `setSkillName`, `setSkillDescription`, `setSkillSourceURI` |
| `ToolExecutionKind.READ_SKILL_RESOURCE` (`read_skill_resource`) | Read a skill resource | Skill setters above, `setSkillResourceName` |
| `ToolExecutionKind.COMMAND` (`command`) | Execute a command, optionally for a skill | Skill/resource setters above, `setProcessExecutableName`, `setProcessExecutablePath`; completion `setProcessExitCode` |

An unset execution kind keeps generic behavior and emits no skill or process attributes. The SDK ignores inapplicable fields.
Skill fields emit `gen_ai.skill.name`, `gen_ai.skill.description`, `gen_ai.skill.source.uri`, and `gen_ai.skill.resource.name`.
Process fields emit `process.executable.name`, `process.executable.path`, and `process.exit.code`.
The SDK does not dual-write `agento11y.skill.name`.

Span names start with `execute_tool <tool>` and use trimmed, nonblank identity:

- `load_skill` appends the skill name, when present.
- `read_skill_resource` appends `<skill> <resource>`, or just `<resource>` without a skill. Without a resource, it appends nothing.
- `command` uses the same resource suffix, then falls back to the executable name, then no suffix.

Resource reads and commands never use a skill-only suffix.
The span name and applicable structural names are available to samplers at creation.
Private fields and the completion exit code are excluded from sampler attributes.

Process fields describe one directly executed process. Do not infer them from shell text, pipelines, or command batches.
`ToolExecutionResult.setProcessExitCode(Long)` accepts a nullable integer: `null` means unknown; `0L` records successful completion.
Exit codes are independent of recorded execution errors.
For example, record a known completion code as follows:

```java
try (ToolExecutionRecorder rec = client.startToolExecution(
        new ToolExecutionStart()
            .setToolName("exec")
            .setExecutionKind(ToolExecutionKind.COMMAND)
            .setSkillName("review")
            .setSkillResourceName("scripts/check.py")
            .setProcessExecutableName("python3"))) {
    rec.setResult(new ToolExecutionResult().setProcessExitCode(0L));
}
```

Skill description, skill source URI, and executable path are private content.
The SDK omits them from spans under effective `METADATA_ONLY` or `FULL_WITH_METADATA_SPANS`, after resolving overrides, inheritance, and the resolver.
Core `NO_TOOL_CONTENT` retains these private fields; arguments/results still require the existing content opt-in.
Every exported skill source URI has userinfo, query, and fragment removed, even under `FULL`.
Invalid or relative URIs are omitted without network or filesystem lookup.
When debug history is enabled, capture modes do not sanitize tool snapshots: raw arguments, results, and error text remain there.

Generic tool recording and `executeToolCalls` remain unchanged.
For `load_skill`, `read_skill_resource`, and `command`, `gen_ai.client.operation.duration` adds `agento11y.tool.execution.kind`.
It also includes a trimmed, nonblank `gen_ai.skill.name` when supplied, including failed attempts and reduced capture modes.
No resource or process metric dimensions are added.
See the [client metric contract](../docs/concepts/tool-call-vs-tool-execution.md#client-metrics).

## Content Capture

`ContentCaptureMode` controls what content the SDK includes in exported generation payloads and OTel span attributes. See [Content Capture Modes](../docs/concepts/content-capture-modes.md) for the canonical mode matrix; the snippets below show how to wire it up in Java.

Client-level default:

```java
Agento11yClient client = new Agento11yClient(new Agento11yClientConfig()
    .setContentCapture(ContentCaptureMode.METADATA_ONLY));
```

The core SDK client treats `ContentCaptureMode.DEFAULT` as `NO_TOOL_CONTENT`.

Per-generation override:

```java
client.withGeneration(
    new GenerationStart()
        .setModel(new ModelRef().setProvider("openai").setName("gpt-5"))
        .setContentCapture(ContentCaptureMode.FULL),
    recorder -> {
        recorder.setResult(new GenerationResult()
            .setOutput(java.util.List.of(
                new Message().setRole(MessageRole.ASSISTANT)
                    .setParts(java.util.List.of(MessagePart.text("hello"))))));
        return null;
    }
);
```

Per-tool-execution override (here `FULL` opts into capturing arguments and results in the span):

```java
try (ToolExecutionRecorder rec = client.startToolExecution(
        new ToolExecutionStart()
            .setToolName("search")
            .setContentCapture(ContentCaptureMode.FULL))) {
    rec.setArguments(Map.of("q", "weather"));
    rec.setResult(Map.of("temp_c", 18));
}
```

Dynamic resolution via `ContentCaptureResolver`:

```java
Agento11yClient client = new Agento11yClient(new Agento11yClientConfig()
    .setContentCaptureResolver(metadata -> {
        if (metadata != null && "healthcare".equals(metadata.get("tenant"))) {
            return ContentCaptureMode.METADATA_ONLY;
        }
        return ContentCaptureMode.DEFAULT;
    }));
```

Resolver exceptions are caught and treated as `METADATA_ONLY` (fail-closed).

Resolution precedence for generations (highest to lowest):

1. Per-generation `ContentCapture`
2. `ContentCaptureResolver` return value
3. `Agento11yClientConfig.contentCapture` (defaults to `NO_TOOL_CONTENT`)

Resolution precedence for tool executions (highest to lowest):

1. Per-tool `ContentCapture`
2. Parent generation's resolved mode
3. `ContentCaptureResolver` return value
4. `Agento11yClientConfig.contentCapture` (defaults to `NO_TOOL_CONTENT`)

User-provided `metadata` and `tags` are not stripped by any capture mode. SDK-internal metadata keys that carry content (e.g. `call_error`, `agento11y.conversation.title`) are stripped along with the matching content. See [Tags and Metadata](../docs/concepts/tags-and-metadata.md) for where client tags, per-generation tags, metadata, and `userId` each show up (export vs spans vs metrics).

## Embedding Observability

Use `startEmbedding(...)` / `withEmbedding(...)` for embedding API calls. Embedding recording emits OTel spans and SDK metrics only, and does not enqueue generation exports.

```java
client.withEmbedding(
    new EmbeddingStart()
        .setAgentName("retrieval-worker")
        .setAgentVersion("1.0.0")
        .setModel(new ModelRef().setProvider("openai").setName("text-embedding-3-small")),
    recorder -> {
        var response = openAiClient.embeddings().create(/* request */);
        recorder.setResult(new EmbeddingResult()
            .setInputCount(2)
            .setInputTokens(response.usage().promptTokens())
            .setInputTexts(java.util.List.of("hello", "world")) // captured only when enabled
            .setResponseModel(response.model()));
        return response;
    }
);
```

Input text capture is opt-in:

```java
Agento11yClientConfig config = new Agento11yClientConfig()
    .setEmbeddingCapture(new EmbeddingCaptureConfig()
        .setCaptureInput(true)
        .setMaxInputItems(20)
        .setMaxTextLength(1024));
```

`setCaptureInput(true)` may expose PII/document content in spans. Keep it disabled by default and enable only for scoped debugging.

TraceQL examples:

- `traces{gen_ai.operation.name="embeddings"}`
- `traces{gen_ai.operation.name="embeddings" && gen_ai.request.model="text-embedding-3-small"}`
- `traces{gen_ai.operation.name="embeddings" && error.type!=""}`

## Auth Modes

Auth is configured for generation export:

- `NONE`
- `TENANT` (injects `X-Scope-OrgID`)
- `BEARER` (injects `Authorization: Bearer <token>`)
- `BASIC` (requires `basicPassword` + `basicUser` or `tenantId`, injects `Authorization: Basic <base64(user:password)>`; also injects `X-Scope-OrgID` when `tenantId` is set — for multi-tenant deployments only, not needed for Grafana Cloud)

Invalid combinations fail fast at client construction. If explicit headers already contain `Authorization` or `X-Scope-OrgID`, explicit headers win.

### Grafana Cloud auth (basic)

For Grafana Cloud, use `BASIC` auth mode. The username is your Grafana Cloud instance/tenant ID and the password is your Grafana Cloud API key:

```java
.setAuth(new AuthConfig()
    .setMode(AuthMode.BASIC)
    .setTenantId(System.getenv("AGENTO11Y_AUTH_TENANT_ID"))
    .setBasicPassword(System.getenv("AGENTO11Y_AUTH_TOKEN")))
```

If your deployment requires a distinct username, set `basicUser` explicitly:

```java
.setAuth(new AuthConfig()
    .setMode(AuthMode.BASIC)
    .setTenantId(System.getenv("AGENTO11Y_AUTH_TENANT_ID"))
    .setBasicUser(System.getenv("AGENTO11Y_AUTH_TENANT_ID"))
    .setBasicPassword(System.getenv("AGENTO11Y_AUTH_TOKEN")))
```

Generation export transport protocols:

- `GenerationExportProtocol.HTTP`
- `GenerationExportProtocol.GRPC`
- `GenerationExportProtocol.NONE` (instrumentation-only; no generation transport)

## Context Defaults

You can set defaults via OTel context and override per-call in `GenerationStart`:

```java
try (Scope ignored = Agento11yContext.withConversationId("conv-ctx")) {
    GenerationRecorder rec = client.startGeneration(new GenerationStart()
        .setModel(new ModelRef().setProvider("openai").setName("gpt-5")));
    // ...
    rec.end();
}
```

Helpers:

- `Agento11yContext.withConversationId(...)`
- `Agento11yContext.withAgentName(...)`
- `Agento11yContext.withAgentVersion(...)`

## Conversation Ratings

Use the SDK helper to submit user-facing ratings:

```java
SubmitConversationRatingResponse result = client.submitConversationRating(
    "conv-123",
    new SubmitConversationRatingRequest()
        .setRatingId("rat-123")
        .setRating(ConversationRatingValue.BAD)
        .setComment("Answer ignored user context")
        .setMetadata(Map.of("channel", "assistant-ui"))
        .setSource("sdk-java"));

System.out.println(result.getRating().getRating() + " hasBad=" + result.getSummary().isHasBadRating());
```

`submitConversationRating(...)` sends requests to `ApiConfig.endpoint`, which should be the Grafana Cloud Agent Observability API URL from Agent Observability configuration, and uses the same generation-export auth headers already configured on the SDK client.

## Lifecycle

- Always call `shutdown()` before process exit.
- `shutdown()` flushes generation batches and closes generation exporter resources.
- `flush()` is available for explicit synchronization points.

## Instrumentation-only mode (no generation send)

```java
Agento11yClient client = new Agento11yClient(new Agento11yClientConfig()
    .setGenerationExport(new GenerationExportConfig()
        .setProtocol(GenerationExportProtocol.NONE)));
```

## SDK metrics

The SDK emits these OTel histograms through your configured OTel meter provider:

- `gen_ai.client.operation.duration`
- `gen_ai.client.token.usage`
- `gen_ai.client.time_to_first_token`
- `gen_ai.client.tool_calls_per_operation`

## Provider Wrappers

Provider modules are wrapper-first for ergonomics, with explicit mapper APIs for full control:

- OpenAI: `providers/openai/README.md`
- Anthropic: `providers/anthropic/README.md`
- Gemini: `providers/gemini/README.md`

Framework helpers:

- Google ADK: `frameworks/google-adk/README.md`

## Environment variables

The SDK reads `AGENTO11Y_*` environment variables at client construction. Caller-supplied
fields on `Agento11yClientConfig` win; env vars fill anything left at the default;
SDK schema defaults fill the rest.

| Env var | Field |
| --- | --- |
| `AGENTO11Y_ENDPOINT` | `GenerationExportConfig.endpoint` |
| `AGENTO11Y_PROTOCOL` | `GenerationExportConfig.protocol` (`http`/`grpc`/`none`) |
| `AGENTO11Y_INSECURE` | `GenerationExportConfig.insecure` (tri-state) |
| `AGENTO11Y_HEADERS` | `GenerationExportConfig.headers` (CSV: `K=V,...`) |
| `AGENTO11Y_EXPORT_TIMEOUT_MS` | `GenerationExportConfig.exportTimeout` (base-10 integer milliseconds, inclusive `1` through `2147483647`; default `30000`) |
| `AGENTO11Y_MAX_RETRIES` | `GenerationExportConfig.maxRetries` (inclusive `1` through `2147483647`; default `5`) |
| `AGENTO11Y_MAX_BACKOFF_MS` | `GenerationExportConfig.maxBackoff` (milliseconds, inclusive `1` through `2147483647`; default `5000`) |
| `AGENTO11Y_QUEUE_SIZE` | `GenerationExportConfig.queueSize` (inclusive `1` through `2147483647`; default `2000`) |
| `AGENTO11Y_AUTH_MODE` | `AuthConfig.mode` (`none`/`tenant`/`bearer`/`basic`) |
| `AGENTO11Y_AUTH_TENANT_ID` | `AuthConfig.tenantId` |
| `AGENTO11Y_AUTH_TOKEN` | `AuthConfig.bearerToken` and/or `basicPassword` (filled when empty) |
| `AGENTO11Y_AGENT_NAME` | `Agento11yClientConfig.agentName` |
| `AGENTO11Y_AGENT_VERSION` | `Agento11yClientConfig.agentVersion` |
| `AGENTO11Y_USER_ID` | `Agento11yClientConfig.userId` |
| `AGENTO11Y_TAGS` | `Agento11yClientConfig.tags` (CSV; applied to generations, spans, and metrics; see [Tags and Metadata](../docs/concepts/tags-and-metadata.md)) |
| `AGENTO11Y_CONTENT_CAPTURE_MODE` | `Agento11yClientConfig.contentCapture` |
| `AGENTO11Y_DEBUG` | `Agento11yClientConfig.debug` (tri-state) |

Use `Agento11yEnvConfig.fromEnv()` to inspect the resolved config without
constructing a client. Invalid values are skipped with a warning. One invalid value does not discard other environment settings.

## Breaking changes (unreleased)

- `GenerationExportConfig.insecure` is now tri-state (`Boolean` instead of
  `boolean`). The default flips from `true` to `false` (TLS on) when neither
  caller nor `AGENTO11Y_INSECURE` provides a value. Existing callers that call
  `setInsecure(true)` keep working through autoboxing. The previous
  `isInsecure()` boolean accessor was replaced by `getInsecure()`
  (returns `Boolean`) and `isInsecureResolved()` (returns `boolean`,
  treats null as TLS on).
- `AuthHeaders.resolve` no longer rejects mode-irrelevant fields (e.g.
  `tenantId` set under `mode=BEARER`). This matches Go/JS/Python and lets env
  layering populate any field independently of mode.

## Best Practices

- Keep raw artifacts disabled in production unless actively debugging.
- Prefer callback APIs (`withGeneration` / `withStreamingGeneration`) to guarantee `end()` runs.
- Configure traces/metrics in your OpenTelemetry SDK setup (or inject `Tracer`/`Meter` into `Agento11yClientConfig`).
- Keep `batchSize` and `queueSize` conservative first, then tune with benchmark data.

## Build, Test, Benchmark

From `sdks/java`:

```bash
./gradlew test
./gradlew :benchmarks:jmh
```

Or from repo root:

```bash
mise run test:java:sdk-all
mise run benchmark:java:sdk
```
