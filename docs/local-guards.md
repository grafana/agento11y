# Local guard packs

Local guard packs check coding-agent prompts and tool calls before they run.
Seven packs deny matching requests; **Secret redaction** rewrites matching secret values in tool arguments.
Use this guide to choose packs and understand their limits.

These checks apply only to calls that your coding agent submits to the local agento11y daemon.
They do not protect other terminal commands, inspect programs that a command launches, or replace an operating-system sandbox.
Local mode requires macOS or Linux.

## Set up packs

For agent-assisted setup, paste this into your coding agent:

```text
Run `agento11y skills show setup-local-guards` and follow it to help me choose, configure, and test local guard packs.
```

Before enabling guards, check whether the session forwards to Cloud.
Guard requests include evaluated content even when generation capture is `metadata_only`.
Local-only mode avoids that relay, but local mode still stores full session content on this machine.

Back up a hand-edited `guards.toml` before changing packs.
Pack updates preserve custom rules but remove TOML comments and formatting.

To try packs before you save them, [replay recorded tool calls](#replay-recorded-tool-calls).
To change packs immediately, follow these steps:

1. Run `agento11y local open` to open the local app.
1. Open **Security** > **Guards**, then turn on **Enable guards**.
1. Turn on each pack you want. Use **view** beside a pack to inspect its examples or secret formats.
1. Start a fresh agent session through local mode, for example `agento11y claude --local` or `agento11y pi --local`.
1. Test the saved rules with the [offline checks](#test-without-running-a-dangerous-command).

Opening the local app alone does not route an agent through it.
The agent needs its agento11y integration, guards enabled, and a local destination.
For Codex, open `/hooks` inside the agent and trust the agento11y hooks after installation.
For hook installation and saved local destinations, refer to [Coding agent observability](../plugins/agento11y/README.md#local-mode).
A Cloud-only session does not evaluate this machine's `guards.toml`.

The switches save immediately.
The main switch saves `AGENTO11Y_GUARDS_ENABLED` in `config.env`; pack switches save rules in `guards.toml` beside it.
The usual path is `~/.config/agento11y/guards.toml`, but configuration discovery can select another directory.
Use the path displayed in the app rather than assuming the default.

Enabling guards does not select any packs for you.
Turning off the main switch removes all known pack rules, so turning it back on does not restore your selection.
Custom rules remain and still apply to requests from agents that have not picked up the disabled setting.
If the rules file cannot be parsed, disabling guards leaves that file unchanged.

Restart the coding agent after changing guard enablement or its destination.
Changes to pack rules take effect on the daemon's next check without a daemon restart.

## Replay recorded tool calls

Use **Guard Replay** (experimental) to check which recorded calls your proposed rules would block, redact, or allow.
A replay runs no tools, contacts no Cloud service, and changes neither your settings nor [Guard activity](#guard-activity).
Replay masks known secrets in previews even if you leave **Secret redaction** off.

To compare a draft with your saved configuration, follow these steps:

1. Run `agento11y local open`.
1. Open **Security** > **Guard Replay**.
   To add one inactive pack to the draft, select **Try in Guard Replay** beside that pack instead.
1. Choose 7, 30 (default), or 90 days. Use **Projects** and **Coding agents** to narrow the comparison.
1. Select the packs to try under **Proposed configuration**.
   If guards are off, selecting a pack previews enabling guards, including existing rules. The live switch stays off.
1. Select **Run replay**.
1. Inspect a call under **Calls with a different decision** to compare both decisions and find the matching rule.
   When available, select **Open conversation** to check what the agent was trying to do.

### Interpret the comparison

Replay compares your saved settings (**Current**) with the draft (**Proposed**) on the same calls from local session history.
The results can differ from live verdicts. Replay includes calls the host never submitted to guards.
With **Guards off**, calls from newly launched agents pass through unchecked.

- **Blocked** means the local rules ask the host to stop the call.
- **Redacted** means the local rules return rewritten arguments. The host might still use the original arguments.
- **Allowed** means the local rules neither block nor rewrite the call.
- **Could not evaluate** counts calls that Replay couldn't compare reliably. Some hosts omit, mask, or truncate arguments or leave out context a rule needs.

Replay skips prompt checks, including **High-risk prompt triage**.
Cloud rules can still affect live calls, but Replay doesn't test them.

Check newly allowed calls as well as newly blocked ones.
The blocked total stays the same if the draft allows one previously blocked call and blocks one previously allowed call.

### Exclude a command from a pack

Expand the command list for **Git safety**, **Destructive commands**, **Permissions**, or **Disk wipe**.
For example, clear **git push --force, -f** under **Git safety** to exclude both spellings.
The pack still checks `git push +<ref>`.

You can also select **Allow git push --force, -f in proposed config** when you inspect a block for that command.
The exclusion applies to all matching calls in that pack. Other rules can still block the same call.

Command counts can overlap and include excluded commands.
Select **Run replay** again to check which decisions change.

After you apply the draft, **Security** > **Guards** lists the exclusions saved in `guards.toml`.
Clearing every command turns the pack off.
Selecting all commands or turning the pack off and back on restores the shipped pack without exclusions.

Replay treats hand-edited packs it doesn't recognize as read-only.

### Apply a draft

Replay filters don't limit enforcement to the projects, agents, or dates you selected.
You can review stale results, but you need a current replay of the exact draft to apply it.
Replay must evaluate at least one call. You can apply the change even if no recorded decisions change.

To save the reviewed changes, follow these steps:

1. Select **Review and apply**.
1. Check the pack changes, exclusions, calls Replay couldn't evaluate, and affected sessions.
   Back up a hand-edited `guards.toml` first. Saving pack changes removes comments and formatting.
1. If guards are off, confirm that you want to enable them and activate any existing rules.
1. If enabling guards starts forwarding live checks to Cloud, confirm that you want to send the evaluated content.
   For checks that local rules allow, this includes messages and tool arguments even with `metadata_only` capture.
1. Confirm any changes to prompt checks that Replay couldn't test.
1. Select **Apply and enforce** to save the changes, or **Cancel** to leave both files unchanged.

The daemon uses saved pack changes on its next check. If you enabled guards, restart the coding agent.
To turn guards off, use **Security** > **Guards**. This removes all known packs.

### Recover from a failed replay or save

- If you see **Preparing recorded calls**, you can edit guard packs while you wait. The viewer checks progress automatically and keeps your edits and time range.
- If low disk space stops preparation, free up disk space and run `agento11y local restart`. The daemon resumes from the last checkpoint. Reload Guard Replay and repeat your edits.
- If the scan reaches a limit, shorten the time range or select fewer projects or agents. Replay accepts up to 250,000 calls, reads up to 512 MiB, and keeps up to 32 MiB of results. Each scan has a one-minute deadline.
- If no calls qualify or Replay can't evaluate any, widen the range or clear filters. You can also [test saved rules offline](#test-without-running-a-dangerous-command).
- If you edit the draft, change the scope, or get a warning that recorded calls changed, run the comparison again.
- If results expire, run the comparison again. The daemon keeps masked results in memory for up to 10 minutes of inactivity.
- If saved rules, guard enablement, or forwarding settings change, reload the starting configuration, repeat your edits, and replay before applying.
- If the daemon saves `guards.toml` but can't update `config.env`, the rules are on disk and guards remain off.
  Check the packs and **Enable guards** in **Security** > **Guards**. Don't resubmit the old draft.
  After fixing the write error, use **Preview enabling guards** to replay the remaining change.

## Choose packs

Examples describe each unmodified pack on its own.
Another pack, a custom rule, or Cloud policy can change the final result.
Treat an allowed example as a matching limit, not a recommendation to run it.

### Secret redaction

This pack replaces recognized API keys, tokens, and private keys in tool arguments with redaction placeholders.
It allows the call unless another rule denies it.
It uses the shared [secret-pattern table](../redaction/README.md); **view** lists the formats included in your installed binary.
An unrecognized password or token can pass unchanged.

Hosts that apply transforms pass the rewritten arguments to the tool, which can break commands that need the original secret.
The Copilot integration applies argument rewrites in Copilot CLI, but drops them in Copilot Chat in VS Code and on unidentified surfaces.
Do not rely on this pack to redact arguments before tool execution on those surfaces.
The pack runs during the tool-call check, called `postflight` in the rules format; that check happens before tool execution.
It does not scrub existing files, earlier transcripts, or arbitrary tool results.

### File safety

The pack matches tool names and argument text, not filesystem access.
For example, it denies `cat .env`, `cat .env.local`, and recognized read, write, edit, or patch calls referencing those names.
In a shell command it judges the words the shell runs, so a commit message that mentions `.env` is allowed.
It allows `cat .envrc`, `cat .environment`, and `cat config.env` when no other rule blocks them.
A file named `.env.example` also matches, even if it contains no secrets.
Other filenames containing secrets are outside this pack's scope.

A different tool name, a symlink, or a program that opens a file internally can avoid these checks.
The pack does not resolve paths or inspect file contents.

### Git safety

The pack denies these command forms, including supported option-order and quoting variations, even for intentional cleanup:

- `git reset --hard`
- `git push --force` and `git push -f`
- `git clean -f`, unless the same option cluster carries `-n`, a dry run, as `git clean -nfd` does
- `git push` with a `+` refspec, such as `git push origin +main`
- `git checkout --`, `git checkout .` and other whole-tree pathspecs (`./`, `./*`, `*`, `:/`)
- `git checkout -f` or `--force`, and `git switch -f`, `--force` or `--discard-changes`
- `git restore` of a path into the working tree, unless `--staged` is its only mode, including paths read from stdin (`xargs git restore`, `--pathspec-from-file -`)
- `git stash drop` and `git stash clear`
- `git branch -D`

Each form is denied with git's global options before the command, such as `git -P` or `git -C dir`, and with the option abbreviations git accepts, such as `git reset --ha` or `git clean --fo`.
It allows `git push --force-with-lease`, `git push --force-if-includes`, ordinary pushes, `git restore --staged`, and `git checkout` of a branch.
`git checkout <path>` and `git checkout <commit> <path>...` are allowed, since a path cannot be told from a branch name; only whole-tree pathspecs and `--` are denied.
A git config change that turns a safety off, such as `git -c clean.requireForce=false clean`, is not checked.
Other commands that rewrite history, such as rebase, are outside this pack's list.

Every shell pack reads a command the way the shell does. It splits the command where the shell splits commands (`;`, `&&`, `||`, `|`, `&`, newlines, `( )`, `{ }`), removes quotes and backslashes, decodes `$'...'` escapes, drops redirections such as `2>&1`, and matches a command's name after any unquoted separator, so a wrapper in front of it (`sudo`, `pkexec`, `ssh host`, `docker exec c`, or one the packs have never heard of) does not hide it, while quoted text, such as a commit message that mentions `git reset --hard`, is not matched. A command named as an unquoted argument, as in `echo rm -rf /`, is judged too.
So `git "reset" --hard`, `cd repo && git reset --hard`, `2>&1 git reset --hard` and `sudo rm -rf /` are denied, while a quoted commit message, a quoted `echo` argument, a comment or a heredoc body that only mentions a blocked command is allowed. A newline ends what can stand in front of a name, so a heredoc body is not matched unless a shell reads it, as in `bash <<EOF`; a heredoc piped into a shell (`cat <<EOF | sh`) is not seen.
The code the shell runs from text is read as commands too: `$(...)` and backticks, also in the body of a heredoc whose delimiter is unquoted (`<<EOF`, which the shell expands), `sh -c` and `bash -c` after options such as `-o pipefail`, `su -c`, `env -S`, `script -c`, `eval`, `watch`, `trap`, `find -exec`, and a heredoc fed to a shell.
Code inside code is read three levels deep, and code at the last level is judged as written.
A shell command longer than 64 KiB is not read; a rule on it fails, so a pack denies it.
A command built when it runs gets past every pack: a variable (`g=git; $g reset --hard`), a git or shell alias, a script file, or text piped into a shell, as in `echo "..." | bash`.

### Destructive commands

The pack denies `rm -rf`, `rm -fr`, separate flags such as `rm -r -f`, and long forms such as `rm --recursive --force`.
The target does not matter: deleting a temporary build directory matches too.

It allows `rm -r`, `rm -f`, and plain `rm` because they do not combine recursive and force options.
Deletion through another program is outside this pack's list.

### Permissions

The pack checks recursive `chmod`/`chown`, and `chmod 777`, targeting `/`, `~`, or `$HOME`.
It denies examples such as `chmod -R 755 /`, `chown -R root ~`, and `chmod 777 "$HOME"`.
It recognizes selected root and home spellings, including `${HOME}`, trailing slashes, `~/.` and `$HOME/.`, and some glob forms.

It allows `chmod -R 755 /tmp`, `chmod -R 755 "$HOME/project"`, and `chmod 755 /`.
It does not expand arbitrary variables or resolve a literal home path such as `/Users/alex` to `$HOME`.

### Disk wipe

The pack denies `dd` writing to a disk device, such as `dd if=/dev/zero of=/dev/sda`, `of=/dev/nvme0n1` or `of=/dev/disk2`, including supported quoting variations for `of=`.
It allows `dd if=/dev/sda of=/tmp/image` and `dd if=/dev/zero of=/tmp/image`, and writes to devices that are not disks, such as `of=/dev/null` or `of=/dev/stdout`.

The other patterns match `mkfs`, `mkfs.*`, and `wipefs`, and `fdisk` and `parted` unless they only list: `fdisk -l`, `parted -l` and `parted /dev/sda print` are allowed, while `fdisk /dev/sdb`, `parted /dev/sdb` and `parted -s /dev/sdb mklabel gpt` are denied.
It does not see a write to a device through other tools, such as `cat disk.img > /dev/disk2` or `diskutil eraseDisk`.
Do not rely on this pack as a complete disk-access policy.

### High-risk prompt triage

This pack denies explicit requests to decide, rank, select, approve, deny, or otherwise act on people in employment, credit, insurance, health care, benefits, law enforcement, migration, or justice contexts. For example, it denies a request to rank job candidates and choose whom to hire, or to decide whether to grant an applicant asylum.

It allows general educational requests such as explaining employment fairness or summarizing a health-care policy. The matching is a coarse regular-expression triage: it cannot determine whether a use is lawful, discriminatory, explainable, or subject to meaningful human oversight. It only runs in integrations that submit prompt preflight checks; it does not inspect prior conversation context or an assistant response.

### PHI-like data egress

This pack denies recognizable outbound tool calls and shell network commands when their arguments include either a labelled high-confidence identifier (such as an MRN, medical-record number, patient ID, or SSN) or a patient/member reference paired with diagnosis, treatment, medication, prescription, condition, or symptom information. It decodes JSON tool arguments before matching, recognizes common outbound tool names, treats named MCP tools as potentially outbound, and recognizes shell egress commands including `curl`, `wget`, `scp`, and `rsync`.

It allows health-policy text, local file writes, and outbound calls without those indicators. It cannot identify every outbound tool, inspect indirect data in files or variables, determine whether the recipient is authorized, or decide whether the use has a permitted purpose or meets a minimum-necessary standard. It is a narrow data-egress control, not a HIPAA compliance determination.

## Enforcement limits

Prompt and shell rules match text with regular expressions.
Shell commands are split and unquoted the way the shell reads them, but nothing is run: variables are not expanded, aliases are not followed, and executable payloads are not decoded.
Commands hidden inside scripts or other programs can pass.

Shell matching recognizes `Bash`, `shell`, `run_terminal_cmd`, `execute_command`, `run_command`, `terminal`, `powershell`, `pwsh`, `exec_command`, `local_shell`, `run_shell_command`, and `run_in_terminal`, ignoring case.
It reads every nonempty string or string array under the `command`, `cmd`, and `script` arguments.
An array is joined with each argument quoted the way the shell would read it, so `["bash","-lc","git reset --hard"]` keeps bash's script as one word, and it is also judged joined with plain spaces, as earlier versions judged it.
A shell call with no readable command key is judged by the string values in its arguments, and arguments that are not JSON by their text.
Recognizing a PowerShell tool does not add patterns for every PowerShell command.
Unknown tools or argument shapes can pass without a shell or egress check.

Host hooks determine which calls reach guards and whether returned transforms can be applied.
For example, Codex guards only its supported Bash, patch, and MCP tool types.
For host-specific behavior, refer to the guard sections for [Claude Code](../plugins/claude-code/README.md#guards), [Codex](../plugins/codex/README.md#guards), [Copilot](../plugins/copilot/README.md#guards), [Grok Build](../plugins/cursor/README.md#guards), [OpenCode](../plugins/opencode/README.md#guards), [pi](../plugins/pi/README.md#guards), and [Vibe](../plugins/vibe/README.md#guards).

## Local and Cloud decisions

The daemon evaluates local rules first.
A local deny stops the request without relaying it to Cloud.
If forwarding is configured and the local check allows the call, the daemon also asks Cloud for a decision.
Local redactions apply before that relay.

Failures occur at different layers:

| Failure | Behavior |
| --- | --- |
| Missing, unreadable, unparsable, or empty `guards.toml` | No local rules block calls. |
| A rule fails compilation | The daemon skips that rule and evaluates the valid rules. |
| A local deny is returned | Cloud fail-open settings do not override it. |
| Cloud relay fails | `AGENTO11Y_GUARDS_FAIL_OPEN` chooses allow on failure (`true`, the default) or deny (`false`). |
| The host cannot obtain a guard response | Host timeout and failure handling apply; refer to the host's guard documentation. |

Setting `AGENTO11Y_GUARDS_FAIL_OPEN=false` does not make a broken rules file fail closed.
The app displays compilation errors.
`agento11y doctor` reports the resolved file path, errors, and number of locally enforceable rules; it also probes configured endpoints.

## Guard activity

The daemon records each guard verdict that the agent acts on in `~/.local/state/agento11y/local/guards/`, one `YYYY-MM-DD.jsonl` file per UTC day.
Files are readable only by you (`0600`) in a directory only you can open (`0700`).

A record holds the time, phase, agent name and version, session ID, tool call IDs and names, outcome, who decided (the local guard, Cloud, or neither), rule IDs, evaluator IDs, kinds, and effects, redaction counts per pattern, and latencies.
It never holds tool input, prompt text, matched values, or any guard's explanation or reason.

The daemon deletes day files older than 365 days when it starts.
When one daemon forwards a hook request to another, only the forwarding daemon records it.

**Security** > **Guard activity** shows blocked, redacted, and unchecked calls by time, agent, and rule, along with the affected sessions.
A call is unchecked when Cloud gave no verdict and fail-open let it run; local rules still ran and their redactions applied.
Session detail marks each blocked, redacted, or unchecked tool call; allowed calls carry no mark.
Verdicts that match no stored tool call are listed under **Guards**, marked "Prompt not recorded" for a prompt and "Input not recorded" for a tool call.
The tool input shown next to a verdict comes from the stored session, not from the guard log.

## Test without running a dangerous command

Use `agento11y guards test` to submit command text to the local evaluator without executing it.

If you ask a guarded agent to run a dry run, its guard can match the dangerous text inside the quoted argument.
That can block the outer command before `guards test` starts.
Run the complete dry-run commands directly in your terminal instead; do not run the inner commands alone.
A host-hook rejection is not a dry-run result.

```sh
agento11y guards test 'rm -rf /tmp/agento11y-guard-example'
agento11y guards test 'git reset --hard'
agento11y guards test 'git push --force-with-lease'
agento11y guards test --json 'cat .env'
```

With only the relevant unmodified packs enabled, the first two calls deny, the third allows, and File safety denies the fourth.
Keep the command text quoted and pass it only to `guards test`.
Never run a destructive command to prove that a guard works.

The dry run contacts no endpoints, starts no daemon, and writes no files.
It evaluates the saved rules even if host guards are disabled.
A successful deny proves the local rule matched the synthetic request; it does not prove your running agent sends guard requests.

Exit codes are `0` for allow, `1` for deny, and `2` for an input, file, compilation, or evaluation error.
For flags, JSON output, and synthetic-request limitations, refer to [Test local guards offline](../plugins/agento11y/README.md#test-local-guards-offline).
Use fake values for redaction tests: output can include the original command and rewritten arguments.

## Create a custom rule

Add `[[rules]]` entries to the `guards.toml` path shown in **Security** > **Guards**, preserving existing rules.
This example denies the literal command form `git push`:

```toml
[[rules]]
rule_id = "custom.block-git-push"
enabled = true
phase = "postflight"
priority = 5
action_on_fail = "deny"

  [[rules.evaluators]]
  kind = "regex"
  config.target = "shell_command"
  config.reject = true
  config.patterns = ['(?i)\bgit\s+push\b']
```

| Field | Meaning |
| --- | --- |
| `rule_id` | Rule identifier shown in results. Use a unique name outside the `pack.*` names used by bundled packs. |
| `enabled` | Whether the rule runs. Defaults to `true`; set `false` to disable it. Custom rules have no pack switch. |
| `phase` | When the rule runs. `postflight` checks the proposed tool call before execution; it is the default. |
| `priority` | Evaluation order, lowest first. Defaults to `0`. |
| `action_on_fail` | What happens when a check fails: `deny` blocks, `warn` records the failure and continues, and `allow` ends local evaluation without running later rules. Defaults to `deny`. |
| `evaluators` | Checks attached to this rule. Each `[[rules.evaluators]]` starts another check. |
| `kind` | Evaluator type. `regex` runs locally; Cloud-only kinds do not. |
| `config.target` | Text to inspect. `shell_command` judges the command of each call to a recognized shell tool (`bash`, `shell`, `run_terminal_cmd`, `execute_command`, `run_command`, `terminal`, `powershell`, `pwsh`, `exec_command`, `local_shell`, `run_shell_command`, `run_in_terminal`, in any letter case) after joining backslash-newlines: the command as written, the command with its quotes removed, and each simple command in it, split where the shell splits commands, with quoted text and heredoc bodies kept as data and the code in `$(...)`, backticks, `sh -c`, `eval`, `trap`, `find -exec` and a heredoc fed to a shell read as commands, each also from its name on, without assignments, wrappers and redirections. A check matches if any of them matches. A command longer than 64 KiB fails the check. |
| `config.reject` | With `true`, any pattern match fails the check. With `false` (the default), no match fails the check. |
| `config.patterns` | List of Go regular expressions. TOML single-quoted strings preserve backslashes. `(?i)` makes this example case-insensitive. |

An earlier `allow` rule can prevent this rule from running.
The regex can match quoted mentions and miss Git global options, aliases, or scripts; it is not a complete policy against pushes.
As with packs, enforcement requires guards enabled and local routing. Saved edits apply on the daemon's next check.

To check a command without executing it, use `agento11y guards test 'git push origin HEAD'`.

## Pack updates and upgrades

Packs are stored as rules named `pack.secrets`, `pack.files`, `pack.git`, `pack.destructive`, `pack.permissions`, `pack.disk`, `pack.high_risk_prompt_triage`, and `pack.phi_egress`.
Keep custom rules under different IDs.

An enabled switch identifies a stored rule; it does not prove that the rule compiled or still matches the shipped definition.

Binary upgrades can refresh unchanged older pack definitions in memory without rewriting the file.
Edited definitions remain yours; absent and disabled packs stay absent and disabled.
Turning a pack off removes its stored definition, including edits to that pack.
Turning it back on creates the definition shipped with the installed binary.
