# Google Antigravity CLI

Run `agento11y agy` from the root of the workspace you want to observe. The launcher adds a hook group to `.agents/hooks.json` and starts the `agy` executable on your PATH. Arguments after `--` go to Antigravity.

```sh
agento11y agy
agento11y agy --local
agento11y agy -- --print 'Summarise this project'
```

Use `agento11y agy install --json` to configure capture without starting a session. Once installed, the hooks also run when you start `agy` directly in that workspace. Antigravity must trust the workspace and allow hooks. Run `agento11y doctor` there to check the installation, or `agento11y agy uninstall` to remove the group. Both install and uninstall preserve other hook groups. If you move the binary, remove the group with the original binary before reinstalling.

## Captured data

The Stop hook reads the current turn from the transcript supplied by the CLI. Each model invocation becomes one generation under Antigravity's conversation ID. This includes the model name, fresh and cached input tokens, output tokens and tool calls. The reported input total includes cache reads. PostToolUse links tool results and execution spans to the host's tool call IDs. Tool timing runs from the transcript step timestamp to receipt of the completion hook.

The default `metadata_only` mode records usage and tool names. Use `no_tool_content` for prompts and replies, `full` to include tool arguments and results, or `full_with_metadata_spans` to keep content off auxiliary spans. Shared redaction and tag settings apply. The adapter keeps an export checkpoint and pending tool identifiers in the agento11y state directory. Antigravity owns the transcript.

Tested with Antigravity CLI 1.5.20. Capture covers live CLI sessions. Historical import, IDE capture and guards are outside this integration.
