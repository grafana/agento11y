# Tags and Metadata

This page describes Grafana SDK tags and metadata. With third-party [OpenTelemetry instrumentation](./otel-setup.md#send-conversations-through-opentelemetry), set `gen_ai.conversation.id` to group calls and `gen_ai.agent.name` to identify the agent on inference spans. Arbitrary resource or span attributes are not automatically SDK client tags or metric dimensions. Keep user and request IDs out of metric labels.

The SDK lets you attach custom key/value data (team, project, environment, request ID, end-user ID) to what you record.
Where each piece of data appears depends on how you attach it.
There are three cross-SDK mechanisms.
Go also supports per-request context tags, which reach OTel metrics.

Each SDK README links here for the language-specific config fields.

## The three mechanisms

| Mechanism | Set where | Cardinality | Generation export (Agent Observability UI) | OTel spans (traces) | OTel metrics |
| --- | --- | --- | --- | --- | --- |
| **Client tags** (`AGENTO11Y_TAGS` / config `tags`) | Once, on the client | Keep low | Yes, merged into every generation | Yes, as `agento11y.tag.<key>` | Yes, as `agento11y.tag.<key>` |
| **Go context tags** (`WithTag` / `WithTags`) | Per request, on the context | Keep low | Yes, merged into the generation | Yes, as `agento11y.tag.<key>` | Yes, as `agento11y.tag.<key>` |
| **Per-generation `tags`** | Per `startGeneration` call | Any | Yes | Only as the `agento11y.generation.tags` JSON document in Go OTel generation-export mode | No |
| **`metadata`** (struct/dict) | Per `startGeneration` call | Any | Yes | Only as the `agento11y.generation.metadata` JSON document in Go OTel generation-export mode | No |

In Go OTel generation-export mode, the generation span is also the transport.
The JSON document attributes preserve export-only tags and metadata without creating `agento11y.tag.<key>` dimensions or metric labels.

There is also a dedicated **`user_id`** field (`AGENTO11Y_USER_ID` / config / per-call / context).
All SDKs record it on the generation export and on the generation span as the `user.id` attribute.
It is **not** a metric label.

## Cross-SDK parity

`user.id` is emitted on the generation span by all five SDKs (Go, Python, JS, Java, .NET).

All five SDKs merge client tags into the generation export and emit them as `agento11y.tag.<key>` attributes on OTel spans and metrics.

Client tags become OTel metric attributes, which become Prometheus label values: one time series per distinct value.

## Setting them

### Client tags and default user id (apply to every generation)

Set client tags with the `AGENTO11Y_TAGS` env var (CSV: `key=value,key=value`) and `AGENTO11Y_USER_ID`. The SDK reads them when you construct the client with no explicit values. To set them in code:

**Go**

```go
cfg := agento11y.Config{}
cfg.Tags = map[string]string{"team": "checkout", "env": "prod"}
cfg.UserID = "u-1234" // default; per-call UserID and context still win
client := agento11y.NewClient(cfg)
```

**Python**

```python
client = Client(ClientConfig(
    tags={"team": "checkout", "env": "prod"},
    user_id="u-1234",
    generation_export=...,
))
```

**TypeScript / JavaScript**

```ts
const agento11y = createAgento11yClient({
  tags: { team: "checkout", env: "prod" },
  userId: "u-1234",
  generationExport: { /* ... */ },
});
```

### Go context tags for one request

Use `WithTag` or `WithTags` to add low-cardinality dimensions to one request and its generation export:

```go
ctx = agento11y.WithTags(ctx, map[string]string{
    "route":  "checkout",
    "region": "us-east-1",
})
ctx, rec := client.StartGeneration(ctx, agento11y.GenerationStart{
    Model: agento11y.ModelRef{Provider: "openai", Name: "gpt-4.1-mini"},
})
```

The SDK also emits context tags on tool execution spans and metrics started with that context, so a filter on a context tag keeps the request's tool calls.
Context tags override client tags on span and metric conflicts.
Generation-start tags override client and context tags only in the generation export.
Generation-result tags override every earlier source there, including generation-start tags.

### Per-generation tags, metadata, and user ID

In the generation export, generation-result values win over generation-start values, which win over client and Go context tags.
Per-generation `tags` and `metadata` remain export-only and don't become span or metric dimensions.

**Go**

```go
ctx, rec := client.StartGeneration(ctx, agento11y.GenerationStart{
    Model:    agento11y.ModelRef{Provider: "openai", Name: "gpt-4.1-mini"},
    UserID:   "u-1234",                                  // -> user.id span attribute + export
    Tags:     map[string]string{"feature": "summarize"}, // export only
    Metadata: map[string]any{"prompt_version": "v2"},   // export only
})
defer rec.End()
```

**Python**

```python
with client.start_generation(GenerationStart(
    model=ModelRef(provider="openai", name="gpt-4.1-mini"),
    user_id="u-1234",                  # -> user.id span attribute + export
    tags={"feature": "summarize"},     # export only
    metadata={"prompt_version": "v2"} # export only
)) as rec:
    ...
```

**TypeScript / JavaScript**

```ts
await agento11y.startGeneration(
  {
    model: { provider: "openai", name: "gpt-4.1-mini" },
    userId: "u-1234",                  // -> user.id span attribute + export
    tags: { feature: "summarize" },    // export only
    metadata: { promptVersion: "v2" }, // export only
  },
  (rec) => { /* rec.setResult(...) */ },
);
```

## Built-in tags from the agent launchers

The coding-agent plugins (claude-code, codex, copilot, grok-build, opencode, pi, vibe) add tags of their own to every generation, on top of whatever you set in `AGENTO11Y_TAGS`. A built-in key wins if you set the same key yourself. A tag is left off when the launcher has no value for it, so a missing key means "unknown" rather than "false".

| Tag | Value | Emitted by |
| --- | --- | --- |
| `cwd` | Working directory of the session. For pi, the directory pi was launched from, which can be a subdirectory of the repo. Left out under `metadata_only`, because the absolute path usually contains the OS account name. In local mode the viewer keeps it, and the daemon drops it from the reduced copy it forwards in every mode but `full`. | all launchers |
| `git.branch` | Branch checked out in that directory, or a short commit SHA when HEAD is detached. Omitted outside a git checkout. | all launchers |
| `cursor.call_kind` | `compaction` for a compaction reported by the `preCompact` hook. Absent on ordinary turns. | grok-build |
| `subagent` | `"true"` on generations from a subagent run. Absent otherwise, never `"false"`. | claude-code, codex, grok-build, opencode |
| `copilot.call_kind` | `compaction` for a compaction Copilot CLI recorded in its session events. Absent on ordinary turns. | copilot |
| `pi.call_kind` | The host made this model call outside a user turn: `compaction` for context compaction, `branch_summary` for a tree-navigation summary. Absent on ordinary turns. | pi |
| `codex.call_kind` | `compaction` for a context compaction Codex recorded in the rollout, from `/compact` or automatic. Absent on ordinary turns. | codex |
| `opencode.call_kind` | `compaction` for a separate OpenCode 2 compaction generation. Absent on ordinary turns. | opencode v2 |
| `claude_code.call_kind` | `compaction` for a context compaction, from `/compact` or automatic. Absent on ordinary turns. | claude-code |

Launchers also set a few keys specific to one host, so this table is not the full list of what arrives on a generation.

### Hermes tags

The [Hermes plugin](../../plugins/hermes/README.md) does not use the shared launcher. It emits no automatic `cwd` and no unconditional `git.branch`. The launcher built-ins above do not apply. Automatic `user`, `repo`, and `git.branch` client tags require the switches below. Explicit `AGENTO11Y_TAGS` values win over automatically resolved values.

Hermes resolves the user from `AGENTO11Y_USER_ID` only; it has no signed-in host-account lookup. Its process-wide client freezes automatic values at initialization, unlike a launcher invocation or a per-session client. Set the switches in Hermes's environment, not the shared launcher's config. `agento11y login` and `doctor` do not configure or diagnose Hermes.

## Opt-in automatic tags (`AGENTO11Y_AUTO_CODING_AGENT_TAGS`)

The built-in tags above are per-generation tags, so they reach the Agent Observability UI but never become metric labels. `AGENTO11Y_AUTO_CODING_AGENT_TAGS` resolves the same kind of session facts and attaches them as **client tags** instead, which is the one mechanism that does reach OTel metrics. That is what lets the Usage and Cost view filter and break down by user, repository, or branch. It is a coding-agent-plugin feature; the SDKs have nothing like it.

The switch is off by default and takes a boolean. With the switch alone, every supported value is tagged:

```sh
AGENTO11Y_AUTO_CODING_AGENT_TAGS=true
```

`AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES` narrows that to the names you list. It defaults to all of them:

```sh
AGENTO11Y_AUTO_CODING_AGENT_TAGS=true
AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo   # `all` is also accepted
```

| Name | Tag key | Value |
| --- | --- | --- |
| `user` | `user` | `AGENTO11Y_USER_ID` if set, then the identity the host agent knows (the signed-in Claude Code, Codex, or Grok Build account). Without either, no `user` tag is attached, so an automatic `user` tag is the session's user ID cut to its first 128 characters. |
| `repo` | `repo` | `owner/name` from the `origin` remote of the checkout. A nested namespace stays whole (`group/subgroup/name`). Without an origin remote, the name of the checkout directory. |
| `branch` | `git.branch` | Branch checked out in the session's directory, or a short commit SHA on detached HEAD. |

Rules that apply to every name:

- Names are case-insensitive. An unsupported name is logged and skipped; the recognized names still apply. A list that names nothing supported attaches nothing.
- The allowlist does nothing on its own. With `AGENTO11Y_AUTO_CODING_AGENT_TAGS` unset or false, no automatic tag is attached and the launcher logs that the list was ignored.
- A key you set yourself in `AGENTO11Y_TAGS` wins. With `AGENTO11Y_TAGS=repo=monorepo` and the `repo` name enabled, the exported tag stays `repo=monorepo`.
- A value that does not resolve leaves its key off. Outside a git checkout, `repo` and `branch` are simply absent.
- Values are trimmed and capped at 128 characters.
- `branch` uses the same `git.branch` key as the per-generation built-in above. In the generation export the per-generation value wins, so the export still shows the branch of that generation; the client tag is what supplies the metric label.

In Prometheus the tags arrive as `agento11y_tag_user`, `agento11y_tag_repo`, and `agento11y_tag_git_branch`.

With both `repo` and `branch` enabled, the Claude Code, Codex and Grok Build plugins also set a per-generation `git.pushes` tag on each generation whose shell commands pushed. Its value lists the pushed branches as space-separated `owner/name:branch@sha` values, at most 20, newest last. Every value ends its branch with `@`, and the commit after it is empty when the value comes from push output that named no commit, or from a read that may have come before the push finished, as with a background command. A branch name may contain `@` but never `:`, so a value splits at its first `:` and its last `@`. Dry runs and pushes that delete branches or send tags are not listed. The repository is the push remote of the checkout the command pushed from, not the session's directory, so a push from another clone is attributed to the right repository. Like every per-generation tag, it never becomes a metric label.

`agento11y login` asks about this too. Choose On under "Automatic tags" and it opens a checklist of the three values, then writes your answers to `config.env`:

- A first run ticks all three. A rerun ticks the names the saved allowlist holds.
- If the saved allowlist names nothing supported, login ticks nothing, because that config attaches no tags today. The checklist refuses an empty answer, so tick the names you want or go back and choose Off.
- Ticking all three writes no allowlist, so a name added in a later version applies too.
- Choosing Off sets the switch to false and deletes the allowlist. No unusable key stays behind.

Run `agento11y doctor` to see the enabled names, the variables that set them, and the value each one resolves to in the current directory before it leaves the machine. `doctor` runs outside a session, so it cannot read the account a host agent signs in to: with `AGENTO11Y_USER_ID` unset it reports `user` as `<depends on the agent>` rather than guessing. Set `AGENTO11Y_USER_ID` to see the exact value.

### Local account identity sources

Automatic user-tag precedence is: explicit `TAGS[user]`, explicit `USER_ID`, host account identity, then absent.
Earlier versions fell back to the operating-system username. To keep a `user` label for agents without account identity, set `AGENTO11Y_USER_ID`, which sets both the tag and the conversation's user.
Both `AGENTO11Y_*` variables and their legacy `SIGIL_*` aliases remain supported.
`USER_ID` accepts arbitrary identifiers, including pseudonyms; it does not require an email address.
An explicit `user` tag does not change conversation identity.
Disabling automatic tags does not disable account identity.

| Plugin | Local source used | Limitation |
| --- | --- | --- |
| Claude Code | Account file selected for its config directory | Uses the selected file only; see selection rules below |
| Codex | Existing `auth.json` email fields | No keyring or ephemeral-auth lookup |
| Grok Build (formerly Cursor) | Saved session email, then current hook email, then the app's signed-in account | Uses the first nonblank email. Headless sessions send no hook email, so they use the account the app caches in `Cursor/User/globalStorage/state.vscdb` under the OS config directory |
| OpenCode | No account lookup | Credential resolution can refresh tokens; private database access is deferred |
| Pi | No account lookup | Supported extension APIs do not expose passive effective-account email |
| Copilot | No account lookup | Inspected account/status fields expose login, not email |
| Vibe, Kiro | No account lookup | Available identity helpers can make network requests |
| Hermes | No account lookup | Observer callbacks do not identify the selected account credential |

Claude first checks `.config.json` in the selected config directory: `CLAUDE_CONFIG_DIR`, or `HOME/.claude` when unset.
Only this legacy directory path uses Unicode Normalization Form C (NFC).
Otherwise, Claude selects `.claude.json` under nonempty `CLAUDE_CONFIG_DIR`, or directly under `HOME`.
A nonempty `CLAUDE_CODE_CUSTOM_OAUTH_URL` changes that second filename to `.claude-custom-oauth.json`; discovery never contacts the URL.
An explicitly empty config directory checks `.config.json` in the working directory before the home candidate.
Relative config directories resolve from the working directory, matching Claude's selection behavior.
A selected file that cannot supply identity does not trigger a search of another account file.
Claude's `AGENTO11Y_USER_ID_SOURCE=accountUuid` selects the account UUID instead of email.

Discovery makes no provider requests, refreshes no credentials, and runs no host account commands.
Plugins do not infer email from usernames, account IDs, Git authors, or another tool's login.
Different account emails remain different users. Set the same explicit `AGENTO11Y_USER_ID` across plugins to unify attribution.
History imports do not add automatic tags.

### Cardinality and personal data

Enabling these names is a deliberate trade. Read this first:

- The `user` value is commonly a work email address. It becomes a Prometheus label and is kept for the metric retention period, which is longer than most log retention. Enable it only where storing that address in metrics is acceptable.
- Every distinct combination of values is one more time series. Users multiply by repositories multiply by branches, and branch names are the fastest-growing of the three: a team that creates a branch per ticket adds a series per ticket, forever.
- `repo` and `user` are usually bounded per organization. `branch` is not. Set `AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo` first and add `branch` only if you need per-branch cost.
- In the pi and opencode plugins the client is built once per session, so their metric labels freeze at session start. A checkout that changes mid-session keeps the label it started with. The hook-based agents (claude-code, codex, copilot, grok-build, vibe) build a client per invocation and follow the checkout.

For Hermes, automatic tags use the same opt-in and allowlist contract, but unsupported names and an inactive allowlist are currently ignored without logging. No per-generation branch override is added. Removing content with `metadata_only` does not remove tags; enabling user or repository labels still exposes those values.

## Built-in metadata from the agent launchers

Metadata is exported but never turned into a metric label, so launchers use it for numbers and for keys with too many distinct values to be a tag.

Codex and copilot also add their own `codex.*` and `copilot.*` keys, so this table is not the full list. A launcher's own docs are the place to look for them.

| Key | Value | Emitted by |
| --- | --- | --- |
| `cost_usd` | Cost the coding agent itself reported, in US dollars. | pi, opencode, vibe |
| `claude_code.compaction.reason` | `manual` (`/compact`) or `auto` (context nearly full). Compaction generations only. | claude-code |
| `claude_code.compaction.tokens_before`, `claude_code.compaction.tokens_after` | Claude Code's count of the context before and after the compaction, in tokens. Not the compaction call's usage, which the transcript does not record. | claude-code |
| `claude_code.compaction.duration_ms` | How long the compaction took, as Claude Code recorded it. | claude-code |
| `claude_code.compaction.precomputed` | `true` when Claude Code prepared the summary in the background before the context filled up. | claude-code |
| `claude_code.compaction.model_source` | `session`: the model is the one of the turn before, since the transcript names none for the compaction. `unavailable` when there is no turn before and SessionStart named no model, with model `unknown`. | claude-code |
| `claude_code.session_start_source` | `clear` on the first generation of a session the user started with `/clear`. | claude-code |
| `pi.tokens_before` | Pi's estimate of the context size before a compaction, in tokens. Compaction generations only. The estimate covers the whole conversation, not this call's input tokens. | pi |
| `pi.compaction.reason` | What triggered the compaction: `manual` (`/compact` or `ctx.compact()`), `threshold` (context limit), or `overflow` (context-overflow recovery). | pi |
| `pi.compaction.will_retry` | `true` when pi retries the turn it aborted to run this compaction. Only overflow recovery retries. | pi |
| `pi.fork.parent_session_id` | Conversation id of the session a fork was taken from. On the fork's first generation only. | pi |
| `pi.fork.parent_generation_id` | Generation id of the trunk turn the fork continues from. Ships as metadata rather than a parent edge, because the trunk only holds that generation if it ran instrumented. | pi |
| `codex.compaction.reason` | `manual` (`/compact`) or `auto`. | codex |
| `codex.compaction.reason_source` | `hook` when the `PostCompact` hook reported the trigger, `rollout` when it was read from the rollout's shape (a turn holding only the compaction is manual). | codex |
| `codex.compaction.model_source` | `hook`, `turn_context` or `session`: where the compaction's model came from. `unavailable` when none of them names one, with model `unknown`. | codex |
| `codex.compaction.window_number` | Codex's context window counter for the thread, when the rollout records it. | codex |
| `codex.compaction.tokens_before`, `codex.compaction.tokens_after` | Context size the model last saw before the compaction, and Codex's own estimate of the compacted context after it. Not the compaction call's usage, which comes from the rollout's `token_usage_record` (`codex.token_usage.source=token_usage_record`). | codex |
| `codex.compaction.summary_omitted` | `too_large` when the rollout line holding the summary was over the 1 MiB live read cap, so the compaction went out without its summary. Absent when the summary was simply empty, as with OpenAI's server-side compaction. | codex |
| `codex.session_start_source` | `clear` on the first generation of a session Codex started for `/clear`. Codex names no previous session, so there is no previous id. `/new` starts as `startup` and is not marked. | codex |
| `opencode.usage_scope` | `logical_compaction` on OpenCode 2 compaction generations. Usage and cost total all attempts within that compaction, not one provider call. Missing usage stays absent. | opencode v2 |
| `opencode.compaction.reason` | `manual` or `auto`, as OpenCode reports it. Overflow recovery also reports `auto`. | opencode v2 |
| `opencode.model_source` | `event` when the compaction terminal names a model; `unavailable` otherwise, with model and provider `unknown`. Failed events name no model. | opencode v2 |
| `opencode.input_source` | `first_observed_prefix` for turns and compactions with an observed start; `unavailable` for compactions without one. Input is observed history, not the final provider request. | opencode v2 |
| `opencode.settlement` | Terminal event or lifecycle outcome that ended the generation. Compactions use only `compaction.ended` or `compaction.failed`. | opencode v2 |
| `opencode.start_time_approximate` | `true` on compactions without an observed start, whose start time equals completion time. `false` when the start was observed. | opencode v2 |
| `opencode.completion_time_approximate` | `true` on compactions, which use terminal-event time. For turns, `false` when stream-completion time was observed, otherwise `true`. | opencode v2 |
| `copilot.compaction.reason` | `manual` for the `manual` trigger, `auto` for every other (`threshold` included); `copilot.compaction.trigger` keeps the raw value. | copilot |
| `copilot.compaction.tokens_before`, `copilot.compaction.tokens_after`, `copilot.compaction.tokens_removed`, `copilot.compaction.messages_removed`, `copilot.compaction.token_limit` | Context size and what the compaction removed, as Copilot CLI reports it. | copilot |
| `copilot.compaction.checkpoint_number`, `copilot.compaction.request_count` | Copilot's checkpoint number for the compaction, and how many model requests it took. | copilot |
| `copilot.compaction.model_source` | `event` when Copilot named the compaction model, `session` when the turn's model was used, `unavailable` otherwise. | copilot |
| `copilot.compaction.provider_id` | Provider id as Copilot reports it, usually `copilot`. The generation's provider is inferred from the model name, as for turns. | copilot |
| `copilot.compaction.start_time_approximate` | `true` when no duration or start event was found and the start equals the completion. | copilot |
| `opencode.parent_session_id` | Session id of the run that spawned this subagent session. On every subagent generation, including one whose parent turn could not be named. | opencode |
| `opencode.child_session_id` | Subagent's own session id. Present when its turns were reparented onto the spawning conversation, where `conversation_id` names the root session of the subagent chain instead. | opencode |
| `cursor.compaction.reason` | `manual` or `auto`, from the `preCompact` hook's `trigger`. | grok-build |
| `cursor.compaction.tokens_before` | Tokens in the context when the compaction started. Grok Build has no hook after a compaction, so there is no `tokens_after`. | grok-build |
| `cursor.compaction.context_usage_percent`, `cursor.compaction.context_window_size`, `cursor.compaction.message_count`, `cursor.compaction.messages_to_compact` | How full the context was, as the `preCompact` hook reports it. | grok-build |
| `cursor.compaction.model_source` | `session` when the hook named no model and the last turn's model was used, `unavailable` when neither was known. Absent when the hook named the model. | grok-build |

Hermes exports host facts under `hermes.*` metadata, including `hermes.request_facts_reused` when it reuses cached request fields. These facts are generation metadata, not client tags or metric labels. Tool names and sampling parameters may remain visible in metadata-only mode; request text and tool schemas do not. See the [Hermes README](../../plugins/hermes/README.md) for clipping and cache limitations.

## See also

- [Content Capture Modes](content-capture-modes.md) — which content fields ship. Content capture does not strip `tags` or `metadata`; both are always exported.
- Per-language SDK READMEs for the full config surface and env-var mapping.
