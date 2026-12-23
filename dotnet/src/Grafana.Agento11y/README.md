# Grafana.Agento11y

Core runtime for normalized generation export and OpenTelemetry-aligned instrumentation.

## Install

```bash
dotnet add package Grafana.Agento11y
```

## Configure `Agento11yClient`

```csharp
using Grafana.Agento11y;

var client = new Agento11yClient(new Agento11yClientConfig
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
        MaxRetries = 5,
        InitialBackoff = TimeSpan.FromMilliseconds(100),
        MaxBackoff = TimeSpan.FromSeconds(5),
        ExportTimeout = TimeSpan.FromSeconds(30),
    },
    Api = new ApiConfig
    {
        Endpoint = "https://agento11y-prod-<region>.grafana.net",
    },
});
```

Configure OTEL exporters (traces/metrics) separately in your application's OTEL setup.

Quick OTEL setup pattern before creating the agento11y client:

```csharp
using OpenTelemetry.Metrics;
using OpenTelemetry.Trace;

using var tracerProvider = Sdk.CreateTracerProviderBuilder()
    .AddSource("github.com/grafana/sigil/sdks/dotnet")
    .AddOtlpExporter()
    .Build();

using var meterProvider = Sdk.CreateMeterProviderBuilder()
    .AddMeter("github.com/grafana/sigil/sdks/dotnet")
    .AddOtlpExporter()
    .Build();
```

Generation export auth is configured in `GenerationExport.Auth`.
`Api.Endpoint` configures helper API calls such as `SubmitConversationRatingAsync(...)`.

`GenerationExport.ExportTimeout` (default `30s`) bounds a single export attempt
on both transports, so each retry gets a fresh budget. Non-positive values fall
back to `30s`, and values above `int.MaxValue` milliseconds are capped there.

Set it from the environment with `AGENTO11Y_EXPORT_TIMEOUT_MS` (legacy
`SIGIL_EXPORT_TIMEOUT_MS`), which takes base-10 integer milliseconds in the
inclusive range `1`..`2147483647`. An explicit `ExportTimeout` in code wins over
the environment variable.

Retry and buffering can also be configured with `AGENTO11Y_MAX_RETRIES`,
`AGENTO11Y_MAX_BACKOFF_MS`, and `AGENTO11Y_QUEUE_SIZE`. Each accepts a base-10
integer in the inclusive range `1`..`2147483647`; explicit values in code win.

Generation export transport protocols:

- `GenerationExportProtocol.Grpc`
- `GenerationExportProtocol.Http`
- `GenerationExportProtocol.None` (instrumentation-only; no generation transport)

## Instrumentation-only mode (no generation send)

```csharp
var client = new Agento11yClient(new Agento11yClientConfig
{
    GenerationExport = new GenerationExportConfig
    {
        Protocol = GenerationExportProtocol.None,
    },
});
```

## Secrets redaction

Use the built-in sanitizer to redact high-confidence secret formats before
generation data is exported:

```csharp
var client = new Agento11yClient(new Agento11yClientConfig
{
    GenerationSanitizer = SecretRedactionSanitizer.Create(),
});
```

The built-in sanitizer:

- redacts high-confidence secret formats in assistant text and thinking
- redacts secret formats plus key/value secrets in system prompts, tool call inputs, and tool results
- redacts email addresses by default
- redacts the conversation title and call error
- redacts historic assistant turns and tool messages in input
- leaves user input unchanged unless input redaction is enabled

User input messages are not redacted by default. To opt in:

```csharp
var client = new Agento11yClient(new Agento11yClientConfig
{
    GenerationSanitizer = SecretRedactionSanitizer.Create(new SecretRedactionOptions
    {
        RedactInputMessages = true,
    }),
});
```

You can also set `AGENTO11Y_REDACT_INPUT_MESSAGES=true`. Explicit options take
precedence over the environment variable.

## Manual generation instrumentation (sync)

Use this API for unsupported providers or custom pipelines.

Use a separate `using` block for each generation, stream, embedding call or tool execution.
Leave the block before starting unrelated work or shutting down the client.
Disposal calls `End()` but does not flush the client. You can still call `End()` explicitly.
Only the first completion takes effect.

Disposal cannot detect an exception. In `catch`, call `SetCallError(ex)` for a model call or `SetExecutionError(ex)` for a tool, then rethrow.

```csharp
using (var recorder = client.StartGeneration(new GenerationStart
{
    ConversationId = "conv-9b2f",
    AgentName = "assistant-core",
    AgentVersion = "1.0.0",
    Model = new ModelRef
    {
        Provider = "openai",
        Name = "gpt-5",
    },
}))
{
    try
    {
        var providerResponseText = await Task.FromResult("Paris is 18C and sunny.");

        recorder.SetResult(new Generation
        {
            Input = new List<Message>
            {
                Message.UserTextMessage("Give me a short weather summary for Paris."),
            },
            Output = new List<Message>
            {
                Message.AssistantTextMessage(providerResponseText),
            },
            Usage = new TokenUsage
            {
                InputTokens = 120,
                OutputTokens = 42,
                TotalTokens = 162,
            },
            StopReason = "stop",
        });
    }
    catch (Exception ex)
    {
        recorder.SetCallError(ex);
        throw;
    }
}
```

## Manual generation instrumentation (stream)

