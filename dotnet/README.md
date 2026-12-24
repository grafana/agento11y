# Grafana Agent Observability .NET SDKs

`Grafana.Agento11y` extends OpenTelemetry-style instrumentation with normalized AI generation records.

Already emitting OpenTelemetry GenAI spans? Agent Observability can ingest compatible spans, including conversation content, without this SDK. Refer to [Choose an instrumentation path](../docs/concepts/otel-setup.md#choose-an-instrumentation-path). The SDK setup below describes direct generation export and companion telemetry.

## Packages

- `Grafana.Agento11y`: core runtime (`Agento11yClient`, generation/tool recorders, generation export)
- `Grafana.Agento11y.OpenAI`: OpenAI Responses + Chat Completions + Embeddings wrappers and mappers
- `Grafana.Agento11y.Anthropic`: Anthropic Messages wrappers and mappers
- `Grafana.Agento11y.Gemini`: Gemini GenerateContent + EmbedContent wrappers and mappers

Package docs:

- Core: [`src/Grafana.Agento11y/README.md`](src/Grafana.Agento11y/README.md)
- OpenAI: [`src/Grafana.Agento11y.OpenAI/README.md`](src/Grafana.Agento11y.OpenAI/README.md)
- Anthropic: [`src/Grafana.Agento11y.Anthropic/README.md`](src/Grafana.Agento11y.Anthropic/README.md)
- Gemini: [`src/Grafana.Agento11y.Gemini/README.md`](src/Grafana.Agento11y.Gemini/README.md)

## Target frameworks

- Core package: `net8.0`, `netstandard2.0`
- Provider packages: `net8.0`

## Install

```bash
dotnet add package Grafana.Agento11y
dotnet add package Grafana.Agento11y.OpenAI
# or: Grafana.Agento11y.Anthropic / Grafana.Agento11y.Gemini
```

For a Grafana Cloud setup walkthrough (where to find the endpoint URL, instance ID, and API token), refer to the [Grafana Cloud setup guide](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/get-started/grafana-cloud/).

## Quickstart (OpenAI Responses wrapper)

The snippet below configures the SDK explicitly. As an alternative, set `AGENTO11Y_*` environment variables and call `new Agento11yClient()` with no arguments — refer to the [environment variables](#environment-variables) section.

```csharp
using System.ClientModel;
using Grafana.Agento11y;
using Grafana.Agento11y.OpenAI;
using OpenAI.Responses;
using OpenTelemetry.Metrics;
using OpenTelemetry.Trace;

#pragma warning disable OPENAI001

var agento11y = new Agento11yClient(new Agento11yClientConfig
{
    GenerationExport = new GenerationExportConfig
    {
        Protocol = GenerationExportProtocol.Http,
        Endpoint = "https://agento11y-prod-<region>.grafana.net",
        Auth = new AuthConfig
        {
            Mode = ExportAuthMode.Basic,
            TenantId = Environment.GetEnvironmentVariable("AGENTO11Y_AUTH_TENANT_ID"),
            BasicPassword = Environment.GetEnvironmentVariable("AGENTO11Y_AUTH_TOKEN"),
        },
        BatchSize = 100,
        FlushInterval = TimeSpan.FromSeconds(1),
        QueueSize = 2000,
        ExportTimeout = TimeSpan.FromSeconds(30),
    },
    Api = new ApiConfig
    {
        Endpoint = "https://agento11y-prod-<region>.grafana.net",
    },
});

// Configure OTel exporters (traces/metrics) separately in your application's OTel setup.
using var tracerProvider = OpenTelemetry.Sdk.CreateTracerProviderBuilder()
    .AddSource("github.com/grafana/sigil/sdks/dotnet")
    .AddOtlpExporter()
    .Build();

using var meterProvider = OpenTelemetry.Sdk.CreateMeterProviderBuilder()
    .AddMeter("github.com/grafana/sigil/sdks/dotnet")
    .AddOtlpExporter()
    .Build();

var openAI = new ResponsesClient(
    new ApiKeyCredential(Environment.GetEnvironmentVariable("OPENAI_API_KEY")!)
);

var inputItems = new List<ResponseItem>
{
    ResponseItem.CreateUserMessageItem("Give me a short weather summary for Paris."),
};

var requestOptions = new CreateResponseOptions
{
    Model = "gpt-5",
    Instructions = "You are concise.",
    MaxOutputTokenCount = 320,
};

var response = await OpenAIRecorder.CreateResponseAsync(
    agento11y,
    openAI,
    inputItems,
    requestOptions: requestOptions,
    options: new OpenAIAgento11yOptions
    {
        ConversationId = "conv-9b2f",
        AgentName = "assistant-core",
        AgentVersion = "1.0.0",
    },
    cancellationToken: CancellationToken.None
);

await agento11y.ShutdownAsync(CancellationToken.None);
```

## Core API

- `StartGeneration(...)` for non-stream operations (`SYNC`)
- `StartStreamingGeneration(...)` for stream operations (`STREAM`)
- `StartEmbedding(...)` for embedding operations (`embeddings`)
- `StartToolExecution(...)` for tool spans/events
- `FlushAsync(...)` for explicit export flush points
- `ShutdownAsync(...)` for graceful shutdown

Wrap each generation, stream, embedding call or tool execution in its own `using` block.
Leave the block before starting unrelated work or shutting down the client.
Disposing the recorder calls `End()`. You can still call `End()` explicitly.
Only the first completion takes effect. Neither method flushes the client.

Call `SetResult(...)` on success. Disposal cannot detect exceptions, so report failures in `catch` before rethrowing:

- For generations and embeddings, call `SetCallError(ex)`.
- For tools, call `SetExecutionError(ex)`.

Check `GenerationRecorder.Error` after completion for local instrumentation or export queue errors.

Generation export transport protocols:

- `GenerationExportProtocol.Grpc`
- `GenerationExportProtocol.Http`
- `GenerationExportProtocol.None` (instrumentation-only; no generation transport)

### Tracing skill loads, resource reads, and commands

Set `ToolExecutionStart.ExecutionKind` explicitly with `ToolExecutionKind`.
The SDK does not infer the execution kind from tool names, paths, or arguments.
These attributes follow the [OpenTelemetry GenAI conventions added in #498](https://github.com/open-telemetry/semantic-conventions-genai/pull/498).
The conventions remain in development.

| Execution kind | Meaning | Applicable fields |
| --- | --- | --- |
| `ToolExecutionKind.LoadSkill` | Load skill instructions | `SkillName`, `SkillDescription`, `SkillSourceURI` |
| `ToolExecutionKind.ReadSkillResource` | Read a skill resource | Skill fields above, `SkillResourceName` |
| `ToolExecutionKind.Command` | Execute a command, optionally for a skill | Skill/resource fields above, `ProcessExecutableName`, `ProcessExecutablePath`; completion `ProcessExitCode` |

`ToolExecutionKind.Unset` (the default) and unrecognized values record generic tool spans without skill or process attributes.
Inapplicable fields are ignored.
Skill fields emit `gen_ai.skill.name`, `gen_ai.skill.description`, `gen_ai.skill.source.uri`, and `gen_ai.skill.resource.name`.
Process fields emit `process.executable.name`, `process.executable.path`, and `process.exit.code`.
The SDK does not dual-write `agento11y.skill.name`.

Span names start with `execute_tool <tool>`.
The SDK trims tool, skill, resource, and executable names and omits blank suffix values:

- `LoadSkill` appends the skill name, when present.
- `ReadSkillResource` appends `<skill> <resource>`, or just `<resource>` without a skill. Without a resource, it appends nothing.
- `Command` uses the same resource suffix. Without a resource, it appends the executable name if present, otherwise nothing.

`ReadSkillResource` and `Command` never use a skill-only suffix.
The activity name, tool identity, and applicable skill, resource, and executable names are available to samplers at creation.
Samplers do not receive descriptions, source URIs, executable paths, or process exit codes.

Process fields describe one directly executed process. Do not infer them from shell text, pipelines, or command batches.
`ToolExecutionEnd.ProcessExitCode` is a nullable integer (`long?`): `null` means unknown; zero records a successful process exit.
The exit code does not set or clear an execution error.
For example, record a known completion code as follows:

```csharp
using (var tool = client.StartToolExecution(new ToolExecutionStart
{
    ToolName = "exec",
    ExecutionKind = ToolExecutionKind.Command,
    SkillName = "review",
    SkillResourceName = "scripts/check.py",
    ProcessExecutableName = "python3",
}))
{
    try
    {
        tool.SetResult(new ToolExecutionEnd { ProcessExitCode = 0L });
    }
    catch (Exception ex)
    {
        tool.SetExecutionError(ex);
        throw;
    }
}
```

`SkillDescription`, `SkillSourceURI`, and `ProcessExecutablePath` are private content.
The SDK omits them from spans under effective `MetadataOnly` or `FullWithMetadataSpans`, after resolving overrides, inheritance, and the resolver.
With `NoToolContent`, the SDK retains these private fields.
Tool arguments and results still require `Full` or the legacy `IncludeContent` opt-in.
Every exported skill source URI has userinfo, query, and fragment removed, even under `Full`.
Invalid or relative URIs are omitted without network or filesystem lookup.

Generic tool recording and `ExecuteToolCalls` remain unchanged.
For `load_skill`, `read_skill_resource`, and `command`, `gen_ai.client.operation.duration` adds `agento11y.tool.execution.kind`.
It also includes a trimmed, nonblank `gen_ai.skill.name` when supplied, including failed attempts and reduced capture modes.
No resource or process metric dimensions are added.
See the [client metric contract](../docs/concepts/tool-call-vs-tool-execution.md#client-metrics).

## Generation export timeout

`GenerationExportConfig.ExportTimeout` defaults to 30 seconds. It bounds one
HTTP or gRPC export attempt, so each retry gets a new timeout. A non-positive
value assigned in code falls back to 30 seconds, and a value above
`int.MaxValue` milliseconds is capped at that limit.

On HTTP the request and its response-body read share one budget. On gRPC the
bound is a per-call deadline. Background flushes are bounded the same way.

Set it from code or from the environment:

```csharp
var agento11y = new Agento11yClient(new Agento11yClientConfig
{
    GenerationExport = new GenerationExportConfig
    {
        ExportTimeout = TimeSpan.FromSeconds(5),
    },
});
```

```bash
AGENTO11Y_EXPORT_TIMEOUT_MS=5000
AGENTO11Y_MAX_RETRIES=5
AGENTO11Y_MAX_BACKOFF_MS=5000
AGENTO11Y_QUEUE_SIZE=2000
```

An explicit `ExportTimeout` assignment always wins over the environment variable,
even when it happens to equal the 30s default.

## Secrets redaction

Use the built-in secrets sanitizer to redact high-confidence secret formats
before generation data is exported. It uses the same gitleaks-derived pattern
set as the other agento11y SDKs and replaces matches with
`[REDACTED:<category>]` placeholders.

```csharp
using Grafana.Agento11y;

var agento11y = new Agento11yClient(new Agento11yClientConfig
{
    GenerationSanitizer = SecretRedactionSanitizer.Create(),
});
```

By default, the sanitizer redacts assistant output, thinking blocks, tool call
arguments, tool results, system prompts, conversation titles, provider call
errors, and email addresses. User input messages are left unchanged unless you
opt in:

```csharp
var agento11y = new Agento11yClient(new Agento11yClientConfig
{
    GenerationSanitizer = SecretRedactionSanitizer.Create(new SecretRedactionOptions
    {
        RedactInputMessages = true,
    }),
});
```

You can also set `AGENTO11Y_REDACT_INPUT_MESSAGES=true`. An explicit
`RedactInputMessages` value takes precedence over the environment variable.

## Embedding observability

Use `StartEmbedding(...)` for manual embedding instrumentation. Embedding recording emits OTel spans and SDK metrics only, and does not enqueue generation export payloads.

```csharp
using (var recorder = client.StartEmbedding(new EmbeddingStart
{
    AgentName = "retrieval-worker",
    AgentVersion = "1.0.0",
    Model = new ModelRef
    {
        Provider = "openai",
        Name = "text-embedding-3-small",
    },
}))
{
    try
    {
        var response = await embeddingClient.GenerateEmbeddingsAsync(new[] { "hello", "world" });
        recorder.SetResult(new EmbeddingResult
        {
            InputCount = 2,
            InputTokens = response.Value.Usage.InputTokenCount,
            InputTexts = new List<string> { "hello", "world" }, // captured only when EmbeddingCapture.CaptureInput=true
            ResponseModel = response.Value.Model,
        });
    }
    catch (Exception ex)
    {
        recorder.SetCallError(ex);
        throw;
    }
}
```

Provider helpers:

- `OpenAIRecorder.GenerateEmbeddingsAsync(...)`
- `GeminiRecorder.EmbedContentAsync(...)`
- Anthropic .NET SDK does not currently expose an embeddings API surface in this repository.

Input text capture is opt-in:

```csharp
var config = new Agento11yClientConfig
{
    EmbeddingCapture = new EmbeddingCaptureConfig
    {
        CaptureInput = true,
        MaxInputItems = 20,
        MaxTextLength = 1024,
    },
};
```

`CaptureInput` can expose PII/document content in spans. Keep it disabled by default and enable only for scoped diagnostics.

TraceQL examples:

- `traces{gen_ai.operation.name="embeddings"}`
- `traces{gen_ai.operation.name="embeddings" && gen_ai.request.model="text-embedding-3-small"}`
- `traces{gen_ai.operation.name="embeddings" && error.type!=""}`

## Content capture

`ContentCaptureMode` controls what content the SDK includes in exported generation payloads and OTel span attributes. See [Content Capture Modes](../docs/concepts/content-capture-modes.md) for the canonical mode matrix and defaults; the snippets below show how to wire it up in C#.

Client-level default:

```csharp
var agento11y = new Agento11yClient(new Agento11yClientConfig
{
    ContentCapture = ContentCaptureMode.MetadataOnly,
});
```

The core SDK client treats `ContentCaptureMode.Default` as `ContentCaptureMode.NoToolContent`: generation content is captured but tool-execution arguments and results stay out of spans.

Per-generation override:

```csharp
var start = new GenerationStart
{
    Model = new ModelRef { Provider = "openai", Name = "gpt-5" },
    ContentCapture = ContentCaptureMode.Full,
};
```

Per-tool-execution override (here `Full` opts into capturing tool arguments and results in the span):

```csharp
var toolStart = new ToolExecutionStart
{
    ToolName = "search",
    ContentCapture = ContentCaptureMode.Full,
};
```

Dynamic resolution via `ContentCaptureResolver`:

```csharp
var agento11y = new Agento11yClient(new Agento11yClientConfig
{
    ContentCaptureResolver = metadata =>
    {
        if (metadata != null && metadata.TryGetValue("tenant", out var tenant) && (string?)tenant == "healthcare")
        {
            return ContentCaptureMode.MetadataOnly;
        }
        return ContentCaptureMode.Default; // defer to ContentCapture
    },
});
```

Exception-throwing resolvers are caught and treated as `ContentCaptureMode.MetadataOnly` (fail-closed).

Resolution precedence for generations (highest to lowest):

1. Per-generation `GenerationStart.ContentCapture`
2. `Agento11yClientConfig.ContentCaptureResolver` return value
3. `Agento11yClientConfig.ContentCapture` (defaults to `ContentCaptureMode.NoToolContent`)

Resolution precedence for tool executions (highest to lowest):

1. Per-tool `ToolExecutionStart.ContentCapture`
2. Parent generation's resolved mode
3. `Agento11yClientConfig.ContentCaptureResolver` return value
4. `Agento11yClientConfig.ContentCapture` (defaults to `ContentCaptureMode.NoToolContent`)

User-provided `Metadata` and `Tags` are not stripped by any capture mode. SDK-internal metadata keys that carry content (e.g. `call_error`, `agento11y.conversation.title`) are stripped along with the matching content. See [Tags and Metadata](../docs/concepts/tags-and-metadata.md) for where client tags, per-generation tags, metadata, and `UserId` each show up (export vs spans vs metrics).

## Context defaults

`Agento11yContext` uses async-local scopes:

- `Agento11yContext.WithConversationId(...)`
- `Agento11yContext.WithAgentName(...)`
- `Agento11yContext.WithAgentVersion(...)`

These defaults are used when a start payload omits those fields.

## Conversation Ratings

Use the SDK helper to submit user-facing ratings:

```csharp
var result = await client.SubmitConversationRatingAsync(
    "conv-123",
    new SubmitConversationRatingRequest
    {
        RatingId = "rat-123",
        Rating = ConversationRatingValue.Bad,
        Comment = "Answer ignored user context",
        Metadata = new Dictionary<string, object?>
        {
            ["channel"] = "assistant-ui",
        },
        Source = "sdk-dotnet",
    },
    CancellationToken.None
);

Console.WriteLine($"{result.Rating.Rating} hasBad={result.Summary.HasBadRating}");
```

`SubmitConversationRatingAsync(...)` sends requests to `Agento11yClientConfig.Api.Endpoint`, which should be the Grafana Cloud Agent Observability API URL from Agent Observability configuration, and uses the same generation-export auth headers already configured on the SDK client.

## .NET best practices

- Create one long-lived `Agento11yClient` per process (for example as a singleton in DI).
- Always call `ShutdownAsync(...)` during process shutdown.
- Keep provider request/response payloads normalized; enable raw artifacts only for debug sessions.
- Use explicit generation export auth config instead of sharing ad-hoc headers.

## Instrumentation-only mode (no generation send)

```csharp
var agento11y = new Agento11yClient(new Agento11yClientConfig
{
    GenerationExport = new GenerationExportConfig
    {
        Protocol = GenerationExportProtocol.None,
    },
});
```

## SDK metrics

The SDK emits these OTel histograms through your configured OTel meter provider:

- `gen_ai.client.operation.duration`
- `gen_ai.client.token.usage`
- `gen_ai.client.time_to_first_token`
- `gen_ai.client.tool_calls_per_operation`

## Environment variables

The SDK reads `AGENTO11Y_*` environment variables at client construction. Caller-supplied
fields on `Agento11yClientConfig` win; environment variables fill anything left at the default;
SDK schema defaults fill the rest.

| Env var | Field |
| --- | --- |
| `AGENTO11Y_ENDPOINT` | `GenerationExportConfig.Endpoint` |
| `AGENTO11Y_PROTOCOL` | `GenerationExportConfig.Protocol` (`http`/`grpc`/`none`) |
| `AGENTO11Y_INSECURE` | `GenerationExportConfig.Insecure` (tri-state `bool?`) |
| `AGENTO11Y_HEADERS` | `GenerationExportConfig.Headers` (CSV: `K=V,...`) |
| `AGENTO11Y_EXPORT_TIMEOUT_MS` | `GenerationExportConfig.ExportTimeout` (base-10 integer milliseconds, inclusive `1`..`2147483647`; default `30000`) |
| `AGENTO11Y_MAX_RETRIES` | `GenerationExportConfig.MaxRetries` (inclusive `1`..`2147483647`; default `5`) |
| `AGENTO11Y_MAX_BACKOFF_MS` | `GenerationExportConfig.MaxBackoff` (milliseconds, inclusive `1`..`2147483647`; default `5000`) |
| `AGENTO11Y_QUEUE_SIZE` | `GenerationExportConfig.QueueSize` (inclusive `1`..`2147483647`; default `2000`) |
| `AGENTO11Y_AUTH_MODE` | `AuthConfig.Mode` (`none`/`tenant`/`bearer`/`basic`) |
| `AGENTO11Y_AUTH_TENANT_ID` | `AuthConfig.TenantId` |
| `AGENTO11Y_AUTH_TOKEN` | `AuthConfig.BearerToken` and/or `BasicPassword` (filled when empty) |
| `AGENTO11Y_AGENT_NAME` | `Agento11yClientConfig.AgentName` |
| `AGENTO11Y_AGENT_VERSION` | `Agento11yClientConfig.AgentVersion` |
| `AGENTO11Y_USER_ID` | `Agento11yClientConfig.UserId` |
| `AGENTO11Y_TAGS` | `Agento11yClientConfig.Tags` (CSV; applied to generations, spans, and metrics; see [Tags and Metadata](../docs/concepts/tags-and-metadata.md)) |
| `AGENTO11Y_CONTENT_CAPTURE_MODE` | `Agento11yClientConfig.ContentCapture` |
| `AGENTO11Y_DEBUG` | `Agento11yClientConfig.Debug` (tri-state `bool?`) |

Every variable also has a legacy `SIGIL_*` spelling (`SIGIL_ENDPOINT`,
`SIGIL_EXPORT_TIMEOUT_MS`, ...). The preferred `AGENTO11Y_*` name is selected
first; the `SIGIL_*` fallback is only read when the preferred one is unset or
blank. Selection happens before validation, so an invalid `AGENTO11Y_*` value is
reported and ignored rather than silently falling back to a stale `SIGIL_*` one.

Use `EnvConfig.FromEnv()` to inspect the resolved config without constructing a
client. Invalid values (bad auth mode, out-of-range
`AGENTO11Y_EXPORT_TIMEOUT_MS`, `AGENTO11Y_MAX_RETRIES`, etc.) are skipped with a warning and the field
keeps its default, so a single typo does not discard the rest of the env layer.

## Breaking changes (unreleased)

- `GenerationExportConfig.Insecure` is now `bool?` instead of `bool`. The
  default flips from `true` to `false` (TLS on) when neither caller nor
  `AGENTO11Y_INSECURE` provides a value. Code that reads the property as a plain
  `bool` needs to coalesce (e.g. `cfg.Insecure ?? false`).
- `ConfigResolver.ResolveHeadersWithAuth` no longer rejects mode-irrelevant
  fields (e.g. `TenantId` set under `Mode = Bearer`). This matches Go/JS/Python
  and lets env layering populate any field independently of mode.

## Local tasks

Run from repository root:

- `mise run test:cs:sdk-core`
- `mise run test:cs:sdk-openai`
- `mise run test:cs:sdk-anthropic`
- `mise run test:cs:sdk-gemini`
