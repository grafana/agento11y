# Google Antigravity

Run `agento11y agy` from the workspace you want to observe with the Antigravity CLI. The launcher adds a hook group to `.agents/hooks.json` and starts the `agy` executable on your PATH. Arguments after `--` go to the CLI. If the hook group cannot be written, the launcher prints the error and starts `agy` without capture.

```sh
agento11y agy
agento11y agy --local
agento11y agy -- --print 'Summarise this project'
```

Use `agento11y agy install --json` to configure the workspace without launching the CLI. The hooks also run when you start `agy` directly in that workspace. Run `agento11y agy uninstall` to remove them from that workspace.

## Desktop app

The desktop app has no launcher. Run this command once to add a hook group to your personal Antigravity configuration in `~/.gemini/config/hooks.json`:

```sh
agento11y agy-desktop install
```

The desktop hooks apply to new turns in the app, including conversations outside a project. If the app was open during installation, reopen it to load the hooks. The command needs the app's data directory, `~/.gemini/antigravity`, which the app creates when it first runs. Without it, `agento11y agy-desktop install --json` reports `missing_host` and changes nothing. Run `agento11y agy-desktop uninstall` to remove the group.

The workspace and desktop commands are independent. `agento11y agy install` and `agento11y agy uninstall` never change the desktop configuration, and the `agy-desktop` commands never change a workspace. Both preserve unrelated and customized hook groups. Antigravity's workspace trust and hook settings still apply. Run `agento11y doctor` from a workspace to check the CLI and desktop hook registrations.

For full conversation capture in Grafana Cloud, select **Full** when you run `agento11y login` or set `AGENTO11Y_CONTENT_CAPTURE_MODE=full` in the saved agento11y configuration. Both clients use that configuration. If you use the local receiver, enable Cloud forwarding to send a copy. In Grafana Cloud, open **Agent > Conversations** and filter by agent `agy`. The `agy.surface` tag identifies `cli` and `desktop` generations.

The Antigravity IDE also runs workspace hooks, but its sessions are not captured. The hooks ignore events whose data is under `~/.gemini/antigravity-ide`.

## Captured data

The Stop hook reads the transcript supplied by Antigravity and exports the model invocations after the adapter's export checkpoint. If one Stop fails or does not run, the next Stop exports the invocations it missed. For a conversation without a checkpoint, the hook exports only the current turn. Each model invocation becomes one generation under Antigravity's conversation ID. This includes the model name, fresh and cached input tokens, output tokens and tool calls. The reported input total includes cache reads. PostToolUse links tool results and execution spans to the host's tool call IDs. Tool timing runs from the transcript step timestamp to receipt of the completion hook.

The default `metadata_only` mode records usage and tool names. Use `no_tool_content` for prompts and replies, `full` to include tool arguments and results, or `full_with_metadata_spans` to keep content off auxiliary spans. Shared redaction and tag settings apply. The adapter keeps an export checkpoint and pending tool identifiers in the agento11y state directory. Antigravity owns the transcript.

## Prompt and tool guards

Set `AGENTO11Y_GUARDS_ENABLED=true` to evaluate the first PreInvocation of each user turn and every PreToolUse. The guards are part of the workspace hook group. They apply to every Antigravity client that runs those hooks, including the desktop app and the IDE in a configured workspace. The desktop hook group has no guards, so desktop conversations outside a configured workspace are not checked. Cloud guard evaluation sends the submitted prompt or tool arguments even in metadata-only capture mode. Local mode uses the receiver's guard rules and relay settings.

A prompt denial stops the turn before the model runs. A tool denial stops that tool call. On a pass, the hook writes nothing and leaves Antigravity to apply its own permissions. For a tool rewrite, the hook returns the changed arguments with Antigravity's `ask` decision. A transform that removes a top-level argument is blocked because Antigravity shallow-merges replacements. A prompt rewrite is also blocked because Antigravity cannot replace the submitted prompt. Warnings let the turn proceed.

Guards use the shared timeout and fail-open settings. For shell guard rules, Antigravity's `run_command.CommandLine` is evaluated as `command`. The adapter restores the native field name before returning a rewrite.

## Import earlier CLI sessions

```sh
agento11y history import agy --dry-run
agento11y history import agy --local
```

The importer reads the full JSONL transcript under each conversation in `~/.gemini/antigravity-cli/brain`. Preview shows session IDs, activity, sizes and invocation counts. Backfill includes submitted prompt text when recoverable, model replies, tool calls and reported usage. Completion times are approximate. Tool results and execution spans require live hook IDs. The importer skips previously imported invocations and live exports recorded for the same destination. A destination can only recognise live exports for which this version recorded a receipt.

History import applies to the CLI.
