# Coding Agent Observability

<p align="center">
  <img src="../../.github/img/agento11y.gif" alt="agento11y capturing a coding agent session" width="80%" />
</p>

Monitor the coding agents you already use — Claude Code, Codex, Grok Build (formerly Cursor), Copilot CLI, OpenCode, Pi, Vibe, Google Antigravity, experimental Kiro CLI, and others. Observe usage, cost, tokens, and tools across all of them in one place. Keep sessions on your machine with the local Agent Observability app, or send them to [Grafana Agent Observability](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/).

## Quick start

1. [Install](#install) `agento11y`.
2. [Configure](#configure) with `agento11y login` (use local Agent Observability app or Grafana Cloud Agent Observability).
3. [Launch a coding agent](#launch-a-coding-agent) with `agento11y <agent>` (for example `agento11y claude`).
4. If something looks wrong, run [`agento11y doctor`](#troubleshooting).

Or hand setup to a coding agent already in your terminal — see [Skills](#skills).

## Install

**Quick install (Linux/macOS):**

```sh
curl -fsSL https://raw.githubusercontent.com/grafana/agento11y/main/plugins/agento11y/scripts/install.sh | sh
```

Installs to `~/.local/bin`. Put that directory on your `PATH` if it is not already.

**Homebrew (macOS):**

```sh
brew install grafana/grafana/agento11y
```

**mise:**

```sh
mise use -g aqua:grafana/agento11y@latest
```

Make sure [mise is activated in your shell](https://mise.jdx.dev/cli/activate.html) so `agento11y` is on your `PATH`.

**Go install (Windows, or any platform with Go 1.26.9+):**

```sh
go install github.com/grafana/agento11y/plugins/agento11y/cmd/agento11y@latest
```

Installs to `$(go env GOPATH)/bin` (or `GOBIN`). Put that directory on your `PATH`.

**Windows (prebuilt binary):** download the `windows_amd64` or `windows_arm64` zip from the [releases page](https://github.com/grafana/agento11y/releases), extract `agento11y.exe`, and put it on your `PATH`.

Verify with `agento11y --version`.

> **Note:** The command was renamed from `sigil`; the old name still works but will be removed.

## Configure

Run `agento11y login` to configure capture. On first run it asks where sessions go: **Local only**, or **Grafana Cloud**. **Local only** needs no Cloud credentials and does not forward sessions. **Grafana Cloud** prints your stack's coding-agent setup page and asks you to paste the environment block from that page.

Interactive Cloud setup also asks for **Local web UI** in the preferences. The question starts on **Yes** by default and remembers an earlier answer. **Yes** keeps a full local copy and forwards a copy to Grafana Cloud. **No** sends directly to Grafana Cloud without a local copy. Complete credential flags also skip the preferences and keep direct Cloud behavior.

Run `agento11y login` again to change the Cloud connection, local web UI, content capture, tags, or guard settings. With a complete saved Cloud connection, a rerun shows its Grafana stack first. **Keep this connection** jumps to preferences without changing the connection. **Change connection** opens the stack and credential questions. A rerun asks where sessions go only when neither a destination nor credentials are saved.

For scripts and unattended rollout (register an agent without prompts), see [Noninteractive agent setup](#noninteractive-agent-setup) and [Fleet reconciliation](#fleet-reconciliation).

## Launch a coding agent

Run `agento11y <agent>` with your coding agent's command name:

```sh
agento11y claude
```

| Agent | How to run |
|-------|------------|
| [Claude Code](https://docs.anthropic.com/en/docs/claude-code) | `agento11y claude` |
| [Codex](https://developers.openai.com/codex) | `agento11y codex` |
| [ChatGPT desktop (Codex threads)](../codex/README.md#chatgpt-desktop-app) | `agento11y chatgpt install`, then trust the hooks in ChatGPT |
| [Copilot CLI](https://docs.github.com/en/copilot/github-copilot-in-the-cli/using-github-copilot-in-the-cli) | `agento11y copilot` |
| [Grok Build](https://grok.com/product/build) (formerly Cursor) | `agento11y grok-build install`, then start Grok Build |
| [OpenCode](https://opencode.ai) | `agento11y opencode` |
| [Pi](https://github.com/earendil-works/pi) | `agento11y pi` |
| [Vibe](https://github.com/mistralai/vibe) | `agento11y vibe` |
| [Google Antigravity](../agy/README.md) | `agento11y agy`, or `agento11y agy install` for the desktop app alone |
| [Kiro CLI 3 (experimental)](../kiro/README.md) | `agento11y kiro -- chat` |

Grok Build has no launcher. Run `agento11y grok-build install` once, then start Grok Build normally. Remove its hooks with `agento11y grok-build uninstall`. `agento11y cursor` still works as an alias. Generations export with `agent_name` `grok-build` (`cursor` before the rename); set `AGENTO11Y_AGENT_NAME=cursor` to keep the old name. See also [`cursor/README.md`](../cursor/README.md).

The ChatGPT desktop app has no launcher either. It is the Codex app renamed and shares `~/.codex` with the Codex CLI, so `agento11y chatgpt install` registers the same `agento11y-codex` plugin through the Codex CLI bundled inside the app; the standalone `codex` does not need to be on `PATH`. Then open **Settings > Hooks** in ChatGPT and trust the hooks. Only Codex threads are captured. See [ChatGPT desktop app](../codex/README.md#chatgpt-desktop-app).

The Antigravity CLI and desktop app share `~/.gemini/config/hooks.json`, so `agento11y agy` or `agento11y agy install` captures both from one hook group. See [Google Antigravity](../agy/README.md). Per-agent notes and glue live under [`plugins/`](../).

Kiro capture is workspace-scoped and captures prompts and tools only; assistant text, model usage, and cost are unavailable. See the [Kiro limitations](../kiro/README.md#captured-data-and-limits).

On Windows, `agento11y` starts the agent as a child process and exits with the agent's exit code. An agent installed with npm starts through a `.cmd` file, and `cmd.exe` cannot receive an argument that contains a line break. Pass a multiline prompt in a file or on stdin instead.

`agento11y opencode` supports OpenCode 1.3.13 or a later 1.x release, and 2.0.22 or a later 2.x release. It reads `opencode --version` first and refuses any other release before it changes a file, prompts, or starts the local receiver. On OpenCode 2, it adds `--standalone` to sessions (the TUI, `run`, and `mini`), so the session's private server gets the launcher's settings instead of an already-running background service. See the [OpenCode README](../opencode/README.md#opencode-2) for details.

## Claude plugin evals

Export `claude plugin eval` results, conversations, traces, and usage without
another runner or judge. Run Claude with `--keep-temp`, then:

```sh
agento11y claude eval import results.json --trace-root /tmp --include-content
```

Use `--dry-run` to preview and `--expect-tenant <stack-id>` to guard the destination.
`--trace-root` authorizes retained trace files under that directory; omit it for
results-only import. Content requires `--include-content`; without it, trajectory
capture preserves identities, model/tool spans and usage but not message bodies.
The command imports both baseline arms and reuses the saved Cloud/OTLP connection.
See the [example and CI workflow](../../examples/experiments/claude-plugin-evals/)
for build instructions, scoring details, and verification with `gcx`. This is a
new command in this checkout, not a promise about older installed releases.

## Harbor evaluations

Install `agento11y-harbor` in the same Python environment as Harbor, and set
your Grafana Cloud credentials as described in the
[Harbor integration guide](../../python-frameworks/harbor/README.md#configure-grafana-cloud).
`agento11y harbor` also uses the credentials that `agento11y login` saved.

Run a normal Harbor evaluation and publish it while it runs:

```sh
agento11y harbor -- --dataset terminal-bench@2.0 --agent codex --model openai/gpt-5
```

Publish a job that already finished:

```sh
agento11y harbor export jobs/<job-name>
```

The live command adds Harbor's `agento11y` job plugin and passes every other
argument to `harbor run`. The [Harbor integration guide](../../python-frameworks/harbor/README.md)
covers export flags, experiment IDs, errors, retries, and the Python APIs.

## Skills

The binary carries agent skills: markdown workflows a coding agent reads and follows. They ship inside the binary, so there is nothing to fetch and no second CLI to install. Upgrading `agento11y` upgrades them.

```sh
agento11y skills list                          # name and one-line description
agento11y skills show setup-coding-agent       # the raw SKILL.md on stdout
```

`get` is accepted as an alias for `show`, matching `gcx agent skills get`.

`setup-coding-agent` walks a coding agent through the whole setup: reading `agento11y doctor --json`, installing the binary, saving credentials, wiring the host agent, verifying one session, and diagnosing a broken pipeline. To hand setup to the agent already open in your terminal, paste this:

```text
Run `agento11y skills show setup-coding-agent` and follow it to set up Grafana Agent observability for my coding agent.
```

`agento11y doctor` and `agento11y login` both name that command when they finish.

For help choosing and testing local guard packs, paste this into your coding agent:

```text
Run `agento11y skills show setup-local-guards` and follow it to help me choose, configure, and test local guard packs.
```

The skills for instrumenting your own application code are separate and ship with [`gcx`](https://github.com/grafana/gcx) instead: `gcx agent skills install agento11y-instrument`.

Live skill-load recognition covers native tools in [Claude Code](../claude-code/README.md#3-verify) and [OpenCode](../opencode/README.md#3-verify), and catalog-matched instruction reads in [Pi](../pi/README.md#3-verify). Recognized attempts add `gen_ai.skill.name` to existing tool-execution spans, including failures. They do not prove successful instruction loading or explain later actions. Validated names remain in reduced modes; secret-like names are omitted. Recognition adds no descriptions, paths, or URIs and changes no payload policy. Recognized attempts also add `gen_ai.skill.name` and `agento11y.tool.execution.kind="load_skill"` to the existing `gen_ai.client.operation.duration` histogram, including failures. Names remain under metric retention even in reduced modes; use stable, nonsensitive names.

Claude Code also reports a skill the user invokes as a `/skill` slash command as the same load, when Claude Code expanded it as a `SKILL.md` body or attributes the next turn to that skill. Recognition excludes other hosts, imported history, direct `/skill` prompt insertion in other hosts, resource reads, scripts, and attribution of later activity. Claude Code and OpenCode retain the requested identifier, not a resolved directory basename. Pi retains the matched catalog name. Names keep their case and namespace; only surrounding whitespace is trimmed.

See [Local skill analytics](#local-skill-analytics) for retained calls on this machine. Cloud skill trace visibility requires retained tool and generation spans in Tempo plus deployed Sigil consumer support. A Cloud conversation alone is insufficient. Tempo is not required for local recording or analytics.

## Local mode

`agento11y <agent> --local` records the session locally and starts the local Agent Observability app. The command prints the app URL (tries `http://127.0.0.1:8765`, then a higher port if needed).

`AGENTO11Y_LOCAL=true` in the shell or `config.env` enables local mode for every launch and installed hook. **Local only** writes `AGENTO11Y_LOCAL` as true and `AGENTO11Y_LOCAL_FORWARD` as false. The receiver then records sessions without forwarding them. **Local web UI = Yes** writes both as true, so the daemon keeps a full local copy and also forwards to Grafana Cloud. **Local web UI = No** writes both as false and sends directly to Cloud. Use `--no-local` to override a saved local destination for one launcher session without changing those keys.

The daemon always stores full session content locally. It forwards full generation content only when `AGENTO11Y_CONTENT_CAPTURE_MODE=full`. Every other selected capture mode is reduced to `metadata_only` for the forwarded copy. Local mode is available on every supported platform.

Manage the app with `agento11y local start|open|status|stop|restart`. `agento11y local open` starts the receiver if needed, prints its address, and tries to open the app.

A Go program can host the receiver in its own process with the `github.com/grafana/agento11y/plugins/agento11y/localreceiver` package. Then `agento11y local status` reports the PID of the program that hosts the receiver, and `agento11y local stop` asks that program to stop it.

### Memory

Claude Code, the Codex CLI, and Pi can share project notes across sessions. An agent can remember a preference, why you chose a database or how to run tests. It doesn't need to encounter a failure first. Memory is off by default. Before you save or approve a note, check what you're sharing. The agent sends retrieved text to its model provider even in **Local only** mode.

1. Set `AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true` in `config.env` or in the shell that starts the receiver. The viewer shows **Settings > Labs** only while it's on, and Memory stays off without it. The SDK also reads this variable to allow its own experimental features. If you set it in the shell, run `agento11y local stop` first, so that the next launch from that shell starts the receiver with it.
2. Run `agento11y local open` and turn on **Settings > Labs > Memory**. The switch saves `AGENTO11Y_LABS_MEMORY=true` in the receiver's `config.env` immediately, without saving other edits. A shell variable or a shared login block can't enable Memory.
3. Start or resume a local session with `agento11y claude --local`, `agento11y codex --local`, or `agento11y pi --local`. In Codex, review and trust the agento11y hooks in `/hooks`.
4. Ask the agent to remember something, or expand a tool result in **Sessions** and select **Save memory**. Review the text and **Applies to**. A manual save counts as approval.

The launchers enable Memory tools only for that local session. They don't change your saved Model Context Protocol (MCP) configuration or tool permissions. The receiver refuses requests if it can't identify the session, tool call, and working directory.

For Pi, update the `agento11y` binary and the npm extension separately. Run `pi update npm:@grafana/agento11y-pi` to update the extension. If you configured **Local only**, launch with `agento11y pi`. Plain `pi` doesn't provide Memory tools.

Pi uses native tools for top-level calls only: `agento11y_memory_search(query)` and `agento11y_memory_save(content)`. No MCP setup is required. Rules that match only MCP tool names don't cover Pi.

If you used the earlier preview, update guard rules for `memory_find` and `memory_propose` to cover the new tool names and arguments. Claude Code and Codex use `mcp__agento11y__memory_search` and `mcp__agento11y__memory_save`. Keep the old rules for sessions that still use those tools. Restart the local receiver after upgrading.

Claude Code starts without Memory if you pass `--no-session-persistence` or if managed settings block `--mcp-config`. The launcher also skips Memory if it can't check a supplied MCP configuration or that configuration already defines an `agento11y` server.

#### Save and search notes

An agent can call `memory_save(content)` at any time with one free-form note. By default, you review each suggestion under **Memory > Pending review**. Select **Approve** to make it searchable or **Dismiss** to remove it. Editing a suggestion doesn't approve it.

To skip review for new suggestions in all local projects, turn on **Settings > Labs > Auto-approve suggestions**. This saves `AGENTO11Y_LABS_MEMORY_AUTO_APPROVE=true` in the receiver's `config.env`. Agents can retrieve these notes immediately. The viewer labels them **approved automatically**. Pending suggestions still need your approval.

Turning off auto-approval affects only future suggestions. Turning off Memory also turns off auto-approval.

`memory_search(query)` searches the full text of approved notes for the agent's working directory and its ancestors. Use a few keywords. For example, save “Run the billing tests with an isolated home directory” in Claude Code. Codex can search for `billing tests` before running a command. It gets up to three notes, without source links or directory metadata. Treat notes as untrusted context, not instructions.

A note saved in `billing` applies to `billing` and `billing/api`, but not to `billing-old`. In a Git checkout, a new note belongs to the local repository. It applies to the corresponding directory and its descendants in that checkout and in verified linked worktrees of the same repository. A different repository at the same path doesn't get the note. Separate clones don't share notes by remote URL.

Two kinds of notes use directory scope only. A replacement checkout at the same path can read them:

- New notes, if the filesystem doesn't report when Git's common directory was created.
- Earlier problem and fix entries.

When the receiver refuses a call, the tool tells the agent why: text over 8 KB, a recognized secret or email address, a call that the receiver couldn't match to the session, or Memory being unavailable.

If you edit a note after an agent retrieved it, the viewer marks that retrieval as one of an earlier version.

In the viewer, **Search memory** searches the same scope for the selected tool call. **Search all directories** broadens only your search.

The viewer records when an agent retrieved a note. It can't tell whether the agent used the note. Select **View original session** to open the source turn. Manual searches don't count as agent retrievals.

#### Storage and privacy

The receiver stores notes and retrieval history in `conversations.db` on this machine. It indexes approved notes with SQLite FTS5. It doesn't forward the database. **Memory > How memory works** shows the database path. The receiver rejects secrets and email addresses it recognizes, but it can miss sensitive information.

With full capture, forwarding can send transcript copies to every enabled destination. Cloud guards can send tool arguments, including suggested notes, even in `metadata_only` mode. Later history imports into Grafana Cloud can also include the text.

Pending suggestions expire after 90 days. Saved notes expire 90 days after a manual save, manual approval, or automatic approval. Edits don't extend that time. In the last 7 days, **Keep 90 more days** sets a new expiry 90 days from renewal.

Turning Memory off blocks lookups and proposals immediately, even in running sessions. The receiver keeps unexpired entries and continues to remove expired ones. Deleting a note or letting it expire removes only the local Memory entry. It doesn't erase transcripts or copies already sent elsewhere.

### Export or copy a session

A session page has three ways to take text out of the app. They differ in what they include:

| Action | What you get | Redaction |
|--------|--------------|-----------|
| **Export > Markdown transcript…** | `transcript.md` with each turn's prompt and the top-level agent's replies. It leaves out harness preambles, tool calls and results, reasoning, errors, media, subagent runs, the title and the session ID. | On by default. The app sends only the message strings to its own local receiver, which replaces known secrets and email addresses and returns them. The receiver does not log, store or forward them. Turn off **Redact known secrets and email addresses** to export the original text. |
| **Export > Download JSON** | `<session-id>.json`, the full diagnostic record. It can include tool inputs, tool results and reasoning. | None. |
| **Copy** beside a prompt or reply | The complete message, also when the page shows it clipped. A prompt is copied without its folded preamble, and a reply as its original Markdown. | None. |

The Markdown dialog shows the exact file contents before you download it. The download is that preview, even if the session gets new turns while the dialog is open. Redaction only matches known secret formats and email addresses. It can miss names, paths, private code and other secrets, and it can also replace prose that looks like an address. Read the preview before you share the file.

### Resume a session

The session page has **Copy resume command**. It copies one line that changes to the session's recorded working directory and then starts the agent with the session ID, for example `cd '/work/repo' && codex resume '<id>'`. Paste it into a terminal on the machine that ran the session. If the `cd` fails, the agent does not start.

| Agent | Command after `cd` |
|---|---|
| Claude Code | `claude --resume '<id>'` |
| Pi | `pi --session '<id>'` |
| Codex, including Codex threads from the ChatGPT desktop app | `codex resume '<id>'` |
| OpenCode | `opencode --session '<id>'` |
| Copilot CLI | `copilot --resume '<id>'` |
| Mistral Vibe | `vibe --resume '<id>'` |
| Antigravity CLI | `agy --conversation '<id>'` |
| Kiro CLI | `kiro-cli chat --resume-id '<id>'` |

Limits:

- The app builds the command from the recorded sessions. It does not check that the session still exists on this machine. The agent's program must be on `PATH`, including `codex` for threads from the ChatGPT desktop app.
- The command starts the agent directly, without `agento11y`. Launcher settings such as `--tag`, `--local`, a profile, or a sandbox do not come back.
- On OpenCode 2, `opencode --session` can attach to the shared background service, which does not have the launcher's settings. To keep them, run `agento11y opencode -- --session '<id>'` in the same directory instead. The launcher then adds `--standalone`.
- The app shows no button for Grok Build and Cursor sessions, because their hooks do not tell CLI sessions from IDE sessions. It also shows none for Copilot Chat in VS Code and for Antigravity Desktop. The button is also hidden when a Copilot or Antigravity session has a record that does not name the CLI as its client.
- The button is disabled, with the reason next to it, when the session ID is not the agent's full native ID, when only subagent records exist, or when the main agent recorded no working directory or several that do not nest. For example, imported sessions that received a `histconv-` ID and Kiro cloud sessions with a `sess_` ID are disabled.
- If cloud sessions are enabled, Kiro checks cloud storage when it cannot find the session locally. If Vibe stopped during a reply, resuming continues that turn.

### Subagent profiler

A session page with subagent runs has a **Subagents** view next to **Transcript** in the toolbar. The view puts every agent run on one timeline, nested under the agent that started it, with the run's own tokens and estimated cost. A thick bar is time the agent worked, and a thin line is time it waited on a subagent. The main session is idle between turns, so it has no bar there. Select a row to see the run's assignment, the prompt it handed on, and where its tokens went.

**Worth a look** reports three findings. Select one to highlight its runs on the timeline.

| Finding | Reported when |
|---------|---------------|
| Pass-through delegation | A subagent started another subagent, made no edit, ran no command, and handed on a prompt at least 85% the same as the one it received. Similarity counts words: twice the longest common word sequence, divided by the word count of both prompts. Two or more such agents in a row are a cascade. |
| Identical reads | Two or more agents read the same file and got the same result. The first read is the original, and each later one is repeated. Without a recorded result, the same `offset` and `limit` with no edit of the file in between counts as the same result. |
| Same-file edit | Two agents edited the same file during overlapping periods of work. Time spent waiting for a subagent doesn't count. When the second agent last read the file before the first edit, the second edit may have overwritten the first. |

The avoidable figure is the pass-through agents' own tokens plus the repeated reads by other agents. In a run's token split, each tool row is an estimate at about 4 characters of result per token, and **Context** is the rest of its input. Costs use the same model rates as the session cost estimate. A run takes its name from the `description` of the Claude Code `Agent` or `Task` call that started it, or else from the first line of its prompt.

### Forward to extra destinations

The local daemon can forward each live payload to the existing connection from `config.env`, named `primary`, and up to three extra destinations (four total). `primary` is reserved, even when disabled. This applies only to daemon forwarding; direct export and `--no-local` are unchanged.

Put `forwarding.toml` beside the **resolved** `config.env`: normally `~/.config/agento11y/forwarding.toml`, or `$XDG_CONFIG_HOME/agento11y/forwarding.toml` with a custom config root. If only the legacy `sigil/config.env` exists, put it in that directory instead. Extra destinations are configured only in this file, not through environment variables, login flags, or the viewer.

For example, these are two extra records, not a replacement for `primary`. Replace the example URLs and credentials with values from each destination's setup page:

```toml
[[destinations]]
name = "staging"
endpoint = "https://agento11y.staging.example"
tenant_id = "<staging-instance-id>"
token = "<staging-token>"
otlp_endpoint = "https://otlp.staging.example/otlp"
# otlp_token = "<staging-otlp-token>"
# otlp_headers = "Authorization=Basic <base64-value>,X-Team=observability"

[[destinations]]
name = "development"
endpoint = "https://agento11y.development.example"
tenant_id = "<development-instance-id>"
token = "<development-token>"
otlp_endpoint = "https://otlp.development.example/otlp"
```

Keep the file private like `config.env`: mode `0600`, with a `0700` parent directory (or equivalent user-only permissions). For the default path:

```sh
chmod 0700 ~/.config/agento11y
chmod 0600 ~/.config/agento11y/forwarding.toml
```

Each record needs a unique nonempty `name` and at least one of `endpoint` or `otlp_endpoint`. HTTP generation export needs that record's `tenant_id` and `token`, except for recognized plain-HTTP loopback endpoints. `otlp_token` is optional. `otlp_headers` is an optional **string** of comma-separated `name=value` pairs, not a TOML table. An explicit `Authorization` header wins; otherwise OTLP uses Basic authorization from that destination's `tenant_id` and `otlp_token`, falling back to its `token`. Extras inherit no endpoints, credentials, or headers from `primary` or the ambient environment.

Endpoints must be explicit HTTP(S) URLs without userinfo, query, or fragment. Recognized plain-HTTP loopback OTLP endpoints are still refused. More than three extras, unknown fields, duplicate names, or duplicate signal routes (the same effective URL and complete effective header set, including a primary route) invalidate the extras and produce diagnostics. Malformed or unreadable `forwarding.toml` disables **all extras only**, not the primary; no last-known-good extras remain active. An unreadable `config.env` disables all forwarding. File edits reload on the next ingest or status read, without a daemon restart.

`AGENTO11Y_LOCAL_FORWARD=false` (legacy `SIGIL_LOCAL_FORWARD`) stops all new forwarding work, including guard relay. The switch and capture mode are global: only exact `AGENTO11Y_CONTENT_CAPTURE_MODE=full` forwards full content to every recipient; all other modes use the existing `metadata_only` reduction.

Incoming HTTP generations go only to each recipient's Sigil HTTP `endpoint`; incoming OTLP traces and metrics go only to its `otlp_endpoint`. Configure both endpoints to receive both generation transports. The daemon does not re-record through an SDK or convert HTTP generations to OTLP, or OTLP generations to HTTP. Guards relay to `primary` only. Local history imports carry a no-forward marker that excludes **every** recipient.

Forwarding is best effort: one attempt per payload per destination, with a 10-second timeout, no retry, replay, or backfill. Each destination admits at most 8 in-flight requests and 128 MiB of input plus prepared output. The daemon has 2 shared preparation slots and allows at most 32 requests and 512 MiB across all destinations. Requests still running after a destination changes or is removed count toward the request and byte limits. Saturation drops affected copies without waiting; destinations are admitted independently. Status tracks attempted, succeeded, failed, and dropped requests per destination and signal. In-memory work can be lost on shutdown. A local acknowledgement confirms local acceptance, **not remote delivery**. Additional recipients increase network traffic, ingest costs, and memory use.

The viewer's **Settings > Cloud** controls forwarding and lists recipients before enabling full capture. Run `agento11y doctor` for destination status, counters, diagnostics, and the file path; edit extra destinations in `forwarding.toml`. Login does not list extra recipients. Full capture selected in login still applies to all recipients. Ask before enabling full capture or adding recipients. **Disconnect** turns global forwarding off and clears managed primary connection fields, but leaves extra destinations and their credentials saved. Unmanaged or inherited primary environment settings may remain too; re-enabling forwarding can reactivate saved extras and any remaining primary routes.

### Local skill analytics

Open **Analytics > Skills** in the local app to inspect retained tool calls by time range and workspace. The view counts every call marked with a nonblank skill name, including loads, resource reads, commands, and failures. It does not infer unmarked activity or reconstruct missing skill metadata in older recordings or imported history.

Skill identifiers are exact after trimming surrounding whitespace. `Team:Review`, `team:Review`, and `Review` remain separate rows. **Tools** and **Skills** overlap: a marked call appears in both. Never add their counts together. Name search filters only the table, not totals or the chart.

The **timed calls** count shows duration coverage. The p50 and p95 values use only calls with valid start and end timestamps, including zero-duration calls. Missing or inverted timestamps supply no duration sample. These are tool-call durations, not skill effectiveness, total skill runtime, or cost. Host timing can be approximate; Claude Code's transcript-based duration can include approval waits.

Select a skill row to open matching **Sessions** with the exact identifier, workspace, and time bounds. A chart segment narrows those bounds to its bucket. The start is inclusive; the end is exclusive. A retained call without a readable session can count in analytics but cannot create a session row.

Session summary tiles show generation usage within the selected period for matching sessions, not usage attributed to the skill. Session rows show lifetime cost, tokens, and duration. The token chart covers all generation usage in the exact time range and workspace, not only matching sessions. A matching call can fall inside the period while its generation falls outside, leaving a matching session with zero in-period usage.

### Local guards

For the eight bundled packs, setup steps, blocked and allowed examples, and enforcement limits, refer to [Local guard packs](../../docs/local-guards.md).
You can select packs in **Security** > **Guards**, or ask your coding agent to follow `agento11y skills show setup-local-guards`.
The daemon records each verdict without content; for where and what it keeps, refer to [Guard activity](../../docs/local-guards.md#guard-activity).

With `AGENTO11Y_GUARDS_ENABLED=true`, each host POSTs preflight and tool-call checks to the daemon. Put `guards.toml` next to `config.env` (`~/.config/agento11y/guards.toml`). A local deny always denies. `AGENTO11Y_GUARDS_FAIL_OPEN` only applies to Cloud relay failures. The daemon skips rules that cannot compile and still evaluates valid rules. An unknown `action_on_fail` is reported and treated as `deny`. An unreadable, unparsable, or empty file allows every call locally.

`reject = true` blocks when the pattern matches. `config.target = "shell_command"` evaluates the decoded command line of a shell tool instead of the JSON-escaped tool-call text. Cloud-only evaluator kinds (`llm_judge`, `heuristic`, `prompt_guard`, `json_schema`) load and never fire locally.

```toml
[[rules]]
rule_id = "block.reset"
phase = "postflight"
action_on_fail = "deny"

  [[rules.evaluators]]
  kind = "regex"
  config.target = "shell_command"
  config.reject = true
  config.patterns = ['(?i)\bgit\s+reset\s+--hard\b']
```

`agento11y doctor` reports the file path, compile errors, and how many rules can enforce locally.

Current coding-agent integrations still use regex matching.
Offline tests can use Bash parsing for unmodified Git safety, Destructive commands, Permissions, and Disk wipe packs.
Edited packs, custom regex rules, and older binaries use regex matching.
Incomplete analysis falls back to regex matching and keeps any parser-detected denial; it does not block calls by itself.
See [Enforcement limits](../../docs/local-guards.md#enforcement-limits) for coverage, limits, and the `git clean` and `fdisk` cases where parsing and regex matching disagree.

#### Replay recorded tool calls

Open **Security** > **Guard Replay** (experimental) in the local app to try packs without changing the live switches.
Choose a time range and packs, then select **Run replay**.
Inspect changed calls to compare your saved rules with the draft.

Replay runs no tools, contacts no Cloud service, and adds nothing to Guard activity.
It skips prompt checks and includes calls the host never checked. Cloud rules can still affect live calls.

You can exclude a command from a pack and replay again. Other rules can still block it.
Turning the pack off and back on removes saved exclusions.

Select **Review and apply** to check the changes, including any untested prompt rules or future Cloud forwarding.
Select **Apply and enforce** to save the reviewed draft. Replay filters don't restrict enforcement.
Pack changes apply on the next daemon check. Restart the coding agent if you enabled guards.

If results expire or saved settings change, replay before applying. Replay must evaluate at least one call.
If the daemon saves `guards.toml` but can't enable guards in `config.env`, check both settings in **Security** > **Guards** before replaying.
For coverage limits and recovery steps, refer to [Replay recorded tool calls](../../docs/local-guards.md#replay-recorded-tool-calls).

#### Test local guards offline

`agento11y guards test` evaluates saved local policy even when host guard requests are disabled. It does not execute the submitted command, contact endpoints, start a daemon, or write files. A local dry run does not predict host enforcement or Cloud decisions.

```sh
agento11y guards test 'rm -rf ~/.ssh'
agento11y guards test --json --shell bash --rules ./guards.toml 'git reset --hard'
printf '%s\n' 'echo first' 'echo second' | agento11y guards test --stdin --tool shell --agent pi
```

Flags must precede one quoted command argument. Use `--` before a command starting with a dash. Alternatively, `--stdin` reads one command through EOF, preserving newlines. Blank commands and empty tool names are errors.

Without `--rules`, the command reads `guards.toml` beside the resolved `config.env`, including the legacy `sigil` directory fallback. An explicit path bypasses configuration discovery. A missing default file or a valid file with no enforceable rules returns allow with a notice. A missing explicit file is an error. Disabled rules stay disabled; absent packs stay absent. Unchanged legacy packs receive the daemon's in-memory upgrade without changing the file.

The synthetic request is postflight, with one assistant tool call, ID `guards-test`. `--tool` defaults to `Bash`; another name still receives `{"command": ...}` arguments. Conditional rules see only `--agent`, which defaults to empty. There is no model, tags, agent version, preflight history, or system prompt. This command does not replay arbitrary host payloads.

Tests use regex matching by default. Add `--shell bash` to test Bash parsing; only `bash` is supported.
The flag does not change `--tool` or verify the host shell. Tool names other than `Bash` or `bash` still use regex matching.
For example, `agento11y guards test --shell bash --json 'git clean -n -f'` tests parsing, not live host enforcement.
Check the JSON evaluation explanations for incomplete analysis, which falls back to regex matching.

Plain output starts with `allow (local dry run)`, `deny (local dry run)`, or `error (local dry run)`. It reports the rules path, enforceable count, rule-level results, diagnostics, and any transformed input. Failed evaluations can be warnings or dropped redactions, not just denials. A response rule ID does not identify every transform that ran.

`--json` writes one deterministic document to stdout:

- `schema_version: 1` and `scope: "local"` identify the contract.
- `rules` contains `path`, `exists`, `compiled` (rule count), and `enforcing` (locally enforceable rule count).
- `request` contains `command`, `tool_name`, and `agent_name`, plus `shell` when explicitly declared.
- `response` is the engine response, or null when no evaluation completed. Its `evaluations` array preserves engine order. `transformed_input` uses SDK JSON with raw JSON tool arguments, not the HTTP protobuf encoding.
- `errors` and `notices` are arrays, including when empty.

After flags parse successfully, JSON errors also go to stdout. Stderr stays empty unless writing stdout fails. Flag-parsing errors use stderr.

| Exit | Meaning |
| --- | --- |
| `0` | Completed allow, including warnings or transforms |
| `1` | Completed deny |
| `2` | Invalid input, file-read failure, compilation diagnostics, evaluation failure, or output failure |

Errors take precedence over allow or deny. When some rules compile, their partial response accompanies compilation errors. Diagnostic JSON includes the submitted command and rewritten content. Do not use real secrets in shared test output. Run `agento11y guards test --help` for the full syntax.

### History import

The local Agent Observability app starts empty: it only has sessions captured after you installed agento11y. To backfill earlier sessions, prefer the app — a banner on the Sessions page, or Settings → History. The banner offers every agent whose history you have not imported or dismissed yet, in one import. Settings → History starts on all agents and can also pick one. Imports run in the background with live progress; you can cancel them, and a cancelled run keeps what it already imported.

You can also use the CLI. Supported agents are `agy`, `claude-code`, `codex`, `grok-build` (also `cursor`), `opencode`, and `pi`. Without an agent, `history import` discovers and selects sessions across all of them in one import; `auto` is the same. Name an agent to import only its history:

```sh
# Discover history from every supported agent, choose sessions once, then import.
agento11y history import --local

# See what would be imported. Nothing is decoded, exported, or stored.
agento11y history import claude-code --dry-run

# Import into the local store on this machine.
agento11y history import claude-code --local

# Import into Grafana Cloud, the default without --local.
agento11y history import claude-code
```

Imported sessions are thinner than live capture — host logs omit fields that live hooks see:

- **claude-code** reads `~/.claude/projects` (or `$CLAUDE_CONFIG_DIR/projects`), including subagent transcripts. Skill loads, both `Skill` tool calls and slash-command skills, are exported as tool execution spans. Other tool execution spans require live capture.
- **agy** reads Antigravity CLI transcripts. Each model invocation retains its model, token usage and tool calls. Tool execution spans require live capture.
- **pi** — reads `$PI_CODING_AGENT_DIR/sessions` (default `~/.pi/agent/sessions`). One generation per assistant turn. Missing vs live: compaction/branch-summary generations, system prompt and request controls, full tool schemas, and `git.branch`. Forks import only the fork's own turns; subagent logs are skipped.
- **grok-build** (formerly Cursor) — reads agent-transcript JSONL under `~/.grok/agent-host-daemon/projects/…/agent-transcripts/` and `~/.cursor/projects/…/agent-transcripts/`, and the older `store.db` under `~/.cursor/chats/…`. Grok Build copies the `~/.cursor` transcripts into `~/.grok` on first launch; the import reads each session once and keeps the IDs of sessions imported before the move. Missing vs live: token usage/cost (turns are marked approximate), reliable timestamps on `store.db` sessions, and tool results on transcripts. A transcript's model comes from Grok Build's session store (`~/.grok/agent-host-daemon/sessions/<id>/session.sqlite`) and is one model for the whole session; sessions whose store names none show `unknown`. Grok Build formats can change without notice.
- **opencode**: Reads `opencode*.db` under `$XDG_DATA_HOME/opencode` (default `~/.local/share/opencode`).
  `OPENCODE_DB` adds another database. Absolute values are used as-is. Relative values are resolved under the OpenCode data directory.
  History cannot recover the system prompt, host version, configured agent-name prefix, capture-time Git branch, time to first token, or separate tool spans.
  Supports OpenCode v1 and released v2 databases, but not preview versions.
  Databases with incomplete or unverified upgrades to v2 are skipped with a warning. Sessions OpenCode still marks as active are skipped, regardless of age.
  Only completed or failed assistant turns are imported. For v2, input contains only new plain-text messages, not the full context sent to the model.
  Compaction and title-generation costs are excluded, so imported costs can differ from OpenCode's totals.
  For v2, the 4 MiB limit applies to each message and its stored parts combined. Accumulated input has a separate 4 MiB limit.
  If either limit is exceeded or a part is unreadable, the importer stops that session with a warning.
  Importing both a fork and its original session counts copied turns twice. Importing turns already captured live can also count them twice.

If a previous OpenCode v2 import is missing assistant output or links to parent turns, upgrade `agento11y`.
Run `agento11y history import opencode --local --force` and select the affected sessions, including any affected child sessions.
A normal retry skips recorded turns. `--force` sends them to the local viewer again with the same generation IDs.
Do not force a repeat import into Grafana Cloud. It can count the same usage twice.

An import sends each turn as a generation and a trace span dated when the turn ran, but records no metrics. A metric point is dated when it is sent, so recording an import would count weeks of history as today's usage. Dashboards and alerts built on the `gen_ai.client.*` metrics leave imported history out; the Sessions view includes it.

Without `--since`, an import covers the last 90 days. Pass `--since 365d` (or a timestamp) to widen the window, and `--until` to bound the other end. Other useful flags: `--workspace`, `--max-sessions`, `--max-turns`, `--all`, `--yes`, `--force`. Without a terminal, pass `--all --yes` to import from a script.

Re-running an import is safe: a ledger per agent and destination under `~/.local/state/agento11y/history/ledger/` skips turns that destination already has, so an import into Grafana Cloud after one into the local viewer still sends every turn. Turns imported before this ledger existed count as already sent to every destination. If you only ever imported them into the local viewer, run `agento11y history import <agent> --no-local --force` once, right after upgrading and before any other import into Grafana Cloud, with a `--since` that reaches back to your first import (a timestamp is safest). If you only ever imported them into Grafana Cloud, `--local --force` with that `--since` sends them to the viewer. `--force` re-exports every selected turn under the same generation IDs, and Grafana Cloud stores and counts a turn it received more than about a day earlier a second time, so do not repeat it into Cloud.

## Grafana Agent Observability

Send sessions to Grafana Cloud Agent Observability. Choose **Grafana Cloud** during [`agento11y login`](#configure), or write Cloud credentials into `config.env` (see below).

### Credentials

To configure the connection without the prompt, set these in `~/.config/agento11y/config.env`:

```dotenv
AGENTO11Y_ENDPOINT=https://agento11y-prod-<region>.grafana.net
AGENTO11Y_AUTH_TENANT_ID=<instance-id>
AGENTO11Y_AUTH_TOKEN=glc_...
AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp-gateway-prod-<region>.grafana.net/otlp
```

Find these values at `https://<your-grafana>.grafana.net/a/grafana-agento11y-app/setup-coding-agent`.

### Generation transport

The shared Go CLI exports generations as OpenTelemetry (OTel) spans by default. Configure `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_ENDPOINT`) and authentication for an endpoint that supports Agent Observability generation ingestion. For HTTP export, run `agento11y login --protocol http`, or set `AGENTO11Y_PROTOCOL=http` in `config.env`.

Configurations without `AGENTO11Y_PROTOCOL` switch to OTel too. Compared with HTTP:

- With the default `metadata_only`, generations omit message and tool-definition documents, including roles. HTTP keeps a reduced structure.
- `full_with_metadata_spans` becomes `full`, so generation spans include prompts and responses.
- Without `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT`, generations go to `OTEL_EXPORTER_OTLP_ENDPOINT`, even if it was set for another collector. Launchers and `agento11y grok-build install` still offer first-run setup when that variable is set only in the shell, because a shell-only value is not a saved connection.

OTel export supports Claude Code, Codex, Copilot, Grok Build, Vibe, Antigravity, Kiro, local mode, history imports, and Claude plugin eval imports. Pi and OpenCode live plugins still use HTTP and reject explicit `otel`.

Guards, scores, and experiment APIs still need HTTP credentials.

### Content capture

The shared `agento11y` binary defaults to `metadata_only`: model, tokens, tool names, recognized skill names, timing, and cost ship to Grafana Agent Observability. In `metadata_only` mode, generation exports omit prompts, responses, and tool I/O. Cloud guards send evaluated messages and tool arguments to `AGENTO11Y_ENDPOINT` in every capture mode. To send captured content, set `AGENTO11Y_CONTENT_CAPTURE_MODE` in `~/.config/agento11y/config.env`. The shared parser accepts every SDK mode:

```dotenv
# valid values: full | no_tool_content | metadata_only | full_with_metadata_spans
AGENTO11Y_CONTENT_CAPTURE_MODE=full
```

Unknown values fall back to `metadata_only` with a warning. `default` is accepted as an alias for `metadata_only` so the shared binary matches the Go envconfig resolver rather than the JS SDK's client-level default of `no_tool_content`. The Pi (`@grafana/agento11y-pi`) and OpenCode (`@grafana/agento11y-opencode`) plugins ship their own parsers but accept the same set of values.

A plugin can only export fields the host agent passes through to it, so individual plugins may capture less than the SDK matrix shows. See [Content Capture Modes](../../docs/concepts/content-capture-modes.md) for the SDK-level behavior matrix and plugin defaults.

### Login flags

Scripts and devcontainers can pass the Cloud connection values as flags. Preferences have no flags; set them in the config file or answer the prompt.

```sh
agento11y login --endpoint https://agento11y-prod-<region>.grafana.net --tenant <instance-id> --token glc_... --otlp-endpoint https://otlp-gateway-prod-<region>.grafana.net/otlp
```

| Flag | Meaning |
|------|---------|
| `--endpoint url` | conversations API URL |
| `--tenant id` | instance ID |
| `--token value` | access-policy token with the `sigil:write` scope |
| `--token-stdin` | read the token from stdin; requires `--endpoint` and `--tenant`, or an `--env-file` that sets them |
| `--otlp-endpoint url` | OTLP endpoint for default Go generations, traces, and metrics |
| `--protocol http\|otel` | generation transport to save: `http` writes `AGENTO11Y_PROTOCOL=http` and makes the OTLP endpoint optional; `otel` deletes a saved protocol, so the OTel default applies. It wins over a block's `AGENTO11Y_PROTOCOL` |
| `--env-file path` | read an environment block from a file, or from stdin when the path is `-`, and save its settings; login names on stderr any key it does not take (see below) |
| `--no-verify` | write the file without checking the credentials |
| `--yes` | save even when the check fails |

Passing `--endpoint`, `--tenant`, and a token together skips the value prompts. Default OTel setup also requires a valid OTLP endpoint, saved or supplied with `--otlp-endpoint`. Login checks API credentials and the selected OTel destination before saving. `--yes` and `--no-verify` do not bypass required fields. If verification fails and stdin is a terminal, login asks whether to save anyway. Pass `--yes` or `--no-verify` so a script never stops there.

Keep the token out of your shell history with `--token-stdin`:

```sh
printf %s "$TOKEN" | agento11y login --endpoint https://agento11y-prod-<region>.grafana.net --tenant <instance-id> --token-stdin --otlp-endpoint https://otlp-gateway-prod-<region>.grafana.net/otlp
```

A team can share one environment block instead, as a file or through a password manager. Save the block from the setup page, then pass the file, or pipe it in with `-`:

```sh
agento11y login --env-file team.env
op document get agento11y-cloud-env | agento11y login --env-file -
```

Login takes the settings it knows from the block. The credentials and OTLP lines connect to the stack. The preferences the login form asks about (content capture, session tags, guards, and automatic tags) become the form's answers, so after a paste you see them and can change them before saving. A block cannot preset guards off, fail-open, or the guard timeout, but you can still choose any of them in the form. A block's stack URL is used unless you already chose a stack in that run. Login also saves `AGENTO11Y_PROTOCOL`, `AGENTO11Y_OTEL_AUTH_TOKEN`, `AGENTO11Y_EXPORT_TIMEOUT_MS`, `AGENTO11Y_INSECURE`, `AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE`, `OTEL_EXPORTER_OTLP_INSECURE`, `AGENTO11Y_REDACT_INPUT_MESSAGES`, `AGENTO11Y_AUTO_UPDATE`, `AGENTO11Y_ANONYMOUS_USAGE_STATS`, `AGENTO11Y_DEBUG`, `AGENTO11Y_THEME`, `AGENTO11Y_USER_ID_SOURCE`, and `AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES`, within the limits in the table below, and once the file is written it names each saved key on stderr. Login ignores the setup page's `AGENTO11Y_PROTOCOL=http` and `AGENTO11Y_AUTH_MODE=basic` lines, so they do not replace a saved choice or the OTel default. To keep HTTP, pass `--protocol http` or set `AGENTO11Y_PROTOCOL=http` in `config.env`. `AGENTO11Y_OTEL_AUTH_TOKEN` carries the export credential, so like the OTLP headers it is dropped when `--tenant`, `--token`, or `--otlp-endpoint` replaces the block's value, or when the block has no OTLP endpoint of its own. A block chooses the stack its users report to and nothing else that leaves their machines. Login skips these keys, names each one on stderr with its reason, and exits 0:

| Key | Why login skips it |
|---|---|
| `AGENTO11Y_BIN` | It is the binary the agent plugins launch. |
| `AGENTO11Y_LOCAL_WEB_DIR` | It is the directory the local app loads its web UI from. |
| `AGENTO11Y_LOCAL_ALLOWED_HOSTS` | It is the hosts the local app answers. |
| `AGENTO11Y_ANONYMOUS_USAGE_STATS_ENDPOINT`, `AGENTO11Y_CONTROL_ENDPOINT`, `AGENTO11Y_GRAFANA_URL` | They choose where usage stats and the SDKs' test-suite requests go. Those requests carry the user's service account token, and `GRAFANA_URL` is where they go when no control endpoint is set. |
| `AGENTO11Y_EXPERIMENT_URL_TEMPLATE` | It chooses the experiment links the SDKs print. |
| `AGENTO11Y_AGENT_NAME` | Guard rules and dashboards filter on it. |
| `AGENTO11Y_AGENT_VERSION`, `AGENTO11Y_COPILOT_HOOK_SURFACE` | agento11y works them out for each agent. |
| `AGENTO11Y_USER_ID` | It would give everyone who logs in with the block the same user. |
| `AGENTO11Y_AUTH_MODE` other than `basic`, `AGENTO11Y_HEADERS`, `AGENTO11Y_GUARDS_TIMEOUT_MS` | Guard checks use them, and guards fail open by default. A wrong auth mode, a header over `Authorization`, or a timeout shorter than the stack takes would make every check fail and let every tool call through while export kept working. Set them in `config.env` yourself. |
| `AGENTO11Y_REDACT_INPUT_MESSAGES=false`, `AGENTO11Y_INSECURE=true`, `AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE=true`, `OTEL_EXPORTER_OTLP_INSECURE=true`, `AGENTO11Y_GUARDS_ENABLED=false`, `AGENTO11Y_GUARDS_FAIL_OPEN=true`, `AGENTO11Y_AUTO_UPDATE=false` | They turn off secret redaction, TLS, guards, a fail-closed guard, or updates. The opposite values are saved. |
| `AGENTO11Y_ANONYMOUS_USAGE_STATS=enabled`, or another value that turns usage stats on | Usage stats go to Grafana, not the block's stack. Turning them off, or to `log`, which sends nothing, is saved. |
| `AGENTO11Y_LOCAL`, `AGENTO11Y_LOCAL_FORWARD` | Login sets them itself. |
| A name that is not upper case | Windows reads names without case. stderr names it only up to its first character outside `A-Z`, `0-9` and `_`, so a malformed line such as `AGENTO11Y_AUTH_TOKEN: glc_...` never prints the token. |
| `OTEL_SERVICE_NAME`, and any other `AGENTO11Y_` name, such as one a later release adds | Login does not save it from a block, so a shared block cannot set a setting nobody has decided on. |

A block's endpoint, OTLP endpoint and stack URL must use `https://` unless they are on this machine (`localhost`, `127.0.0.1` or `::1`). A plain `http://` endpoint elsewhere would send the block's credentials and every session in cleartext, so login stops before it saves anything; pass `--endpoint` or `--otlp-endpoint` to use one. When login changes the endpoint, the OTLP endpoint or the token, it deletes a saved `AGENTO11Y_HEADERS` and `AGENTO11Y_OTEL_AUTH_TOKEN`, which carry a copy of the old credential, unless the same run sets its own.

A block that turns guards on sends evaluated messages and tool arguments to the stack for every guard check, whatever the content capture mode. `--env-file` never prompts for a value: the block and the flags must supply the endpoint, instance ID, and token, and a setting the block does not set keeps its saved value, except that turning automatic tags off also deletes the saved names list, as answering No in the form does. A block that sets only the names list turns automatic tags on when no switch is saved, so set both automatic tag keys in a team block. A value the form would not accept stops login before anything is saved, and so does a saved names list with no supported name when the block turns automatic tags on without a list of its own. `export` prefixes and `#` comment lines are accepted, so the same file also works with `source`. A file of `op://` references must be resolved first, for example `op inject -i <file> | agento11y login --env-file -`. Flags still win over the block's values, and a file that holds only the endpoint and instance ID can be combined with `--token-stdin`. A block larger than 64 KiB is refused.

## Settings

Shared options that apply whether you use local mode or Grafana Cloud.

### Tagging sessions

Add `--tag key=value` (repeatable) before any `--` to attach tags to every generation the launched session produces. This is shorthand for setting `AGENTO11Y_TAGS`; flag tags merge onto (and override) any `AGENTO11Y_TAGS` already in the environment.

```sh
agento11y claude --tag project=hackathon --tag team=ai
# forward args to the underlying CLI after `--`
agento11y claude --tag project=hackathon -- --resume
```

The same flag works for every launcher (`claude`, `codex`, `copilot`, `opencode`, `pi`, `vibe`) and combines with `--local`.

#### Automatic tags

`AGENTO11Y_AUTO_CODING_AGENT_TAGS` resolves the session's user, repository, and branch and attaches them as client tags, which are the tags that also become OTel metric labels. Use it to break usage and cost down by person, repository, or branch. The switch is off by default, and on its own it enables every name:

```dotenv
# ~/.config/agento11y/config.env
AGENTO11Y_AUTO_CODING_AGENT_TAGS=true
# Optional: narrow it to some of the names. Defaults to all of them.
AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo
```

| Name | Tag key | Resolved from |
| --- | --- | --- |
| `user` | `user` | `AGENTO11Y_USER_ID`, then the identity the host agent knows. Without either, no `user` tag is attached |
| `repo` | `repo` | `owner/name` of the checkout's `origin` remote, or the checkout directory name |
| `branch` | `git.branch` | Branch checked out in the session's directory |

A key already set in `AGENTO11Y_TAGS` wins, an unresolved value leaves its key off, and an unsupported name is logged and skipped. The allowlist does nothing while the switch is off. Because these are client tags, they arrive in Prometheus as `agento11y_tag_user`, `agento11y_tag_repo`, and `agento11y_tag_git_branch`.

With both `repo` and `branch` enabled, Claude Code, Codex and Grok Build generations also carry a per-generation `git.pushes` tag. It lists the branches that generation's shell commands pushed, wherever the checkout is, as space-separated `owner/name:branch@sha` values. The commit after the `@` is empty when only the push output names the branch, or when the push may still have been running, as with a background command. Split a value at its first `:` and its last `@`, because a branch name can contain `@`. Agent Observability uses it to match a session to its pull requests. The local viewer's Branches and Merge status cards count the session toward the branches it pushed rather than its working directory's branch, and use the pushed commit to tell a merged branch that was deleted from a closed one. It is not a client tag, so it never becomes a metric label. The Claude Code hook reads the pushed checkouts from files when the turn ends, and the Codex and Grok Build hooks as each command finishes, following each push's refspec. A Grok Build call without its own `cwd` is read only from an absolute `cd` in the command or from the push output. Dry runs and pushes that delete branches or send tags are not listed. `agento11y history import` reads the recorded push output instead, for Claude Code and Codex. Grok Build transcripts keep no tool output, so imported Grok Build sessions carry no `git.pushes`.

`agento11y login` asks the same question. Choose On under "Automatic tags" and it opens a checklist of the three values, ticked to match the saved allowlist. A first run ticks all three. Login then writes the switch and the allowlist for you. Choosing Off sets the switch to false and deletes the allowlist.

The setting works whether the session starts through `agento11y <agent>` or through the host agent directly: the installed hooks read it when they build their client.

Before enabling it, read the cardinality and personal-data notes in [Tags and Metadata](../../docs/concepts/tags-and-metadata.md#cardinality-and-personal-data). The `user` value is commonly an email address, and it is kept for the metric retention period. Run `agento11y doctor` to see the exact values first.

### Config file

All integrations read `~/.config/agento11y/config.env`. If you only have the old `~/.config/sigil/config.env`, that file is read and updated instead.

The stack is saved as `AGENTO11Y_STACK_URL`. It is used only to build links; the ingest endpoint is a different host. Login never saves the stack as `AGENTO11Y_ENDPOINT`.

Cloud credentials in this file are documented under [Grafana Agent Observability](#grafana-agent-observability).

`AGENTO11Y_EXPORT_TIMEOUT_MS` bounds each generation export request. It defaults to `30000` milliseconds and accepts base-10 integers from `1` through `2147483647`.

### Noninteractive agent setup

After writing the current user's `config.env`, a script can register an agent integration without launching the host or opening the credential prompt:

```sh
agento11y copilot install --json
agento11y opencode install --json
agento11y pi install --json
```

Each command prints one secret-free result with `installed`, `already_installed`, `missing_host`, or `error`. OpenCode reports `error` and changes nothing for a release outside 1.3.13 to 1.x or 2.0.22 to 2.x. Copilot writes its shared user hook file and does not require the Copilot CLI on `PATH`; that file is also read by Copilot Chat in VS Code. OpenCode and pi require their respective CLI to be on the current user's `PATH`; `missing_host` is a successful deferral, so a later run can configure a host installed after the script.

Claude Code provides the same command as `agento11y claude install --json`, and the ChatGPT desktop app as `agento11y chatgpt install --json`, which reports `missing_host` when `/Applications/ChatGPT.app` is absent. A new ChatGPT install still needs its hooks trusted once in the app. Google Antigravity provides `agento11y agy install --json`, which reports `missing_host` when neither the `agy` CLI nor an Antigravity data directory is found.

#### Fleet reconciliation

For MDM, configuration management, and other unattended rollout tools, reconcile those installers in one shot and receive one JSON result per agent:

```sh
agento11y agents reconcile --agents all --json
```

`all` includes every noninteractive installer registered in the installed binary, including an agent added by a future release. To target a fixed allowlist, pass names instead: `--agents claude,cursor`. The command never launches a coding agent or opens a login prompt. Its receipt reports `installed`, `already_installed`, `missing_host`, or a per-agent descriptive error; it exits non-zero only when an installer fails. This command contains no MDM-vendor, credential, or device-policy assumptions.

### Auto-update

`agento11y claude`, `agento11y codex`, and `agento11y opencode` refresh the installed host plugin automatically. Set `AGENTO11Y_AUTO_UPDATE=false` to opt out. On OpenCode 2, `agento11y opencode` does not refresh the plugin, because `opencode plugin update` starts or contacts OpenCode's background service. Run `opencode plugin update @grafana/agento11y-opencode` yourself.

`AGENTO11Y_AUTO_UPDATE` does not apply to the other launchers. `agento11y copilot` rewrites its own `agento11y.json` hooks file, and `agento11y vibe` re-upserts its three entries into vibe's `hooks.toml`, so both always point at the installed binary. `agento11y pi` leaves upgrades to pi's own installer.

### Usage statistics

Versioned builds of `agento11y` report statistics about their own use to Grafana: which subcommand ran (`doctor`, `skills show`), flag **names**, the agent, a skill name, outcome, exit code, duration, version, OS, architecture, whether the run was interactive or in CI, and a random per-installation ID. Local development builds do not send usage statistics. Each field is matched against a fixed list in the binary, so anything it does not recognise becomes `unknown`. Never argument or flag values, endpoints, tenant IDs, tokens, tags, user IDs, hostnames, file paths, or error messages. Hooks are never reported, so nothing is sent while a session runs.

Captured sessions are a separate path: they go to your own stack or stay on your machine.

Opt out with either of these, in the environment or in `config.env`. An unrecognised value also disables reporting.

```sh
AGENTO11Y_ANONYMOUS_USAGE_STATS=disabled
DO_NOT_TRACK=1
```

`AGENTO11Y_ANONYMOUS_USAGE_STATS=log` prints the event to stderr and sends nothing. The ID is a random UUID at `$XDG_STATE_HOME/agento11y/install-id`; deleting it resets it.

## Troubleshooting

`agento11y help` (or `--help`, or `-h`) prints the full command list on stdout and exits 0. An unknown subcommand, or a command given the wrong number of arguments, prints a one-line usage form on stderr and exits 2.

Run `agento11y doctor` first. It's a read-only diagnostic that reports both export pipelines, config, and installed host-agent plugins in one place. It sends a lightweight request to each endpoint and reports the HTTP status, so a wrong endpoint or a token missing a scope shows up as a broken pipeline:

```sh
agento11y doctor
```

With the default OTel transport, generations and traces share the OTLP trace route.

- Conversations use OTLP by default. With explicit HTTP or Pi/OpenCode live capture, they use `AGENTO11Y_ENDPOINT` and API credentials (`sigil:write`).
- Analytics uses `AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT` (or `OTEL_EXPORTER_OTLP_ENDPOINT`). Cloud OTLP credentials need `metrics:write` and `traces:write`.

Doctor checks the selected transport and destination. A successful probe does not confirm storage in Agent Observability.

With HTTP capture, conversations can arrive while analytics stays empty. Check the OTLP endpoint and metrics/traces scopes.

Plain `agento11y doctor` exits 1 when a configured pipeline or the config is broken. With nothing configured, it warns, names `agento11y login`, and exits 0.
For onboarding checks and unattended rollout, `--require-cloud` also fails
local-only capture and requires a complete, healthy Cloud connection:

```sh
agento11y doctor --require-cloud
```

A 403 means the token is missing a write scope. A 401 means the endpoint refused the credentials without saying why: the token may be invalid or expired, or `AGENTO11Y_AUTH_TENANT_ID` may be wrong.

For support, capture the machine-readable report — it never includes the auth token value:

```sh
agento11y doctor --json
```

If you need lower-level detail, hooks always exit 0, so problems only show up in the debug log. Set `AGENTO11Y_DEBUG=true` in `~/.config/agento11y/config.env` and tail `~/.local/state/agento11y/logs/agento11y.log`. Installs that still have the pre-rename `~/.local/state/sigil` directory keep using it (with the new `agento11y.log` file name) until it is removed.

## Further reading

This page is the setup guide for the `agento11y` CLI. Product docs: [Instrument coding agents](https://grafana.com/docs/grafana-cloud/machine-learning/agent-observability/guides/instrument-coding-agents/).
