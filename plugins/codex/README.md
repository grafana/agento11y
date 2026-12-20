# Agent Observability for Codex

Sends Codex turns to [Grafana Agent Observability](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/): model, tokens, tools, timing, and optionally the conversation content.

> Experimental. Codex hooks and plugin lifecycle config are still feature-flagged.

## 1. Install and launch

**Quick install (Linux/macOS):**

```sh
curl -fsSL https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.sh | sh
agento11y codex
```

**Quick install (Windows PowerShell 5.1 or PowerShell 7):**

```powershell
irm https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.ps1 | iex
agento11y codex
```

**Homebrew (macOS):**

```sh
brew install grafana/grafana/agento11y
agento11y codex
```

**Go install (any platform with Go 1.26.9+):**

```sh
go install github.com/grafana/agento11y/plugins/agento11y/cmd/agento11y@latest
agento11y codex
```

The Unix script installs `agento11y` to `~/.local/bin`; `go install` uses `go env GOPATH`/bin (or `GOBIN`). Make sure that directory is on your `PATH`. The Windows script updates `PATH` and installs only `agento11y.exe`. See the [`agento11y` binary README](../agento11y/README.md#install) for installer options and the manual ZIP fallback. The command was renamed from `sigil`; the Unix quick installer and Homebrew still add that alias, but it will be removed.

On first run, `agento11y codex` asks where sessions go, saves the answer to `~/.config/agento11y/config.env`, then registers `agento11y-codex@agento11y` and launches Codex. **Grafana Cloud** asks for the credentials below. **Local only** sets `AGENTO11Y_LOCAL=true` and starts the local receiver for that launch. The question needs macOS or Linux and a terminal; see [Configure](../agento11y/README.md#configure) for the full rules.

On first launch only, open `/hooks` inside Codex and trust each `agento11y-codex@agento11y` hook. Codex requires this manual review after plugin install.

<details>
<summary>Manual plugin registration</summary>

```sh
codex plugin marketplace add grafana/agento11y
codex plugin add agento11y-codex@agento11y
```

On current Codex builds the `hooks` and `plugin_hooks` features are stable by default (`codex features list` confirms this), so no `config.toml` edits are needed. Older builds gated this on feature flags — if `/hooks` is empty after install, add the following to `~/.codex/config.toml`:

```toml
[plugins."agento11y-codex@agento11y"]
enabled = true

[features]
codex_hooks = true
```

Older Codex builds use `hooks = true` and `plugin_hooks = true` instead of `codex_hooks`. Run `codex features list` to see which flag names your build accepts.

Restart Codex, open `/hooks`, and trust the seven `agento11y-codex@agento11y` hooks (first-run review is expected).

</details>

### ChatGPT desktop app

The ChatGPT desktop app for macOS is the Codex app renamed. It reads the same `~/.codex` as the CLI and runs plugin hooks for local Codex threads, so it uses this plugin. It has no launcher and does not put a `codex` binary on `PATH`, so register the plugin with:

```sh
agento11y login               # once, if you have not chosen where sessions go
agento11y chatgpt install
```

This runs the same marketplace and plugin registration as `agento11y codex`, through the Codex CLI bundled at `/Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex`. Then, in ChatGPT, open **Settings > Hooks** (or **Review hooks** in the composer), trust the seven `agento11y-codex@agento11y` hooks, and start a new Codex thread. `agento11y doctor` lists the app as `chatgpt`.

What is captured:

- Local Codex threads only. Ordinary ChatGPT chats and cloud-orchestrated Work threads do not run local hooks.
- Turns from the app carry the tag `codex.originator=Codex Desktop`, read from the session transcript, so they can be told apart from CLI turns. The agent name stays `codex`.
- Hooks run `agento11y` from the app, so it must be on the `PATH` the app gives hook commands. If the hooks are trusted but nothing arrives, run `agento11y doctor`, then see [Troubleshooting](#troubleshooting).

The plugin is shared with the Codex CLI: `agento11y chatgpt uninstall` removes it for both.

## 2. Credentials

When `agento11y codex` prompts and you pick Grafana Cloud, it asks which Grafana stack you are on, then prints that stack's coding-agent setup page (`https://<your-stack>.grafana.net/a/grafana-agento11y-app/setup-coding-agent`) and tries to open it in a browser. Copy the environment block that page hands out, paste it into the next prompt, and the endpoint, instance ID, token, and OTLP endpoint are all filled from it. The stack is saved, so a later run offers it back and you press Enter. Make sure Agent Observability is enabled on your stack: an administrator opens **Observability → Agent Observability** once and accepts the terms.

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

Run one turn in Codex and let it finish — the plugin only exports completed turns, so `/exit` mid-turn means nothing is sent. Then open **Agent Observability → Conversations** in Grafana Cloud.

If nothing shows up:

```sh
AGENTO11Y_DEBUG=true agento11y codex  # one turn
tail -f ~/.local/state/agento11y/logs/agento11y.log
```

## Compactions and /clear

Each context compaction is exported as its own generation, tagged `codex.call_kind=compaction`, with `codex.compaction.reason` set to `manual` (`/compact`) or `auto`. It carries the compaction call's own tokens and, outside `metadata_only`, the summary Codex wrote (redacted). Codex often compacts remotely and keeps only an encrypted summary; then the generation has no output. A manual `/compact` gets no Stop hook of its own, so it is sent with the next finished turn. A compaction that no turn follows, such as `/compact` right before you exit, is sent by the `SessionEnd` hook when Codex shuts the session down. The reason comes from the `PostCompact` hook: after updating, open `/hooks` and trust `PostCompact` and `SessionEnd`. Until then the reason is read from the shape of the session transcript, and a compaction no turn follows is sent only if the session is resumed.

After `/clear`, Codex starts a new session. Its first turn carries the metadata `codex.session_start_source=clear`. Nothing in the new session names the old one, so the two are not linked.

## Guards

Guards apply [Agent Observability rules](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/guides/guards/) to submitted messages and tool calls.

Guards are off by default:

```sh
AGENTO11Y_GUARDS_ENABLED=true agento11y codex
```

Guards can be

- `preflight`: stop the turn before the message reaches the model.
- `postflight`: block the tool call and tell the model why. A redact rule rewrites the tool arguments.

Codex only guards these tool types: Bash, the `apply_patch` variants, and MCP tools. See the [Codex hooks docs](https://developers.openai.com/codex/hooks) for the supported set.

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
| `AGENTO11Y_REDACT_INPUT_MESSAGES` | `true` | Redact known secret formats out of user prompt text. Set to `false` to export prompts without redaction; assistant and tool content stay redacted. |
| `AGENTO11Y_TAGS` | — | `key=value,key=value` tags on every generation and as `agento11y.tag.<key>` on OTel spans/metrics (e.g. `project=my-app`). |
| `AGENTO11Y_AUTO_CODING_AGENT_TAGS` | `false` | Opt in to client tags resolved for the session: the user, the repository, and the branch. Unlike the built-ins, these reach OTel metrics as `agento11y_tag_*` labels. See [Tags and Metadata](../../docs/concepts/tags-and-metadata.md#opt-in-automatic-tags-agento11y_auto_coding_agent_tags) for the cardinality and personal-data trade-offs. |
| `AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES` | all names | Narrows the switch above to a comma-separated subset of `user`, `repo`, `branch` (`all` is also accepted). Does nothing while the switch is off. |
| `AGENTO11Y_USER_ID` | — | Override the user id. |
| `AGENTO11Y_AGENT_NAME` | `codex` | Override the exported `agent_name`. Subagent turns become `<name>/subagent`. Avoid a `/` in the name itself: a slash marks a subagent generation, so every turn of the run is counted as one. Guard rules and dashboards that filter on `codex` no longer match the generations this run exports. |
| `AGENTO11Y_LOCAL` | `false` | Send Codex captures (launches and installed hooks) to the local viewer at `http://127.0.0.1:8765` instead of Grafana Cloud. Local mode always stores full content. Cloud forwarding also requires `AGENTO11Y_LOCAL_FORWARD`. |
| `AGENTO11Y_DEBUG` | `false` | Log to `~/.local/state/agento11y/logs/agento11y.log`. |
| `AGENTO11Y_GUARDS_ENABLED` | `false` | See [Guards](#guards). |
| `AGENTO11Y_GUARDS_FAIL_OPEN` | `true` | On guard failure, send the message or run the tool call. Set `false` to block the message or call. |
| `AGENTO11Y_GUARDS_TIMEOUT_MS` | `1500` | Per-call guard timeout. |
| `AGENTO11Y_AUTO_UPDATE` | `true` | Refresh the `agento11y-codex` plugin automatically. Set `false` to pin the installed version. |

If your OTLP **Instance ID** (on the OpenTelemetry card) differs from your Agent Observability Instance ID, set `OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic <base64(otlp-id:glc_token)>`.

## Troubleshooting

| Symptom | Try |
|---|---|
| `/hooks` is empty | Enable the hook feature flags (`codex features list`), enable `plugins."agento11y-codex@agento11y"`, restart Codex. |
| Hooks listed but inactive | Open `/hooks` and trust each one. |
| Command not found | Reinstall `agento11y` (see step 1). Check `agento11y --version` and that its install dir is on `PATH`. |
| No data appears | Let turns finish (interrupted turns are not exported). Then check the debug log. |
| Subagent appears as a normal turn | Codex hook payloads don't always carry the parent link. Known limitation. |
