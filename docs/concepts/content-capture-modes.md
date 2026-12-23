# Content Capture Modes

Content capture decides which fields the agento11y SDK includes in exported generations, workflow steps, and OTel span attributes. Use it to exclude prompts, tool I/O, and model responses from destinations that should not receive them.

Each SDK README links here for language-specific examples.

These modes configure Grafana SDKs and plugins, not third-party OpenTelemetry instrumentation. For the [OpenTelemetry ingestion path](./otel-setup.md#send-conversations-through-opentelemetry), configure content capture and redaction in your instrumentation before export. Prompts and responses must be present in GenAI span attributes to populate conversation content. Metrics or OTLP logs alone are not a substitute.

## Modes

| Mode | Meaning |
| --- | --- |
| `default` | Inherit from the next layer in the resolution chain. At the client level this resolves to `no_tool_content`. |
| `full` | Export all content: generation messages, thinking, system prompts, tool arguments and results, embedding input texts. |
| `no_tool_content` | Export full generation content. Omit tool-execution arguments and results unless the caller uses the legacy `IncludeContent` opt-in. Matches the pre-`ContentCaptureMode` SDK default. |
| `metadata_only` | For gRPC/HTTP, preserve structure (message roles, part kinds, tool names, media kind/MIME metadata, model, token usage, timing, IDs) and strip text, tool arguments, tool results, media URLs/data URLs, thinking, system prompts, conversation titles, raw artifacts, tool descriptions, tool input schemas, and detailed error messages. |
| `full_with_metadata_spans` | Send full content over gRPC/HTTP generation ingest, but omit content fields from OTel spans. With OTel generation export (the `agento11y` CLI default; an experimental opt-in in the SDKs), this mode is upgraded to `full`. |

`default` is never written into telemetry. It is the placeholder for "inherit"; the SDK resolves it to one of the four concrete modes before exporting anything.

## Behavior matrix

| Mode | Generation export (gRPC/HTTP) | Generation span | Tool execution span | Embedding span |
| --- | --- | --- | --- | --- |
| `full` | Full content. | Content attributes included. | Arguments and results included. | Input texts included when `EmbeddingCapture.CaptureInput` is on. |
| `no_tool_content` | Full content. | Content attributes included. | Arguments and results omitted unless the legacy content opt-in is set. | Input texts included when `EmbeddingCapture.CaptureInput` is on. |
| `metadata_only` | Structure only. Messages, tool args/results, media URLs/data URLs, thinking, system prompts, conversation titles, artifacts, error text removed. | Content attributes omitted. | Arguments and results omitted. | Input texts omitted. |
| `full_with_metadata_spans` | Full content. | Content attributes omitted (`agento11y.conversation.title` and related fields). | Arguments and results omitted. Equivalent to `metadata_only` for tool spans because there is no separate gRPC export for tool executions. | Input texts omitted. Equivalent to `metadata_only` for embedding spans for the same reason. |

The matrix above describes gRPC/HTTP generation export with companion spans. OTel generation export differs as described below.

Embedding input text capture is gated by both the effective capture mode and `EmbeddingCapture.CaptureInput` / `embeddingCapture.captureInput`. Setting the flag does not bypass `metadata_only` or `full_with_metadata_spans`.

### Workflow steps

Go, Python, and JS export workflow steps through their own gRPC/HTTP ingest channel. Java and .NET have no workflow-step API.

| Mode | Workflow step export |
| --- | --- |
| `full`, `no_tool_content`, `full_with_metadata_spans` | `input_state`, `output_state`, and `error` are exported as given. |
| `metadata_only` | `input_state` and `output_state` are removed. A non-empty `error` is replaced by its category, such as `rate_limit`, `timeout`, or `sdk_error`. Step name, IDs, linked generations, parent steps, timing, tags, and metadata are kept. |

A framework adapter step, such as a LangGraph node captured with `capture_workflow_steps=True`, carries the graph state, which usually includes the conversation messages and tool results. `no_tool_content` does not remove tool results from that state. Use `metadata_only` to keep the state out of the ingest channel. The generation sanitizer does not run on workflow steps.

### Decision spans (experimental)

[Decision spans](./decisions.md) have no export other than the span.

| Mode | Decision span |
| --- | --- |
| `full`, `no_tool_content` | `agento11y.decision.input`, question prompts, result reasoning, refusal text, and the call error event are included. |
| `metadata_only` | Input, prompts, reasoning, refusal text, and the call error event are dropped. A refused answer keeps `"refused": true` with `"refusal": ""`. |
| `full_with_metadata_spans` | Same as `metadata_only`. With experimental OTel generation export, the SDK resolves this mode to `full`. |

Question keys, roles, subjects, option and level labels, values, probabilities, and distributions are metadata in every mode. They also become metric attributes and stored values, so keep user content out of them.

### Skill and process attribute privacy

[Skill loads, resource reads, and commands](./tool-call-vs-tool-execution.md#tracing-skill-loads-resource-reads-and-commands) use these additional fields:

| Fields | `full` | Effective `metadata_only` / `full_with_metadata_spans` |
| --- | --- | --- |
| Skill name, resource name, executable name, completion exit code | Retained when applicable to the execution kind. | Retained when applicable to the execution kind. |
| Skill description (`gen_ai.skill.description`), source URI (`gen_ai.skill.source.uri`), executable path (`process.executable.path`) | Included when applicable. | Excluded from spans. |

These filtering and sampling rules apply to typed skill and process fields.
Filtering uses the **effective** mode after resolution, not the requested mode.
Go and Python clients using experimental OTel generation export resolve `full_with_metadata_spans` to `full`.
On those clients, the three private attributes can reach spans. Use `metadata_only` to exclude them.
The matrix above otherwise applies to the normal gRPC/HTTP generation export.
Go `otelgenai` includes private fields only when `CaptureMode.SpanContent()` permits them.
The three private fields never enter sampler inputs, regardless of capture mode.

Skill source URIs exported from typed fields lose all user information, query parameters, and fragments, including under `full`.
For example, `https://user:secret@skills.example.com/review?token=abc#notes` becomes `https://skills.example.com/review`.
Malformed values are omitted without failing the tool call. URI scrubbing performs no filesystem or network lookup.
Core recorders can retain private inputs in memory. Capture modes control export, not sanitization of in-memory copies.

In Go `otelgenai`, raw `Invocation.Attributes` and attributes returned by end hooks bypass capture filtering and URI scrubbing.
They can override typed attributes. Callers must filter private attributes and sanitize source URIs themselves.

Do not use `no_tool_content` as a privacy boundary for skill descriptions, source URIs, or executable paths.
The existing arguments/results behavior is unchanged, including the legacy content opt-in under `no_tool_content`.
That opt-in does not bypass effective `metadata_only` or `full_with_metadata_spans`.
The five SDK clients retain `agento11y.tool.execution.kind` and nonblank `gen_ai.skill.name` on recognized tool-duration observations in every capture mode.
No other skill or process fields become automatic metric dimensions. Standalone Go `otelgenai` automatic dimensions remain unchanged.
Skill names remain under metric retention even in reduced modes; use stable, nonsensitive names.
See [client metrics](./tool-call-vs-tool-execution.md#client-metrics) for applicability and cardinality.
The local forwarder also strips the three private attributes from spans and span events in reduced modes.

### OTel generation export

This SDK/launcher transport option is separate from ingestion of third-party OpenTelemetry GenAI spans. You do not need to enable it to use an existing framework's OTel instrumentation.

OTel generation export sends generations as spans. See the [CLI guide](../../plugins/agento11y/README.md#generation-transport) for setup and supported agents.

| Selected mode | OTel generation export |
| --- | --- |
| `full` | Full captured content in the generation span. |
| `no_tool_content` | Full generation content; separate tool-execution spans omit arguments and results. |
| `metadata_only` | Entire message and tool-definition documents are omitted, including roles and tool metadata within those documents. Separate tool spans remain available. HTTP retains reduced structure instead. |
| `full_with_metadata_spans` | Upgraded to `full` by the SDK for direct OTel export. Do not use it to keep content out of generation spans. |

Local capture stays full. Only `AGENTO11Y_CONTENT_CAPTURE_MODE=full` forwards full content to Cloud; every other mode forwards `metadata_only`.

## Caveats

No capture mode strips user-provided `metadata` or `tags` on a generation, tool execution, or workflow step. SDK-internal metadata keys that carry content (e.g. `call_error`, `agento11y.conversation.title`) are stripped along with the matching content. Keep sensitive content out of `metadata` and `tags` when using `metadata_only` or `full_with_metadata_spans`.

Capture modes decide *which fields ship*, not what's inside them. To sanitize the fields that do ship (e.g. strip secrets out of assistant text under `full`), use the pre-ingest redactor: `GenerationSanitizer` in Go, `generationSanitizer` in JS/TS, the equivalent in Python.

`full_with_metadata_spans` only protects spans, subject to the OTel resolution caveat above. Generation content still flows through the SDK's generation export channel. Use `metadata_only` if you also want the ingest channel to receive no content.

JS and Java completed debug history is disabled by default (`debugBufferSize: 0`).
Opt in programmatically with `new Agento11yClient({ debugBufferSize: 64 })` in JS or `new Agento11yClientConfig().setDebugBufferSize(64)` in Java.
The capacity limits each record type independently across all conversations. It does not change export queues, telemetry, or capture policy.
When enabled, completed-tool snapshots retain raw arguments, results, error text, and private skill and process fields even in reduced modes.
Do not treat those snapshots as sanitized or safe to export. Tool arguments and results still reference the original payload objects.
The capacity counts records, not bytes; active recorders, pending exports, and caller-held snapshots can retain additional data.

## Defaults

The default differs between SDK clients and coding-agent plugins.

| Surface | Default mode |
| --- | --- |
| Core SDK client (Go, Python, JS/TS, Java, .NET) | `no_tool_content`. Generation content is captured; tool-execution arguments and results stay out of spans. |
| Coding-agent plugins (shared `agento11y` binary, `@grafana/agento11y-pi`, `@grafana/agento11y-opencode`, `agento11y-hermes`) | `metadata_only`. Coding-agent sessions usually run on shared machines, so the plugins ship metadata-only by default. |

`default` at the client level resolves to `no_tool_content`. To get full content on a core SDK client, set `contentCapture: 'full'` (or the language equivalent) explicitly.

These defaults apply to `agento11y-hermes` starting at `0.11.0`. The retired `grafana-agento11y-hermes` `0.10.0` defaults to full content without shared secret redaction. Uninstall the old distribution before installing the renamed package. Refer to the [Hermes installation guide](../../plugins/hermes/README.md#install).

## Resolution precedence

The SDK resolves capture mode differently by recording type and language.

Generation starts:

- Go, JS/TS, Java, and .NET: per-generation `ContentCapture` / `contentCapture` > `ContentCaptureResolver` / `contentCaptureResolver` return value > client-level setting.
- Python: per-generation `content_capture` > `with_content_capture_mode(...)` when set > `content_capture_resolver` return value > client-level setting.

Tool executions:

- Go, Python, Java, and .NET: per-tool `ContentCapture` / `content_capture` > parent generation's resolved mode (or Python's public capture-mode scope) > resolver return value > client-level setting.
- JS/TS: per-tool `contentCapture` > resolver return value > client-level setting. The JS SDK does not propagate capture mode through async context.

Decisions (experimental):

- Go and Python: per-decision `ContentCapture` / `content_capture` > parent generation's resolved mode (or Python's `with_content_capture_mode(...)`) > resolver return value > client-level setting. This is the same order as tool executions.

Embeddings:

- All SDKs: resolver return value > client-level setting, then the embedding input-capture flag gates whether input texts can be attached to spans.

Workflow steps:

- Go, Python, and JS: resolver return value > client-level setting. The resolver receives the step's `metadata`. Go passes it a background context, because `EnqueueWorkflowStep` takes none. Python does not read `with_content_capture_mode(...)` for workflow steps.

A resolver return value of `default` defers to the next layer. Resolver exceptions are caught and treated as `metadata_only` (fail-closed).

## Configuring capture

Per-language READMEs include code examples:

- Go: [`go/README.md`](../../go/README.md)
- Python: [`python/README.md`](../../python/README.md)
- JS/TS: [`js/README.md`](../../js/README.md)
- Java: [`java/README.md`](../../java/README.md)
- .NET: [`dotnet/README.md`](../../dotnet/README.md)

For coding-agent plugins, the relevant env var is `AGENTO11Y_CONTENT_CAPTURE_MODE`. All plugins (the shared `agento11y` binary used by Claude Code, Codex, Copilot, Grok Build (formerly Cursor), Vibe, and Kiro; Pi via `@grafana/agento11y-pi`; OpenCode via `@grafana/agento11y-opencode`; Hermes via `agento11y-hermes`) accept `full`, `no_tool_content`, `metadata_only`, and `full_with_metadata_spans`. `default` is accepted as an alias for `metadata_only` so plugins match the Go envconfig resolver rather than the JS SDK's client-level default of `no_tool_content`.

Under `metadata_only` and `default`, the coding-agent plugins also leave out their built-in `cwd` tag, because the session's absolute working directory usually contains the OS account name. This is the plugins' rule for a tag they set themselves; the SDK still never strips user-provided tags.

Unknown values fall back to `metadata_only`. The launchers, Pi, and OpenCode log a warning; Hermes falls back silently. A plugin can still export less than the SDK allows. For example, an adapter may drop a field if the host agent does not pass it through.

### Live tool exports in Pi and OpenCode

Pi and OpenCode include tool bodies in generations only in `full` and `full_with_metadata_spans`. Only `full` includes tool bodies in spans. The plugins redact the complete export copy before clipping, even if you disable prompt redaction. These limits do not change guard inputs or the data the tool receives.

For each call, the plugins keep up to 4,096 UTF-8 bytes of argument JSON and 1 MiB of result text measured after JSON escaping. They stop before a character that would exceed the limit. The ` [truncated]` marker and the quotes around a clipped JSON prefix are extra. A clipped argument is a JSON string, even if the original was an object.

Several results together can still exceed the SDK's 16 MiB default generation limit or the receiver's request limit. Clipping alone does not trigger a warning. Each client warns once when it detects generation loss, regardless of capture mode or debug settings. Pi uses the interactive UI or headless stderr. OpenCode 1 writes to stderr and requests a toast. OpenCode 2 writes to server stderr, which the TUI may hide. Neither plugin detects every loss or saves unsent generations for recovery.

### Pi observation limits

The Pi plugin uses Pi 1.4.0 as its supported test baseline. Restart the process once after upgrading from the older dotenv loader.

Capture modes do not restore fields that Pi cannot verify. In every mode, the plugin omits system prompts, offered-tool bodies, and uncorrelated request controls. `Generation.tools` contains name-only definitions from finalized assistant proposals, not the complete offered catalog.

Incremental user input and prompt-derived titles come from observed request content with validated correspondence to finalized entries. Missing or ambiguous correspondence omits bodies; the plugin never falls back to raw restored history.

Tool proposals, guard-stage input, and post-execution `tool_result.input` are separate observations. Transformed or uncertain proposal bodies are omitted rather than replaced with prepared arguments. Tool spans label permitted input as `tool_result.input`; tools can mutate arguments, so it is not an execution-entry snapshot.

Guards cover supported ordinary context and built-in summary preparation. Pi can substitute forced prompts after the ordinary hook, and later extensions can change requests. These hooks are not a final provider boundary. Postflight transforms do not guarantee protection of arbitrary historical replay after reload or resume.

Numeric `pi.tool_usage.*` metadata remains separate from assistant token and cost totals. Pi already aggregates nested tool usage into finalized top-level results. One-hour cache-write fields are subsets of cache-write counts, not additional tokens. Reduced capture modes retain this numeric detail.

See [Pi capture and guard limits](../../plugins/pi/README.md#capture-and-attribution-limits) for attribution, lineage, and summary limits.

## Secret redaction in the plugins

Capture modes choose which fields ship. Redaction scrubs the fields that do ship.

A plugin redacts known secret formats out of every content field it exports: user prompts, system prompts, assistant text, thinking, conversation titles, error messages, tool arguments, and tool results. This covers both copies of the tool payload, the one in the generation and the one on the tool-execution span. Only the prompt has a flag.

Set `AGENTO11Y_REDACT_INPUT_MESSAGES=false` in `~/.config/agento11y/config.env` or the environment to export prompt text without redaction. The flag covers the prompt only: every other field stays redacted, and message structure, roles, token counts, tags, and IDs do not change. An unrecognised value keeps redaction on, so a typo cannot disable it.

For Hermes, set variables in Hermes's environment or its `.env`, which overrides shell exports. The plugin does not read the shared launcher's config file. Prompt redaction defaults to on; the same opt-out applies. Hermes also sanitizes tool-execution spans itself. Payload limits and upstream request clipping can reduce content further. Hermes also redacts secret-pattern matches in hook-derived IDs and metadata. Custom `AGENTO11Y_TAGS` values are not sanitized.

### Strength per field

There are two pattern tiers. Tier 1 is high-confidence secret formats (`glc_…`, `AKIA…`, a PEM block, a connection string). Tier 2 is the key/value heuristics (`PASSWORD=…`, `"token": "…"`), which catch a secret with no recognisable format but also fire on ordinary text.

Every plugin applies the same tier per content field as the SDKs' generation sanitizer:

| Field | Tier | Why |
| --- | --- | --- |
| User prompt | 1 + 2 | Where a human pastes a `.env` file, a config block or a command line. |
| System prompt | 1 + 2 | Assembled content: tool definitions, environment dumps, pasted config. |
| Tool arguments, tool results | 1 + 2 | Structured data, on the generation and on the span. |
| Tool descriptions and encoded schemas (JS sanitizer and OpenCode 2 plugin only) | 1 + 2 | Copied definitions, including schema member names and key/value pairs. |
| Assistant text, thinking | 1 | Model prose. |
| Conversation title | 1 | The agent's own session title when it has one (Claude Code's, for example), else the first prompt, truncated. |
| Error messages | 1 | Sentences. |

Tier 2 on a prompt has a real cost: `sort key: name` is exported as `sort key: [REDACTED:env-secret-value]`, because the heuristic cannot tell that `key:` is part of a sentence. Turn prompt redaction off with `AGENTO11Y_REDACT_INPUT_MESSAGES=false` if the prompt text matters more than the coverage. Tier 2 is kept off prose for that reason, and a secret a model repeats in prose is still caught by tier 1 as long as it has a known format.

The JS sanitizer validates tool schema JSON before and after redacting the complete encoded string. It omits invalid schema bodies instead of restoring raw content. It preserves executable host definitions and follows the configured email policy. Go, Python, and .NET sanitizers still lack equivalent tool-definition redaction. Pi omits offered-tool bodies regardless of this SDK capability. The OpenCode plugin exports offered-tool bodies on OpenCode 2 only, outside `metadata_only`. It redacts each description. It redacts each schema twice: first every string value as plain text, then the encoded schema. It omits a schema that is not valid JSON after redaction.

On a tool payload that decodes as JSON, the shared `agento11y` binary also redacts a value under a secret-looking key (`authorization`, `cookie`, `client_secret`), which the tier 2 key list does not cover. The SDK-based OpenCode, Pi, and Hermes sanitizers do not: they redact the encoded JSON as text, so they catch only the key names in the tier 2 patterns.

## Related

- [Tool Calls vs Tool Executions](./tool-call-vs-tool-execution.md): explains why tool-execution spans have their own content-capture story.
- SDK `GenerationSanitizer` / `generationSanitizer`: pre-ingest redaction; runs alongside capture modes, not as a replacement.
