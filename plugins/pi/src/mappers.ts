import {
  type ContentCaptureMode,
  type GenerationResult,
  type GenerationStart,
  type Message,
  redactSecretTextLightweight,
  redactToolPayload,
  type TokenUsage,
  type ToolDefinition,
} from "@grafana/agento11y";

// includesToolBodies decides whether tool argument JSON and tool result content
// are included in the proto export.
//
// Both `full` and `full_with_metadata_spans` ship full content in the proto
// export per the SDK contract (see go/agento11y/content_capture.go on
// ContentCaptureModeFullWithMetadataSpans). The two modes only differ on the
// OTel span side, which is handled inside the SDK, not in this mapper.
function includesToolBodies(contentCapture: ContentCaptureMode): boolean {
  return (
    contentCapture === "full" || contentCapture === "full_with_metadata_spans"
  );
}

/**
 * Tag key marking a generation that pi's host made outside a user turn.
 * Values: `compaction` (context compaction) and `branch_summary` (tree
 * navigation summary). Prefixed with `pi.` because no cross-launcher
 * convention exists for host-initiated model calls.
 */
const PI_CALL_KIND_TAG = "pi.call_kind";

/**
 * Pi's AssistantMessage shape from @mariozechner/pi-ai.
 * Declared here to avoid hard import (pi types are external at runtime).
 */
export interface PiAssistantMessage {
  role: "assistant";
  content: PiContentBlock[];
  provider: string;
  model: string;
  responseModel?: string | null;
  responseId?: string;
  usage: {
    input: number;
    output: number;
    reasoning?: number;
    cacheRead: number;
    cacheWrite: number;
    cacheWrite1h?: number;
    totalTokens: number;
    cost?: {
      input: number;
      output: number;
      cacheRead: number;
      cacheWrite: number;
      total: number;
    };
  };
  stopReason: string;
  errorMessage?: string;
  timestamp: number;
}

export type PiContentBlock =
  | { type: "text"; text: string }
  | { type: "thinking"; thinking: string; redacted?: boolean }
  | {
      type: "toolCall";
      id: string;
      name: string;
      arguments?: Record<string, unknown>;
    };

/** Pi's TextContent / ImageContent / UserMessage shapes from @mariozechner/pi-ai. */
export interface PiTextContent {
  type: "text";
  text: string;
}

export interface PiImageContent {
  type: "image";
  data: string;
  mimeType: string;
}

export interface PiUserMessage {
  role: "user";
  content: string | (PiTextContent | PiImageContent)[];
  timestamp: number;
}

export interface PiToolResult {
  role: "toolResult";
  toolCallId: string;
  toolName: string;
  content: Array<{ type: string; text?: string }>;
  details?: unknown;
  usage?: PiUsageLike;
  isError: boolean;
  timestamp: number;
}

export interface ToolTiming {
  toolCallId: string;
  toolName: string;
  skillName?: string;
  startedAt: number;
  completedAt: number;
  isError: boolean;
}

/**
 * Cap for the conversation title. Counts code points, not UTF-16 units, so a
 * trailing surrogate pair (emoji) is never split.
 */
export const MAX_TITLE_LEN = 100;

// A whole redaction marker, as the SDK's redactor writes one.
const REDACTION_MARKER = /\[REDACTED:[a-z0-9-]+\]/g;

/**
 * Clip a redacted title to MAX_TITLE_LEN code points. A clip that would split a
 * redaction marker cuts before the marker instead, so the title never ends in
 * a partial `[REDACTED:...`.
 */
function clipTitle(redacted: string): string {
  const codepoints = Array.from(redacted);
  if (codepoints.length <= MAX_TITLE_LEN) return redacted;
  const cut = codepoints.slice(0, MAX_TITLE_LEN).join("").length;
  for (const marker of redacted.matchAll(REDACTION_MARKER)) {
    const start = marker.index;
    if (start >= cut) break;
    if (start + marker[0].length > cut) {
      return redacted.slice(0, start).trimEnd();
    }
  }
  return redacted.slice(0, cut);
}

let lastTitleSource: string | undefined;
let lastTitle = "";

/**
 * Redact a title source and clip it. Redaction runs first, with the redaction
 * the SDK's generation sanitizer applies to `conversationTitle`: a secret the
 * clip splits no longer matches its pattern, so the sanitizer's own pass over
 * the clipped title would leave its first part in the export.
 *
 * The title is resolved on every turn from the same first prompt, which can be
 * a large paste, so the last result is kept.
 */
function titleFrom(value: string): string {
  if (value === lastTitleSource) return lastTitle;
  lastTitleSource = value;
  lastTitle = clipTitle(redactSecretTextLightweight(value).trim());
  return lastTitle;
}