```csharp
using (var recorder = client.StartStreamingGeneration(new GenerationStart
{
    ConversationId = "conv-stream",
    AgentName = "assistant-core",
    AgentVersion = "1.0.0",
    Model = new ModelRef
    {
        Provider = "openai",
        Name = "gpt-5",
    },
}))
{
    try
    {
        var chunks = new List<string>();
        await foreach (var chunk in StreamAsync())
        {
            chunks.Add(chunk);
        }

        recorder.SetResult(new Generation
        {
            Input = new List<Message>
            {
                Message.UserTextMessage("Stream a short weather summary for Paris."),
            },
            Output = new List<Message>
            {
                Message.AssistantTextMessage(string.Concat(chunks)),
            },
        });
    }
    catch (Exception ex)
    {
        recorder.SetCallError(ex);
        throw;
    }
}

static async IAsyncEnumerable<string> StreamAsync()
{
    yield return "Paris is ";
    yield return "18C and sunny.";
    await Task.CompletedTask;
}
```

## Agent runs

Wrap each agent run (the model calls and tool executions for one input) in an `invoke_agent` span. Agent Observability turns it into the agent latency metric `agento11y_agent_invocation_duration_seconds` and stores no generation for it.

```csharp
using (var run = client.StartAgentRun(new AgentRunStart { AgentName = "support-agent", ConversationId = conversationId }))
{
    // Generations and tool executions started here are children of the run.
}
```

If the run waits for a person, such as for an approval, record the wait with `run.SetPausedDuration(timeSpan)`; Agent Observability then also reports the run without the wait. Call `run.SetCallError(exception)` when the run fails. See [agent runs](https://github.com/grafana/agento11y/blob/main/docs/concepts/agent-runs.md).

## Tool execution instrumentation

```csharp
using (var tool = client.StartToolExecution(new ToolExecutionStart
{
    ToolName = "weather",
    ToolCallId = "call_weather_1",
    ToolType = "function",
    ToolDescription = "Get weather by city",
    ConversationId = "conv-9b2f",
    AgentName = "assistant-core",
    AgentVersion = "1.0.0",
    IncludeContent = true,
}))
{
    try
    {
        var args = new { city = "Paris" };
        var result = await Task.FromResult<object>(new
        {
            city = "Paris",
            tempC = 18,
            condition = "sunny",
        });

        tool.SetResult(new ToolExecutionEnd
        {
            Arguments = args,
            Result = result,
        });
    }
    catch (Exception ex)
    {
        tool.SetExecutionError(ex);
        throw;
    }
}
```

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
See the [client metric contract](https://github.com/grafana/agento11y/blob/main/docs/concepts/tool-call-vs-tool-execution.md#client-metrics).

## Context defaults with async-local scopes

In this example, `GenerateAsync()` calls your provider and returns a `Generation`.

```csharp
using var _conversation = Agento11yContext.WithConversationId("conv-default");
using var _agentName = Agento11yContext.WithAgentName("assistant-core");
using var _agentVersion = Agento11yContext.WithAgentVersion("1.0.0");

using (var recorder = client.StartGeneration(new GenerationStart
{
    Model = new ModelRef
    {
        Provider = "openai",
        Name = "gpt-5",
    },
}))
{
    try
    {
        recorder.SetResult(await GenerateAsync());
    }
    catch (Exception ex)
    {
        recorder.SetCallError(ex);
        throw;
    }
}
```

If `ConversationId`, `AgentName`, or `AgentVersion` are omitted in `GenerationStart` or `ToolExecutionStart`, the current `Agento11yContext` values are applied.

## Error semantics

- `SetCallError(...)` records provider-call failures as generation `CallError` and span status.
- `SetResult(..., mappingError)` lets you keep generation data while marking mapper failures.
- `GenerationRecorder.Error` and `ToolExecutionRecorder.Error` represent local SDK failures only (validation/enqueue/shutdown path), not provider-call failures.
- Generation/tool spans always include:
  - `agento11y.sdk.name=sdk-dotnet`
- Normalized generation metadata always includes the same key.
- If caller metadata provides a conflicting value for this key, the SDK overwrites it.

## Auth modes and header precedence

Per export path, supported auth modes are:

- `ExportAuthMode.None`
- `ExportAuthMode.Tenant` (`X-Scope-OrgID`)
- `ExportAuthMode.Bearer` (`Authorization: Bearer <token>`)
- `ExportAuthMode.Basic` (requires `BasicPassword` + `BasicUser` or `TenantId`, injects `Authorization: Basic <base64(user:password)>`; also injects `X-Scope-OrgID` when `TenantId` is set — for multi-tenant deployments only, not needed for Grafana Cloud)

Explicit transport headers take precedence over auth-derived headers (`Authorization`, `X-Scope-OrgID`, case-insensitive).

### Grafana Cloud auth (basic)

For Grafana Cloud, use `Basic` auth mode. The username is your Grafana Cloud instance/tenant ID and the password is your Grafana Cloud API key:

```csharp
Auth = new AuthConfig
{
    Mode = ExportAuthMode.Basic,
    TenantId = Environment.GetEnvironmentVariable("AGENTO11Y_AUTH_TENANT_ID") ?? "",
    BasicPassword = Environment.GetEnvironmentVariable("AGENTO11Y_AUTH_TOKEN") ?? "",
},
```

If your deployment requires a distinct username, set `BasicUser` explicitly:

```csharp
Auth = new AuthConfig
{
    Mode = ExportAuthMode.Basic,
    TenantId = Environment.GetEnvironmentVariable("AGENTO11Y_AUTH_TENANT_ID") ?? "",
    BasicUser = Environment.GetEnvironmentVariable("AGENTO11Y_AUTH_TENANT_ID") ?? "",
    BasicPassword = Environment.GetEnvironmentVariable("AGENTO11Y_AUTH_TOKEN") ?? "",
},
```

## Lifecycle and performance guidance

- Reuse one `Agento11yClient` for the process lifetime.
- Call `ShutdownAsync(...)` on graceful shutdown to flush pending generation batches.
- Use `FlushAsync(...)` before short-lived jobs exit if needed.
- Keep raw artifacts disabled by default in production.
