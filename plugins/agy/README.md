# Google Antigravity CLI

Run `agento11y agy` from the root of the workspace you want to observe. The launcher adds a hook group to `.agents/hooks.json` and starts the `agy` executable on your PATH. Arguments after `--` go to Antigravity.

```sh
agento11y agy
agento11y agy --local
agento11y agy -- --print 'Summarise this project'
```

Use `agento11y agy install --json` to configure capture without starting a session. Once installed, the hooks also run when you start `agy` directly in that workspace. Antigravity must trust the workspace and allow hooks. Run `agento11y doctor` there to check the installation, or `agento11y agy uninstall` to remove the group. Both install and uninstall preserve other hook groups. Install points the group at the current binary after you move it or switch from `sigil`. A group you have edited is left alone.

## Captured data

The Stop hook reads the current turn from the transcript supplied by the CLI. Each model invocation becomes one generation under Antigravity's conversation ID. This includes the model name, fresh and cached input tokens, output tokens and tool calls. The reported input total includes cache reads. PostToolUse links tool results and execution spans to the host's tool call IDs. Tool timing runs from the transcript step timestamp to receipt of the completion hook.

The default `metadata_only` mode records usage and tool names. Use `no_tool_content` for prompts and replies, `full` to include tool arguments and results, or `full_with_metadata_spans` to keep content off auxiliary spans. Shared redaction and tag settings apply. The adapter keeps an export checkpoint and pending tool identifiers in the agento11y state directory. Antigravity owns the transcript.

## Prompt and tool guards

Set `AGENTO11Y_GUARDS_ENABLED=true` to evaluate the first PreInvocation of each user turn and every PreToolUse. Cloud guard evaluation sends the submitted prompt or tool arguments even in metadata-only capture mode. Local mode uses the receiver's guard rules and relay settings.

A prompt denial stops the turn before the model runs. A tool denial stops that tool call. On a pass, the hook writes nothing and leaves Antigravity to apply its own permissions. For a tool rewrite, the hook returns the changed arguments with Antigravity's `ask` decision. A transform that removes a top-level argument is blocked because Antigravity shallow-merges replacements. A prompt rewrite is also blocked because Antigravity cannot replace the submitted prompt. Warnings let the turn proceed.

Guards use the shared timeout and fail-open settings. For shell guard rules, Antigravity's `run_command.CommandLine` is evaluated as `command`. The adapter restores the native field name before returning a rewrite.

## Import earlier CLI sessions

```sh
agento11y history import agy --dry-run
agento11y history import agy --local
```

The importer reads the full JSONL transcript under each conversation in `~/.gemini/antigravity-cli/brain`. Preview shows session IDs, activity, sizes and invocation counts. Backfill includes submitted prompt text when recoverable, model replies, tool calls and reported usage. Completion times are approximate. Tool results and execution spans require live hook IDs. The importer skips previously imported invocations and live exports recorded for the same destination. A destination can only recognise live exports for which this version recorded a receipt.

Tested with Google Antigravity CLI 1.5.21 on Linux. This integration covers the CLI.