/** Inputs for {@link resolveConversationTitle}. */
export interface ResolveConversationTitleOptions {
  /** User-defined session name from pi's `SessionManager.getSessionName()`. */
  sessionName?: string;
  /** First user prompt text seen in the session (first prompt wins). */
  firstUserText?: string;
  /** Session id, used as the last-resort fallback. */
  conversationId?: string;
  contentCapture: ContentCaptureMode;
}

/**
 * Resolve the conversation title shown in Agent Observability.
 *
 * Pi exposes a real, user-defined session name via `getSessionName()`; prefer
 * it whenever set. Otherwise derive a title from the first user prompt, the
 * same approach the Claude Code and Cursor plugins take since neither host
 * exposes a name. The derived title is suppressed in `metadata_only` because
 * the prompt body is dropped from the export in that mode; a user-set session
 * name is metadata rather than content, so it survives. Falls back to the
 * session id when nothing else is available.
 *
 * The returned title is redacted before it is clipped; see titleFrom. The
 * SDK's generation sanitizer runs `redactLightweight` over it again on export.
 */
export function resolveConversationTitle(
  opts: ResolveConversationTitleOptions,
): string | undefined {
  const name = opts.sessionName?.trim();
  if (name) return titleFrom(name);

  if (opts.contentCapture !== "metadata_only") {
    const derived = opts.firstUserText?.trim();
    if (derived) return titleFrom(derived);
  }

  return opts.conversationId;
}

/** Optional context for building a GenerationStart seed. */
export interface MapGenerationStartOptions {
  conversationId?: string;
  conversationTitle?: string;
  agentName: string;
  agentVersion?: string;
  startedAt: number;
  /** Names from finalized assistant proposals, not the offered catalog. */
  tools?: Pick<ToolDefinition, "name">[];
  tags?: Record<string, string>;
  /**
   * Deterministic generation ID. When set, overrides the SDK's random
   * `gen-*` ID so Agent Observability can link this generation in the dependency graph.
   * Resolved from the active Pi session branch in `index.ts`.
   */
  generationId?: string;
  /**
   * Producer-supplied parent generation IDs. Pi uses this to point at the
   * previous assistant turn on the same branch.
   */
  parentGenerationIds?: string[];
  /** Extra generation metadata, e.g. the fork's trunk link. */
  metadata?: Record<string, unknown>;
}

/** Build the GenerationStart seed from an assistant message and context. */
export function mapGenerationStart(
  msg: PiAssistantMessage,
  opts: MapGenerationStartOptions,
): GenerationStart {
  const {
    conversationId,
    conversationTitle,
    agentName,
    agentVersion,
    startedAt,
    tools,
    tags,
    generationId,
    parentGenerationIds,
    metadata,
  } = opts;
  // Tags on the seed override client-level SIGIL_TAGS (the SDK merges
  // `{...clientTags, ...seedTags}`), matching claude-code/cursor.
  const start: GenerationStart = {
    conversationId,
    ...(conversationTitle ? { conversationTitle } : {}),
    agentName,
    agentVersion,
    effectiveVersion: agentVersion,
    model: { provider: msg.provider, name: msg.model },
    startedAt: new Date(startedAt),
    ...(tools && tools.length > 0 ? { tools: mapTools(tools) } : {}),
    ...(tags && Object.keys(tags).length > 0 ? { tags } : {}),
  };
  if (generationId) {
    start.id = generationId;
  }
  if (parentGenerationIds && parentGenerationIds.length > 0) {
    start.parentGenerationIds = parentGenerationIds;
  }
  if (msg.content.some((b) => b.type === "thinking")) {
    start.thinkingEnabled = true;
  }
  if (metadata && Object.keys(metadata).length > 0) {
    start.metadata = { ...metadata };
  }
  return start;
}

/**
 * Build the GenerationResult from an assistant message.
 *
 * `toolResults` must contain finalized top-level messages. Pi already folds nested
 * usage into those messages; execution observations must not be added here.
 *
 * `completedAtMs` should be the time the provider stream finished
 * (assistant `message_end`). `msg.timestamp` is unreliable as a completion
 * marker: pi providers set it via `Date.now()` when constructing the
 * assistant message object — i.e. *before* the API request is sent — so
 * it is closer to a start timestamp than an end timestamp. Falls back to
 * `msg.timestamp` only when no end timestamp was observed.
 */
export function mapGenerationResult(
  msg: PiAssistantMessage,
  toolResults: PiToolResult[],
  contentCapture: ContentCaptureMode,
  input?: Message[],
  completedAtMs?: number,
): GenerationResult {
  const result: GenerationResult = {
    responseId: msg.responseId,
    responseModel: msg.responseModel ?? msg.model,
    usage: mapPiUsage(msg.usage),
    stopReason: mapStopReason(msg.stopReason),
    completedAt: new Date(completedAtMs ?? msg.timestamp),
    metadata: {
      ...(msg.usage.cost !== undefined
        ? { cost_usd: msg.usage.cost.total }
        : {}),
      ...mapCacheWrite1hMetadata(msg.usage),
      ...mapToolUsageMetadata(toolResults),
    },
  };

  if (input && input.length > 0) {
    result.input = input;
  }

  // Always emit structural tool_call / tool_result parts so the SDK can count
  // them for the `gen_ai.client.tool_calls_per_operation` histogram. Body
  // content (assistant text, tool args, tool results) is included per
  // contentCapture; in `metadata_only` the SDK strips content before export.
  const output: Message[] = [
    ...mapAssistantOutput(msg, contentCapture),
    ...mapToolResultsOutput(toolResults, contentCapture),
  ];
  if (output.length > 0) {
    result.output = output;
  }

  return result;
}

