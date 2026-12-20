# Agent Observability plugins for coding agents

Send conversations from your coding agent to [Grafana Agent Observability](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/) — model, tokens, tool calls, timing, and optionally the conversation content.

Full docs: [Instrument coding agents](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/guides/instrument-coding-agents/).

The [Hermes plugin](hermes/README.md) is installed separately in Hermes's Python environment. The launcher instructions below do not apply to Hermes.

## Install

Use Homebrew on macOS, PowerShell on Windows, or `go install` on any platform with Go 1.26.9+.

**macOS** — Homebrew:

```sh
brew install grafana/grafana/agento11y
```

Upgrade later with `brew upgrade grafana/grafana/agento11y`.

**Windows (Windows PowerShell 5.1 or PowerShell 7):**

```powershell
irm https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.ps1 | iex
```

The script installs per user and updates `PATH`. Re-run it to upgrade. See the [shared installation guide](agento11y/README.md#install) for options and the manual ZIP fallback if corporate policy blocks scripts.

**Go install (any platform with Go 1.26.9+):**

```sh
go install github.com/grafana/agento11y/plugins/agento11y/cmd/agento11y@latest
```

This installs `agento11y` to `go env GOPATH`/bin (or `GOBIN`); make sure that directory is on your `PATH`. Re-run the same command to upgrade.

Verify the install with `agento11y --version`.

The command was renamed from `sigil`. The Unix quick installer and Homebrew still add that alias, but it will be removed. The Windows installer adds only `agento11y.exe`.

## Launch your agent

Launch with `agento11y <agent>`, where `<agent>` is `agy`, `claude`, `codex`, `copilot`, `opencode`, `pi`, or `vibe`. A first launch asks where sessions go, saves the answer to `~/.config/agento11y/config.env`, then installs the agent plugin or extension and launches the agent. **Grafana Cloud** continues to the credential questions. **Local only** sets `AGENTO11Y_LOCAL=true` and starts the local receiver for that launch. The launcher asks nothing when local mode is already on (`--local` or `AGENTO11Y_LOCAL=true`) or when stdin is not a terminal. The destination question also needs macOS or Linux, with no destination and no credentials saved yet; Windows cannot run the local receiver, so its flow starts at the Cloud questions.

Grok Build (formerly Cursor) has no launcher; see [`cursor/README.md`](cursor/README.md) for setup.

## All plugins

| Agent | Plugin | Status |
|-------|--------|--------|
| Google Antigravity | [`agy/`](agy/) | Experimental |
| [Claude Code](https://docs.anthropic.com/en/docs/claude-code) | [`claude-code/`](claude-code/) | Available |
| [Codex](https://developers.openai.com/codex) | [`codex/`](codex/) | Experimental |
| [Copilot CLI](https://docs.github.com/en/copilot/github-copilot-in-the-cli/using-github-copilot-in-the-cli) | [`copilot/`](copilot/) | Experimental |
| [Grok Build](https://grok.com/product/build) (formerly Cursor) | [`cursor/`](cursor/) | Available |
| [OpenCode](https://opencode.ai) | [`opencode/`](opencode/) | Available |
| [Pi](https://github.com/earendil-works/pi) | [`pi/`](pi/) | Available |
| [Vibe](https://github.com/mistralai/mistral-vibe) | [`vibe/`](vibe/) | Experimental |
| [Hermes](https://github.com/NousResearch/hermes-agent) | [`hermes/`](hermes/) | Separate Python plugin; no launcher |

## Content and redaction

Plugins send metadata only by default. `AGENTO11Y_CONTENT_CAPTURE_MODE=full` adds conversation content; see [Content Capture Modes](../docs/concepts/content-capture-modes.md).

When a plugin exports content, it redacts known secret formats first. That covers user prompts, system prompts, assistant text, thinking, conversation titles, error messages, tool arguments, and tool results, on the generation and on the tool-execution span. Set `AGENTO11Y_REDACT_INPUT_MESSAGES=false` to send user prompts without redaction; everything else stays redacted. The strength differs per field, and prose fields are deliberately treated more gently than pasted content; [Content Capture Modes](../docs/concepts/content-capture-modes.md#strength-per-field) has the table.

The [Hermes installation guide](hermes/README.md#install) explains migration from `grafana-agento11y-hermes` to `agento11y-hermes`. The retired `0.10.0` package defaults to full content without shared secret redaction.

## Configuration

Plugins backed by the `agento11y` launcher share one config file at `~/.config/agento11y/config.env`. If you only have the old `~/.config/sigil/config.env`, that file is read and updated instead. The launcher creates or updates it on first run; `agento11y login` re-runs the same prompt later. On macOS and Linux the prompt starts by asking where sessions go, when no destination and no credentials are saved; a rerun with saved credentials skips that question. The Grafana Cloud path asks for your Grafana stack, prints that stack's coding-agent setup page, and tries to open it in a browser. The credentials are then filled from the environment block you paste back. The stack is saved, so a later run offers it back and you press Enter. The same values can be passed as `--endpoint`, `--tenant`, and `--token` (or `--token-stdin`). An environment block can also be passed with `--env-file`. All of these outrank the prompt and let login run where there is no terminal to prompt on. Grok Build has no launcher, so run `agento11y grok-build install` (or register its plugin in-app) and run `agento11y login` once for the shared config.
