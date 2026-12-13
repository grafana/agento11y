# Grafana Agent Observability SDK

<p align="center">
  <img src="./assets/readme/agento11y-tri-shot.png" alt="Grafana Agent observability landing, analytics, and conversation explore views" width="100%" />
</p>

[Grafana Agent Observability](https://grafana.com/docs/grafana-cloud/observe-and-act/agent-observability/) monitors the agents you build and the coding agents you use. This repo provides the open-source SDKs and plugins that send telemetry to it.

## Coding agent observability

Capture sessions from the coding agents you already use — Claude Code, Codex, Grok Build (formerly Cursor), Copilot CLI, OpenCode, Pi, Vibe, Google Antigravity, experimental Kiro CLI, and others — so you can observe usage, cost, tokens, and tools across all of them in one place.

For Hermes, use its separate [Python plugin guide](plugins/hermes/README.md). The shared launcher does not support Hermes.

For the other coding agents, install `agento11y`:

```sh
# Linux or macOS
curl -fsSL https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.sh | sh
# macOS with Homebrew
brew install grafana/grafana/agento11y
# Any platform with Go 1.26.9+
go install github.com/grafana/agento11y/plugins/agento11y/cmd/agento11y@latest
```

On Windows, use Windows PowerShell 5.1 or PowerShell 7:

```powershell
irm https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.ps1 | iex
```

Then run `agento11y login` and launch your agent, for example `agento11y codex`. The [Coding Agent Observability guide](plugins/agento11y/README.md#install) covers all install options, configuration, and supported agents.

## Observability for agents you build

Use Grafana Agent Observability to monitor generations, tools, cost, traces, and evals in your apps and services. Choose compatible OpenTelemetry instrumentation or a Grafana SDK (Go, Python, JS, .NET, Java).

### Use existing OpenTelemetry instrumentation

OpenTelemetry GenAI spans can populate conversations, including captured prompts, responses, tool calls, and token usage, without a Grafana SDK or a custom generation exporter. Metrics alone do not carry this content.

Follow [Instrument agents with OpenTelemetry](https://grafana.com/docs/grafana-cloud/observe-and-act/agent-observability/get-started/opentelemetry/) to configure your stack's OTLP endpoint, opt in with `agento11y.record=true`, and capture GenAI message attributes. Reuse `gen_ai.conversation.id` across calls in a conversation. A framework does not need a dedicated Grafana adapter, but its exported spans must match the supported format.

For the requirements and the differences from SDK export, refer to [OpenTelemetry setup](docs/concepts/otel-setup.md). Do not export the same call through both instrumentation paths. The rest of this README covers the Grafana SDK path.

### Instrument an application with an AI coding agent

If you want your own app or agent code instrumented, the recommended path is the `agento11y-instrument` agent skill. [`gcx`](https://github.com/grafana/gcx) is Grafana's CLI for working with Grafana Cloud resources; see the [`gcx` installation docs](https://github.com/grafana/gcx#installation) if you want more detail.

Install `gcx` with the quick install script:

```sh
curl -fsSL https://raw.githubusercontent.com/grafana/gcx/main/scripts/install.sh | sh
```

Or with Homebrew:

```sh
brew install gcx
```

Then install the skill:

```sh
gcx agent skills install agento11y-instrument
```

If `gcx` is already installed but the skill is missing, update `gcx` first. Homebrew users can run `brew update && brew upgrade gcx`; script users can re-run the quick install script.

```text
Use the `agento11y-instrument` skill to instrument this codebase with Grafana Agent observability.
```

The skill inspects your code, applies the SDK with small diffs after confirmation, and verifies that data lands in Grafana Cloud with `gcx agento11y`.

If your agent does not support skills, give it [`llms.txt`](llms.txt) and ask it to `Instrument this codebase with Grafana Agent observability`. The agent wires the [SDK](#sdks) into your app or agent code.

Or open the Agent Observability plugin in your Grafana Cloud stack and use the onboarding wizard.

### Instrument an application manually

Set the [`AGENTO11Y_*` env vars](#grafana-cloud-credentials) and construct the client. To configure it explicitly instead, see the per-SDK READMEs linked under [SDKs](#sdks).

#### TypeScript

```ts
import { Agento11yClient } from "@grafana/agento11y";

const client = new Agento11yClient(); // reads AGENTO11Y_* env vars

await client.startGeneration(
  { conversationId: "conv-1", model: { provider: "openai", name: "gpt-5" } },
  async (recorder) => {
    recorder.setResult({ output: [{ role: "assistant", content: "Hello" }] });
  },
);

await client.shutdown();
```

#### Python

```python
from agento11y import Client, GenerationStart, ModelRef, assistant_text_message

client = Client()  # reads AGENTO11Y_* env vars

with client.start_generation(
    GenerationStart(
        conversation_id="conv-1",
        model=ModelRef(provider="openai", name="gpt-5"),
    )
) as rec:
    rec.set_result(output=[assistant_text_message("Hello")])

client.shutdown()
```

#### Go

```go
client := agento11y.NewClient(agento11y.Config{}) // reads AGENTO11Y_* env vars
defer func() { _ = client.Shutdown(context.Background()) }()

ctx, rec := client.StartGeneration(context.Background(), agento11y.GenerationStart{
    ConversationID: "conv-1",
    Model:          agento11y.ModelRef{Provider: "openai", Name: "gpt-5"},
})
defer rec.End()

rec.SetResult(agento11y.Generation{
    Output: []agento11y.Message{agento11y.AssistantTextMessage("Hello from Grafana Agent observability")},
}, nil)
```

### SDKs

| Language | Package | Path |
|----------|---------|------|
| Go | `github.com/grafana/agento11y/go` | [`go/`](go/) |
| Python | `agento11y` | [`python/`](python/) |
| TypeScript/JavaScript | `@grafana/agento11y` | [`js/`](js/) |
| .NET/C# | `Grafana.Agento11y` | [`dotnet/`](dotnet/) |
| Java | `com.grafana.agento11y` | [`java/`](java/) |

### Provider adapters

| Language | Providers | Where |
|----------|-----------|-------|
| Go | Anthropic, OpenAI, Gemini | [`go-providers/`](go-providers/) |
| Python | Anthropic, OpenAI, Gemini | [`python-providers/`](python-providers/) |
| Java | Anthropic, OpenAI, Gemini | [`java/providers/`](java/providers/) |
| .NET | Anthropic, OpenAI, Gemini | [`dotnet/src/`](dotnet/src/) |
| TypeScript/JavaScript | Anthropic, OpenAI, Gemini | Subpath exports of `@grafana/agento11y`. See [`js/README.md`](js/README.md). |

### Framework integrations

These are Grafana SDK adapters, not the complete list of frameworks that can send data to Agent Observability. Frameworks with compatible OpenTelemetry GenAI instrumentation can use the [OpenTelemetry path](#use-existing-opentelemetry-instrumentation) without an adapter.

| Language | Frameworks | Where |
|----------|------------|-------|
| Python | LangChain, LangGraph, OpenAI Agents, LlamaIndex, Google ADK, Strands Agents, Claude Agent SDK, LiteLLM, Pydantic AI | [`python-frameworks/`](python-frameworks/) |
| TypeScript/JavaScript | LangChain, LangGraph, OpenAI Agents, LlamaIndex, Google ADK, Strands, Vercel AI SDK | Subpath exports of `@grafana/agento11y`. See [`js/README.md`](js/README.md). |
| Go | Google ADK | [`go-frameworks/`](go-frameworks/) |
| Java | Google ADK | [`java/frameworks/`](java/frameworks/) |

### Runnable examples

Self-contained examples grouped into three tiers. See [`examples/README.md`](examples/README.md) for the full map.

The getting-started quickstarts each make a real LLM call and record the generation to Grafana Agent observability.

| Stack | Example |
|-------|---------|
| Go | [`examples/getting-started/go/`](examples/getting-started/go/) |
| Go hooks and guards | [`examples/getting-started/go-hooks/`](examples/getting-started/go-hooks/) |
| Go decision spans (experimental, no LLM call) | [`examples/getting-started/go-decisions/`](examples/getting-started/go-decisions/) |
| Python | [`examples/getting-started/python/`](examples/getting-started/python/) |
| Python hooks and guards | [`examples/getting-started/python-hooks/`](examples/getting-started/python-hooks/) |
| Python (multi-agent) | [`examples/getting-started/python-multi-agent/`](examples/getting-started/python-multi-agent/) |
| Python + Pydantic AI | [`examples/getting-started/python-pydantic-ai/`](examples/getting-started/python-pydantic-ai/) |
| Python + Strands | [`examples/getting-started/python-strands/`](examples/getting-started/python-strands/) |
| Python + Claude Agent SDK | [`examples/getting-started/python-claude-agent-sdk/`](examples/getting-started/python-claude-agent-sdk/) |
| TypeScript | [`examples/getting-started/typescript/`](examples/getting-started/typescript/) |
| TypeScript hooks and guards | [`examples/getting-started/typescript-hooks/`](examples/getting-started/typescript-hooks/) |
| TypeScript + Strands | [`examples/getting-started/typescript-strands/`](examples/getting-started/typescript-strands/) |

The experiments are offline evals: run an agent over a dataset, grade it, and publish the results. See [`examples/experiments/README.md`](examples/experiments/README.md).

| Stack | Example |
|-------|---------|
| Python | [`examples/experiments/python/`](examples/experiments/python/) |
| Go | [`examples/experiments/go/`](examples/experiments/go/) |
| Go (evaluator stored in your tenant) | [`examples/experiments/go/cloud-evaluator/`](examples/experiments/go/cloud-evaluator/) |
| TypeScript (evaluator stored in your tenant) | [`examples/experiments/typescript/`](examples/experiments/typescript/) |
| Promptfoo | [`examples/experiments/promptfoo/`](examples/experiments/promptfoo/) |
| DeepEval | [`examples/experiments/deepeval/`](examples/experiments/deepeval/) |
| Harbor | [`examples/experiments/harbor/`](examples/experiments/harbor/) |
| CI quality gate (Python, Go, or TypeScript) | [`examples/experiments/ci/`](examples/experiments/ci/) |

The reference app is a fuller FastAPI service with framework callbacks and manual instrumentation side by side.

| Stack | Example |
|-------|---------|
| Python + LangChain (FastAPI) | [`examples/python-langchain/`](examples/python-langchain/) |
| Python + LangChain (Amazon Bedrock AgentCore) | [`examples/bedrock-agentcore/`](examples/bedrock-agentcore/) |

### Hooks and guards

Application SDK hooks evaluate Agent Observability guard rules on your request path before a provider call. A guard can allow the request, deny it, or return transformed input such as redacted messages. Go, Python, and TypeScript hook requests propagate the active conversation and OpenTelemetry trace correlation so Agent Observability can show a denied preflight attempt in conversation detail even when no generation was created. See the SDK READMEs for manual hook evaluation, and the runnable [`examples/getting-started/go-hooks/`](examples/getting-started/go-hooks/), [`examples/getting-started/python-hooks/`](examples/getting-started/python-hooks/), and [`examples/getting-started/typescript-hooks/`](examples/getting-started/typescript-hooks/) examples for preflight guard setups.

### Content capture and privacy

The SDKs default to `no_tool_content`: full generation messages ship to Agent Observability, but tool-execution arguments and results stay out of spans. The coding-agent plugins default to `metadata_only`. See [Content Capture Modes](docs/concepts/content-capture-modes.md) for the mode matrix, defaults per surface, and the generation, tool-execution, and embedding resolution rules.

The SDKs emit spans and metrics through OpenTelemetry providers your application registers, and do not create those providers themselves. With direct SDK export, conversations can still arrive without those providers, but companion traces and client-metrics panels can be missing. Generation cost is calculated at ingest from reported usage and the applicable model price, independently of client token metrics. See [OpenTelemetry Setup](docs/concepts/otel-setup.md) for the wiring and the failure modes.

To attach custom key/values (team, project, env, request id, end-user id), see [Tags and Metadata](docs/concepts/tags-and-metadata.md). It covers which of client tags, per-generation tags, metadata, and `user_id` reach the generation export vs OTel spans vs metrics, and the cardinality rules for metric labels.

### Grafana Cloud credentials

All four connection values (API URL, Instance ID, API token, and OTLP endpoint) live on the Connection tab of the Agent Observability plugin in your stack:

```
https://<your-stack>.grafana.net/plugins/grafana-agento11y-app
```

Follow *Create a token in Cloud Access Policies* on the Connection page and create one token scoped with `sigil:write`, `metrics:write`, `traces:write`, and `logs:write`. The same token then covers both `AGENTO11Y_AUTH_TOKEN` (Agent Observability ingest) and `OTEL_EXPORTER_OTLP_HEADERS` (OTel traces and metrics).

See the [Grafana Cloud Agent observability getting started docs](https://grafana.com/docs/grafana-cloud/observe-and-act/agent-observability/get-started/grafana-cloud/) for the full setup flow.

### Why Grafana Agent observability

- Compatible OpenTelemetry GenAI spans can supply conversations and generations through your existing OTLP pipeline. Grafana SDKs also support direct generation export with companion OTel traces and metrics.
- It uses OTel GenAI semantic conventions where they exist. agento11y-specific fields cover agent versions, generation IDs, and tool executions.
- Prompt and tool changes create agent versions when the producer does not send a version string.
- Evaluators can score live traffic, so teams can find regressions without reviewing every conversation manually.

## Contributing

Contributor notes (proto regeneration, mise tasks, conformance suites) live in [`docs/development.md`](docs/development.md). Agent context for working in this repo is in [`CLAUDE.md`](CLAUDE.md).

## License

[Apache License 2.0](LICENSE)