/**
 * Pi's `Usage` shape, read structurally. Every field is optional because the
 * plugin also reads usage off persisted session entries written by older pi
 * versions, where the field may be missing entirely.
 */
export interface PiUsageLike {
  input?: number;
  output?: number;
  reasoning?: number;
  cacheRead?: number;
  cacheWrite?: number;
  cacheWrite1h?: number;
  totalTokens?: number;
  cost?: { total?: number };
}

/**
 * Map pi usage to the SDK's `TokenUsage`. Shared by the turn path and the
 * summary path so the two cannot drift.
 *
 * Pi already includes `cacheWrite1h` in `cacheWrite` and reasoning in `output`.
 * Keep those subsets separate from totals. Preserve Pi's reported `totalTokens`
 * rather than recomputing it.
 */
export function mapPiUsage(usage: PiUsageLike): TokenUsage {
  return {
    inputTokens: usage.input ?? 0,
    outputTokens: usage.output ?? 0,
    totalTokens: usage.totalTokens ?? 0,
    cacheReadInputTokens: usage.cacheRead ?? 0,
    cacheWriteInputTokens: usage.cacheWrite ?? 0,
    ...(usage.reasoning !== undefined
      ? { reasoningTokens: usage.reasoning }
      : {}),
  };
}

function isUsageNumber(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value) && value >= 0;
}

function mapCacheWrite1hMetadata(usage?: PiUsageLike): Record<string, number> {
  return isUsageNumber(usage?.cacheWrite1h)
    ? { "pi.usage.cache_write_1h_input_tokens": usage.cacheWrite1h }
    : {};
}

const TOOL_USAGE_FIELDS = [
  ["input", "input_tokens"],
  ["output", "output_tokens"],
  ["totalTokens", "total_tokens"],
  ["cacheRead", "cache_read_input_tokens"],
  ["cacheWrite", "cache_write_input_tokens"],
  ["reasoning", "reasoning_tokens"],
  ["cacheWrite1h", "cache_write_1h_input_tokens"],
] as const;

// Pi folds nested usage into each finalized top-level ToolResultMessage.usage.
// Do not read execution events, details, or nestedCalls here, or count them again.
function mapToolUsageMetadata(
  toolResults: PiToolResult[],
): Record<string, number> {
  const metadata: Record<string, number> = {};
  const overflowed = new Set<string>();
  const add = (field: string, value: unknown): void => {
    if (!isUsageNumber(value)) return;
    const key = `pi.tool_usage.${field}`;
    if (overflowed.has(key)) return;
    const sum = (metadata[key] ?? 0) + value;
    if (!Number.isFinite(sum)) {
      // A partial sum would underreport usage. Omit the overflowing field entirely.
      delete metadata[key];
      overflowed.add(key);
    } else {
      metadata[key] = sum;
    }
  };
  for (const result of toolResults) {
    const usage = result.usage;
    if (!usage) continue;
    for (const [source, field] of TOOL_USAGE_FIELDS) {
      add(field, usage[source]);
    }
    add("cost_usd", usage.cost?.total);
  }
  return metadata;
}

/** Token-count fields on pi's `Usage`. The `cost` block is not one of them. */
export const PI_USAGE_TOKEN_FIELDS = [
  "input",
  "output",
  "reasoning",
  "cacheRead",
  "cacheWrite",
  "totalTokens",
] as const;

/**
 * True when the host reported at least one token count. A usage object that
 * carries only a cost says nothing about tokens, and every token field is
 * serialized on the exported record, so mapping it would report "0 tokens"
 * where the truth is "unknown".
 */
function hasPiTokenCounts(usage: PiUsageLike): boolean {
  return PI_USAGE_TOKEN_FIELDS.some((key) => Number.isFinite(usage[key]));
}

/**
 * Which host summary operation produced a generation. `compaction` covers
 * manual `/compact`, `ctx.compact()`, threshold auto-compaction, and
 * context-overflow recovery; `branch_summary` covers tree-navigation
 * summaries.
 */
export type PiSummaryKind = "compaction" | "branch_summary";

/**
 * Fields read from persisted summary entries. Older entries can omit usage.
 */
