# Agent Observability for GitHub Copilot CLI

Forwards completed GitHub Copilot turns, hook-visible tool calls, error
metadata, subagent lifecycle metadata, and optional prompt/tool content to
[Grafana Agent Observability](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/).
Powered by the shared `agento11y` binary and driven by a single hooks file at
`~/.copilot/hooks/agento11y.json`, which is read by **both** the GitHub Copilot CLI
and Copilot Chat in **VS Code**. Each exported turn is tagged with the host it
came from (`hook.surface` = `copilot-cli` or `vscode`).

> Experimental. GitHub Copilot CLI plugin support is still evolving, and the
> current documented hook payloads do not expose final assistant response text,
> reliable full token usage, or stable native turn IDs for completed turns. This
> plugin therefore exports one generation per completed turn using a local
> synthetic turn ID at the hook layer, then enriches the completed turn from
> Copilot CLI's local `events.jsonl` transcript when that artifact is present.

## 1. Install and launch

**Quick install (Linux/macOS):**

```sh
curl -fsSL https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.sh | sh
agento11y copilot -- <copilot args>
```

**Quick install (Windows PowerShell 5.1 or PowerShell 7):**

```powershell
irm https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.ps1 | iex
agento11y copilot
```

**Homebrew (macOS):**

```sh
brew install grafana/grafana/agento11y
agento11y copilot -- <copilot args>
```

**Go install (any platform with Go 1.26.9+):**

```sh
go install github.com/grafana/agento11y/plugins/agento11y/cmd/agento11y@latest
agento11y copilot -- <copilot args>
```

