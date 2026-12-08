# Google Antigravity

Run `agento11y agy` to configure capture and start the `agy` executable on your PATH. Arguments after `--` go to the CLI. If the hooks cannot be written, the launcher prints the error and starts `agy` without capture.

```sh
agento11y agy
agento11y agy --local
agento11y agy -- --print 'Summarise this project'
```

The launcher adds one hook group to the global Antigravity configuration, `~/.gemini/config/hooks.json`. The Antigravity CLI and the desktop app both load that file, so the group captures CLI sessions in every directory and desktop conversations, including those outside a project. This works like the user-scope plugin that Claude Code's CLI and desktop app share. If the desktop app was open during installation, reopen it to load the hooks.

Use `agento11y agy install --json` to configure capture without launching the CLI, for example when you only use the desktop app. It reports `missing_host` and changes nothing when `agy` is not on your PATH and neither `~/.gemini/antigravity` nor `~/.gemini/antigravity-cli` exists. Run `agento11y agy uninstall` to remove the group. Install and uninstall preserve unrelated and customized hook groups. Antigravity's workspace trust and hook settings still apply. Run `agento11y doctor` to check the registration.

Earlier releases added the group to each workspace's `.agents/hooks.json`. Existing workspace hooks keep capturing and evaluating guards while a running client reloads its configuration. If both groups run, capture uses one export checkpoint and guard deliveries with matching event identities share one evaluation. `agento11y agy uninstall` also removes the legacy group from the current workspace.

For full conversation capture in Grafana Cloud, select **Full** when you run `agento11y login` or set `AGENTO11Y_CONTENT_CAPTURE_MODE=full` in the saved agento11y configuration. Both clients use that configuration. If you use the local receiver, enable Cloud forwarding to send a copy. In Grafana Cloud, open **Agent > Conversations** and filter by agent `agy`. The `agy.surface` tag identifies `cli` and `desktop` generations.

The Antigravity IDE is not captured. The hooks ignore capture events whose data is under `~/.gemini/antigravity-ide`.

## Captured data

The Stop hook reads the transcript supplied by Antigravity and exports the model invocations after the adapter's export checkpoint. If one Stop fails or does not run, the next Stop exports the invocations it missed. For a conversation without a checkpoint, the hook exports only the current turn. Each model invocation becomes one generation under Antigravity's conversation ID. This includes the model name, fresh and cached input tokens, output tokens and tool calls. The reported input total includes cache reads. PostToolUse links tool results and execution spans to the host's tool call IDs. Tool timing runs from the transcript step timestamp to receipt of the completion hook.

The default `metadata_only` mode records usage and tool names. Use `no_tool_content` for prompts and replies, `full` to include tool arguments and results, or `full_with_metadata_spans` to keep content off auxiliary spans. Shared redaction and tag settings apply. The adapter keeps an export checkpoint and pending tool identifiers in the agento11y state directory. Antigravity owns the transcript.

## Prompt and tool guards

Set `AGENTO11Y_GUARDS_ENABLED=true` to evaluate the first PreInvocation of each user turn and every PreToolUse. The guards are part of the global hook group, so they apply to the CLI and the desktop app in every directory, and to any other Antigravity client that runs the group. Cloud guard evaluation sends the submitted prompt or tool arguments even in metadata-only capture mode. Local mode uses the receiver's guard rules and relay settings.

A prompt denial stops the turn before the model runs. A tool denial stops that tool call. On a pass, the hook writes nothing and leaves Antigravity to apply its own permissions. For a tool rewrite, the hook returns the changed arguments with Antigravity's `ask` decision. A transform that removes a top-level argument is blocked because Antigravity shallow-merges replacements. A prompt rewrite is also blocked because Antigravity cannot replace the submitted prompt. Warnings let the turn proceed.

Guards use the shared timeout and fail-open settings. For shell guard rules, Antigravity's `run_command.CommandLine` is evaluated as `command`. The adapter restores the native field name before returning a rewrite.

## Import earlier CLI sessions

```sh
agento11y history import agy --dry-run
agento11y history import agy --local
```

The importer reads the full JSONL transcript under each conversation in `~/.gemini/antigravity-cli/brain`. Preview shows session IDs, activity, sizes and invocation counts. Backfill includes submitted prompt text when recoverable, model replies, tool calls and reported usage. Completion times are approximate. Tool results and execution spans require live hook IDs. The importer skips previously imported invocations and live exports recorded for the same destination. A destination can only recognise live exports for which this version recorded a receipt.

History import applies to the CLI.