export interface PiSummaryEntryLike {
  id?: string;
  timestamp?: string;
  summary?: string;
  /** Pre-compaction context estimate. Compaction entries only. */
  tokensBefore?: number;
  usage?: PiUsageLike;
  /** True when an extension supplied the summary and no model call happened. */
  fromHook?: boolean;
}

/** Inputs for {@link mapSummaryGenerationStart}. */
export interface MapSummaryGenerationStartOptions {
  kind: PiSummaryKind;
  conversationId?: string;
  conversationTitle?: string;
  agentName: string;
  agentVersion?: string;
  model?: { provider: string; name: string };
  startedAt: number;
  tags?: Record<string, string>;
  generationId?: string;
  parentGenerationIds?: string[];
  /** Extra generation metadata, e.g. the fork's trunk link. */
  metadata?: Record<string, unknown>;
}

/**
 * Build the `GenerationStart` seed for a host summary operation.
 *
 * No `operationName` is set on purpose: the SYNC path (`startGeneration`)
 * defaults it to `generateText`, which discriminates these calls from turns
 * (`streamText`) without adding a new `gen_ai.operation.name` label value.
 */
export function mapSummaryGenerationStart(
  opts: MapSummaryGenerationStartOptions,
): GenerationStart {
  const start: GenerationStart = {
    conversationId: opts.conversationId,
    ...(opts.conversationTitle
      ? { conversationTitle: opts.conversationTitle }
      : {}),
    agentName: opts.agentName,
    agentVersion: opts.agentVersion,
    effectiveVersion: opts.agentVersion,
    model: { provider: "unknown", name: "unknown" },
    startedAt: new Date(opts.startedAt),
    tags: { ...opts.tags, [PI_CALL_KIND_TAG]: opts.kind },
  };
  if (opts.generationId) {
    start.id = opts.generationId;
  }
  if (opts.parentGenerationIds && opts.parentGenerationIds.length > 0) {
    start.parentGenerationIds = opts.parentGenerationIds;
  }
  // Summary entries do not identify physical calls; one operation can include several.
  start.metadata = {
    ...opts.metadata,
    "pi.summary.model_attribution": "unknown",
    "pi.summary.operation_aggregate": true,
    ...(opts.model
      ? {
          "pi.summary.selected_model": opts.model.name,
          "pi.summary.selected_provider": opts.model.provider,
        }
      : {}),
  };
  return start;
}

/** Inputs for {@link mapSummaryGenerationResult}. */
export interface MapSummaryGenerationResultOptions {
  entry: PiSummaryEntryLike;
  contentCapture: ContentCaptureMode;
  completedAt: number;
  /** `manual` | `threshold` | `overflow`, compaction only. */
  reason?: string;
  /** True when the aborted turn is retried after this compaction. */
  willRetry?: boolean;
}

/**
 * Build the `GenerationResult` for a host summary operation.
 *
 * The summary text goes in `output` as a single assistant text part, never in
 * metadata or tags: content capture strips `output` but never touches
 * `metadata`/`tags`, so a summary in metadata would leak in `metadata_only`.
 * The gate is `contentCapture !== "metadata_only"`, matching assistant text on
 * the turn path — the summary is assistant text, not a tool body, so the
 * `no_tool_content` split does not apply to it.
 *
 * `usage` is omitted entirely when the entry reports no token counts. The
 * exported record always serializes every token field, so a zeroed block
 * reads as "this call used 0 tokens" rather than "the host did not say".
 * `tokensBefore` is a context estimate for the whole conversation, not this
 * call's input token count, so it stays in metadata.
 *
 * `cost_usd` is set whenever pi priced the call, including a cost of `0`,
 * which is what the turn path does in {@link mapGenerationResult}.
 */
export function mapSummaryGenerationResult(
  opts: MapSummaryGenerationResultOptions,
): GenerationResult {
  const { entry, contentCapture, completedAt } = opts;

  const metadata: Record<string, unknown> = mapCacheWrite1hMetadata(
    entry.usage,
  );
  const cost = entry.usage?.cost?.total;
  if (typeof cost === "number") {
    metadata.cost_usd = cost;
  }
  if (typeof entry.tokensBefore === "number") {
    metadata["pi.tokens_before"] = entry.tokensBefore;
  }
  if (typeof opts.reason === "string" && opts.reason.length > 0) {
    metadata["pi.compaction.reason"] = opts.reason;
  }
  if (typeof opts.willRetry === "boolean") {
    metadata["pi.compaction.will_retry"] = opts.willRetry;
  }

  const result: GenerationResult = {
    stopReason: "end_turn",
    completedAt: new Date(completedAt),
    metadata,
  };
  if (entry.usage && hasPiTokenCounts(entry.usage)) {
    result.usage = mapPiUsage(entry.usage);
  }

  const summary = entry.summary;
  if (
    contentCapture !== "metadata_only" &&
    typeof summary === "string" &&
    summary.trim().length > 0
  ) {
    result.output = [
      { role: "assistant", parts: [{ type: "text", text: summary }] },
    ];
  }

  return result;
}