The Unix script installs `agento11y` to `~/.local/bin`; `go install` uses `go env GOPATH`/bin (or `GOBIN`). Make sure that directory is on your `PATH`. The Windows script updates `PATH` and installs only `agento11y.exe`. See the [`agento11y` binary README](../agento11y/README.md#install) for installer options and the manual ZIP fallback. The command was renamed from `sigil`; the Unix quick installer and Homebrew still add that alias, but it will be removed.

On first run, `agento11y copilot` asks where sessions go, saves the answer to `~/.config/agento11y/config.env`, then writes `~/.copilot/hooks/agento11y.json`, removes any legacy `sigil-copilot` plugin, and launches Copilot CLI. **Grafana Cloud** asks for the credentials below. **Local only** sets `AGENTO11Y_LOCAL=true` and starts the local receiver for that launch. The question needs macOS or Linux and a terminal; see [Configure](../agento11y/README.md#configure) for the full rules.

For VS Code, no launch wrapper is needed — once `~/.copilot/hooks/agento11y.json` exists, add `~/.copilot/hooks` to the `chat.hookFilesLocations` setting and Copilot Chat picks it up.

> The integration deliberately does **not** register a Copilot CLI plugin. The
> CLI runs hooks from the plugin store *and* `~/.copilot/hooks`, so a plugin
> alongside the shared file would fire every hook (and export every turn)
> twice. The single shared file covers both the CLI and VS Code; the hook
> dispatcher infers the host at runtime.

## 2. Credentials

When `agento11y copilot` prompts and you pick Grafana Cloud, it asks which Grafana stack you are on, then prints that stack's coding-agent setup page (`https://<your-stack>.grafana.net/a/grafana-agento11y-app/setup-coding-agent`) and tries to open it in a browser. Copy the environment block that page hands out, paste it into the next prompt, and the endpoint, instance ID, token, and OTLP endpoint are all filled from it. The stack is saved, so a later run offers it back and you press Enter. Make sure Agent Observability is enabled on your stack: an administrator opens **Observability → Agent Observability** once and accepts the terms.

To type the values instead, press Enter on the empty paste box. They come from three Grafana Cloud pages:

1. **Agent Observability → Configuration**
   - **API URL** → `AGENTO11Y_ENDPOINT`
   - **Instance ID** → `AGENTO11Y_AUTH_TENANT_ID`

2. **Administration → Users and access → Cloud access policies**
   - Create a policy with scopes `sigil:write`, `metrics:write`, `traces:write`.
   - Add a token. The `glc_…` value is shown once → `AGENTO11Y_AUTH_TOKEN`.

3. **Grafana Cloud Portal → your stack → OpenTelemetry card**
   - **OTLP endpoint URL** → `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT`

Run `agento11y login` later to update saved credentials; a rerun asks the Cloud questions again.

<details>
<summary>Non-interactive config.env</summary>

Create or update `~/.config/agento11y/config.env` (if you already have the old `~/.config/sigil/config.env`, edit that one instead):

```dotenv
AGENTO11Y_ENDPOINT=https://agento11y-prod-<region>.grafana.net
AGENTO11Y_AUTH_TENANT_ID=<instance-id>
AGENTO11Y_AUTH_TOKEN=glc_...
AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp-gateway-prod-<region>.grafana.net/otlp
```

</details>

To also send the conversation text (with automatic secret redaction), add this to your `config.env`:

```dotenv
AGENTO11Y_CONTENT_CAPTURE_MODE=full
```

## 3. Verify

Start a Copilot CLI session in a repository and give it a prompt that triggers
at least one tool call. The plugin only exports completed turns at `agentStop`.
Then open **Agent Observability → Conversations** in Grafana Cloud and look for
generations with `agent_name=copilot`.

If nothing shows up:

```sh
AGENTO11Y_DEBUG=true agento11y copilot   # one turn
tail -f ~/.local/state/agento11y/logs/agento11y.log
```

## Supported Hook Events

The shared hooks file wires these GitHub Copilot hook triggers:

- `sessionStart`
- `sessionEnd`
- `userPromptSubmitted`
- `preToolUse`
- `postToolUse`
- `postToolUseFailure`
- `errorOccurred`
- `subagentStart`
- `subagentStop`
- `agentStop`

`agentStop` exports completed turns. `sessionEnd` checks for late compactions
and cleans up turn state. If a turn is still active, it leaves that turn for
`agentStop`. The handler accepts both lower-camel and PascalCase event names.

## Content Capture (HTTP)

| Mode | User prompt | Assistant text | Tool args/results | Error text |
| --- | --- | --- | --- | --- |
| `metadata_only` | stripped | stripped | tool names/status only | stripped |
| `no_tool_content` | included with redaction | included with redaction | tool names/status only | stripped |
| `full` | included with redaction | included with redaction | included with redaction | included with redaction |
| `full_with_metadata_spans` | included on generation export with redaction; stripped on OTel spans | included on generation export with redaction; stripped on OTel spans | tool names/status only | stripped |

Captured prompt, assistant, and tool content is redacted before export. Set `AGENTO11Y_REDACT_INPUT_MESSAGES=false` to export prompt text without redaction; assistant and tool content stay redacted. See [Content Capture Modes](../../docs/concepts/content-capture-modes.md) for the cross-SDK reference.

## Guards

Guards apply [Agent Observability rules](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/guides/guards/) to submitted messages and tool calls. 
Guards can block tool calls that match a deny rule. They're off by default:

```sh
AGENTO11Y_GUARDS_ENABLED=true agento11y copilot
```

By default, transport errors and timeouts let the tool call through. Set `AGENTO11Y_GUARDS_FAIL_OPEN=false` to block tool calls on errors instead. Raise or lower `AGENTO11Y_GUARDS_TIMEOUT_MS` (default `1500`) to trade latency against tolerance for slow evaluators.

Copilot does not support blocking messages with `preflight` guards. 

### Transform guards (redaction)

When guards are enabled and a [Transform rule](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/guides/guards/) matches a tool call, the redacted arguments replace what the tool receives.

Limits:

- Transforms apply in `copilot-cli`. Copilot Chat in VS Code expects a different hook response shape for argument rewrites that has not been verified end to end, so no rewrite is sent there and VS Code tool calls run with their original arguments. Deny rules work on both surfaces.
- Each guarded tool call adds one synchronous hook round-trip (`AGENTO11Y_GUARDS_TIMEOUT_MS`). Transform redaction fails open: when the transform cannot be applied, the original arguments pass through unchanged. Transport errors follow `AGENTO11Y_GUARDS_FAIL_OPEN`.
- When arguments are redacted, the exported tool record carries the redacted arguments the tool actually ran with.

## All options

| Variable | Default | Description |
|---|---|---|
| `AGENTO11Y_ENDPOINT` | — | Agent Observability API URL. Find it at `/plugins/grafana-agento11y-app`. |
| `AGENTO11Y_AUTH_TENANT_ID` | — | Grafana Cloud instance ID. |
| `AGENTO11Y_AUTH_TOKEN` | — | `glc_…` Cloud Access Policy Token. |
| `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT` | — | Required for default OTel generations, traces, and metrics. Falls back to `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `AGENTO11Y_OTEL_AUTH_TOKEN` | `AGENTO11Y_AUTH_TOKEN` | Override the OTel password. |
| `AGENTO11Y_CONTENT_CAPTURE_MODE` | `metadata_only` | `metadata_only`, `no_tool_content`, `full`, or `full_with_metadata_spans`. |
| `AGENTO11Y_REDACT_INPUT_MESSAGES` | `true` | Redact known secret formats out of user prompt text. Set to `false` to export prompts without redaction; assistant and tool content stay redacted. |
| `AGENTO11Y_TAGS` | — | `key=value,key=value` tags on every generation and as `agento11y.tag.<key>` on OTel spans/metrics (e.g. `project=my-app`). |
| `AGENTO11Y_AUTO_CODING_AGENT_TAGS` | `false` | Opt in to client tags resolved for the session: the user, the repository, and the branch. Unlike the built-ins, these reach OTel metrics as `agento11y_tag_*` labels. See [Tags and Metadata](../../docs/concepts/tags-and-metadata.md#opt-in-automatic-tags-agento11y_auto_coding_agent_tags) for the cardinality and personal-data trade-offs. |
| `AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES` | all names | Narrows the switch above to a comma-separated subset of `user`, `repo`, `branch` (`all` is also accepted). Does nothing while the switch is off. |
| `AGENTO11Y_USER_ID` | — | Override the user id. |
| `AGENTO11Y_AGENT_NAME` | `copilot` | Override the exported `agent_name`. The model-provider fallback stays `copilot`, so a turn whose provider Copilot neither reports nor implies through the model name is still exported as `copilot`. Avoid a `/` in the name: a slash marks a subagent generation, so every turn of the run is counted as one. Guard rules and dashboards that filter on `copilot` no longer match the generations this run exports. |
| `AGENTO11Y_LOCAL` | `false` | Send Copilot hook captures to the local viewer at `http://127.0.0.1:8765` instead of Grafana Cloud. Local mode always stores full content. Cloud forwarding also requires `AGENTO11Y_LOCAL_FORWARD`. |
| `AGENTO11Y_DEBUG` | `false` | Log to `~/.local/state/agento11y/logs/agento11y.log`. |
| `AGENTO11Y_GUARDS_ENABLED` | `false` | Enable tool-call guards. When on, each Copilot `preToolUse` hook is evaluated against Agent Observability: tool calls denied by guard rules are blocked, and Transform rules redact tool arguments in `copilot-cli`. |
| `AGENTO11Y_GUARDS_FAIL_OPEN` | `true` | When the guard call fails (timeout, network, 5xx), proceed with the tool call. Set `false` for strict mode. |
| `AGENTO11Y_GUARDS_TIMEOUT_MS` | `1500` | Per-call timeout. Lower = less added latency on every tool call, higher = better tolerance for slow `llm_judge` evaluators. |
| `AGENTO11Y_COPILOT_HOOK_SURFACE` | _(auto)_ | Override the detected host surface (`copilot-cli` or `vscode`). Normally inferred at runtime; set explicitly only when driving capture through a custom hooks config. |

If your OTLP **Instance ID** (on the OpenTelemetry card) differs from your Agent Observability Instance ID, set `OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic <base64(otlp-id:glc_token)>`.

## What Gets Exported

When the documented Copilot hook payloads provide it, the plugin exports:

- session id as the Agent Observability conversation id
- a local synthetic turn id in metadata
- user prompt text
- assistant response text from the local Copilot transcript when available
- model, Copilot CLI version, reasoning effort, and request/message identifiers from the local Copilot transcript when available
- output token counts from the local Copilot transcript when available
- tool names and tool call order
- tool arguments and results when the effective capture mode is `full`
- tool status from `PostToolUse` and `PostToolUseFailure`
- error metadata from `ErrorOccurred`
- subagent lifecycle metadata from `SubagentStart` and `SubagentStop`
- timestamps and turn duration
- each context compaction (automatic or `/compact`) as its own generation, read from the `session.compaction_complete` events in `events.jsonl` (see below)

### Compactions

Copilot CLI compacts the conversation in the background and no hook fires for it, so the plugin finds compactions in the local transcript at the next `agentStop`. Each one becomes a generation tagged `copilot.call_kind=compaction`:

- usage, model and duration come from the event's `compactionTokensUsed`, the only place Copilot reports the compaction call's tokens; when the event has no model, the session's model is used and `copilot.compaction.model_source=session` says so
- metadata `copilot.compaction.reason` (`manual` for the `manual` trigger, `auto` for `threshold` and any other trigger; the raw value stays in `copilot.compaction.trigger`), `tokens_before`, `tokens_after`, `messages_removed`, `tokens_removed`, `token_limit` and `checkpoint_number`, all under `copilot.compaction.`
- the summary as the assistant output, through the full secret redactor, unless the capture mode is `metadata_only`
- a failed compaction is exported with stop reason `error`
- the parent is the turn that was running when the compaction started, and the first turn that starts after the compaction completes gets the compaction as its parent

Each `agentStop` resumes from the saved position in `events.jsonl` and exports compactions from the next 32 MiB. If more data remains, it can look ahead for the turn's parent without capturing summaries or advancing the saved position. At `sessionEnd`, the plugin scans for any remaining compactions, including ones that finished after the last turn. Both hooks allow two seconds for scanning and skip lines over 1 MiB. If time runs out, a later hook can continue the scan, but a turn already exported may lack its parent.

When `sessionEnd` reports `abort`, `timeout`, `error` or `user_exit`, the plugin omits links to the unfinished turn because it may never be exported.

The plugin skips compactions that predate session tracking. It keeps the turn counter, scan position and one key per exported compaction across resumes until stale state is cleaned up. The generation ID uses the session ID and the compaction's request ID, falling back to the event ID or checkpoint number when necessary.

Exported generations are tagged with:

- `entrypoint=copilot`
- `hook.surface` — `copilot-cli` or `vscode`, inferred at runtime (see below)
- `cwd` when Copilot includes it, except under `metadata_only`, because the absolute path usually contains the OS account name
- `hook.source` when Copilot includes it

### Surface detection (`copilot-cli` vs `vscode`)

The Copilot hook payload carries no host identifier, and one shared
`~/.copilot/hooks/agento11y.json` serves both hosts, so the surface is resolved at
runtime:

1. An explicit `AGENTO11Y_COPILOT_HOOK_SURFACE` env var wins (the in-repo
   `plugins/copilot/hooks.json` sets `copilot-cli` for anyone driving capture
   through a plugin instead of the shared file).
2. Otherwise, if a `copilot` process is an ancestor of the hook, the surface is
   `copilot-cli` — this holds even when the CLI runs inside a VS Code
   integrated terminal.
3. Otherwise the surface is `vscode` (Copilot Chat's extension host spawns the
   hook, with no `copilot` ancestor).

The resolved surface is also written to the `copilot.hook_surface` metadata
field and the `AGENTO11Y_DEBUG` log line (`dispatch: event=… surface=…`).

## Limitations / Known Gaps

- The current documented Copilot hook payloads still do not carry final assistant response text, model, or usage directly. This plugin recovers those fields from the local Copilot CLI `events.jsonl` transcript on `agentStop`.
- Current observed Copilot CLI transcripts expose assistant text, model, request ids, message ids, native turn ids, reasoning effort, and output token counts. They do not appear to expose input token counts, cache token counts, or reasoning token counts for completed turns, so usage and cost can still be partial.
- Copilot does not document a stable native turn ID in these hook payloads. This plugin creates a local monotonic turn ID per session and hashes it into the Agent Observability generation id.
- Subagent hooks do not currently expose enough durable identity to synthesize separate child generations safely, so subagent activity is exported as parent-turn metadata only.
- `session.truncation` events (Copilot dropping old messages without a model call) are not exported.
- Copilot's `sessionStart` hook reports `source=new` for a plain new launch too, so a session started by `/clear` cannot be told apart from one, and the hook carries no link to the previous session. The plugin therefore adds no /clear marker and no previous session id.
- This package targets the local Copilot CLI and Copilot Chat in VS Code via the shared `~/.copilot/hooks/agento11y.json`. Copilot cloud agent uses repository-level `.github/hooks/*.json` instead, and GitHub documents cloud-agent outbound network access as restricted by the firewall by default.

## Troubleshooting

| Symptom | Try |
|---|---|
| Hooks file missing at `~/.copilot/hooks/agento11y.json` | Re-run `agento11y copilot -- <args>` (it writes the file before launching). For VS Code, also add `~/.copilot/hooks` to `chat.hookFilesLocations`. |
| Turns appear twice in Agent Observability | A leftover `sigil-copilot` plugin is firing alongside the shared file. Remove it: `copilot plugin uninstall sigil-copilot` (newer `agento11y copilot` runs do this automatically). |
| Command not found | Reinstall `agento11y` (see step 1). Check `agento11y --version` and that its install dir is on `PATH`. |
| Hooks run but nothing appears in Agent Observability | Run `agento11y doctor`. Default OTel needs a usable OTLP destination; explicit HTTP needs the API endpoint and credentials. |
| No latency/tool charts in Agent Observability | Set `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT` so the plugin can emit traces and metrics. |
| Prompt or tool content is missing | Check `AGENTO11Y_CONTENT_CAPTURE_MODE`. The default is `metadata_only`. |
| Assistant response text is missing | Check that `agentStop` included a readable `transcriptPath` and that the local `events.jsonl` transcript still exists under `~/.copilot/session-state/<session-id>/`. |
| Model or output tokens are still missing | The local Copilot transcript for that turn did not include those fields. This plugin can only export the fields Copilot recorded locally. |
| Cloud agent cannot reach Agent Observability | Expected unless your admin allows the agento11y endpoint through the cloud-agent firewall. This plugin is documented for Copilot CLI first. |
