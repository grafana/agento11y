# Agent Observability for Grok Build (formerly Cursor)

Sends Grok Build agent generations to [Grafana Agent Observability](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/): prompts, replies, tool calls, and token usage.

[Cursor is now Grok Build](https://grok.com/news/cursor-is-now-grok-build). The app still keeps its settings and hooks under `~/.cursor`, so nothing moves on disk. Every `agento11y grok-build` command below also works as `agento11y cursor`, and hooks wired by an older release keep working. Generations now export with `agent_name` `grok-build` instead of `cursor`; see `AGENTO11Y_AGENT_NAME` below to keep the old name.

## 1. Install the shared binary

**Quick install (Linux/macOS):**

```sh
curl -fsSL https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.sh | sh
```

**Quick install (Windows PowerShell 5.1 or PowerShell 7):**

```powershell
irm https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.ps1 | iex
```

**Homebrew (macOS):**

```sh
brew install grafana/grafana/agento11y
```

**Go install (any platform with Go 1.26.9+):**

```sh
go install github.com/grafana/agento11y/plugins/agento11y/cmd/agento11y@latest
```

The Unix script installs `agento11y` to `~/.local/bin`; `go install` uses `go env GOPATH`/bin (or `GOBIN`). Make sure that directory is on your `PATH`. The Windows script updates `PATH` and installs only `agento11y.exe`. See the [`agento11y` binary README](../agento11y/README.md#install) for installer options and the manual ZIP fallback. The command was renamed from `sigil`; the Unix quick installer and Homebrew still add that alias, but it will be removed.

Grok Build is a GUI app with no `agento11y grok-build` launcher, so after installing the binary you wire the hooks once with `agento11y grok-build install` (next step), then add credentials.

## 2. Wire the hooks

Run this once from a terminal:

```sh
agento11y grok-build install
```

It registers `agento11y cursor hook` for the Grok Build events agento11y captures in `~/.cursor/hooks.json`, merging with any hooks other tools already added. Re-running is safe: it updates agento11y's entry in place instead of adding a duplicate. On first run it also runs the same setup prompt as `agento11y login`, which asks where sessions go. **Local only** is saved for later hooks, and the local receiver starts on the next Grok Build hook, not during the install. **Grafana Cloud** continues to the credential questions. The destination question needs macOS or Linux, a terminal, and no destination and no credentials saved yet; Windows cannot run the local receiver, so its flow starts at the Cloud questions. The install asks nothing when local mode is already on (`AGENTO11Y_LOCAL=true`) or when stdin is not a terminal.

To undo the wiring later, run `agento11y grok-build uninstall` — it removes only agento11y's entries and leaves other tools' hooks alone.

<details>
<summary>Alternative: register the plugin inside Grok Build</summary>

Instead of `agento11y grok-build install`, you can register the plugin from the app's command palette:

```
/add-plugin grafana/agento11y
```

Do not use both. `/add-plugin` and `agento11y grok-build install` write to the same `~/.cursor/hooks.json`, so running both captures every turn twice. Pick one.

</details>

## 3. Add your credentials

`agento11y grok-build install` already prompts for these on first run; run `agento11y login` from a terminal to enter or change them later. After you pick Grafana Cloud, the prompt asks which Grafana stack you are on, then prints that stack's coding-agent setup page (`https://<your-stack>.grafana.net/a/grafana-agento11y-app/setup-coding-agent`) and tries to open it in a browser. Copy the environment block that page hands out, paste it into the next prompt, and the endpoint, instance ID, token, and OTLP endpoint are all filled from it. The stack is saved, so a later run offers it back and you press Enter. A rerun of `agento11y login` goes straight to the Cloud questions, and asks where sessions go only when neither that answer nor credentials are saved. Make sure Agent Observability is enabled on your stack: an administrator opens **Observability → Agent Observability** once and accepts the terms.

To type the values instead, press Enter on the empty paste box. They come from three Grafana Cloud pages:

1. **Agent Observability → Configuration**
   - **API URL** → `AGENTO11Y_ENDPOINT`
   - **Instance ID** → `AGENTO11Y_AUTH_TENANT_ID`

2. **Administration → Users and access → Cloud access policies**
   - Create a policy with scopes `sigil:write`, `metrics:write`, `traces:write`.
   - Add a token. The `glc_…` value is shown once → `AGENTO11Y_AUTH_TOKEN`.

3. **Grafana Cloud Portal → your stack → OpenTelemetry card**
   - **OTLP endpoint URL** → `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT`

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

Captured prompt, assistant, and tool content is redacted before export.

## 4. Verify

Use the Grok Build agent for one turn, then open **Agent Observability → Conversations** in Grafana Cloud. A new generation should appear within a few seconds.

If nothing shows up, add `AGENTO11Y_DEBUG=true` to `~/.config/agento11y/config.env` (Grok Build launches from the GUI, so a shell env var won't reach the hooks) and tail the log:

```sh
tail -f ~/.local/state/agento11y/logs/agento11y.log
```

### Grok Build

Cursor is now Grok Build, and its new agent runtime sends less in its hooks than Cursor did:

- No token counts, so its turns show no token usage or cost.
- No app version: it sends `headless` instead, which agento11y leaves out.
- Tool hooks carry the conversation ID instead of the turn's, and `headless` as their model. agento11y files each tool call under the turn its prompt opened, and takes the turn's model from `afterAgentThought` and `stop`.

## Compactions

When Grok Build compacts the context, on `/compact` or when the context fills up, its `preCompact` hook exports one extra generation tagged `cursor.call_kind=compaction`. Its metadata says whether it was `manual` or `auto` and how full the context was (`cursor.compaction.tokens_before`, `context_usage_percent`, `context_window_size`, `message_count`, `messages_to_compact`). The hook reports no summary and no token usage, so the generation has neither. It links to the last turn before it, or to the compaction before it when two happen before the next turn, and the next turn links to it. A `preCompact` delivered again for the same compaction is not exported twice.

Hooks wired by an older release do not include `preCompact`. Run `agento11y grok-build install` again to add it.

## Guards

Guards apply [Agent Observability rules](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/guides/guards/) to submitted messages and tool calls.

Guards are off by default. Grok Build launches from the GUI, so enable them in `~/.config/agento11y/config.env`:

```sh
AGENTO11Y_GUARDS_ENABLED=true
```

Guards can be

- `preflight`: stop the turn before the message reaches the model.
- `postflight`: block the tool call and tell the model why. A redact rule rewrites the tool arguments.

When enabled, guards send every submitted message and tool argument to `AGENTO11Y_ENDPOINT`, regardless of `AGENTO11Y_CONTENT_CAPTURE_MODE`.

Each message can wait up to `AGENTO11Y_GUARDS_TIMEOUT_MS` (1500 ms by default) before the turn starts.

## All options

| Variable | Default | Description |
|---|---|---|
| `AGENTO11Y_ENDPOINT` | — | Agent Observability API URL. Find it at `/plugins/grafana-agento11y-app`. |
| `AGENTO11Y_AUTH_TENANT_ID` | — | Grafana Cloud instance ID. |
| `AGENTO11Y_AUTH_TOKEN` | — | `glc_…` Cloud Access Policy Token. |
| `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT` | — | Required for default OTel generations, traces, and metrics. Falls back to `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `AGENTO11Y_OTEL_AUTH_TOKEN` | `AGENTO11Y_AUTH_TOKEN` | Override the OTel password. |
| `AGENTO11Y_CONTENT_CAPTURE_MODE` | `metadata_only` | `metadata_only`, `no_tool_content`, `full`, or `full_with_metadata_spans`. See [Content Capture Modes](../../docs/concepts/content-capture-modes.md). |
| `AGENTO11Y_TAGS` | — | `key=value,key=value` tags on every generation and as `agento11y.tag.<key>` on OTel spans/metrics (e.g. `project=my-app`). Built-ins (`git.branch`, `cwd`, `subagent`) win on generation-export tag collision. |
| `AGENTO11Y_AUTO_CODING_AGENT_TAGS` | `false` | Opt in to client tags resolved for the session: the user, the repository, and the branch. Unlike the built-ins, these reach OTel metrics as `agento11y_tag_*` labels. See [Tags and Metadata](../../docs/concepts/tags-and-metadata.md#opt-in-automatic-tags-agento11y_auto_coding_agent_tags) for the cardinality and personal-data trade-offs. |
| `AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES` | all names | Narrows the switch above to a comma-separated subset of `user`, `repo`, `branch` (`all` is also accepted). Does nothing while the switch is off. |
| `AGENTO11Y_USER_ID` | saved session email, then hook email, then signed-in account | Override the user ID with any identifier, including a pseudonym. |
| `AGENTO11Y_AGENT_NAME` | `grok-build` | Override the exported `agent_name`. Releases before the rename exported `cursor`; set `AGENTO11Y_AGENT_NAME=cursor` to keep dashboards and guard rules that filter on it matching. Avoid a `/` in the name: a slash marks a subagent generation, so every turn of the run is counted as one. Guard rules and dashboards that filter on `grok-build` no longer match the generations this run exports. |
| `AGENTO11Y_LOCAL` | `false` | Send Grok Build hook captures to the local viewer at `http://127.0.0.1:8765` instead of Grafana Cloud. Local mode always stores full content. Cloud forwarding also requires `AGENTO11Y_LOCAL_FORWARD`. |
| `AGENTO11Y_DEBUG` | `false` | Log to `~/.local/state/agento11y/logs/agento11y.log`. |
| `AGENTO11Y_GUARDS_ENABLED` | `false` | See [Guards](#guards). |
| `AGENTO11Y_GUARDS_FAIL_OPEN` | `true` | On timeout, network error, or 5xx, send the message or run the tool call. Set `false` to block the message or call. |
| `AGENTO11Y_GUARDS_TIMEOUT_MS` | `1500` | Guard timeout per message or tool call. Raise it for slow `llm_judge` evaluators. |
| `AGENTO11Y_BIN` | auto | Override the binary path if you installed `agento11y` (or the legacy `sigil`) somewhere unusual. |

Grok Build uses the first nonblank identity: explicit `AGENTO11Y_USER_ID`, saved session email, current hook email, then the email of the account signed in to the app.
Headless sessions, which the CLI and clients such as T3 Code run through the app's agent host, send no hook email, so they take the signed-in account the app caches in `Cursor/User/globalStorage/state.vscdb` under the OS config directory.
That value supplies conversation identity and the optional automatic `user` tag; an explicit `user` tag stays independent.
Without account identity, no automatic `user` tag is attached.
Disabling automatic tags does not disable account identity.
See [Local account identity sources](../../docs/concepts/tags-and-metadata.md#local-account-identity-sources) for supported sources across plugins.

If your OTLP **Instance ID** (on the OpenTelemetry card) differs from your Agent Observability Instance ID, set `OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic <base64(otlp-id:glc_token)>`.