/**
 * Pi's AgentMessage union as exposed in the `context` event. Declared
 * structurally to avoid hard-importing pi-ai/pi-agent-core types at runtime.
 * Matches `UserMessage | AssistantMessage | ToolResultMessage` from
 * @mariozechner/pi-ai, plus any custom AgentMessage extensions, which we
 * pass through without touching.
 */
export type PiAgentMessage =
  | PiUserMessage
  | PiAssistantMessage
  | PiToolResult
  | { role?: string };

/**
 * Map pi's `ContextEvent.messages` (the full conversation pi is about to
 * send to the model) to agento11y `Message[]` for a preflight hook evaluation.
 *
 * Differences from `mapUserMessage`/`mapAssistantOutput`:
 * - All roles (user, assistant, tool) are mapped 1:1 so the redacted
 *   round-trip can be aligned by index. Returning fewer messages would
 *   break that alignment.
 * - `contentCapture` is intentionally NOT applied. The hook server only
 *   sees these messages in memory and never persists them; redacting them
 *   here would defeat the point of running transforms (Vercel adapter
 *   takes the same approach for the same reason).
 * - Provider-signed `thinking` parts are dropped from the forward payload:
 *   they carry an opaque provider signature, are not transformable, and
 *   would needlessly inflate the hook request. The original pi message is
 *   kept by the caller, so the `thinking` block survives untouched on the
 *   write-back side.
 * - Image content is skipped (agento11y's `MessagePart` union has no image
 *   type), mirroring `mapUserMessage`.
 */
export function mapAgentMessagesForHook(messages: PiAgentMessage[]): Message[] {
  return messages.map(mapAgentMessageForHook);
}

function mapAgentMessageForHook(msg: PiAgentMessage): Message {
  // Null / non-object slot. Emit a placeholder so the 1:1 index alignment
  // between forward and write-back arrays is preserved; dropping it here
  // would shrink `forward` below `piMessages` and force the whole transform
  // to be discarded on write-back. The write-back side skips slots it cannot
  // touch.
  if (!msg || typeof msg !== "object") {
    return { role: "unknown", parts: [] };
  }
  const role = (msg as { role?: unknown }).role;

  if (role === "user") {
    return mapUserMessageForHook(msg as PiUserMessage);
  }
  if (role === "assistant") {
    return mapAssistantMessageForHook(msg as PiAssistantMessage);
  }
  if (role === "toolResult") {
    return mapToolResultForHook(msg as PiToolResult);
  }
  // Unknown / custom AgentMessage subtype. Emit a placeholder so the
  // index alignment between forward and write-back arrays is preserved.
  return { role: String(role ?? "unknown"), parts: [] };
}

function mapUserMessageForHook(msg: PiUserMessage): Message {
  const text = userMessageText(msg);
  return {
    role: "user",
    parts: text.length > 0 ? [{ type: "text", text }] : [],
  };
}

function mapAssistantMessageForHook(msg: PiAssistantMessage): Message {
  // Concatenate all assistant text parts into a single text part. `thinking`
  // blocks carry an opaque provider signature that must round-trip unchanged,
  // so they are dropped from the forward payload. `toolCall` blocks are
  // dropped here too: postflight tool-arg redaction has its own path through
  // `runToolCallGuard`, and forwarding the call here would duplicate it.
  const textParts: string[] = [];
  const partList: NonNullable<Message["parts"]> = [];
  for (const block of msg.content) {
    if (block.type === "text" && block.text.length > 0) {
      textParts.push(block.text);
    }
  }
  if (textParts.length > 0) {
    partList.push({ type: "text", text: textParts.join("\n") });
  }
  return { role: "assistant", parts: partList };
}

/** Keep blocks separate until export: they may split one JSON value or hold independent documents. */
export function toolResultBlocks(content: PiToolResult["content"]): string[] {
  return content
    .filter(
      (c): c is { type: "text"; text: string } =>
        c?.type === "text" && typeof c.text === "string" && c.text.length > 0,
    )
    .map((c) => c.text);
}

function mapToolResultForHook(tr: PiToolResult): Message {
  // Guards must see the original text, not the sanitized export copy.
  const text = toolResultBlocks(tr.content).join("\n");
  return {
    role: "tool",
    parts: [
      {
        type: "tool_result",
        toolResult: {
          toolCallId: tr.toolCallId,
          name: tr.toolName,
          content: text,
          isError: tr.isError,
        },
      },
    ],
  };
}

/**
 * Write redacted text from a server-side preflight transform back into the
 * original pi messages, in place. Returns true on a clean apply, false when
 * any safety check fails (counts diverge, role mismatch, no text part where
 * one is expected). On a false return, callers must NOT replace pi's
 * outgoing `messages` — the transform is dropped and the original text
 * flows through unchanged.
 *
 * `thinking` parts on assistant messages are never touched: their opaque
 * provider signature must round-trip unchanged. Only the assistant text
 * blocks are overwritten, and only when the redacted message exposes a
 * single text part covering them all.
 */
