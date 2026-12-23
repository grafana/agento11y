# Agent Observability for Qoder

[Qoder](https://docs.qoder.com) is sent to [Grafana Agent Observability](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/) by registering hooks in `~/.qoder/settings.json` that forward each event to the `agento11y` binary. Qoder writes Claude-Code-shaped hooks and transcripts, so the shared binary reuses that capture pipeline: `Stop` and `SessionEnd` export one generation per model request, `PreToolUse` enforces guard policy when guards are enabled, and `UserPromptSubmit` can block a prompt.

> Status: **Experimental.** Verified end-to-end against Qoder.

By default only metadata is sent (token counts, model, tool names). Set `AGENTO11Y_CONTENT_CAPTURE_MODE` to `full`, `no_tool_content`, `metadata_only`, or `full_with_metadata_spans` to control what is sent. Exported content is redacted for known secret formats first. See [Content Capture Modes](../../docs/concepts/content-capture-modes.md).

## 1. Install

Install the shared binary (renamed from `sigil`; the old name still works):

```sh
brew install grafana/grafana/agento11y   # macOS
# or: go install github.com/grafana/agento11y/plugins/agento11y/cmd/agento11y@latest
```

Qoder has no launcher. Wire the hooks once, then start Qoder normally:

```sh
agento11y qoder install
```

The command merges five hook events (`SessionStart`, `UserPromptSubmit`, `PreToolUse`, `Stop`, `SessionEnd`) into `~/.qoder/settings.json`. It preserves every other tool's entries and unrelated settings keys byte-for-byte, refuses to overwrite a customised agento11y hook group, and is idempotent. Re-run it after moving the binary; the hooks store its absolute path. `agento11y qoder install --json` prints a machine-readable receipt (`installed`, `already_installed`, or `missing_host`).

Install does not prompt for a destination or start the local receiver. Sessions follow the saved connection in `~/.config/agento11y/config.env` (create it with `agento11y login`), or stay local with `AGENTO11Y_LOCAL=true`.

Remove the hooks with:

```sh
agento11y qoder uninstall
```

Uninstall keeps other tools' entries and removes the settings file only when agento11y owned everything in it.

## 2. Verify

Run a Qoder session, then:

```sh
agento11y local open    # local mode: Sessions should list the conversation with agent qoder
agento11y doctor        # reports the qoder hook status and probes the export pipeline
```

For Grafana Cloud, check **Conversations** for `agent_name` `qoder`.

## 3. Import history

Sessions recorded before install live under `~/.qoder/projects`:

```sh
agento11y history import qoder --dry-run
agento11y history import qoder --local   # or without --local for Grafana Cloud
```

Qoder omits `requestId` on transcript lines; the importer groups content-block fragments by the shared Anthropic message id, so one model request becomes one generation, matching live capture.

## Captured data and limits

- Qoder reports opaque model names (`mode-…`). Tokens (including cache read/write buckets), timing, thinking, text, and tool calls export fully, but there is no price data for these names, so cost panels stay empty.
- No end-user id is exported: Qoder has no account file the binary can read, and it never reads another host's credentials.
- Guard rules scoped to specific Anthropic model names do not match Qoder's opaque models; agent- and tool-scoped rules work.
- A session captured live and then imported from history exports twice under different generation IDs, the same limitation Claude Code has. Import only sessions from before install.