export function applyRedactedText(
  piMessages: PiAgentMessage[],
  redactedAgento11yMessages: Message[],
): boolean {
  if (piMessages.length !== redactedAgento11yMessages.length) {
    return false;
  }
  for (let i = 0; i < piMessages.length; i++) {
    const pi = piMessages[i];
    const sig = redactedAgento11yMessages[i];
    if (!sig) return false;
    // Null / non-object pi slot: nothing writable here. The mapper emitted a
    // placeholder to keep alignment, so skip it rather than dropping the
    // redaction for every other message in the turn.
    if (typeof pi !== "object" || pi === null) continue;
    const ok = applyRedactedToMessage(pi, sig);
    if (!ok) return false;
  }
  return true;
}

/**
 * Maps each user message's text to the text a redact guard returned for it,
 * for the user messages the guard changed. `forward` and `redacted` are the
 * index-aligned arrays `applyRedactedText` accepted.
 *
 * Incremental input and prompt-derived titles use `RequestObservation`,
 * independently of this text-keyed map.
 */
export function userTextRedactions(
  forward: Message[],
  redacted: Message[],
): Map<string, string> {
  const out = new Map<string, string>();
  for (let i = 0; i < forward.length && i < redacted.length; i++) {
    const sent = forward[i];
    const returned = redacted[i];
    if (sent?.role !== "user" || !returned) continue;
    const before = extractTextFromAgento11yMessage(sent);
    const after = extractTextFromAgento11yMessage(returned);
    // A guard can redact a prompt to nothing, so only missing text means the
    // guard returned no change.
    if (before !== null && after !== null && before !== after) {
      out.set(before, after);
    }
  }
  return out;
}

/** The token a redact guard writes in place of each match. */
const REDACTION_TOKEN = "[REDACTED]";

/**
 * Returns the text a redact guard removed when it turned `before` into
 * `after`. The guard replaces each match with a fixed token, so the literal
 * text between the tokens in `after` lines up with `before`, and what `before`
 * holds between those literals is what the guard removed. Text changed any
 * other way, including to an empty string, counts as removed whole.
 *
 * Unlike the whole text, these spans also match where the same value turns up
 * in another form, such as pi's session name.
 */
export function removedSpans(before: string, after: string): string[] {
  if (before === after) return [];
  const literals = after.split(REDACTION_TOKEN);
  const head = literals[0] ?? "";
  const tail = literals[literals.length - 1] ?? "";
  if (
    literals.length === 1 ||
    head.length + tail.length > before.length ||
    !before.startsWith(head) ||
    !before.endsWith(tail)
  ) {
    return sensitivePieces([before]);
  }
  const end = before.length - tail.length;
  const spans: string[] = [];
  let pos = head.length;
  for (const literal of literals.slice(1, -1)) {
    const at = before.indexOf(literal, pos);
    if (at < 0 || at + literal.length > end) return sensitivePieces([before]);
    spans.push(before.slice(pos, at));
    pos = at + literal.length;
  }
  spans.push(before.slice(pos, end));
  return sensitivePieces(spans);
}

// A span can hold an earlier redaction's token when a second guard matched
// across it. Only the text around the token is sensitive.
function sensitivePieces(spans: string[]): string[] {
  return spans
    .flatMap((span) => span.split(REDACTION_TOKEN))
    .map((piece) => piece.trim())
    .filter((piece) => piece !== "");
}

// The shortest word redactSharedWords treats as sensitive. Shorter words are
// too likely to appear in a prompt by coincidence.
const MIN_SHARED_WORD = 4;

/**
 * Redacts each word of `value` that also appears in one of `texts`.
 *
 * When a guard redacts a whole prompt, there is no telling which part of it
 * was sensitive, so a title that quotes any of it is redacted word by word.
 * Leading and trailing punctuation is ignored when matching a word.
 */
export function redactSharedWords(
  value: string,
  texts: Iterable<string>,
): string {
  const sources = [...texts];
  if (sources.length === 0) return value;
  return value
    .split(/(\s+)/)
    .map((word) => {
      if (word.includes(REDACTION_TOKEN)) return word;
      const core = word.replace(/^[\p{P}\p{S}]+|[\p{P}\p{S}]+$/gu, "");
      if (core.length < MIN_SHARED_WORD) return word;
      return sources.some((text) => text.includes(core))
        ? word.replace(core, REDACTION_TOKEN)
        : word;
    })
    .join("");
}

/**
 * Replaces every occurrence of each span in `value` with the redaction token.
 * Overlapping occurrences merge into one, so the result doesn't depend on the
 * order the spans were recorded in.
 */
export function redactSpans(value: string, spans: Iterable<string>): string {
  const ranges: Array<[number, number]> = [];
  for (const span of spans) {
    if (span === "") continue;
    for (
      let at = value.indexOf(span);
      at >= 0;
      at = value.indexOf(span, at + 1)
    ) {
      ranges.push([at, at + span.length]);
    }
  }
  ranges.sort((a, b) => a[0] - b[0]);
  const merged: Array<[number, number]> = [];
  for (const [from, to] of ranges) {
    const last = merged[merged.length - 1];
    if (last && from <= last[1]) last[1] = Math.max(last[1], to);
    else merged.push([from, to]);
  }
  let out = "";
  let pos = 0;
  for (const [from, to] of merged) {
    out += value.slice(pos, from) + REDACTION_TOKEN;
    pos = to;
  }
  return out + value.slice(pos);
}

/** Returns `message` with its text redacted when `redactions` has its text. */
export function withRedactedUserText(
  message: Message,
  redactions: Map<string, string>,
): Message {
  if (message.role !== "user") return message;
  const text = extractTextFromAgento11yMessage(message);
  const redacted = text === null ? undefined : redactions.get(text);
  if (redacted === undefined) return message;
  return { ...message, parts: [{ type: "text", text: redacted }] };
}

function applyRedactedToMessage(pi: PiAgentMessage, sig: Message): boolean {
  const role = (pi as { role?: unknown }).role;
  if (role === "user") {
    return applyRedactedToUser(pi as PiUserMessage, sig);
  }
  if (role === "assistant") {
    return applyRedactedToAssistant(pi as PiAssistantMessage, sig);
  }
  if (role === "toolResult") {
    return applyRedactedToToolResult(pi as PiToolResult, sig);
  }
  // Unknown role: leave untouched, but accept (alignment preserved).
  return true;
}

function extractTextFromAgento11yMessage(sig: Message): string | null {
  // Accept both shapes: legacy `content` shorthand and the typed `parts`
  // array. The Agent Observability server emits typed parts on the transformed payload,
  // but tolerate either to keep round-tripping robust to wire changes.
  if (typeof sig.content === "string") return sig.content;
  if (!sig.parts) return null;
  let acc = "";
  let seenText = false;
  for (const p of sig.parts) {
    if (p.type === "text") {
      if (seenText) acc += "\n";
      acc += p.text;
      seenText = true;
    }
  }
  return seenText ? acc : null;
}

function applyRedactedToUser(pi: PiUserMessage, sig: Message): boolean {
  const redacted = extractTextFromAgento11yMessage(sig);
  if (redacted === null) {
    // Server stripped the message to nothing (e.g. image-only original).
    // Leave pi untouched — there is nothing meaningful to write back.
    return true;
  }
  if (typeof pi.content === "string") {
    pi.content = redacted;
    return true;
  }
  // Array-shaped content: collapse all text parts into the first text
  // slot and empty the rest. We do not attempt to split the redacted text
  // back across multiple slots because the regex transform may have
  // changed or added newlines, and a misaligned split would silently
  // misrepresent message structure. Image parts are left untouched.
  return collapseTextParts(
    pi.content as Array<PiTextContent | PiImageContent>,
    redacted,
  );
}

function applyRedactedToAssistant(
  pi: PiAssistantMessage,
  sig: Message,
): boolean {
  const redacted = extractTextFromAgento11yMessage(sig);
  if (redacted === null) {
    // No text in the redacted payload (e.g. assistant turn had only tool
    // calls / thinking originally). Leave pi untouched.
    return true;
  }
  // Collapse text blocks but never touch `thinking` or `toolCall` blocks:
  // their provider signatures must round-trip unchanged.
  return collapseTextParts(
    pi.content as Array<{ type: string; text?: string }>,
    redacted,
  );
}

function applyRedactedToToolResult(pi: PiToolResult, sig: Message): boolean {
  // For tool-result messages the server keeps the `tool_result` part shape
  // and redacts `toolResult.content` in place (grafana/sigil
  // `internal/eval/hooks/transform.go`). The text part path is intentionally
  // ignored here: the SDK does not synthesize a standalone text part for
  // redacted tool results, so falling back to `extractTextFromAgento11yMessage`
  // would silently miss the redaction.
  const redacted = extractToolResultContent(sig);
  if (redacted === null) return true;
  return collapseTextParts(
    pi.content as Array<{ type: string; text?: string }>,
    redacted,
  );
}

function extractToolResultContent(sig: Message): string | null {
  if (!sig.parts) return null;
  for (const p of sig.parts) {
    if (p.type !== "tool_result") continue;
    const c = p.toolResult?.content;
    if (typeof c === "string") return c;
  }
  return null;
}

/**
 * Walk a content array, replace the first `text` block's text with
 * `redacted`, and clear text on any other `text` blocks. Non-text blocks
 * (`thinking`, `toolCall`, `image`) are left untouched. Returns true if at
 * least one text block was found and updated, or if there were no text
 * blocks at all (nothing to redact). Mutates `parts` in place.
 */
function collapseTextParts(
  parts: Array<{ type: string; text?: string }>,
  redacted: string,
): boolean {
  let firstText: { type: string; text?: string } | undefined;
  let firstTextIndex = -1;
  for (let i = 0; i < parts.length; i++) {
    const part = parts[i];
    if (part?.type === "text") {
      firstText = part;
      firstTextIndex = i;
      break;
    }
  }
  if (!firstText) return true;
  firstText.text = redacted;
  for (let i = firstTextIndex + 1; i < parts.length; i++) {
    const part = parts[i];
    if (part?.type === "text") part.text = "";
  }
  return true;
}

/**
 * Map a pi user message to an agento11y input Message. Returns null in
 * `metadata_only` (mirrors how assistant text/thinking is dropped) and for
 * empty/whitespace-only content. Image parts are skipped because agento11y's
 * `MessagePart` union has no image type; multiple text parts are joined with
 * a newline.
 */
export function mapUserMessage(
  msg: PiUserMessage,
  contentCapture: ContentCaptureMode,
): Message | null {
  if (contentCapture === "metadata_only") return null;

  const text = userMessageText(msg);
  if (text.trim().length === 0) return null;

  return {
    role: "user",
    parts: [{ type: "text", text }],
  };
}

/**
 * Flatten a pi user message to plain text. String content passes through;
 * a content array keeps text parts (joined with a newline) and drops images,
 * which agento11y's `MessagePart` union cannot represent.
 */
export function userMessageText(msg: PiUserMessage): string {
  if (typeof msg.content === "string") return msg.content;
  return msg.content
    .filter((c): c is PiTextContent => c.type === "text")
    .map((c) => c.text)
    .join("\n");
}

/** Assistant proposals do not establish execution or the offered catalog. */
export function mapTools(
  tools: Pick<ToolDefinition, "name">[],
): ToolDefinition[] {
  const defs: ToolDefinition[] = [];
  const seen = new Set<string>();
  for (const tool of tools) {
    if (!tool || typeof tool.name !== "string" || seen.has(tool.name)) continue;
    seen.add(tool.name);
    defs.push({ name: tool.name });
  }
  return defs;
}

/**
 * Map assistant message content blocks to agento11y output messages.
 * - text/thinking parts: only when contentCapture allows body content.
 * - tool_call parts: always emitted (structure needed for the SDK's
 *   tool_calls_per_operation metric); inputJSON is only filled when the mode
 *   includes tool bodies (`full` or `full_with_metadata_spans`).
 */
function mapAssistantOutput(
  msg: PiAssistantMessage,
  contentCapture: ContentCaptureMode,
): Message[] {
  const messages: Message[] = [];
  const includeBodies = contentCapture !== "metadata_only";

  for (const block of msg.content) {
    switch (block.type) {
      case "text": {
        if (includeBodies && block.text.trim().length > 0) {
          messages.push({
            role: "assistant",
            parts: [{ type: "text", text: block.text }],
          });
        }
        break;
      }
      case "thinking": {
        if (block.redacted) break;
        if (includeBodies && block.thinking.trim().length > 0) {
          messages.push({
            role: "assistant",
            parts: [{ type: "thinking", thinking: block.thinking }],
          });
        }
        break;
      }
      case "toolCall": {
        messages.push({
          role: "assistant",
          parts: [
            {
              type: "tool_call",
              toolCall: {
                id: block.id,
                name: block.name,
                inputJSON: includesToolBodies(contentCapture)
                  ? redactToolPayload(JSON.stringify(block.arguments) ?? "")
                  : "",
              },
            },
          ],
        });
        break;
      }
    }
  }

  return messages;
}

/**
 * Map pi tool results to agento11y tool result messages. Always emits the
 * structural part; body content is included only when the mode includes tool
 * bodies (`full` or `full_with_metadata_spans`).
 */
function mapToolResultsOutput(
  toolResults: PiToolResult[],
  contentCapture: ContentCaptureMode,
): Message[] {
  const messages: Message[] = [];
  const includeBody = includesToolBodies(contentCapture);

  for (const tr of toolResults) {
    let content = "";
    if (includeBody) {
      content = redactToolPayload(toolResultBlocks(tr.content));
    }

    messages.push({
      role: "tool",
      parts: [
        {
          type: "tool_result",
          toolResult: {
            toolCallId: tr.toolCallId,
            name: tr.toolName,
            content,
            isError: tr.isError,
          },
        },
      ],
    });
  }

  return messages;
}

function mapStopReason(reason: string): string {
  switch (reason) {
    case "stop":
      return "end_turn";
    case "length":
      return "max_tokens";
    case "toolUse":
      return "tool_use";
    case "error":
      return "error";
    case "aborted":
      return "aborted";
    default:
      return reason;
  }
}
