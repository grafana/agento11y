import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const {
  loadConfigMock,
  loadGuardIntentMock,
  createAgento11yClientMock,
  reportExportFailureMock,
  createTelemetryProvidersMock,
  resolveGitBranchMock,
  loggerMock,
} = vi.hoisted(() => ({
  loadConfigMock: vi.fn(),
  loadGuardIntentMock: vi.fn(),
  createAgento11yClientMock: vi.fn(),
  reportExportFailureMock: vi.fn(),
  createTelemetryProvidersMock: vi.fn(),
  resolveGitBranchMock: vi.fn(),
  loggerMock: { debug: vi.fn(), warn: vi.fn(), error: vi.fn() },
}));

vi.mock("./logger.js", () => ({ logger: loggerMock }));

vi.mock("./config.js", async (importOriginal) => {
  const actual = await importOriginal<typeof import("./config.js")>();
  return {
    ...actual,
    loadConfig: loadConfigMock,
    loadGuardIntent: loadGuardIntentMock,
  };
});

vi.mock("./client.js", () => ({
  createAgento11yClient: createAgento11yClientMock,
  reportExportFailure: reportExportFailureMock,
}));

vi.mock("./telemetry.js", () => ({
  createTelemetryProviders: createTelemetryProvidersMock,
}));

vi.mock("./git.js", () => ({
  resolveGitBranch: resolveGitBranchMock,
}));

import {
  type Agento11yClient,
  createSecretRedactionSanitizer,
  type GenerationResult,
  type HookEvaluateRequest,
} from "@grafana/agento11y";
import type {
  SessionBeforeCompactEvent,
  SessionBeforeTreeEvent,
} from "@mariozechner/pi-coding-agent";
import registerExtension, { emitToolSpans } from "./index.js";
import { stablePiGenerationId } from "./lineage.js";
import { LocalReceiverError } from "./local.js";
import {
  mapAgentMessagesForHook,
  type PiAssistantMessage,
  type PiToolResult,
} from "./mappers.js";
import { ToolExecutions, type ToolObservation } from "./toolExecutions.js";

const fakeStartToolExecution = vi.fn(() => ({
  setResult: vi.fn(),
  setCallError: vi.fn(),
  end: vi.fn(),
  getError: vi.fn(),
}));

interface RecorderLike {
  setResult: (value: unknown) => void;
  setCallError: (error: Error) => void;
  setFirstTokenAt?: (firstTokenAt: Date) => void;
  startToolExecution: Agento11yClient["startToolExecution"];
}

interface ToolRecorderLike {
  setResult: ReturnType<typeof vi.fn>;
  setCallError: ReturnType<typeof vi.fn>;
  end: ReturnType<typeof vi.fn>;
  getError: ReturnType<typeof vi.fn>;
}

interface Agento11yLike {
  startStreamingGeneration: (
    seed: unknown,
    run: (recorder: RecorderLike) => Promise<void>,
  ) => Promise<void>;
  // Host summarization calls (compaction, branch summary) go through the
  // synchronous path. Optional, because the fakes in turn-path tests leave it
  // off. Any test that expects a summary export needs it: FakePi.emit
  // swallows a missing handler and the plugin's handlers swallow throws into
  // logger.error, so a fake without startGeneration makes a broken export
  // look like a passing test.
  startGeneration?: (
    seed: unknown,
    run: (recorder: RecorderLike) => Promise<void>,
  ) => Promise<void>;
  startToolExecution: ReturnType<typeof vi.fn>;
  shutdown: () => Promise<void>;
}

function assistantMessageUpdate(
  overrides?: Partial<{ type: string; delta: string }>,
) {
  return {
    message: {
      role: "assistant",
      content: [{ type: "text", text: "h" }],
      provider: "anthropic",
      model: "claude-sonnet-4",
      usage: {
        input: 0,
        output: 0,
        cacheRead: 0,
        cacheWrite: 0,
        totalTokens: 0,
      },
      stopReason: "stop",
      timestamp: Date.now(),
    },
    assistantMessageEvent: {
      type: overrides?.type ?? "text_delta",
      contentIndex: 0,
      delta: overrides?.delta ?? "h",
      partial: {},
    },
  };
}

class FakePi {
  handlers = new Map<string, (event: any, ctx: any) => Promise<void> | void>();
  getAllTools?: () => unknown;
  getActiveTools?: () => string[];

  on(event: string, handler: (event: any, ctx: any) => Promise<void> | void) {
    this.handlers.set(event, handler);
  }

  async emit(event: string, payload: any = {}, ctx: any = defaultCtx) {
    const handler = this.handlers.get(event);
    if (!handler) return;
    await handler(payload, ctx);
  }
}

// Pi's live model, as exposed on ctx.model. `id` (not `name`) is what
// assistant messages carry as their model, so the summary export path reads
// `id`.
const defaultModel = { provider: "anthropic", id: "claude-sonnet-4" };

beforeEach(() => {
  reportExportFailureMock.mockReset();
  loadGuardIntentMock.mockReset().mockReturnValue({
    enabled: false,
    failOpen: true,
    timeoutMs: 1500,
  });
});

const defaultCtx = {
  cwd: process.cwd(),
  sessionManager: {
    getSessionFile: () => "session-1",
    getSessionId: () => "sess-default-id",
  },
  model: defaultModel,
};

function makeCtx({
  sessionFile,
  sessionId,
  model = defaultModel,
}: {
  sessionFile?: string | (() => string | undefined);
  sessionId: string | (() => string);
  model?: { provider: string; id: string };
}) {
  const fileFn =
    typeof sessionFile === "function"
      ? sessionFile
      : () => sessionFile ?? "session-1";
  const idFn = typeof sessionId === "function" ? sessionId : () => sessionId;
  return {
    cwd: process.cwd(),
    sessionManager: {
      getSessionFile: fileFn,
      getSessionId: idFn,
    },
    model,
  };
}

// A fake session entry as returned by ReadonlySessionManager.getBranch().
// Loose on purpose: message entries carry `message`, compaction and
// branch_summary entries carry summary/usage/timestamp instead.
interface FakeBranchEntry {
  type: string;
  id: string;
  parentId: string | null;
  message?: unknown;
  timestamp?: string;
  summary?: string;
  tokensBefore?: number;
  usage?: unknown;
  fromHook?: boolean;
}

// ctxWithBranch is a fake ReadonlySessionManager that returns a static
// session branch. Turn tests track which assistant entry each turn_end
// should hit by swapping a shared `currentMessage` reference between turns,
// mirroring how the real pi runtime appends entries to the tree. Pass
// `{ model: null }` to simulate a session with no resolvable model.
function ctxWithBranch(
  sessionId: string,
  branch: FakeBranchEntry[] | (() => FakeBranchEntry[]),
  opts?: { model?: { provider: string; id: string } | null },
) {
  const model = opts ? (opts.model ?? undefined) : defaultModel;
  const branchFn = typeof branch === "function" ? branch : () => branch;
  return {
    cwd: process.cwd(),
    sessionManager: {
      getSessionFile: () => "pi-session.jsonl",
      getSessionId: () => sessionId,
      getHeader: () => ({
        type: "session",
        id: sessionId,
        timestamp: "2020-01-01T00:00:00.000Z",
      }),
      getBranch: branchFn,
    },
    model,
  };
}

// Finalized entries appear only after all message_end handlers settle.
function requestCtx(sessionId = "request-session") {
  const entries: FakeBranchEntry[] = [];
  const ctx = ctxWithBranch(sessionId, entries);
  Object.assign(ctx.sessionManager, { getEntries: () => entries });
  return { ctx, entries };
}

async function appendObservedUser(
  pi: FakePi,
  ctx: ReturnType<typeof ctxWithBranch>,
  entries: FakeBranchEntry[],
  text: string,
  timestamp = entries.length + 1,
) {
  const message = { role: "user", content: text, timestamp };
  await pi.emit("message_end", { message }, ctx);
  entries.push({
    type: "message",
    id: `u-${entries.length}`,
    parentId: null,
    message,
  });
  await pi.emit(
    "context_with_system",
    { messages: entries.map((entry) => entry.message) },
    ctx,
  );
}

function compactionGuardEvent(): SessionBeforeCompactEvent {
  return {
    type: "session_before_compact",
    reason: "manual",
    willRetry: false,
    signal: new AbortController().signal,
    branchEntries: [],
    customInstructions: "Falcon instructions",
    preparation: {
      firstKeptEntryId: "kept",
      tokensBefore: 400,
      isSplitTurn: true,
      settings: { enabled: true, reserveTokens: 100, keepRecentTokens: 50 },
      messagesToSummarize: [
        { role: "user", content: "Falcon user", timestamp: 1 },
      ],
      turnPrefixMessages: [
        { role: "user", content: "Falcon prefix", timestamp: 2 },
      ],
      previousSummary: "Falcon previous",
      fileOps: {
        read: new Set(["Falcon/read"]),
        written: new Set(["Falcon/written"]),
        edited: new Set(["Falcon/edited"]),
      },
    },
  };
}

function treeGuardEvent(): SessionBeforeTreeEvent {
  return {
    type: "session_before_tree",
    signal: new AbortController().signal,
    preparation: {
      targetId: "target",
      oldLeafId: "leaf",
      commonAncestorId: "common",
      userWantsSummary: true,
      customInstructions: "Falcon instructions",
      replaceInstructions: true,
      entriesToSummarize: [
        {
          type: "message",
          id: "user",
          parentId: null,
          timestamp: "2026-01-01T00:00:00Z",
          message: { role: "user", content: "Falcon user", timestamp: 1 },
        },
      ],
    },
  };
}

const summaryGuardCases = [
  {
    eventName: "session_before_compact",
    callKind: "compaction",
    createEvent: compactionGuardEvent,
  },
  {
    eventName: "session_before_tree",
    callKind: "branch_summary",
    createEvent: treeGuardEvent,
  },
];

function assistantMessage() {
  return {
    role: "assistant",
    content: [{ type: "text", text: "hello" }],
    provider: "anthropic",
    model: "claude-sonnet-4",
    usage: {
      input: 10,
      output: 20,
      cacheRead: 0,
      cacheWrite: 0,
      totalTokens: 30,
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
    },
    stopReason: "stop",
    timestamp: Date.now(),
  };
}

describe("extension lifecycle", () => {
  beforeEach(() => {
    loadConfigMock.mockReset();
    createAgento11yClientMock.mockReset();
    createTelemetryProvidersMock.mockReset();
    // Default: no git repo. Individual tests opt into a branch by overriding.
    resolveGitBranchMock.mockReset();
    resolveGitBranchMock.mockReturnValue(undefined);
    loggerMock.debug.mockReset();
    loggerMock.warn.mockReset();
    loggerMock.error.mockReset();
  });

  it.each([
    undefined,
    0,
    7,
  ])("uses assistant message_end timestamp and preserves reasoning=%s", async (reasoning) => {
    // `msg.timestamp` is set by pi providers when constructing the
    // AssistantMessage object — i.e. before the HTTP request — so it sits
    // near turn_start, not at stream completion. The plugin must instead
    // pick up Date.now() from the assistant `message_end` event, which
    // fires immediately after the provider stream's done/error event.
    let capturedSeed: { startedAt: Date } | undefined;
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
      setFirstTokenAt: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (seed, run) => {
        capturedSeed = seed as { startedAt: Date };
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    const msg = assistantMessage();
    if (reasoning !== undefined) Object.assign(msg.usage, { reasoning });
    // Deliberately ancient timestamp; if the plugin still uses
    // msg.timestamp, the assertion below will catch it.
    msg.timestamp = 1700000000000;

    await pi.emit("session_start");
    await pi.emit("turn_start");

    const beforeMessageEnd = Date.now();
    await pi.emit("message_end", { message: { role: "assistant" } });
    const afterMessageEnd = Date.now();

    await pi.emit("turn_end", { message: msg, toolResults: [] });

    expect(recorder.setResult).toHaveBeenCalledTimes(1);
    const result = recorder.setResult.mock.calls[0]![0] as {
      completedAt: Date;
      usage: Record<string, number>;
      metadata: Record<string, unknown>;
    };
    expect(result.usage).toEqual({
      inputTokens: 10,
      outputTokens: 20,
      totalTokens: 30,
      cacheReadInputTokens: 0,
      cacheWriteInputTokens: 0,
      ...(reasoning !== undefined ? { reasoningTokens: reasoning } : {}),
    });
    expect(Object.hasOwn(result.usage, "reasoningTokens")).toBe(
      reasoning !== undefined,
    );
    expect(result.metadata.cost_usd).toBe(0);
    const completedAt = result.completedAt.getTime();
    expect(completedAt).toBeGreaterThanOrEqual(beforeMessageEnd);
    expect(completedAt).toBeLessThanOrEqual(afterMessageEnd);
    expect(completedAt).not.toBe(msg.timestamp);

    // Sanity: startedAt is from turn_start and predates completedAt, so
    // duration is positive (not the ~0 we got from msg.timestamp before).
    expect(capturedSeed!.startedAt.getTime()).toBeLessThanOrEqual(completedAt);
  });

  it("falls back to msg.timestamp when no assistant message_end is observed", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
      setFirstTokenAt: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    const msg = assistantMessage();
    msg.timestamp = 1700000005000;

    await pi.emit("session_start");
    await pi.emit("turn_start");
    // No assistant message_end — simulates extension-stripped events or
    // older pi versions. Plugin should fall back to msg.timestamp.
    await pi.emit("turn_end", { message: msg, toolResults: [] });

    const result = recorder.setResult.mock.calls[0]![0] as {
      completedAt: Date;
    };
    expect(result.completedAt.getTime()).toBe(msg.timestamp);
  });

  it("keeps firstTokenAt within [startedAt, completedAt] when streaming", async () => {
    // Smoke check that the TTFT, startedAt and completedAt timestamps are
    // mutually consistent: with streaming + assistant message_end, TTFT
    // must not exceed the generation duration.
    let capturedSeed: { startedAt: Date } | undefined;
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
      setFirstTokenAt: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (seed, run) => {
        capturedSeed = seed as { startedAt: Date };
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    await pi.emit("message_update", assistantMessageUpdate());
    await pi.emit("message_end", { message: { role: "assistant" } });
    await pi.emit("turn_end", { message: assistantMessage(), toolResults: [] });

    expect(recorder.setFirstTokenAt).toHaveBeenCalledTimes(1);
    const firstTokenAt = (
      recorder.setFirstTokenAt.mock.calls[0]![0] as Date
    ).getTime();
    const startedAt = capturedSeed!.startedAt.getTime();
    const completedAt = (
      recorder.setResult.mock.calls[0]![0] as { completedAt: Date }
    ).completedAt.getTime();

    expect(startedAt).toBeLessThanOrEqual(firstTokenAt);
    expect(firstTokenAt).toBeLessThanOrEqual(completedAt);
  });

  it("records streaming generations and first-token time from message_update", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
      setFirstTokenAt: vi.fn(),
    };

    const sigil = {
      startGeneration: vi.fn(),
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    // Pi emits message_update events for each streamed chunk; only the first
    // one should be captured as the time-to-first-token.
    await pi.emit("message_update", assistantMessageUpdate({ delta: "he" }));
    await pi.emit("message_update", assistantMessageUpdate({ delta: "llo" }));
    await pi.emit("turn_end", { message: assistantMessage(), toolResults: [] });

    expect(sigil.startStreamingGeneration).toHaveBeenCalledTimes(1);
    expect(sigil.startGeneration).not.toHaveBeenCalled();
    expect(recorder.setFirstTokenAt).toHaveBeenCalledTimes(1);
    const firstTokenAt = recorder.setFirstTokenAt.mock.calls[0]![0] as Date;
    expect(firstTokenAt).toBeInstanceOf(Date);
    expect(Number.isNaN(firstTokenAt.getTime())).toBe(false);
  });

  it("does not call setFirstTokenAt when no message_update fires", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
      setFirstTokenAt: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    await pi.emit("turn_end", { message: assistantMessage(), toolResults: [] });

    expect(sigil.startStreamingGeneration).toHaveBeenCalledTimes(1);
    expect(recorder.setFirstTokenAt).not.toHaveBeenCalled();
  });

  it("ignores message_update for non-assistant roles", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
      setFirstTokenAt: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    // Defensive: pi only emits message_update for assistant streaming, but
    // ignore any other roles regardless to avoid mis-attributing TTFT.
    await pi.emit("message_update", {
      message: { role: "user", content: "hey", timestamp: Date.now() },
      assistantMessageEvent: { type: "text_delta", delta: "x" },
    });
    await pi.emit("turn_end", { message: assistantMessage(), toolResults: [] });

    expect(recorder.setFirstTokenAt).not.toHaveBeenCalled();
  });

  it("handles the happy path and exports one generation with user input", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "full",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    const { ctx, entries } = requestCtx();
    await pi.emit("session_start", {}, ctx);
    await pi.emit("turn_start", {}, ctx);
    await appendObservedUser(pi, ctx, entries, "hey");
    await pi.emit("tool_execution_start", {
      toolCallId: "c1",
      toolName: "read",
    });
    await pi.emit("tool_execution_end", { toolCallId: "c1", isError: false });
    await pi.emit(
      "turn_end",
      { message: assistantMessage(), toolResults: [] },
      ctx,
    );

    expect(sigil.startStreamingGeneration).toHaveBeenCalledTimes(1);
    expect(recorder.setResult).toHaveBeenCalledTimes(1);
    expect(recorder.setCallError).not.toHaveBeenCalled();

    const result = recorder.setResult.mock.calls[0]![0] as {
      input?: Array<{
        role: string;
        parts?: Array<{ type: string; text?: string }>;
      }>;
    };
    expect(result.input).toBeDefined();
    expect(result.input).toHaveLength(1);
    expect(result.input?.[0]?.role).toBe("user");
    expect(result.input?.[0]?.parts?.[0]).toEqual({
      type: "text",
      text: "hey",
    });
  });

  it("force flushes telemetry after exporting a turn", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };
    const telemetry = {
      tracer: { tracer: true },
      meter: { meter: true },
      forceFlush: vi.fn(async () => {}),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
      otlp: { endpoint: "http://localhost:4318", headers: {} },
    });
    createTelemetryProvidersMock.mockReturnValue(telemetry);
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    await pi.emit("turn_end", { message: assistantMessage(), toolResults: [] });

    expect(createTelemetryProvidersMock).toHaveBeenCalledWith(
      {
        endpoint: "http://localhost:4318",
        headers: {},
      },
      "sess-default-id",
    );
    expect(createAgento11yClientMock).toHaveBeenCalledWith(
      expect.anything(),
      expect.objectContaining({
        tracer: telemetry.tracer,
        meter: telemetry.meter,
      }),
    );
    expect(telemetry.forceFlush).toHaveBeenCalledTimes(1);
  });

  it("does not print telemetry flush failures", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };
    const telemetry = {
      tracer: { tracer: true },
      meter: { meter: true },
      forceFlush: vi.fn(async () => {
        throw new Error("flush timeout");
      }),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
      otlp: { endpoint: "http://localhost:4318", headers: {} },
    });
    createTelemetryProvidersMock.mockReturnValue(telemetry);
    createAgento11yClientMock.mockReturnValue(sigil);

    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      const pi = new FakePi();
      registerExtension(pi as any);

      await pi.emit("session_start");
      await pi.emit("turn_start");
      await pi.emit("turn_end", {
        message: assistantMessage(),
        toolResults: [],
      });
      await Promise.resolve();

      expect(telemetry.forceFlush).toHaveBeenCalledTimes(1);
      expect(warn).not.toHaveBeenCalled();
      expect(error).not.toHaveBeenCalled();
    } finally {
      warn.mockRestore();
      error.mockRestore();
    }
  });

  it("leaves input empty on a tool-loop continuation with no user message_end", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "full",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    const { ctx, entries } = requestCtx();
    await pi.emit("session_start", {}, ctx);

    // Turn 1: a finalized user occurrence is observed in the request.
    await pi.emit("turn_start", {}, ctx);
    await appendObservedUser(pi, ctx, entries, "hey");
    await pi.emit(
      "turn_end",
      { message: assistantMessage(), toolResults: [] },
      ctx,
    );

    // Turn 2: observing the same occurrence must not capture it twice.
    await pi.emit("turn_start", {}, ctx);
    await pi.emit(
      "context_with_system",
      { messages: entries.map((entry) => entry.message) },
      ctx,
    );
    await pi.emit(
      "turn_end",
      { message: assistantMessage(), toolResults: [] },
      ctx,
    );

    expect(sigil.startStreamingGeneration).toHaveBeenCalledTimes(2);
    expect(recorder.setResult).toHaveBeenCalledTimes(2);

    const turn1 = recorder.setResult.mock.calls[0]![0] as { input?: unknown[] };
    const turn2 = recorder.setResult.mock.calls[1]![0] as { input?: unknown[] };
    expect(turn1.input).toBeDefined();
    expect(turn1.input).toHaveLength(1);
    expect(turn2.input).toBeUndefined();
  });

  it("clamps startedAt when msg.timestamp precedes turnStartTime", async () => {
    let capturedSeed: any;
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (seed, run) => {
        capturedSeed = seed;
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");

    // Simulate msg.timestamp that is earlier than turnStartTime
    // (can happen with clock adjustments)
    const msg = assistantMessage();
    msg.timestamp = Date.now() - 5000;

    await pi.emit("turn_end", { message: msg, toolResults: [] });

    expect(sigil.startStreamingGeneration).toHaveBeenCalledTimes(1);
    // startedAt must be <= completedAt
    const startedAt = capturedSeed.startedAt.getTime();
    const completedAt = msg.timestamp;
    expect(startedAt).toBeLessThanOrEqual(completedAt);
  });

  it("emits tool execution spans on turn_end", async () => {
    const toolRecorders: ToolRecorderLike[] = [];
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
    };

    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({
          ...recorder,
          startToolExecution: sigil.startToolExecution,
        });
      }),
      startToolExecution: vi.fn(() => {
        const tr: ToolRecorderLike = {
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        };
        toolRecorders.push(tr);
        return tr;
      }),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    await pi.emit("tool_execution_start", {
      toolCallId: "c1",
      toolName: "read",
    });
    await pi.emit("tool_execution_end", { toolCallId: "c1", isError: false });
    await pi.emit("tool_execution_start", {
      toolCallId: "c2",
      toolName: "write",
    });
    await pi.emit("tool_execution_end", { toolCallId: "c2", isError: true });

    const msg = assistantMessage();
    (msg as any).content = [
      { type: "toolCall", id: "c1", name: "read", arguments: { path: "a.go" } },
      {
        type: "toolCall",
        id: "c2",
        name: "write",
        arguments: { path: "b.go" },
      },
    ];

    await pi.emit("turn_end", { message: msg, toolResults: [] });

    expect(sigil.startToolExecution).toHaveBeenCalledTimes(2);
    expect(toolRecorders).toHaveLength(2);
    expect(toolRecorders[0]!.end).toHaveBeenCalled();
    expect(toolRecorders[1]!.end).toHaveBeenCalled();
    expect(toolRecorders[1]!.setCallError).toHaveBeenCalled();
  });

  it("swallows sigil failures instead of throwing", async () => {
    const sigil = {
      startStreamingGeneration: vi.fn(async () => {
        throw new Error("transport down");
      }),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const warn = vi.spyOn(console, "warn").mockImplementation(() => {});
    const error = vi.spyOn(console, "error").mockImplementation(() => {});
    try {
      const pi = new FakePi();
      registerExtension(pi as any);

      await pi.emit("session_start");
      await pi.emit("turn_start");

      await expect(
        pi.emit("turn_end", { message: assistantMessage(), toolResults: [] }),
      ).resolves.toBeUndefined();

      // Never touch the terminal: it would corrupt pi's TUI frame.
      expect(warn).not.toHaveBeenCalled();
      expect(error).not.toHaveBeenCalled();
    } finally {
      warn.mockRestore();
      error.mockRestore();
    }
  });

  it.each([
    "turn",
    "compaction",
    "tree",
    "shutdown",
    "replacement",
  ])("reports %s export loss without disrupting the host", async (operation) => {
    const fail = async () => {
      throw new Error("private transport details");
    };
    const sigil = {
      startStreamingGeneration: vi.fn(fail),
      startGeneration: vi.fn(fail),
      shutdown: vi.fn(async () => {}),
    };
    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);
    const pi = new FakePi();
    registerExtension(pi as any);
    await pi.emit("session_start");
    const entry = {
      id: "failed-summary",
      summary: "summary",
      timestamp: new Date().toISOString(),
    };
    if (operation === "turn") {
      await pi.emit("turn_start");
      await pi.emit("turn_end", {
        message: assistantMessage(),
        toolResults: [],
      });
    } else if (operation === "compaction") {
      await pi.emit("session_compact", { compactionEntry: entry });
    } else if (operation === "tree") {
      await pi.emit("session_tree", { summaryEntry: entry });
    } else {
      sigil.shutdown.mockImplementation(fail);
      await pi.emit(
        operation === "shutdown" ? "session_shutdown" : "session_start",
      );
    }
    expect(reportExportFailureMock).toHaveBeenCalledExactlyOnceWith(sigil);
    expect(loggerMock.debug.mock.calls.map(([message]) => message)).not.toEqual(
      expect.arrayContaining([expect.stringContaining("generation queued")]),
    );
  });

  it("warns and skips when assistant message shape is invalid", async () => {
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
    };
    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    // Missing required fields (e.g. usage, content) — should fail validation.
    await pi.emit("turn_end", {
      message: { role: "assistant" },
      toolResults: [],
    });

    expect(sigil.startStreamingGeneration).not.toHaveBeenCalled();
    expect(loggerMock.warn).toHaveBeenCalledWith(
      expect.stringContaining("did not validate"),
    );
  });

  it("uses sessionId, not file basename, as conversationId", async () => {
    // Two distinct pi sessions whose session files share a basename
    // (e.g. extensions that spawn child sessions under <root>/run-N/session.jsonl)
    // must emit distinct conversationIds.
    const seeds: Array<{ conversationId?: string }> = [];
    const recorder = { setResult: vi.fn(), setCallError: vi.fn() };
    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (seed, run) => {
        seeds.push(seed as { conversationId?: string });
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    // Session 1: filename basename === "session.jsonl", uuid AAA
    const ctxA = makeCtx({
      sessionFile: "/tmp/runs/run-0/session.jsonl",
      sessionId: "019dd89e-ffad-76ae-9f80-454acd646039",
    });
    await pi.emit("session_start", {}, ctxA);
    await pi.emit("turn_start", {}, ctxA);
    await pi.emit(
      "turn_end",
      {
        message: assistantMessage(),
        toolResults: [],
      },
      ctxA,
    );
    await pi.emit("session_shutdown", {}, ctxA);

    // Session 2: same basename, different uuid BBB
    const ctxB = makeCtx({
      sessionFile: "/tmp/runs/run-1/session.jsonl",
      sessionId: "019de579-98b4-7619-9157-8a6a4f61d487",
    });
    await pi.emit("session_start", {}, ctxB);
    await pi.emit("turn_start", {}, ctxB);
    await pi.emit(
      "turn_end",
      {
        message: assistantMessage(),
        toolResults: [],
      },
      ctxB,
    );

    expect(seeds).toHaveLength(2);
    expect(seeds[0]!.conversationId).toBe(
      "019dd89e-ffad-76ae-9f80-454acd646039",
    );
    expect(seeds[1]!.conversationId).toBe(
      "019de579-98b4-7619-9157-8a6a4f61d487",
    );
    expect(seeds[0]!.conversationId).not.toBe(seeds[1]!.conversationId);
  });

  it("refreshes conversationId per turn when sessionId changes mid-life", async () => {
    // SessionManager reassigns this.sessionId on fork/branch
    // (session-manager.js:927,961). The plugin must observe the current
    // sessionId at every turn_end, not just at session_start.
    const seeds: Array<{ conversationId?: string }> = [];
    const recorder = { setResult: vi.fn(), setCallError: vi.fn() };
    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (seed, run) => {
        seeds.push(seed as { conversationId?: string });
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    let currentId = "id-before-fork";
    const ctx = makeCtx({
      sessionFile: "/tmp/sess/session.jsonl",
      sessionId: () => currentId,
    });

    await pi.emit("session_start", {}, ctx);
    await pi.emit("turn_start", {}, ctx);
    await pi.emit(
      "turn_end",
      {
        message: assistantMessage(),
        toolResults: [],
      },
      ctx,
    );

    // Simulate fork/branch: sessionManager swaps sessionId.
    currentId = "id-after-fork";

    await pi.emit("turn_start", {}, ctx);
    await pi.emit(
      "turn_end",
      {
        message: assistantMessage(),
        toolResults: [],
      },
      ctx,
    );

    expect(seeds).toHaveLength(2);
    expect(seeds[0]!.conversationId).toBe("id-before-fork");
    expect(seeds[1]!.conversationId).toBe("id-after-fork");
  });

  it("yields undefined conversationId when sessionId is empty (no-session mode)", async () => {
    // session-manager.js:430 initializes sessionId to "" before newSession()
    // runs, and --no-session never assigns one. We must not emit a literal
    // empty string as the conversationId.
    let capturedSeed: { conversationId?: string } | undefined;
    const recorder = { setResult: vi.fn(), setCallError: vi.fn() };
    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (seed, run) => {
        capturedSeed = seed as { conversationId?: string };
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    const ctx = makeCtx({ sessionFile: undefined, sessionId: "" });

    await pi.emit("session_start", {}, ctx);
    await pi.emit("turn_start", {}, ctx);
    await pi.emit(
      "turn_end",
      {
        message: assistantMessage(),
        toolResults: [],
      },
      ctx,
    );

    expect(capturedSeed).toBeDefined();
    expect(capturedSeed!.conversationId).toBeUndefined();
  });

  describe.each(
    (
      [
        "full",
        "no_tool_content",
        "full_with_metadata_spans",
        "metadata_only",
      ] as const
    ).flatMap((capture) =>
      (["parts", "content"] as const).map((form) => ({ capture, form })),
    ),
  )("guards (context redaction recording: $capture, $form)", ({
    capture,
    form,
  }) => {
    // A guard-only pattern: the plugin's own secret redaction doesn't know it,
    // so only the guard's transform can remove it from what is recorded.
    const PROMPT = "Status update on Project Falcon for the board";
    const REDACTED = "Status update on [REDACTED] for the board";

    function setupGuardedTurn(transformedText?: string) {
      const seeds: Array<{ conversationTitle?: string }> = [];
      const recorder = {
        setResult: vi.fn(),
        setCallError: vi.fn(),
        setFirstTokenAt: vi.fn(),
      };
      const evaluateHook = vi.fn().mockResolvedValue({
        action: "allow",
        evaluations: [],
        ...(transformedText !== undefined
          ? {
              transformedInput: {
                messages: [
                  {
                    role: "user",
                    name: "pi:0",
                    ...(form === "content"
                      ? { content: transformedText }
                      : { parts: [{ type: "text", text: transformedText }] }),
                  },
                ],
              },
            }
          : {}),
      });
      const sigil = {
        startStreamingGeneration: vi.fn(async (seed, run) => {
          seeds.push(seed as { conversationTitle?: string });
          await run(recorder);
        }),
        startToolExecution: vi.fn(() => ({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        })),
        shutdown: vi.fn(async () => {}),
        evaluateHook,
      } as Agento11yLike & { evaluateHook: ReturnType<typeof vi.fn> };

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: capture,
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);
      return { seeds, recorder, evaluateHook };
    }

    async function runTurn(pi: FakePi, baseCtx = defaultCtx) {
      const { ctx: request, entries } = requestCtx();
      const ctx = {
        ...baseCtx,
        sessionManager: {
          ...baseCtx.sessionManager,
          ...request.sessionManager,
        },
      };
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      const user = { role: "user", content: PROMPT, timestamp: 1 };
      await pi.emit("message_end", { message: user }, ctx);
      entries.push({
        type: "message",
        id: "u1",
        parentId: null,
        message: user,
      });
      const event = { messages: [{ ...user }] };
      const result = (await pi.handlers.get("context_with_system")!(
        event,
        ctx,
      )) as { messages: typeof event.messages } | undefined;
      await pi.emit("message_end", { message: { role: "assistant" } }, ctx);
      await pi.emit(
        "turn_end",
        { message: assistantMessage(), toolResults: [] },
        ctx,
      );
      return { event, result };
    }

    function namedSession(name: string) {
      return {
        ...defaultCtx,
        sessionManager: {
          ...defaultCtx.sessionManager,
          getSessionName: () => name,
        },
      };
    }

    function recordedInputText(recorder: {
      setResult: ReturnType<typeof vi.fn>;
    }): string[] {
      const result = recorder.setResult.mock.calls[0]![0] as {
        input?: Array<{ parts: Array<{ text?: string }> }>;
      };
      return (result.input ?? []).flatMap((m) =>
        m.parts.map((part) => part.text ?? ""),
      );
    }

    it("records the redacted prompt and title, not the original", async () => {
      const { seeds, recorder, evaluateHook } = setupGuardedTurn(REDACTED);
      const pi = new FakePi();
      registerExtension(pi as any);

      const { event, result } = await runTurn(pi);

      expect(evaluateHook).toHaveBeenCalledTimes(1);
      expect(event.messages[0]!.content).toBe(PROMPT);
      expect(result?.messages).not.toBe(event.messages);
      expect(result?.messages[0]?.content).toBe(REDACTED);
      expect(recordedInputText(recorder)).toEqual(
        capture === "metadata_only" ? [] : [REDACTED],
      );
      if (capture === "metadata_only") {
        expect(seeds[0]!.conversationTitle).toBe("request-session");
      } else {
        expect(seeds[0]!.conversationTitle).toContain("[REDACTED]");
      }
      expect(seeds[0]!.conversationTitle).not.toContain("Falcon");
    });

    // pi prefers a user-set session name over the first prompt. No guard sees
    // the name, so it is redacted with what the guard removed from the prompt.
    it.each([
      ["is the prompt", PROMPT],
      ["quotes the redacted value", "Project Falcon notes"],
    ])("redacts a session name that %s", async (_case, name) => {
      const { seeds } = setupGuardedTurn(REDACTED);
      const pi = new FakePi();
      registerExtension(pi as any);

      await runTurn(pi, namedSession(name));

      expect(seeds[0]!.conversationTitle).toContain("[REDACTED]");
      expect(seeds[0]!.conversationTitle).not.toContain("Falcon");
    });

    // A guard that redacts the whole prompt doesn't say which part was
    // sensitive, so a name quoting any of the prompt is redacted word by word.
    it("redacts a session name quoting a prompt redacted to one token", async () => {
      const { seeds } = setupGuardedTurn("[REDACTED]");
      const pi = new FakePi();
      registerExtension(pi as any);

      await runTurn(pi, namedSession("Project Falcon"));

      expect(seeds[0]!.conversationTitle).toContain("[REDACTED]");
      expect(seeds[0]!.conversationTitle).not.toContain("Falcon");
    });

    it("omits capture and preserves native text for an invalid empty transform", async () => {
      const { seeds, recorder } = setupGuardedTurn("");
      const pi = new FakePi();
      registerExtension(pi as any);

      const { event, result } = await runTurn(pi);

      expect(event.messages[0]!.content).toBe(PROMPT);
      expect(result).toBeUndefined();
      expect(recordedInputText(recorder)).toEqual([]);
      // An unprovable transform cannot authorize a body or prompt title.
      const seed = seeds[0] as {
        conversationTitle?: string;
        conversationId?: string;
      };
      expect(seed.conversationTitle).toBe(seed.conversationId);
      expect(seed.conversationTitle).not.toContain("Falcon");
    });

    it("records the prompt as sent when the guard changes nothing", async () => {
      const { seeds, recorder } = setupGuardedTurn();
      const pi = new FakePi();
      registerExtension(pi as any);

      await runTurn(pi);

      expect(recordedInputText(recorder)).toEqual(
        capture === "metadata_only" ? [] : [PROMPT],
      );
      if (capture === "metadata_only") {
        expect(seeds[0]!.conversationTitle).toBe("request-session");
      } else {
        expect(seeds[0]!.conversationTitle).toContain("Falcon");
      }
    });
  });

  describe("guards (tool_call wiring)", () => {
    function makeRecorder() {
      return {
        setResult: vi.fn(),
        setCallError: vi.fn(),
        setFirstTokenAt: vi.fn(),
      };
    }

    function makeAgento11yLike(
      evaluateHook?: ReturnType<typeof vi.fn>,
    ): Agento11yLike & { evaluateHook?: ReturnType<typeof vi.fn> } {
      const recorder = makeRecorder();
      return {
        startStreamingGeneration: vi.fn(async (_seed, run) => {
          await run({
            ...recorder,
            startToolExecution: fakeStartToolExecution,
          });
        }),
        startToolExecution: vi.fn(() => ({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        })),
        shutdown: vi.fn(async () => {}),
        ...(evaluateHook ? { evaluateHook } : {}),
      } as Agento11yLike & { evaluateHook?: ReturnType<typeof vi.fn> };
    }

    it("does not call evaluateHook when guards are disabled", async () => {
      const evaluateHook = vi.fn();
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: false, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      const handler = fakePi.handlers.get("tool_call")!;
      const result = await handler(
        { toolCallId: "c1", toolName: "bash", input: { command: "ls" } },
        defaultCtx,
      );

      expect(evaluateHook).not.toHaveBeenCalled();
      expect(result).toBeUndefined();
    });

    it("returns undefined (allow) when guards allow the tool call", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      const handler = fakePi.handlers.get("tool_call")!;
      const result = await handler(
        { toolCallId: "c1", toolName: "bash", input: { command: "ls" } },
        defaultCtx,
      );

      expect(evaluateHook).toHaveBeenCalledTimes(1);
      expect(result).toBeUndefined();
    });

    it("reads the current session ID for every tool guard", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);
      let currentId = "guard-before-fork";
      let unavailable = false;
      const ctx = makeCtx({
        sessionId: () => {
          if (unavailable) throw new Error("session ID unavailable");
          return currentId;
        },
      });

      await fakePi.emit("session_start", {}, ctx);
      const handler = fakePi.handlers.get("tool_call")!;
      const event = {
        toolCallId: "c1",
        toolName: "bash",
        input: { command: "ls" },
      };
      await handler(event, ctx);
      currentId = "guard-after-fork";
      await handler(event, ctx);
      unavailable = true;
      await handler(event, ctx);

      expect(evaluateHook).toHaveBeenCalledTimes(3);
      expect(
        evaluateHook.mock.calls.map(
          ([req]) =>
            (req as { context: { conversationId?: string } }).context
              .conversationId,
        ),
      ).toEqual(["guard-before-fork", "guard-after-fork", undefined]);
    });

    it("returns { block, reason } when guards deny the tool call", async () => {
      const evaluateHook = vi.fn().mockResolvedValue({
        action: "deny",
        reason: "blocked rm -rf",
        evaluations: [],
      });
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      const handler = fakePi.handlers.get("tool_call")!;
      const result = await handler(
        { toolCallId: "c1", toolName: "bash", input: { command: "rm -rf /" } },
        defaultCtx,
      );

      expect(result).toMatchObject({ block: true });
      const reason = (result as unknown as { reason: string }).reason;
      expect(reason).toContain("blocked rm -rf");
      expect(reason).toContain("A Grafana Agent Observability policy");
      expect(reason).toContain('"bash"');
      expect(reason).toContain("Stop and tell the user");
    });

    it("forwards the model cached from the current assistant message_end", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      await fakePi.emit("message_end", { message: assistantMessage() });
      const handler = fakePi.handlers.get("tool_call")!;
      await handler(
        { toolCallId: "c1", toolName: "bash", input: { command: "ls" } },
        defaultCtx,
      );

      const req = evaluateHook.mock.calls[0]![0] as {
        context: { model: { provider: string; name: string } };
      };
      expect(req.context.model).toEqual({
        provider: "anthropic",
        name: "claude-sonnet-4",
      });
    });

    it("falls back to unknown model when no assistant message has ended yet", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      const handler = fakePi.handlers.get("tool_call")!;
      await handler(
        { toolCallId: "c1", toolName: "bash", input: { command: "ls" } },
        defaultCtx,
      );

      const req = evaluateHook.mock.calls[0]![0] as {
        context: { model: { provider: string; name: string } };
      };
      expect(req.context.model).toEqual({
        provider: "unknown",
        name: "unknown",
      });
    });

    it("clears the cached model on session_shutdown", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      await fakePi.emit("message_end", { message: assistantMessage() });
      await fakePi.emit("session_shutdown");

      // Re-init session and immediately try a tool_call (no assistant message yet).
      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      const handler = fakePi.handlers.get("tool_call")!;
      await handler(
        { toolCallId: "c1", toolName: "bash", input: { command: "ls" } },
        defaultCtx,
      );

      const req = evaluateHook.mock.calls[0]![0] as {
        context: { model: { provider: string; name: string } };
      };
      expect(req.context.model).toEqual({
        provider: "unknown",
        name: "unknown",
      });
    });

    it("applies transformedInput tool args to event.input via in-place mutation", async () => {
      const evaluateHook = vi.fn().mockResolvedValue({
        action: "allow",
        evaluations: [],
        transformedInput: {
          output: [
            {
              role: "assistant",
              parts: [
                {
                  type: "tool_call",
                  toolCall: {
                    id: "c1",
                    name: "bash",
                    inputJSON: '{"command":"echo [REDACTED]"}',
                  },
                },
              ],
            },
          ],
        },
      });
      const sigil = makeAgento11yLike(evaluateHook);

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      await fakePi.emit("turn_start");
      const handler = fakePi.handlers.get("tool_call")!;
      const event = {
        toolCallId: "c1",
        toolName: "bash",
        input: { command: "echo sk-real-secret" },
      };
      const result = await handler(event, defaultCtx);

      // Allow the call (no block) but mutate input in place.
      expect(result).toBeUndefined();
      expect(event.input).toEqual({ command: "echo [REDACTED]" });
    });
  });

  describe("guards (context wiring — preflight transform)", () => {
    function makeRecorder() {
      return {
        setResult: vi.fn(),
        setCallError: vi.fn(),
        setFirstTokenAt: vi.fn(),
      };
    }

    function makeAgento11yLike(
      evaluateHook?: ReturnType<typeof vi.fn>,
    ): Agento11yLike & { evaluateHook?: ReturnType<typeof vi.fn> } {
      const recorder = makeRecorder();
      return {
        startStreamingGeneration: vi.fn(async (_seed, run) => {
          await run({
            ...recorder,
            startToolExecution: fakeStartToolExecution,
          });
        }),
        startToolExecution: vi.fn(() => ({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        })),
        shutdown: vi.fn(async () => {}),
        ...(evaluateHook ? { evaluateHook } : {}),
      } as Agento11yLike & { evaluateHook?: ReturnType<typeof vi.fn> };
    }

    function preflightConfig() {
      return {
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" as const },
        agentName: "pi",
        contentCapture: "metadata_only" as const,
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      };
    }

    it("does not call evaluateHook when guards are disabled", async () => {
      const evaluateHook = vi.fn();
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue({
        ...preflightConfig(),
        guards: { enabled: false, timeoutMs: 1500, failOpen: true },
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      const result = await handler(
        {
          messages: [{ role: "user", content: "hello", timestamp: 1 }],
        },
        defaultCtx,
      );

      expect(evaluateHook).not.toHaveBeenCalled();
      expect(result).toBeUndefined();
    });

    it("replaces outgoing messages with redacted text from transformedInput", async () => {
      const evaluateHook = vi.fn().mockResolvedValue({
        action: "allow",
        evaluations: [],
        transformedInput: {
          messages: [
            {
              role: "user",
              name: "pi:0",
              parts: [
                {
                  type: "text",
                  text: "my email is [REDACTED_EMAIL]",
                },
              ],
            },
          ],
        },
      });
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      const piMessages = [
        {
          role: "user",
          content: "my email is leak@example.com",
          timestamp: 1,
        },
      ];
      const result = await handler({ messages: piMessages }, defaultCtx);

      expect(evaluateHook).toHaveBeenCalledTimes(1);
      const [_req, override] = evaluateHook.mock.calls[0]!;
      expect(override).toEqual({
        enabled: true,
        phases: ["preflight"],
        failOpen: false,
        strictTransforms: true,
      });
      expect(result).toEqual({
        messages: [
          { ...piMessages[0], content: "my email is [REDACTED_EMAIL]" },
        ],
      });
      expect((result as any).messages).not.toBe(piMessages);
      expect(piMessages[0]!.content).toBe("my email is leak@example.com");
    });

    it("reads the current session ID for every context guard", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);
      let currentId = "guard-before-fork";
      let unavailable = false;
      const ctx = makeCtx({
        sessionId: () => {
          if (unavailable) throw new Error("session ID unavailable");
          return currentId;
        },
      });

      await fakePi.emit("session_start", {}, ctx);
      const handler = fakePi.handlers.get("context_with_system")!;
      const event = {
        messages: [{ role: "user", content: "hello", timestamp: 1 }],
      };
      await handler(event, ctx);
      currentId = "guard-after-fork";
      await handler(event, ctx);
      unavailable = true;
      await handler(event, ctx);

      expect(evaluateHook).toHaveBeenCalledTimes(3);
      expect(
        evaluateHook.mock.calls.map(
          ([req]) =>
            (req as { context: { conversationId?: string } }).context
              .conversationId,
        ),
      ).toEqual(["guard-before-fork", "guard-after-fork", undefined]);
    });

    it("returns undefined when the server emits no transformedInput", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      const piMessages = [{ role: "user", content: "hello", timestamp: 1 }];
      const result = await handler({ messages: piMessages }, defaultCtx);
      expect(result).toBeUndefined();
      expect(piMessages[0]!.content).toBe("hello");
    });

    it("fails open (no transform) when evaluateHook throws", async () => {
      const evaluateHook = vi.fn().mockRejectedValue(new Error("timeout"));
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      const piMessages = [
        { role: "user", content: "hello secret@example.com", timestamp: 1 },
      ];
      const result = await handler({ messages: piMessages }, defaultCtx);
      expect(result).toBeUndefined();
      expect(piMessages[0]!.content).toBe("hello secret@example.com");
    });

    it("passes through unchanged when redacted message count diverges", async () => {
      // Only one outgoing message but the server returned two. Pi keeps
      // the originals: we refuse to apply a misaligned redaction.
      loggerMock.debug.mockReset();
      const evaluateHook = vi.fn().mockResolvedValue({
        action: "allow",
        evaluations: [],
        transformedInput: {
          messages: [
            {
              role: "user",
              name: "pi:0",
              parts: [{ type: "text", text: "a" }],
            },
            {
              role: "user",
              name: "pi:1",
              parts: [{ type: "text", text: "b" }],
            },
          ],
        },
      });
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      const piMessages = [{ role: "user", content: "original", timestamp: 1 }];
      const result = await handler({ messages: piMessages }, defaultCtx);
      expect(result).toBeUndefined();
      expect(piMessages[0]!.content).toBe("original");
      expect(loggerMock.warn).toHaveBeenCalledWith(
        expect.stringContaining("preflight transform dropped"),
      );
    });

    it("keeps thinking parts on assistant messages untouched during redaction", async () => {
      const evaluateHook = vi.fn().mockResolvedValue({
        action: "allow",
        evaluations: [],
        transformedInput: {
          messages: [
            {
              role: "user",
              name: "pi:0",
              parts: [{ type: "text", text: "hi [REDACTED]" }],
            },
            {
              role: "assistant",
              name: "pi:1",
              parts: [{ type: "text", text: "answer" }],
            },
          ],
        },
      });
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      const piMessages = [
        { role: "user", content: "hi secret@example.com", timestamp: 1 },
        {
          role: "assistant",
          content: [
            { type: "thinking", thinking: "opaque-sig" },
            { type: "text", text: "original" },
          ],
          provider: "anthropic",
          model: "claude-sonnet-4",
          usage: {
            input: 0,
            output: 0,
            cacheRead: 0,
            cacheWrite: 0,
            totalTokens: 0,
          },
          stopReason: "stop",
          timestamp: 2,
        },
      ];
      const result = (await handler(
        { messages: piMessages },
        defaultCtx,
      )) as any;

      expect(piMessages[0]!.content).toBe("hi secret@example.com");
      expect(result.messages[0]!.content).toBe("hi [REDACTED]");
      // Thinking part preserved unchanged on the copied assistant message.
      expect(result.messages[1].content[0]).toBe(
        (piMessages[1]!.content as any[])[0],
      );
      const asst = result.messages[1] as {
        content: Array<{ type: string; text?: string; thinking?: string }>;
      };
      expect(asst.content[0]).toEqual({
        type: "thinking",
        thinking: "opaque-sig",
      });
      expect(asst.content[1]).toMatchObject({
        type: "text",
        text: "answer",
      });
    });

    it("uses the current model on the first ordinary preflight", async () => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      await handler(
        {
          messages: [{ role: "user", content: "hello", timestamp: 1 }],
        },
        defaultCtx,
      );
      const req = evaluateHook.mock.calls[0]![0] as {
        context: { model: { provider: string; name: string } };
      };
      expect(req.context.model).toEqual({
        provider: defaultModel.provider,
        name: defaultModel.id,
      });
    });

    it.each([
      {
        model: { provider: "openai", id: "switched-model" },
        expected: { provider: "openai", name: "switched-model" },
      },
      {
        model: { provider: "pi", id: "virtual", api: "pi-virtual" },
        expected: { provider: "unknown", name: "unknown" },
      },
      { model: undefined, expected: { provider: "unknown", name: "unknown" } },
    ])("uses current ordinary model $model, but the previous assistant for tool guards", async ({
      model,
      expected,
    }) => {
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      loadConfigMock.mockResolvedValue({
        ...preflightConfig(),
        autoTags: {
          user: "auto-user",
          team: "auto-team",
          "git.branch": "auto-branch",
        },
        configuredTags: {
          team: "configured-team",
          cwd: "configured-cwd",
          "git.branch": "configured-branch",
        },
      });
      resolveGitBranchMock.mockReturnValue("builtin-branch");
      createAgento11yClientMock.mockReturnValue(
        makeAgento11yLike(evaluateHook),
      );
      const pi = new FakePi();
      registerExtension(pi as any);
      const ctx = { ...defaultCtx, cwd: "/workspace", model };
      await pi.emit("session_start", {}, ctx);
      await pi.emit("message_end", { message: assistantMessage() }, ctx);
      await pi.emit(
        "context_with_system",
        { messages: [{ role: "user", content: "hello", timestamp: 1 }] },
        ctx,
      );
      await pi.emit(
        "tool_call",
        { toolCallId: "c1", toolName: "bash", input: { command: "ls" } },
        ctx,
      );
      expect(evaluateHook).toHaveBeenCalledTimes(2);
      const ordinary = evaluateHook.mock.calls[0]![0] as any;
      const tool = evaluateHook.mock.calls[1]![0] as any;
      expect(ordinary.context.model).toEqual(expected);
      expect(tool.context.model).toEqual({
        provider: "anthropic",
        name: "claude-sonnet-4",
      });
      const tags = {
        user: "auto-user",
        team: "configured-team",
        cwd: "/workspace",
        "git.branch": "builtin-branch",
      };
      expect(ordinary.context.tags).toEqual(tags);
      expect(tool.context.tags).toEqual(tags);
    });

    it("applies redacted tool-result content from the server's tool_result part", async () => {
      // Regression for the bug where the plugin only walked text parts and
      // silently dropped the server's redacted `tool_result.content`. The
      // server transforms ToolResult.Content in place and returns it on the
      // same tool_result part, not as a synthetic text part.
      const evaluateHook = vi.fn().mockResolvedValue({
        action: "allow",
        evaluations: [],
        transformedInput: {
          messages: [
            {
              role: "user",
              name: "pi:0",
              parts: [{ type: "text", text: "run it" }],
            },
            {
              role: "tool",
              name: "pi:1",
              parts: [
                {
                  type: "tool_result",
                  toolResult: {
                    toolCallId: "c1",
                    name: "bash",
                    content: "token=[REDACTED_API_KEY]",
                  },
                },
              ],
            },
          ],
        },
      });
      const sigil = makeAgento11yLike(evaluateHook);
      loadConfigMock.mockResolvedValue(preflightConfig());
      createAgento11yClientMock.mockReturnValue(sigil);

      const fakePi = new FakePi();
      registerExtension(fakePi as any);

      await fakePi.emit("session_start");
      const handler = fakePi.handlers.get("context_with_system")!;
      const piMessages = [
        { role: "user", content: "run it", timestamp: 1 },
        {
          role: "toolResult",
          toolCallId: "c1",
          toolName: "bash",
          content: [{ type: "text", text: "token=sk-LEAKED" }],
          isError: false,
          timestamp: 2,
        },
      ];
      const result = await handler({ messages: piMessages }, defaultCtx);
      expect((result as any).messages).not.toBe(piMessages);
      expect((result as any).messages[0]).toBe(piMessages[0]);
      expect((piMessages[1]!.content as any[])[0].text).toBe("token=sk-LEAKED");
      const tr = (result as any).messages[1] as {
        content: Array<{ type: string; text?: string }>;
      };
      expect(tr.content[0]).toMatchObject({
        type: "text",
        text: "token=[REDACTED_API_KEY]",
      });
    });
  });

  it("emits git.branch in every capture mode and cwd unless metadata_only", async () => {
    // git.branch is low-cardinality session metadata and ships in every
    // content-capture mode. cwd usually holds the OS account name, so
    // metadata_only leaves it on the machine (matches claude-code/cursor).
    resolveGitBranchMock.mockReturnValue("feature-x");

    for (const mode of [
      "full",
      "metadata_only",
      "no_tool_content",
      "full_with_metadata_spans",
    ] as const) {
      resolveGitBranchMock.mockClear();

      let capturedSeed: { tags?: Record<string, string> } | undefined;
      const recorder = {
        setResult: vi.fn(),
        setCallError: vi.fn(),
        setFirstTokenAt: vi.fn(),
      };
      const sigil: Agento11yLike = {
        startStreamingGeneration: vi.fn(async (seed, run) => {
          capturedSeed = seed as { tags?: Record<string, string> };
          await run({
            ...recorder,
            startToolExecution: fakeStartToolExecution,
          });
        }),
        startToolExecution: vi.fn(() => ({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        })),
        shutdown: vi.fn(async () => {}),
      };

      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: mode,
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const pi = new FakePi();
      registerExtension(pi as any);

      await pi.emit("session_start");
      await pi.emit("turn_start");
      const ctx = { ...defaultCtx, cwd: "/session/workspace" };
      await pi.emit(
        "turn_end",
        {
          message: assistantMessage(),
          toolResults: [],
        },
        ctx,
      );

      expect(resolveGitBranchMock, `mode=${mode}`).toHaveBeenCalledWith(
        ctx.cwd,
      );
      expect(capturedSeed!.tags, `mode=${mode}`).toEqual(
        mode === "metadata_only"
          ? { "git.branch": "feature-x" }
          : { "git.branch": "feature-x", cwd: ctx.cwd },
      );
    }
  });

  it("emits cwd tag without git.branch when not in a git repo", async () => {
    resolveGitBranchMock.mockReturnValue(undefined);

    let capturedSeed: { tags?: Record<string, string> } | undefined;
    const recorder = {
      setResult: vi.fn(),
      setCallError: vi.fn(),
      setFirstTokenAt: vi.fn(),
    };
    const sigil: Agento11yLike = {
      startStreamingGeneration: vi.fn(async (seed, run) => {
        capturedSeed = seed as { tags?: Record<string, string> };
        await run({ ...recorder, startToolExecution: fakeStartToolExecution });
      }),
      startToolExecution: vi.fn(() => ({
        setResult: vi.fn(),
        setCallError: vi.fn(),
        end: vi.fn(),
        getError: vi.fn(),
      })),
      shutdown: vi.fn(async () => {}),
    };

    loadConfigMock.mockResolvedValue({
      endpoint: "http://localhost:8080/api/v1/generations:export",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "full",
    });
    createAgento11yClientMock.mockReturnValue(sigil);

    const pi = new FakePi();
    registerExtension(pi as any);

    await pi.emit("session_start");
    await pi.emit("turn_start");
    await pi.emit("turn_end", {
      message: assistantMessage(),
      toolResults: [],
    });

    expect(resolveGitBranchMock).toHaveBeenCalledTimes(1);
    expect(capturedSeed!.tags).toEqual({ cwd: process.cwd() });
  });

  describe.each([
    "full",
    "full_with_metadata_spans",
    "no_tool_content",
    "metadata_only",
  ] as const)("request capture contract: %s", (mode) => {
    function setup() {
      const seeds: Array<Record<string, unknown>> = [];
      const recorder = {
        setResult: vi.fn(),
        setCallError: vi.fn(),
        setFirstTokenAt: vi.fn(),
        startToolExecution: fakeStartToolExecution,
      };
      const sigil: Agento11yLike = {
        startStreamingGeneration: vi.fn(async (seed, run) => {
          seeds.push(seed as Record<string, unknown>);
          await run(recorder);
        }),
        startToolExecution: fakeStartToolExecution,
        shutdown: vi.fn(async () => {}),
      };
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: mode,
      });
      createAgento11yClientMock.mockReturnValue(sigil);
      const pi = new FakePi();
      return { pi, seeds, recorder };
    }

    const foreground = {
      max_tokens: 4096,
      temperature: 0.2,
      top_p: 0.9,
      tool_choice: { type: "tool", name: "read" },
      thinking: { type: "enabled", budget_tokens: 2048 },
    };
    const warm = {
      max_tokens: 1,
      temperature: 0.8,
      top_p: 0.4,
      tool_choice: { type: "none" },
      thinking: { type: "enabled", budget_tokens: 512 },
    };

    it.each([
      { name: "warm then foreground", payloads: [warm, foreground] },
      { name: "foreground then warm", payloads: [foreground, warm] },
      {
        name: "one-token foreground",
        payloads: [warm, { ...foreground, max_tokens: 1 }],
      },
      {
        name: "warming without a one-token marker",
        payloads: [foreground, { ...warm, max_tokens: 512 }],
      },
      {
        name: "Gemini-shaped callbacks",
        payloads: [
          {
            config: {
              maxOutputTokens: 8192,
              temperature: 0.4,
              topP: 0.95,
              toolConfig: { functionCallingConfig: { mode: "ANY" } },
              thinkingConfig: { thinkingBudget: 2048 },
            },
          },
        ],
      },
    ])("omits uncorrelated controls and intermediate prompts: $name", async ({
      payloads,
    }) => {
      const { pi, seeds, recorder } = setup();
      registerExtension(pi as any);
      const { ctx, entries } = requestCtx();
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "before_agent_start",
        { systemPrompt: "early prompt" },
        ctx,
      );
      await pi.emit("agent_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      const raw = {
        role: "user",
        content: "persisted raw input",
        timestamp: 1,
      };
      await pi.emit("message_end", { message: raw }, ctx);
      entries.push({ type: "message", id: "u1", parentId: null, message: raw });
      const context = {
        messages: [
          { role: "system", content: "intermediate prompt", timestamp: 0 },
          { ...raw, content: "observed safe input" },
        ],
      };
      await pi.emit("context_with_system", context, ctx);
      // Pi can replace the system prompt and project user content after this hook.
      context.messages[0]!.content = "forced provider prompt";
      context.messages[1]!.content = "later host projection";
      for (const payload of payloads) {
        await pi.emit("before_provider_request", { payload }, ctx);
      }
      await pi.emit(
        "turn_end",
        { message: assistantMessage(), toolResults: [] },
        ctx,
      );
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("context_with_system", context, ctx);
      await pi.emit(
        "turn_end",
        { message: assistantMessage(), toolResults: [] },
        ctx,
      );

      await pi.emit("turn_start", {}, ctx);
      const next = {
        role: "user",
        content: "persisted raw next input",
        timestamp: 3,
      };
      await pi.emit("message_end", { message: next }, ctx);
      entries.push({
        type: "message",
        id: "u2",
        parentId: "u1",
        message: next,
      });
      await pi.emit(
        "context_with_system",
        {
          messages: [
            ...context.messages,
            { ...next, content: "observed safe next input" },
          ],
        },
        ctx,
      );
      await pi.emit(
        "turn_end",
        { message: assistantMessage(), toolResults: [] },
        ctx,
      );

      expect(seeds).toHaveLength(3);
      expect(pi.handlers.has("before_provider_request")).toBe(false);
      const results = recorder.setResult.mock.calls.map(([result]) => result);
      for (const seed of [...seeds, ...results]) {
        for (const field of [
          "systemPrompt",
          "maxTokens",
          "temperature",
          "topP",
          "toolChoice",
        ]) {
          expect(seed[field], field).toBeUndefined();
        }
        expect(
          Object.keys((seed.metadata as object) ?? {}).filter((key) =>
            key.startsWith("agento11y.gen_ai.request."),
          ),
        ).toEqual([]);
      }
      expect(results[0].input).toEqual(
        mode === "metadata_only"
          ? undefined
          : [
              {
                role: "user",
                parts: [{ type: "text", text: "observed safe input" }],
              },
            ],
      );
      expect(results[1].input).toBeUndefined();
      expect(results[2].input).toEqual(
        mode === "metadata_only"
          ? undefined
          : [
              {
                role: "user",
                parts: [{ type: "text", text: "observed safe next input" }],
              },
            ],
      );
      expect(seeds.map((seed) => seed.conversationTitle)).toEqual(
        Array(3).fill(
          mode === "metadata_only" ? "request-session" : "observed safe input",
        ),
      );
      expect(JSON.stringify({ seeds, results })).not.toMatch(
        /early prompt|intermediate prompt|forced provider prompt|persisted raw input|later host projection/,
      );
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it.each([
      "hidden catalog",
      "empty active set",
      "throwing registry",
      "unavailable registry",
    ])("reports unique name-only proposals, including blocked calls, with %s", async (registry) => {
      const { pi, seeds, recorder } = setup();
      const getAllTools = vi.fn(() => {
        if (registry === "throwing registry")
          throw new Error("registry unavailable");
        return [
          {
            name: "offered_unused",
            description: "private catalog",
            parameters: { secret: "schema body" },
          },
          {
            name: "read",
            description: "private read definition",
            parameters: { path: "schema body" },
          },
          {
            name: "bash",
            description: "hidden bash definition",
            parameters: { command: "schema body" },
          },
        ];
      });
      const getActiveTools = vi.fn(() =>
        registry === "empty active set" ? [] : ["offered_unused"],
      );
      if (registry !== "unavailable registry") {
        pi.getAllTools = getAllTools;
        pi.getActiveTools = getActiveTools;
      }
      registerExtension(pi as any);
      await pi.emit("session_start");
      await pi.emit("turn_start");
      const calls = [
        {
          type: "toolCall",
          id: "read-1",
          name: "read",
          arguments: { path: "a" },
        },
        {
          type: "toolCall",
          id: "read-2",
          name: "read",
          arguments: { path: "b" },
        },
        {
          type: "toolCall",
          id: "blocked",
          name: "bash",
          arguments: { command: "blocked" },
        },
      ];
      const toolResults = calls.map((call) => ({
        role: "toolResult",
        toolCallId: call.id,
        toolName: call.name,
        content: [
          {
            type: "text",
            text: call.id === "blocked" ? "blocked by host" : "read result",
          },
        ],
        isError: call.id === "blocked",
        timestamp: 2,
      }));
      await pi.emit("message_end", {
        message: {
          ...assistantMessage(),
          content: [
            {
              type: "toolCall",
              id: "early",
              name: "early_proposal",
              arguments: {},
            },
          ],
        },
      });
      // Execution-only names cannot establish a proposal in the assistant response.
      await pi.emit("tool_execution_start", {
        toolCallId: "nested",
        toolName: "execution_only",
        args: {},
      });
      await pi.emit("tool_execution_end", {
        toolCallId: "nested",
        toolName: "execution_only",
        isError: false,
      });
      await pi.emit("turn_end", {
        message: {
          ...assistantMessage(),
          content: calls,
          stopReason: "toolUse",
        },
        toolResults,
      });
      await pi.emit("turn_start");
      await pi.emit("turn_end", {
        message: assistantMessage(),
        toolResults: [],
      });

      expect(seeds).toHaveLength(2);
      expect(seeds[0]!.tools).toEqual([{ name: "read" }, { name: "bash" }]);
      expect(seeds[1]!.tools).toBeUndefined();
      expect(getAllTools).not.toHaveBeenCalled();
      expect(getActiveTools).not.toHaveBeenCalled();
      const output = recorder.setResult.mock.calls[0]![0].output;
      expect(output).toEqual([
        ...calls.map((call) => ({
          role: "assistant",
          parts: [
            {
              type: "tool_call",
              toolCall: {
                id: call.id,
                name: call.name,
                inputJSON: expect.any(String),
              },
            },
          ],
        })),
        ...toolResults.map((result) => ({
          role: "tool",
          parts: [
            {
              type: "tool_result",
              toolResult: {
                toolCallId: result.toolCallId,
                name: result.toolName,
                content: expect.any(String),
                isError: result.isError,
              },
            },
          ],
        })),
      ]);
      if (mode === "metadata_only" || mode === "no_tool_content") {
        for (const message of output) {
          for (const part of message.parts) {
            if (part.toolCall) expect(part.toolCall.inputJSON).toBe("");
            if (part.toolResult) expect(part.toolResult.content).toBe("");
          }
        }
      }
      expect(JSON.stringify(seeds)).not.toMatch(
        /offered_unused|private catalog|private read definition|hidden bash definition|schema body|execution_only|early_proposal/,
      );
      expect(loggerMock.error).not.toHaveBeenCalled();
    });
  });

  describe("generation lineage", () => {
    function setupClient() {
      const seeds: Array<{
        id?: string;
        parentGenerationIds?: string[];
      }> = [];
      const recorder = {
        setResult: vi.fn(),
        setCallError: vi.fn(),
        setFirstTokenAt: vi.fn(),
      };
      const sigil: Agento11yLike = {
        startStreamingGeneration: vi.fn(async (seed, run) => {
          seeds.push(seed as { id?: string; parentGenerationIds?: string[] });
          await run({
            ...recorder,
            startToolExecution: fakeStartToolExecution,
          });
        }),
        startToolExecution: vi.fn(() => ({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        })),
        shutdown: vi.fn(async () => {}),
      };
      return { sigil, seeds };
    }

    it("emits deterministic pi-* generation id when branch data is available", async () => {
      const { sigil, seeds } = setupClient();
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const msg = assistantMessage();
      const ctx = ctxWithBranch("pi-conv-1", [
        {
          type: "message",
          id: "u1",
          parentId: null,
          message: { role: "user" },
        },
        {
          type: "message",
          id: "a1",
          parentId: "u1",
          message: msg,
        },
      ]);

      const pi = new FakePi();
      registerExtension(pi as any);

      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toMatch(/^pi-[a-f0-9]{24}$/);
      // First assistant turn — no parent.
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
    });

    it("is stable across re-exports of the same conversationId + session entry", async () => {
      // Re-running the export pipeline against the same session state
      // (same conversationId, same assistant entry id) must produce the
      // same generation id. This is what makes the dependency graph robust
      // to retries.
      const { sigil, seeds } = setupClient();
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const msg = assistantMessage();
      const branch = [
        {
          type: "message",
          id: "u1",
          parentId: null,
          message: { role: "user" },
        },
        {
          type: "message",
          id: "a1",
          parentId: "u1",
          message: msg,
        },
      ];

      const piA = new FakePi();
      registerExtension(piA as any);
      const ctxA = ctxWithBranch("pi-conv-1", branch);
      await piA.emit("session_start", {}, ctxA);
      await piA.emit("turn_start", {}, ctxA);
      await piA.emit("turn_end", { message: msg, toolResults: [] }, ctxA);

      const piB = new FakePi();
      registerExtension(piB as any);
      const ctxB = ctxWithBranch("pi-conv-1", branch);
      await piB.emit("session_start", {}, ctxB);
      await piB.emit("turn_start", {}, ctxB);
      await piB.emit("turn_end", { message: msg, toolResults: [] }, ctxB);

      expect(seeds).toHaveLength(2);
      expect(seeds[0]!.id).toBe(seeds[1]!.id);
    });

    it("links a second assistant turn to the first one on the same branch", async () => {
      const { sigil, seeds } = setupClient();
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const msg1 = assistantMessage();
      const msg2 = assistantMessage();
      // Branch grows as turns proceed: turn 1 sees only [u1, a1]; turn 2
      // sees [u1, a1, u2, a2]. Encode this with a closure-backed branch.
      let branch: Array<{
        type: string;
        id: string;
        parentId: string | null;
        message?: { role: string } | null;
      }> = [
        {
          type: "message",
          id: "u1",
          parentId: null,
          message: { role: "user" },
        },
        { type: "message", id: "a1", parentId: "u1", message: msg1 },
      ];
      const ctx = {
        sessionManager: {
          getSessionFile: () => "pi-session.jsonl",
          getSessionId: () => "pi-conv-2",
          getHeader: () => ({
            type: "session",
            id: "pi-conv-2",
            timestamp: "2020-01-01T00:00:00.000Z",
          }),
          getBranch: () => branch,
        },
      };

      const pi = new FakePi();
      registerExtension(pi as any);

      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg1, toolResults: [] }, ctx);

      // Pi appends the user message and assistant response to the tree as
      // turn 2 progresses.
      branch = [
        ...branch,
        {
          type: "message",
          id: "u2",
          parentId: "a1",
          message: { role: "user" },
        },
        { type: "message", id: "a2", parentId: "u2", message: msg2 },
      ];
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg2, toolResults: [] }, ctx);

      expect(seeds).toHaveLength(2);
      expect(seeds[0]!.id).toMatch(/^pi-[a-f0-9]{24}$/);
      expect(seeds[1]!.id).toMatch(/^pi-[a-f0-9]{24}$/);
      expect(seeds[0]!.id).not.toBe(seeds[1]!.id);

      // Turn 1 is the first assistant on the branch — no parent.
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      // Turn 2 points back to turn 1.
      expect(seeds[1]!.parentGenerationIds).toEqual([seeds[0]!.id]);
    });

    it("omits lineage fields when getBranch is unavailable (older pi)", async () => {
      // Older pi runtimes do not expose getBranch on ReadonlySessionManager;
      // the plugin must not set id or parentGenerationIds so the SDK keeps
      // its random `gen-*` fallback behavior.
      const { sigil, seeds } = setupClient();
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const pi = new FakePi();
      registerExtension(pi as any);
      // defaultCtx has no getBranch.
      await pi.emit("session_start");
      await pi.emit("turn_start");
      await pi.emit("turn_end", {
        message: assistantMessage(),
        toolResults: [],
      });

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toBeUndefined();
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
    });

    it("omits lineage when conversationId is empty", async () => {
      // No conversationId (no-session mode): we cannot hash a stable id.
      const { sigil, seeds } = setupClient();
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
      });
      createAgento11yClientMock.mockReturnValue(sigil);

      const msg = assistantMessage();
      const ctx = ctxWithBranch("", [
        { type: "message", id: "a1", parentId: null, message: msg },
      ]);

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds[0]!.id).toBeUndefined();
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
    });
  });

  describe("guards (summary readiness and wiring)", () => {
    function setup({ enabled = true, failOpen = false } = {}) {
      const guards = { enabled, failOpen, timeoutMs: 1500 };
      loadGuardIntentMock.mockReturnValue(guards);
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "summary-agent",
        agentVersion: "summary-version",
        contentCapture: "metadata_only",
        guards,
        autoTags: {
          user: "auto-user",
          team: "auto-team",
          "git.branch": "auto-branch",
          "pi.call_kind": "auto-kind",
        },
        configuredTags: {
          team: "configured-team",
          cwd: "configured-cwd",
          "git.branch": "configured-branch",
          "pi.call_kind": "configured-kind",
        },
      });
      const evaluateHook = vi
        .fn()
        .mockResolvedValue({ action: "allow", evaluations: [] });
      createAgento11yClientMock.mockReturnValue({
        evaluateHook,
        startStreamingGeneration: vi.fn(),
        startToolExecution: vi.fn(),
        shutdown: vi.fn(async () => {}),
      });
      const pi = new FakePi();
      registerExtension(pi as any);
      return { pi, evaluateHook };
    }

    function redact(request: HookEvaluateRequest) {
      return {
        action: "allow",
        transformedInput: {
          messages: JSON.parse(
            JSON.stringify(request.input?.messages).replaceAll(
              "Falcon",
              "[REDACTED]",
            ),
          ),
        },
      };
    }

    it.each(
      summaryGuardCases.flatMap((summary) =>
        [true, false].map((failOpen) => ({ ...summary, failOpen })),
      ),
    )("leaves $eventName untouched when guards are disabled (failOpen=$failOpen)", async ({
      eventName,
      createEvent,
      failOpen,
    }) => {
      const { pi, evaluateHook } = setup({ enabled: false, failOpen });
      await pi.emit("session_start");
      const event = createEvent();
      const original = structuredClone(event.preparation);
      const result = await pi.handlers.get(eventName)!(event, defaultCtx);

      expect(result).toBeUndefined();
      expect(event.preparation).toEqual(original);
      expect(evaluateHook).not.toHaveBeenCalled();
      expect(loggerMock.warn).not.toHaveBeenCalled();
    });

    it.each(
      summaryGuardCases.flatMap((summary) =>
        [
          {
            model: { provider: "openai", id: "current-physical" },
            expected: { provider: "openai", name: "current-physical" },
          },
          {
            model: { provider: "pi", id: "virtual", api: "pi-virtual" },
            expected: { provider: "unknown", name: "unknown" },
          },
          {
            model: undefined,
            expected: { provider: "unknown", name: "unknown" },
          },
        ].map((modelCase) => ({ ...summary, ...modelCase })),
      ),
    )("evaluates $eventName with effective tags and current model $model", async ({
      eventName,
      callKind,
      createEvent,
      model,
      expected,
    }) => {
      const { pi, evaluateHook } = setup();
      await pi.emit("session_start");
      await pi.emit("message_end", { message: assistantMessage() });
      const ctx = {
        ...makeCtx({ sessionId: "summary-session" }),
        cwd: "/summary/workspace",
        model,
      };
      resolveGitBranchMock.mockReturnValue("summary-branch");
      const event = createEvent();
      const original = structuredClone(event.preparation);
      const result = await pi.handlers.get(eventName)!(event, ctx);

      expect(result).toBeUndefined();
      expect(event.preparation).toEqual(original);
      expect(evaluateHook).toHaveBeenCalledExactlyOnceWith(
        {
          phase: "preflight",
          context: {
            agentName: "summary-agent",
            agentVersion: "summary-version",
            conversationId: "summary-session",
            model: expected,
            tags: {
              user: "auto-user",
              team: "configured-team",
              cwd: ctx.cwd,
              "git.branch": "summary-branch",
              "pi.call_kind": callKind,
            },
          },
          input: {
            messages: expect.arrayContaining([
              expect.objectContaining({
                role: "user",
                parts: [{ type: "text", text: "Falcon user" }],
              }),
              expect.objectContaining({
                role: "user",
                parts: [{ type: "text", text: "Falcon instructions" }],
              }),
            ]),
          },
        },
        {
          enabled: true,
          phases: ["preflight"],
          failOpen: false,
          strictTransforms: true,
          signal: event.signal,
        },
      );
      expect(resolveGitBranchMock).toHaveBeenLastCalledWith(ctx.cwd);
      expect(loggerMock.warn).not.toHaveBeenCalled();
    });

    it("cancels an approved compaction instruction rewrite without changing any preparation", async () => {
      const { pi, evaluateHook } = setup({ failOpen: true });
      evaluateHook.mockImplementation(redact);
      await pi.emit("session_start");
      const event = compactionGuardEvent();
      const preparation = event.preparation;
      const original = structuredClone(preparation);
      const messages = preparation.messagesToSummarize;
      const prefix = preparation.turnPrefixMessages;
      const fileOps = preparation.fileOps;
      const result = await pi.handlers.get("session_before_compact")!(event, {
        ...defaultCtx,
        hasUI: true,
        ui: { notify: vi.fn() },
      });

      expect(evaluateHook).toHaveBeenCalledTimes(1);
      expect(result).toEqual({ cancel: true });
      expect(event.preparation).toBe(preparation);
      expect(preparation).toEqual(original);
      expect(preparation.messagesToSummarize).toBe(messages);
      expect(preparation.turnPrefixMessages).toBe(prefix);
      expect(preparation.fileOps).toBe(fileOps);
      expect(event.customInstructions).toBe("Falcon instructions");
      expect(loggerMock.warn).toHaveBeenCalledWith(
        expect.stringContaining("summary cancelled"),
      );
    });

    it.each([
      true,
      false,
    ])("returns approved tree instructions while preserving replaceInstructions=%s", async (replaceInstructions) => {
      const { pi, evaluateHook } = setup();
      evaluateHook.mockImplementation(redact);
      await pi.emit("session_start");
      const event = treeGuardEvent();
      event.preparation.replaceInstructions = replaceInstructions;
      const entries = event.preparation.entriesToSummarize;
      const persisted = entries[0]!;
      const original = structuredClone(persisted);
      const result = await pi.handlers.get("session_before_tree")!(
        event,
        defaultCtx,
      );

      expect(evaluateHook).toHaveBeenCalledTimes(1);
      expect(result).toEqual({ customInstructions: "[REDACTED] instructions" });
      expect(event.preparation.customInstructions).toBe("Falcon instructions");
      expect(event.preparation.replaceInstructions).toBe(replaceInstructions);
      expect(event.preparation.entriesToSummarize).toBe(entries);
      expect(entries[0]).toMatchObject({
        message: { content: "[REDACTED] user" },
      });
      expect(entries[0]).not.toBe(persisted);
      expect(persisted).toEqual(original);
    });

    it("skips ready guards for tree navigation without a summary", async () => {
      const { pi, evaluateHook } = setup();
      await pi.emit("session_start");
      const event = treeGuardEvent();
      event.preparation.userWantsSummary = false;
      const original = structuredClone(event.preparation);
      const result = await pi.handlers.get("session_before_tree")!(
        event,
        defaultCtx,
      );

      expect(result).toBeUndefined();
      expect(event.preparation).toEqual(original);
      expect(evaluateHook).not.toHaveBeenCalled();
      expect(loggerMock.warn).not.toHaveBeenCalled();
    });
  });

  // --- Host summarization calls (compaction, branch summary) ---
  //
  // These run outside pi's agent loop: no turn_*, message_*, or provider
  // events fire, so the only signals are session_before_compact /
  // session_compact and session_before_tree / session_tree.
  describe("host summarization export", () => {
    interface CapturedSeed {
      id?: string;
      conversationId?: string;
      conversationTitle?: string;
      agentName?: string;
      agentVersion?: string;
      operationName?: string;
      metadata?: Record<string, unknown>;
      model?: { provider: string; name: string };
      startedAt?: Date;
      tags?: Record<string, string>;
      parentGenerationIds?: string[];
    }
    interface CapturedResult {
      usage?: Record<string, number>;
      metadata?: Record<string, unknown>;
      output?: Array<{ role: string; parts: Array<Record<string, unknown>> }>;
      completedAt?: Date;
      stopReason?: string;
      responseModel?: string;
    }

    function setupClient(opts?: { startGenerationError?: Error }) {
      const seeds: CapturedSeed[] = [];
      const results: CapturedResult[] = [];
      const turnSeeds: Array<Record<string, unknown>> = [];
      const turnResults: Array<Record<string, unknown>> = [];
      const firstTokens: Date[] = [];
      const turnErrors: Error[] = [];
      const sigil: Agento11yLike = {
        startStreamingGeneration: vi.fn(async (seed, run) => {
          turnSeeds.push(seed as Record<string, unknown>);
          await run({
            startToolExecution: fakeStartToolExecution,
            setResult: (value: unknown) => {
              turnResults.push(value as Record<string, unknown>);
            },
            setCallError: (error: Error) => {
              turnErrors.push(error);
            },
            setFirstTokenAt: (time: Date) => {
              firstTokens.push(time);
            },
          });
        }),
        startGeneration: vi.fn(async (seed, run) => {
          if (opts?.startGenerationError) throw opts.startGenerationError;
          seeds.push(seed as CapturedSeed);
          await run({
            startToolExecution: fakeStartToolExecution,
            setResult: (value: unknown) => {
              results.push(value as CapturedResult);
            },
            setCallError: vi.fn(),
          });
        }),
        startToolExecution: vi.fn(() => ({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        })),
        shutdown: vi.fn(async () => {}),
      };
      return {
        sigil,
        seeds,
        results,
        turnSeeds,
        turnResults,
        firstTokens,
        turnErrors,
      };
    }

    function useConfig(
      sigil: Agento11yLike,
      contentCapture:
        | "metadata_only"
        | "full"
        | "no_tool_content"
        | "full_with_metadata_spans" = "full",
    ) {
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        agentVersion: "0.82.1",
        contentCapture,
      });
      createAgento11yClientMock.mockReturnValue(sigil);
    }

    const COMPACTION_TS = "2025-01-01T00:00:05.000Z";
    const COMPACTION_AT = Date.parse(COMPACTION_TS);

    function compactionEntry(
      overrides?: Partial<FakeBranchEntry>,
    ): FakeBranchEntry {
      return {
        type: "compaction",
        id: "c1",
        parentId: "a1",
        timestamp: COMPACTION_TS,
        summary: "Earlier: we split the exporter and fixed two tests.",
        tokensBefore: 152000,
        usage: {
          input: 120000,
          output: 8000,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 128000,
          cost: { total: 2.5 },
        },
        ...overrides,
      };
    }

    // u1 -> a1 -> <summary entry>: the shape pi produces when compaction runs
    // right after an assistant turn.
    function branchWith(...tail: FakeBranchEntry[]): FakeBranchEntry[] {
      return [
        {
          type: "message",
          id: "u1",
          parentId: null,
          message: { role: "user" },
        },
        {
          type: "message",
          id: "a1",
          parentId: "u1",
          message: { role: "assistant" },
        },
        ...tail,
      ];
    }

    it.each([
      undefined,
      0,
      7,
    ])("exports one generation for a threshold auto-compaction with reasoning=%s", async (reasoning) => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      if (reasoning !== undefined) Object.assign(entry.usage!, { reasoning });
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));
      ctx.cwd = "/session/summary-workspace";
      resolveGitBranchMock.mockReturnValue("summary-branch");

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("session_before_compact", { reason: "threshold" }, ctx);
      await pi.emit(
        "session_compact",
        {
          compactionEntry: entry,
          fromExtension: false,
          reason: "threshold",
          willRetry: false,
        },
        ctx,
      );

      expect(sigil.startGeneration).toHaveBeenCalledTimes(1);
      // Not the streaming path: there is no token stream to time.
      expect(sigil.startStreamingGeneration).not.toHaveBeenCalled();
      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toMatch(/^pi-[a-f0-9]{24}$/);
      expect(seeds[0]!.id).toBe(stablePiGenerationId("pi-conv-1", "c1"));
      expect(seeds[0]!.tags?.["pi.call_kind"]).toBe("compaction");
      expect(seeds[0]!.tags).toMatchObject({
        cwd: ctx.cwd,
        "git.branch": "summary-branch",
      });
      expect(resolveGitBranchMock).toHaveBeenCalledWith(ctx.cwd);
      expect(seeds[0]!.conversationId).toBe("pi-conv-1");
      expect(seeds[0]!.agentName).toBe("pi");
      expect(seeds[0]!.model).toEqual({ provider: "unknown", name: "unknown" });
      expect(seeds[0]!.metadata).toMatchObject({
        "pi.summary.model_attribution": "unknown",
        "pi.summary.operation_aggregate": true,
        "pi.summary.selected_provider": "anthropic",
        "pi.summary.selected_model": "claude-sonnet-4",
      });
      expect(results[0]!.responseModel).toBeUndefined();
      // No explicit operationName: the SYNC path defaults it to generateText.
      expect(seeds[0]!.operationName).toBeUndefined();
      // Parent is the assistant turn that preceded the compaction.
      expect(seeds[0]!.parentGenerationIds).toEqual([
        stablePiGenerationId("pi-conv-1", "a1"),
      ]);
      expect(results[0]!.usage).toEqual({
        inputTokens: 120000,
        outputTokens: 8000,
        totalTokens: 128000,
        cacheReadInputTokens: 0,
        cacheWriteInputTokens: 0,
        ...(reasoning !== undefined ? { reasoningTokens: reasoning } : {}),
      });
      expect(results[0]!.metadata?.cost_usd).toBe(2.5);
      expect(results[0]!.stopReason).toBe("end_turn");
      expect(results[0]!.completedAt).toEqual(new Date(COMPACTION_AT));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    // willRetry is only true on overflow recovery, so the reason and the retry
    // flag travel together.
    it.each([
      { reason: "manual", willRetry: false },
      { reason: "threshold", willRetry: false },
      { reason: "overflow", willRetry: true },
    ])("exports metadata for a $reason compaction", async (event) => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("session_before_compact", { reason: event.reason }, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false, ...event },
        ctx,
      );

      expect(sigil.startGeneration).toHaveBeenCalledTimes(1);
      expect(seeds[0]!.tags?.["pi.call_kind"]).toBe("compaction");
      expect(seeds[0]!.operationName).toBeUndefined();
      expect(results[0]!.metadata).toEqual({
        cost_usd: 2.5,
        "pi.tokens_before": 152000,
        "pi.compaction.reason": event.reason,
        "pi.compaction.will_retry": event.willRetry,
      });
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("records a zero cost, matching the turn path", async () => {
      const { sigil, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry({
        usage: {
          input: 10,
          output: 2,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 12,
          cost: { total: 0 },
        },
      });
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(results[0]!.metadata?.cost_usd).toBe(0);
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("skips extension-supplied compaction (fromExtension)", async () => {
      const { sigil } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry({ fromHook: true });
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("session_before_compact", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: true },
        ctx,
      );

      expect(sigil.startGeneration).not.toHaveBeenCalled();
      expect(
        loggerMock.debug.mock.calls.map(([m]) => String(m)),
      ).toContainEqual(expect.stringContaining("supplied by an extension"));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("skips a compaction entry marked fromHook even when fromExtension is false", async () => {
      const { sigil } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry({ fromHook: true });
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(sigil.startGeneration).not.toHaveBeenCalled();
      expect(
        loggerMock.debug.mock.calls.map(([m]) => String(m)),
      ).toContainEqual(expect.stringContaining("came from an extension"));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("exports nothing for plain tree navigation without a summary", async () => {
      const { sigil } = setupClient();
      useConfig(sigil);
      const ctx = ctxWithBranch("pi-conv-1", branchWith());

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("session_before_tree", {}, ctx);
      await pi.emit(
        "session_tree",
        { newLeafId: "a1", oldLeafId: "a1", summaryEntry: undefined },
        ctx,
      );

      expect(sigil.startGeneration).not.toHaveBeenCalled();
      expect(loggerMock.error).not.toHaveBeenCalled();
      // Plain navigation is the common case and stays out of the log.
      expect(
        loggerMock.debug.mock.calls.map(([m]) => String(m)),
      ).not.toContainEqual(expect.stringContaining("branch_summary"));
    });

    it.each([
      undefined,
      0,
      7,
    ])("exports a branch_summary generation with reasoning=%s", async (reasoning) => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry: FakeBranchEntry = {
        type: "branch_summary",
        id: "b1",
        parentId: "a1",
        timestamp: COMPACTION_TS,
        summary: "The abandoned branch explored a caching layer.",
        usage: {
          input: 40000,
          output: 900,
          cacheRead: 0,
          cacheWrite: 0,
          totalTokens: 40900,
          cost: { total: 0.4 },
          ...(reasoning !== undefined ? { reasoning } : {}),
        },
      };
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("session_before_tree", {}, ctx);
      await pi.emit(
        "session_tree",
        { newLeafId: "b1", oldLeafId: "a1", summaryEntry: entry },
        ctx,
      );

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.operationName).toBeUndefined();
      expect(seeds[0]!.tags?.["pi.call_kind"]).toBe("branch_summary");
      expect(results).toHaveLength(1);
      expect(results[0]!.usage).toEqual({
        inputTokens: 40000,
        outputTokens: 900,
        totalTokens: 40900,
        cacheReadInputTokens: 0,
        cacheWriteInputTokens: 0,
        ...(reasoning !== undefined ? { reasoningTokens: reasoning } : {}),
      });
      expect(seeds[0]!.id).toBe(stablePiGenerationId("pi-conv-1", "b1"));
      expect(seeds[0]!.parentGenerationIds).toEqual([
        stablePiGenerationId("pi-conv-1", "a1"),
      ]);
      // tokensBefore only exists on compaction entries.
      expect(results[0]!.metadata).toEqual({ cost_usd: 0.4 });
      expect(results[0]!.output?.[0]?.parts[0]).toEqual({
        type: "text",
        text: "The abandoned branch explored a caching layer.",
      });
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("exports the entry session_tree carried, not the newest one on the branch", async () => {
      // session_tree resolves its entry with getEntry(summaryId), an exact id
      // lookup, so the event's entry is authoritative. The positional branch
      // scan exists only to correct session_compact's find-by-summary-text.
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const eventEntry: FakeBranchEntry = {
        type: "branch_summary",
        id: "b1",
        parentId: "a1",
        timestamp: COMPACTION_TS,
        summary: "Explored a caching layer.",
      };
      const laterEntry: FakeBranchEntry = {
        ...eventEntry,
        id: "b9",
        parentId: "b1",
      };
      const ctx = ctxWithBranch(
        "pi-conv-1",
        branchWith(eventEntry, laterEntry),
      );

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_tree",
        { newLeafId: "b9", oldLeafId: "a1", summaryEntry: eventEntry },
        ctx,
      );

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toBe(stablePiGenerationId("pi-conv-1", "b1"));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("does not re-export the same summary entry twice", async () => {
      const { sigil } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      const event = { compactionEntry: entry, fromExtension: false };
      await pi.emit("session_compact", event, ctx);
      await pi.emit("session_compact", event, ctx);

      expect(sigil.startGeneration).toHaveBeenCalledTimes(1);
      expect(
        loggerMock.debug.mock.calls.map(([m]) => String(m)),
      ).toContainEqual(expect.stringContaining("already exported"));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("resolves the newest branch entry when the event hands back an older duplicate", async () => {
      // session_compact finds its entry by summary text, first match in the
      // whole session file, so two byte-identical summaries make it carry the
      // older entry. Resolving positionally from the branch avoids re-sending
      // an already-exported generation id.
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const first = compactionEntry({ id: "c1", parentId: "a1" });
      const second = compactionEntry({ id: "c2", parentId: "a2" });
      let branch = branchWith(first);
      const ctx = ctxWithBranch("pi-conv-1", () => branch);

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: first, fromExtension: false },
        ctx,
      );

      branch = [
        ...branch,
        {
          type: "message",
          id: "u2",
          parentId: "c1",
          message: { role: "user" },
        },
        {
          type: "message",
          id: "a2",
          parentId: "u2",
          message: { role: "assistant" },
        },
        second,
      ];
      // Pi hands us `first` again because the summaries are identical.
      await pi.emit(
        "session_compact",
        { compactionEntry: first, fromExtension: false },
        ctx,
      );

      expect(seeds.map((s) => s.id)).toEqual([
        stablePiGenerationId("pi-conv-1", "c1"),
        stablePiGenerationId("pi-conv-1", "c2"),
      ]);
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("is a silent no-op before session_start and after session_shutdown", async () => {
      const { sigil } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));
      const event = { compactionEntry: entry, fromExtension: false };

      const pi = new FakePi();
      registerExtension(pi as any);

      await pi.emit("session_compact", event, ctx);
      expect(sigil.startGeneration).not.toHaveBeenCalled();

      await pi.emit("session_start", {}, ctx);
      await pi.emit("session_shutdown", {}, ctx);
      await pi.emit("session_compact", event, ctx);

      expect(sigil.startGeneration).not.toHaveBeenCalled();
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("prefers ctx.model over the model cached from the last assistant message", async () => {
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "message_end",
        {
          message: {
            ...assistantMessage(),
            provider: "openai",
            model: "gpt-5",
          },
        },
        ctx,
      );
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(seeds[0]!.model).toEqual({ provider: "unknown", name: "unknown" });
      expect(seeds[0]!.metadata).toMatchObject({
        "pi.summary.selected_provider": "anthropic",
        "pi.summary.selected_model": "claude-sonnet-4",
      });
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("does not use the last seen model when ctx.model is unavailable", async () => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry), {
        model: null,
      });

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "message_end",
        {
          message: {
            ...assistantMessage(),
            provider: "openai",
            model: "gpt-5",
          },
        },
        ctx,
      );
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(seeds[0]!.model).toEqual({ provider: "unknown", name: "unknown" });
      expect(seeds[0]!.metadata?.["pi.summary.selected_model"]).toBeUndefined();
      expect(
        seeds[0]!.metadata?.["pi.summary.selected_provider"],
      ).toBeUndefined();
      expect(results[0]!.responseModel).toBeUndefined();
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("exports unknown attribution when no model is selected", async () => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry), {
        model: null,
      });

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(sigil.startGeneration).toHaveBeenCalledTimes(1);
      expect(seeds[0]!.model).toEqual({ provider: "unknown", name: "unknown" });
      expect(results[0]!.responseModel).toBeUndefined();
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("drops the summary text in metadata_only but keeps usage, tags and metadata", async () => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil, "metadata_only");
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(results[0]!.output).toBeUndefined();
      expect(results[0]!.usage?.inputTokens).toBe(120000);
      expect(seeds[0]!.tags?.["pi.call_kind"]).toBe("compaction");
      expect(results[0]!.metadata?.["pi.tokens_before"]).toBe(152000);
      // The summary must not leak through metadata or tags, which content
      // capture never strips.
      expect(JSON.stringify([seeds[0], results[0]])).not.toContain(
        "split the exporter",
      );
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    // The summary is assistant text, not a tool body, so the no_tool_content
    // split does not apply to it: every mode except metadata_only keeps it.
    it.each([
      "full",
      "no_tool_content",
      "full_with_metadata_spans",
    ] as const)("keeps the summary text in %s", async (contentCapture) => {
      const { sigil, results } = setupClient();
      useConfig(sigil, contentCapture);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(results[0]!.output).toEqual([
        {
          role: "assistant",
          parts: [
            {
              type: "text",
              text: "Earlier: we split the exporter and fixed two tests.",
            },
          ],
        },
      ]);
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("exports without a usage block when the host reports no usage", async () => {
      const { sigil, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry({ usage: undefined });
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(results).toHaveLength(1);
      expect(results[0]!.usage).toBeUndefined();
      // The pre-compaction context estimate is still reported; it is not a
      // substitute for the missing input token count.
      expect(results[0]!.metadata?.["pi.tokens_before"]).toBe(152000);
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it.each([
      {
        name: "a usage object with a cost but no token counts",
        usage: { cost: { total: 1.75 } },
        cost: 1.75,
      },
      {
        name: "a usage object with nothing mappable",
        usage: { input: "lots", cost: { total: "free" } },
        cost: undefined,
      },
      ...[0, 7].map((reasoning) => ({
        name: `reasoning-only usage with ${reasoning} tokens`,
        usage: { reasoning },
        cost: undefined,
        wantUsage: {
          inputTokens: 0,
          outputTokens: 0,
          totalTokens: 0,
          cacheReadInputTokens: 0,
          cacheWriteInputTokens: 0,
          reasoningTokens: reasoning,
        },
      })),
      ...["7", NaN, Infinity].map((reasoning) => ({
        name: `invalid reasoning ${String(reasoning)} (type: ${typeof reasoning})`,
        usage: { reasoning, cost: { total: 0.5 } },
        cost: 0.5,
      })),
    ])("maps summary usage for $name", async (testCase) => {
      const { usage, cost } = testCase;
      const { sigil, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry({ usage });
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(results).toHaveLength(1);
      expect(results[0]!.usage).toEqual(
        "wantUsage" in testCase ? testCase.wantUsage : undefined,
      );
      expect(results[0]!.metadata?.cost_usd).toBe(cost);
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it.each([
      { name: "missing", timestamp: undefined },
      { name: "not a parseable date", timestamp: "whenever" },
    ])("falls back to the current time when the entry timestamp is $name", async ({
      timestamp,
    }) => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry({ timestamp });
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));
      const now = Date.parse("2025-02-02T03:04:05.000Z");
      const nowSpy = vi.spyOn(Date, "now").mockReturnValue(now);

      try {
        const pi = new FakePi();
        registerExtension(pi as any);
        await pi.emit("session_start", {}, ctx);
        await pi.emit(
          "session_compact",
          { compactionEntry: entry, fromExtension: false },
          ctx,
        );
      } finally {
        nowSpy.mockRestore();
      }

      expect(results).toHaveLength(1);
      expect(results[0]!.completedAt).toEqual(new Date(now));
      // No start signal was seen, so startedAt collapses onto completedAt
      // rather than inverting the window.
      expect(seeds[0]!.startedAt).toEqual(new Date(now));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("takes startedAt from session_before_compact", async () => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));
      const startedAt = COMPACTION_AT - 5_000;
      const nowSpy = vi.spyOn(Date, "now").mockReturnValue(startedAt);

      try {
        const pi = new FakePi();
        registerExtension(pi as any);
        await pi.emit("session_start", {}, ctx);
        await pi.emit("session_before_compact", {}, ctx);
        await pi.emit(
          "session_compact",
          { compactionEntry: entry, fromExtension: false },
          ctx,
        );
      } finally {
        nowSpy.mockRestore();
      }

      expect(seeds[0]!.startedAt).toEqual(new Date(startedAt));
      expect(results[0]!.completedAt).toEqual(new Date(COMPACTION_AT));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("falls back to the entry timestamp when no start signal was seen", async () => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(seeds[0]!.startedAt).toEqual(new Date(COMPACTION_AT));
      expect(results[0]!.completedAt).toEqual(new Date(COMPACTION_AT));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("overwrites an orphaned start from an unobserved compaction failure", async () => {
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));
      const orphaned = COMPACTION_AT - 60_000;
      const real = COMPACTION_AT - 3_000;
      const nowSpy = vi.spyOn(Date, "now").mockReturnValue(orphaned);

      try {
        const pi = new FakePi();
        registerExtension(pi as any);
        await pi.emit("session_start", {}, ctx);
        await pi.emit("session_before_compact", {}, ctx);
        // ... aborted, no session_compact ...
        nowSpy.mockReturnValue(real);
        await pi.emit("session_before_compact", {}, ctx);
        await pi.emit(
          "session_compact",
          { compactionEntry: entry, fromExtension: false },
          ctx,
        );
      } finally {
        nowSpy.mockRestore();
      }

      expect(seeds[0]!.startedAt).toEqual(new Date(real));
      expect(seeds[0]!.startedAt).not.toEqual(new Date(orphaned));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("does not reuse a consumed start for a later compaction", async () => {
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const first = compactionEntry({ id: "c1" });
      const second = compactionEntry({
        id: "c2",
        parentId: "c1",
        timestamp: "2025-01-01T00:10:05.000Z",
      });
      let branch = branchWith(first);
      const ctx = ctxWithBranch("pi-conv-1", () => branch);
      const firstStart = COMPACTION_AT - 5_000;
      const nowSpy = vi.spyOn(Date, "now").mockReturnValue(firstStart);

      try {
        const pi = new FakePi();
        registerExtension(pi as any);
        await pi.emit("session_start", {}, ctx);
        await pi.emit("session_before_compact", {}, ctx);
        await pi.emit(
          "session_compact",
          { compactionEntry: first, fromExtension: false },
          ctx,
        );
        branch = branchWith(first, second);
        await pi.emit(
          "session_compact",
          { compactionEntry: second, fromExtension: false },
          ctx,
        );
      } finally {
        nowSpy.mockRestore();
      }

      expect(seeds[0]!.startedAt).toEqual(new Date(firstStart));
      // Second export has no start of its own, so it falls back to its own
      // entry timestamp instead of inheriting the first one's start.
      expect(seeds[1]!.startedAt).toEqual(
        new Date(Date.parse("2025-01-01T00:10:05.000Z")),
      );
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("clamps startedAt so it never exceeds completedAt", async () => {
      const { sigil, seeds, results } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));
      // Clock jumped forward after the entry was written (or the entry came
      // from a machine with a different clock).
      const nowSpy = vi
        .spyOn(Date, "now")
        .mockReturnValue(COMPACTION_AT + 60_000);

      try {
        const pi = new FakePi();
        registerExtension(pi as any);
        await pi.emit("session_start", {}, ctx);
        await pi.emit("session_before_compact", {}, ctx);
        await pi.emit(
          "session_compact",
          { compactionEntry: entry, fromExtension: false },
          ctx,
        );
      } finally {
        nowSpy.mockRestore();
      }

      expect(seeds[0]!.startedAt).toEqual(new Date(COMPACTION_AT));
      expect(results[0]!.completedAt).toEqual(new Date(COMPACTION_AT));
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it.each([
      "threshold",
      "overflow",
      "request",
    ])("retains active input and timing through %s compaction", async (reason) => {
      const { sigil, seeds, turnSeeds, turnResults, firstTokens } =
        setupClient();
      useConfig(sigil);
      const branch = branchWith();
      const ctx = ctxWithBranch("active-compaction", branch);
      const pi = new FakePi();
      registerExtension(pi as any);
      const clock = vi
        .spyOn(Date, "now")
        .mockReturnValue(COMPACTION_AT - 10_000);
      try {
        await pi.emit("session_start", {}, ctx);
        await pi.emit(
          "before_agent_start",
          { systemPrompt: "run prompt" },
          ctx,
        );
        await pi.emit("turn_start", {}, ctx);
        await appendObservedUser(pi, ctx, branch, "active input");
        clock.mockReturnValue(COMPACTION_AT - 8_000);
        await pi.emit("message_update", assistantMessageUpdate(), ctx);
        clock.mockReturnValue(COMPACTION_AT - 5_000);
        await pi.emit("session_before_compact", { reason }, ctx);
        const entry = compactionEntry({ parentId: branch.at(-1)!.id });
        branch.push(entry);
        await pi.emit(
          "session_compact",
          { compactionEntry: entry, reason },
          ctx,
        );
        clock.mockReturnValue(COMPACTION_AT + 2_000);
        const msg = assistantMessage();
        await pi.emit("message_end", { message: msg }, ctx);
        branch.push({
          type: "message",
          id: "answer",
          parentId: "c1",
          message: msg,
        });
        await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);
        expect(seeds[0]!.startedAt).toEqual(new Date(COMPACTION_AT - 5_000));
        expect(turnSeeds[0]!.startedAt).toEqual(
          new Date(COMPACTION_AT - 10_000),
        );
        expect(turnResults[0]!.completedAt).toEqual(
          new Date(COMPACTION_AT + 2_000),
        );
        expect(firstTokens).toEqual([new Date(COMPACTION_AT - 8_000)]);
        expect(turnResults[0]!.input).toEqual([
          { role: "user", parts: [{ type: "text", text: "active input" }] },
        ]);
      } finally {
        clock.mockRestore();
      }
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it.each([
      "threshold",
      "overflow",
      "request",
    ])("retries after %s compaction without another startup hook", async (reason) => {
      const { sigil, turnSeeds, turnResults, firstTokens, turnErrors } =
        setupClient();
      useConfig(sigil);
      const branch = branchWith();
      const ctx = ctxWithBranch("retry-compaction", branch);
      const pi = new FakePi();
      registerExtension(pi as any);
      const clock = vi
        .spyOn(Date, "now")
        .mockReturnValue(COMPACTION_AT - 10_000);
      try {
        await pi.emit("session_start", {}, ctx);
        await pi.emit(
          "before_agent_start",
          { systemPrompt: "retry prompt" },
          ctx,
        );
        await pi.emit("agent_start", {}, ctx);
        await pi.emit("turn_start", {}, ctx);
        await appendObservedUser(pi, ctx, branch, "attempt input");
        const failed = {
          ...assistantMessage(),
          stopReason: "error",
          errorMessage: "retryable",
        };
        clock.mockReturnValue(COMPACTION_AT - 9_000);
        await pi.emit("message_update", assistantMessageUpdate(), ctx);
        await pi.emit("message_end", { message: failed }, ctx);
        branch.push({
          type: "message",
          id: "failed",
          parentId: branch.at(-1)!.id,
          message: failed,
        });
        await pi.emit("turn_end", { message: failed, toolResults: [] }, ctx);
        await pi.emit("agent_end", { messages: [failed] }, ctx);
        await pi.emit("session_before_compact", { reason }, ctx);
        await pi.emit(
          "session_compact_failed",
          { reason, error: "cancelled" },
          ctx,
        );
        clock.mockReturnValue(COMPACTION_AT);
        await pi.emit("agent_start", {}, ctx);
        await pi.emit("turn_start", {}, ctx);
        const success = assistantMessage();
        clock.mockReturnValue(COMPACTION_AT + 1_000);
        await pi.emit("message_update", assistantMessageUpdate(), ctx);
        clock.mockReturnValue(COMPACTION_AT + 2_000);
        await pi.emit("message_end", { message: success }, ctx);
        branch.push({
          type: "message",
          id: "success",
          parentId: "failed",
          message: success,
        });
        await pi.emit("turn_end", { message: success, toolResults: [] }, ctx);
        expect(turnSeeds.map((seed) => seed.id)).toEqual([
          stablePiGenerationId("retry-compaction", "failed"),
          stablePiGenerationId("retry-compaction", "success"),
        ]);
        expect(turnSeeds.map((seed) => seed.systemPrompt)).toEqual([
          undefined,
          undefined,
        ]);
        expect(turnSeeds[1]!.startedAt).toEqual(new Date(COMPACTION_AT));
        expect(firstTokens).toEqual([
          new Date(COMPACTION_AT - 9_000),
          new Date(COMPACTION_AT + 1_000),
        ]);
        expect(turnErrors).toHaveLength(1);
        expect(turnResults[0]!.input).toHaveLength(1);
        expect(turnResults[1]!.input).toBeUndefined();
        await pi.emit("agent_settled", {}, ctx);
        await pi.emit("turn_start", {}, ctx);
        await pi.emit("turn_end", { message: success, toolResults: [] }, ctx);
        expect(turnSeeds[2]!.systemPrompt).toBeUndefined();
      } finally {
        clock.mockRestore();
      }
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it.each([
      {
        name: "reported compaction failure",
        before: "session_before_compact",
        terminal: "session_compact_failed",
        kind: "compaction",
      },
      {
        name: "cancelled compaction",
        before: "session_before_compact",
        terminal: undefined,
        kind: "compaction",
        cancel: true,
      },
      {
        name: "cancelled tree summary",
        before: "session_before_tree",
        terminal: undefined,
        kind: "branch_summary",
        cancel: true,
      },
      {
        name: "tree navigation",
        before: "session_before_tree",
        terminal: "session_tree",
        kind: "branch_summary",
      },
      {
        name: "extension compaction",
        before: "session_before_compact",
        terminal: "session_compact",
        kind: "compaction",
        fromExtension: true,
      },
      {
        name: "extension tree summary",
        before: "session_before_tree",
        terminal: "session_tree",
        kind: "branch_summary",
        fromExtension: true,
      },
    ])("consumes timing without fabricating usage for $name", async ({
      before,
      terminal,
      kind,
      cancel,
      fromExtension,
    }) => {
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const entry = { ...compactionEntry(), type: kind };
      const ctx = ctxWithBranch("summary-cleanup", branchWith(entry));
      const pi = new FakePi();
      registerExtension(pi as any);
      const clock = vi
        .spyOn(Date, "now")
        .mockReturnValue(COMPACTION_AT - 10_000);
      try {
        await pi.emit("session_start", {}, ctx);
        const result = await pi.handlers.get(before)!(
          {
            type: before,
            preparation: { userWantsSummary: true },
            signal: cancel ? AbortSignal.abort() : new AbortController().signal,
          },
          ctx,
        );
        if (cancel) expect(result).toEqual({ cancel: true });
        if (terminal)
          await pi.emit(
            terminal,
            fromExtension
              ? {
                  fromExtension,
                  compactionEntry: entry,
                  summaryEntry: entry,
                }
              : {},
            ctx,
          );
        expect(sigil.startGeneration).not.toHaveBeenCalled();
        expect(sigil.startStreamingGeneration).not.toHaveBeenCalled();
        await pi.emit(
          kind === "compaction" ? "session_compact" : "session_tree",
          {
            compactionEntry: entry,
            summaryEntry: entry,
          },
          ctx,
        );
        expect(seeds[0]!.startedAt).toEqual(new Date(COMPACTION_AT));
      } finally {
        clock.mockRestore();
      }
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("discards the turn state that a manual mid-stream /compact abandons", async () => {
      // Older hosts can abandon the active turn before manual compaction.
      const { sigil, turnResults } = setupClient();
      useConfig(sigil, "full");
      const msg = assistantMessage();
      const branch = branchWith();
      const ctx = ctxWithBranch("pi-conv-1", branch);

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await appendObservedUser(pi, ctx, branch, "abandoned prompt");
      await pi.emit("session_before_compact", { reason: "manual" }, ctx);

      // The compacted request no longer includes the abandoned occurrence,
      // even though the legacy getBranch API still exposes persisted history.
      await pi.emit("turn_start", {}, ctx);
      const fresh = {
        role: "user",
        content: "fresh prompt",
        timestamp: branch.length + 1,
      };
      await pi.emit("message_end", { message: fresh }, ctx);
      branch.push({
        type: "message",
        id: "fresh",
        parentId: branch.at(-1)!.id,
        message: fresh,
      });
      await pi.emit(
        "context_with_system",
        {
          messages: [
            { role: "compactionSummary", summary: "Compacted context" },
            fresh,
          ],
        },
        ctx,
      );
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      const input = turnResults[0]?.input as
        | Array<{ parts: Array<{ text?: string }> }>
        | undefined;
      expect(input).toHaveLength(1);
      expect(input?.[0]?.parts[0]?.text).toBe("fresh prompt");
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("swallows an export failure into logger.error", async () => {
      const { sigil } = setupClient({
        startGenerationError: new Error("queue closed"),
      });
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      // The log names the entry: this catch is the only place an export
      // failure surfaces, and the two summary kinds interleave in the log.
      expect(loggerMock.error).toHaveBeenCalledWith(
        "session_compact failed, entry=c1",
        expect.any(Error),
      );
    });

    it("retries a previously failed entry on the next event", async () => {
      // The entry id is only recorded once the recorder accepted it, so a
      // transient export failure does not permanently drop the generation.
      let fail = true;
      const seeds: CapturedSeed[] = [];
      const sigil: Agento11yLike = {
        startStreamingGeneration: vi.fn(async () => {}),
        startGeneration: vi.fn(async (seed, run) => {
          if (fail) {
            fail = false;
            throw new Error("transient");
          }
          seeds.push(seed as CapturedSeed);
          await run({
            startToolExecution: fakeStartToolExecution,
            setResult: vi.fn(),
            setCallError: vi.fn(),
          });
        }),
        startToolExecution: vi.fn(),
        shutdown: vi.fn(async () => {}),
      };
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      const event = { compactionEntry: entry, fromExtension: false };
      await pi.emit("session_compact", event, ctx);
      await pi.emit("session_compact", event, ctx);

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toBe(stablePiGenerationId("pi-conv-1", "c1"));
    });

    it("clears summary state across sessions", async () => {
      // A new session_start must not inherit the previous session's exported
      // entry ids or pending starts.
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = ctxWithBranch("pi-conv-1", branchWith(entry));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(seeds).toHaveLength(2);
      expect(seeds[0]!.id).toBe(seeds[1]!.id);
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("falls back to the event entry when getBranch is unavailable", async () => {
      const { sigil, seeds } = setupClient();
      useConfig(sigil);
      const entry = compactionEntry();
      const ctx = {
        sessionManager: {
          getSessionFile: () => "pi-session.jsonl",
          getSessionId: () => "pi-conv-1",
        },
        model: defaultModel,
      };

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: entry, fromExtension: false },
        ctx,
      );

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toBe(stablePiGenerationId("pi-conv-1", "c1"));
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(loggerMock.error).not.toHaveBeenCalled();
    });
  });

  describe("generation lineage on a forked session", () => {
    // These tests drive the real header read in sessionOrigin.ts against
    // session files on disk, so they cover the wiring, not just the pure
    // lineage function.
    const TRUNK_ID = "0199aaaa-1111-7000-8000-aaaaaaaaaaaa";
    const FORK_ID = "0199bbbb-2222-7000-8000-bbbbbbbbbbbb";
    const TRUNK_STARTED_AT = "2020-01-01T00:00:00.000Z";
    const BEFORE_FORK = "2020-01-01T00:00:30.000Z";
    const FORKED_AT = "2020-01-01T00:01:00.000Z";
    const AFTER_FORK = "2020-01-01T00:02:00.000Z";

    let dir: string;
    let trunkFile: string;
    let forkFile: string;

    beforeEach(() => {
      dir = mkdtempSync(join(tmpdir(), "pi-fork-lineage-"));
      trunkFile = join(dir, "trunk.jsonl");
      forkFile = join(dir, "fork.jsonl");
      writeSessionFile(trunkFile, trunkHeader());
      writeSessionFile(forkFile, forkHeader());
    });

    afterEach(() => {
      rmSync(dir, { recursive: true, force: true });
    });

    function writeSessionFile(path: string, header: Record<string, unknown>) {
      writeFileSync(path, `${JSON.stringify(header)}\n`);
    }

    function trunkHeader(): Record<string, unknown> {
      return {
        type: "session",
        version: 3,
        id: TRUNK_ID,
        timestamp: TRUNK_STARTED_AT,
        cwd: "/fixture/worktree",
      };
    }

    function forkHeader(
      overrides: Record<string, unknown> = {},
    ): Record<string, unknown> {
      return {
        type: "session",
        version: 3,
        id: FORK_ID,
        timestamp: FORKED_AT,
        cwd: "/fixture/worktree",
        parentSession: trunkFile,
        ...overrides,
      };
    }

    interface ForkSeed {
      id?: string;
      parentGenerationIds?: string[];
      metadata?: Record<string, unknown>;
    }

    function setupForkClient() {
      const seeds: ForkSeed[] = [];
      const recorder = {
        setResult: vi.fn(),
        setCallError: vi.fn(),
        setFirstTokenAt: vi.fn(),
      };
      const sigil: Agento11yLike = {
        startStreamingGeneration: vi.fn(async (seed, run) => {
          seeds.push(seed as ForkSeed);
          await run({
            ...recorder,
            startToolExecution: fakeStartToolExecution,
          });
        }),
        startGeneration: vi.fn(async (seed, run) => {
          seeds.push(seed as ForkSeed);
          await run({
            ...recorder,
            startToolExecution: fakeStartToolExecution,
          });
        }),
        startToolExecution: vi.fn(() => ({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          end: vi.fn(),
          getError: vi.fn(),
        })),
        shutdown: vi.fn(async () => {}),
      };
      loadConfigMock.mockResolvedValue({
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        agentName: "pi",
        contentCapture: "metadata_only",
      });
      createAgento11yClientMock.mockReturnValue(sigil);
      return { sigil, seeds };
    }

    function messageEntry(
      id: string,
      parentId: string | null,
      role: string,
      timestamp: string,
      message: unknown = { role },
    ) {
      return { type: "message", id, parentId, timestamp, message };
    }

    /**
     * The fork's branch: `a1` was copied from the trunk with its id and
     * timestamp intact, `u2` and `a2` are the fork's own first turn.
     */
    function forkBranch(assistantMsg: unknown) {
      return [
        messageEntry("u1", null, "user", BEFORE_FORK),
        messageEntry("a1", "u1", "assistant", BEFORE_FORK),
        messageEntry("u2", "a1", "user", AFTER_FORK),
        messageEntry("a2", "u2", "assistant", AFTER_FORK, assistantMsg),
      ];
    }

    /** The fork's second turn, appended to `forkBranch`. */
    function forkBranchTurnTwo(first: unknown, second: unknown) {
      return [
        ...forkBranch(first),
        messageEntry("u3", "a2", "user", "2020-01-01T00:03:00.000Z"),
        messageEntry(
          "a3",
          "u3",
          "assistant",
          "2020-01-01T00:03:01.000Z",
          second,
        ),
      ];
    }

    function ctxForSession(
      sessionFile: string,
      sessionId: string,
      branch: unknown[],
    ) {
      return {
        sessionManager: {
          getSessionFile: () => sessionFile,
          getSessionId: () => sessionId,
          getBranch: () => branch,
        },
      };
    }

    it("suppresses the parent edge and records the trunk link as metadata", async () => {
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const ctx = ctxForSession(forkFile, FORK_ID, forkBranch(msg));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toBe(stablePiGenerationId(FORK_ID, "a2"));
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toEqual({
        "pi.fork.parent_session_id": TRUNK_ID,
        "pi.fork.parent_generation_id": stablePiGenerationId(TRUNK_ID, "a1"),
      });
    });

    it("links the fork's second turn to its first", async () => {
      const { seeds } = setupForkClient();
      const first = assistantMessage();
      const second = assistantMessage();
      let branch: unknown[] = forkBranch(first);
      const ctx = {
        sessionManager: {
          getSessionFile: () => forkFile,
          getSessionId: () => FORK_ID,
          getBranch: () => branch,
        },
      };

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: first, toolResults: [] }, ctx);

      branch = forkBranchTurnTwo(first, second);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: second, toolResults: [] }, ctx);

      expect(seeds).toHaveLength(2);
      expect(seeds[1]!.id).toBe(stablePiGenerationId(FORK_ID, "a3"));
      expect(seeds[1]!.parentGenerationIds).toEqual([
        stablePiGenerationId(FORK_ID, "a2"),
      ]);
      expect(seeds[1]!.metadata).toBeUndefined();
    });

    it("links a resumed fork's turn to the fork's own earlier turn", async () => {
      // `pi -c` on a forked session: the header still says fork, and this
      // plugin instance has exported nothing yet, but the parent turn was
      // added after the fork so its generation exists under FORK_ID.
      const { seeds } = setupForkClient();
      const second = assistantMessage();
      const ctx = ctxForSession(
        forkFile,
        FORK_ID,
        forkBranchTurnTwo(assistantMessage(), second),
      );

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: second, toolResults: [] }, ctx);

      expect(seeds[0]!.parentGenerationIds).toEqual([
        stablePiGenerationId(FORK_ID, "a2"),
      ]);
      expect(seeds[0]!.metadata).toBeUndefined();
    });

    it("keeps the edge on a --session continuation of the trunk", async () => {
      // Same branch shape, but the header has no parentSession. A fresh
      // process resuming the trunk has exported nothing yet, and the
      // parent generation exists under this very conversation id.
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const ctx = ctxForSession(trunkFile, TRUNK_ID, forkBranch(msg));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds[0]!.parentGenerationIds).toEqual([
        stablePiGenerationId(TRUNK_ID, "a1"),
      ]);
      expect(seeds[0]!.metadata).toBeUndefined();
    });

    it("re-resolves fork state when the session is cloned mid-process", async () => {
      // `/clone` emits session_start with reason "fork" and hands the
      // extension a session manager pointing at the new file
      // (agent-session-runtime.js). The trunk's answer must not be reused.
      const { seeds } = setupForkClient();
      const trunkMsg = assistantMessage();
      const forkMsg = assistantMessage();
      let sessionFile = trunkFile;
      let sessionId = TRUNK_ID;
      let branch: unknown[] = forkBranch(trunkMsg);
      const ctx = {
        sessionManager: {
          getSessionFile: () => sessionFile,
          getSessionId: () => sessionId,
          getBranch: () => branch,
        },
      };

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: trunkMsg, toolResults: [] }, ctx);

      sessionFile = forkFile;
      sessionId = FORK_ID;
      branch = forkBranch(forkMsg);
      await pi.emit(
        "session_start",
        { reason: "fork", previousSessionFile: trunkFile },
        ctx,
      );
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: forkMsg, toolResults: [] }, ctx);

      expect(seeds).toHaveLength(2);
      expect(seeds[0]!.parentGenerationIds).toEqual([
        stablePiGenerationId(TRUNK_ID, "a1"),
      ]);
      expect(seeds[1]!.parentGenerationIds).toBeUndefined();
      expect(seeds[1]!.metadata).toEqual({
        "pi.fork.parent_session_id": TRUNK_ID,
        "pi.fork.parent_generation_id": stablePiGenerationId(TRUNK_ID, "a1"),
      });
    });

    it("suppresses the edge without metadata when the trunk file is unreadable", async () => {
      writeSessionFile(
        forkFile,
        forkHeader({ parentSession: join(dir, "deleted-trunk.jsonl") }),
      );
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const ctx = ctxForSession(forkFile, FORK_ID, forkBranch(msg));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toBeUndefined();
    });

    it("suppresses the edge without metadata when the fork header has no timestamp", async () => {
      // Nothing places the parent on either side of the fork, so neither
      // an edge nor a trunk pointer can be trusted.
      const { seeds } = setupForkClient();
      const header = forkHeader();
      delete header.timestamp;
      writeSessionFile(forkFile, header);
      const msg = assistantMessage();
      const ctx = ctxForSession(forkFile, FORK_ID, forkBranch(msg));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toBeUndefined();
    });

    it("uses getHeader when the runtime exposes it, without touching the file", async () => {
      // The production path: a real SessionManager answers getHeader() from
      // memory, so only the trunk file is ever read.
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const getSessionFile = vi.fn(() => forkFile);
      const ctx = {
        sessionManager: {
          getHeader: () => forkHeader(),
          getSessionFile,
          getSessionId: () => FORK_ID,
          getBranch: () => forkBranch(msg),
        },
      };

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toEqual({
        "pi.fork.parent_session_id": TRUNK_ID,
        "pi.fork.parent_generation_id": stablePiGenerationId(TRUNK_ID, "a1"),
      });
      expect(getSessionFile).not.toHaveBeenCalled();
    });

    it("reads the fork header once per conversation", async () => {
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const getSessionFile = vi.fn(() => forkFile);
      const ctx = {
        sessionManager: {
          getSessionFile,
          getSessionId: () => FORK_ID,
          getBranch: () => forkBranch(msg),
        },
      };

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      for (let i = 0; i < 3; i++) {
        await pi.emit("turn_start", {}, ctx);
        await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);
      }

      expect(seeds).toHaveLength(3);
      expect(getSessionFile).toHaveBeenCalledTimes(1);
    });

    it("omits the trunk generation id when the parent predates the trunk session", async () => {
      // A fork of a fork: the trunk copied `a1` in from an older session and
      // never exported it, so no generation for it exists under TRUNK_ID
      // either. The edge stays suppressed, the metadata goes away.
      writeSessionFile(trunkFile, {
        ...trunkHeader(),
        timestamp: "2020-01-01T00:00:45.000Z",
      });
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const ctx = ctxForSession(forkFile, FORK_ID, forkBranch(msg));

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toBeUndefined();
    });

    it.each([
      { name: "same factory", replace: false, reload: false, cacheMiss: false },
      {
        name: "replacement factory",
        replace: true,
        reload: false,
        cacheMiss: false,
      },
      {
        name: "replacement and reload",
        replace: true,
        reload: true,
        cacheMiss: false,
      },
      {
        name: "reload cache miss",
        replace: true,
        reload: true,
        cacheMiss: true,
      },
      {
        name: "unknown trunk start and reload",
        replace: true,
        reload: true,
        cacheMiss: false,
        unknownStart: true,
      },
    ])("retains in-memory fork ancestry across $name", async ({
      replace,
      reload,
      cacheMiss,
      unknownStart,
    }) => {
      // `pi --no-session` plus `/fork`: createBranchedSession writes no
      // `parentSession` when the manager does not persist, and there is no
      // session file either, so the session_start reason and the trunk the
      // plugin was already on are all it has to work from.
      const { seeds } = setupForkClient();
      const trunkMsg = assistantMessage();
      const forkMsg = assistantMessage();
      // An in-memory manager answers getHeader() from memory. The header
      // carries the new id and the fork instant, but no parentSession.
      let header: Record<string, unknown> = {
        type: "session",
        id: TRUNK_ID,
        timestamp: unknownStart ? undefined : TRUNK_STARTED_AT,
      };
      let branch: unknown[] = forkBranch(trunkMsg);
      const ctx = {
        sessionManager: {
          getHeader: () => header,
          getSessionFile: () => undefined,
          getSessionId: () => header.id as string,
          getBranch: () => branch,
        },
      };

      let pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", { reason: "startup" }, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: trunkMsg, toolResults: [] }, ctx);
      await pi.emit("session_shutdown", {}, ctx);
      if (replace) {
        pi = new FakePi();
        registerExtension(pi as any);
      }
      header = { type: "session", id: FORK_ID, timestamp: FORKED_AT };
      branch = forkBranch(forkMsg);
      await pi.emit("session_start", { reason: "fork" }, ctx);
      if (reload) {
        await pi.emit("session_shutdown", {}, ctx);
        pi = new FakePi();
        registerExtension(pi as any);
        if (cacheMiss) {
          const otherCtx = ctxWithBranch("unrelated-manager", []);
          await pi.emit("session_start", { reason: "startup" }, otherCtx);
        } else {
          await pi.emit("session_start", { reason: "reload" }, ctx);
        }
      }
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: forkMsg, toolResults: [] }, ctx);

      expect(seeds).toHaveLength(2);
      expect(seeds[0]!.parentGenerationIds).toEqual(
        unknownStart ? undefined : [stablePiGenerationId(TRUNK_ID, "a1")],
      );
      // Copied entry ids must not become nonexistent local generations.
      expect(seeds[1]!.id).toBe(stablePiGenerationId(FORK_ID, "a2"));
      expect(seeds[1]!.parentGenerationIds).toBeUndefined();
      expect(seeds[1]!.metadata).toEqual(
        unknownStart
          ? undefined
          : {
              "pi.fork.parent_session_id": TRUNK_ID,
              "pi.fork.parent_generation_id": stablePiGenerationId(
                TRUNK_ID,
                "a1",
              ),
            },
      );
    });

    it.each([
      { name: "fork start", reason: "fork", reload: false },
      { name: "fork reload", reason: "fork", reload: true },
      {
        name: "headerless startup",
        reason: "startup",
        reload: true,
        noHeader: true,
      },
      {
        name: "unusable header",
        reason: "startup",
        reload: true,
        unusable: true,
      },
    ])("suppresses uncertain edges for $name", async ({
      reason,
      reload,
      noHeader,
      unusable,
    }) => {
      // Same path, but the plugin never saw the trunk conversation, so it
      // has no trunk id. The edge must still go.
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const ctx = {
        sessionManager: {
          getHeader: () =>
            noHeader
              ? undefined
              : {
                  type: "session",
                  id: FORK_ID,
                  timestamp: unusable ? undefined : FORKED_AT,
                },
          getSessionFile: () => undefined,
          getSessionId: () => FORK_ID,
          getBranch: () => forkBranch(msg),
        },
      };

      let pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", { reason }, ctx);
      if (reload) {
        await pi.emit("session_shutdown", {}, ctx);
        pi = new FakePi();
        registerExtension(pi as any);
        await pi.emit("session_start", { reason: "reload" }, ctx);
      }
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);

      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toBeUndefined();
    });

    it.each([
      { name: "local entry in the immediate trunk", inherited: false },
      {
        name: "earlier entry inherited by the immediate trunk",
        inherited: true,
      },
    ])("forks again from $name and preserves ancestry through navigation", async ({
      inherited,
    }) => {
      const { seeds } = setupForkClient();
      let header = {
        type: "session",
        id: TRUNK_ID,
        timestamp: TRUNK_STARTED_AT,
      };
      const msg = assistantMessage();
      let branch = forkBranch(assistantMessage());
      const ctx = {
        sessionManager: {
          getHeader: () => header,
          getSessionId: () => header.id,
          getBranch: () => branch,
        },
      };
      let pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", { reason: "startup" }, ctx);
      await pi.emit("session_shutdown", {}, ctx);
      header = { type: "session", id: FORK_ID, timestamp: FORKED_AT };
      pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", { reason: "fork" }, ctx);
      await pi.emit("session_shutdown", {}, ctx);
      header = {
        type: "session",
        id: "fork-of-fork",
        timestamp: "2020-01-01T00:03:00.000Z",
      };
      const parentId = inherited ? "a1" : "a2";
      const copied = inherited ? branch.slice(0, 2) : branch;
      branch = [
        ...copied,
        messageEntry("u3", parentId, "user", "2020-01-01T00:04:00.000Z"),
        messageEntry("a3", "u3", "assistant", "2020-01-01T00:04:01.000Z", msg),
      ];
      pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", { reason: "fork" }, ctx);
      await pi.emit("session_shutdown", {}, ctx);
      pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", { reason: "reload" }, ctx);
      await pi.emit(
        "session_before_tree",
        { preparation: { userWantsSummary: false } },
        ctx,
      );
      await pi.emit("session_tree", { newLeafId: parentId }, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, ctx);
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toEqual(
        inherited
          ? undefined
          : {
              "pi.fork.parent_session_id": FORK_ID,
              "pi.fork.parent_generation_id": stablePiGenerationId(
                FORK_ID,
                "a2",
              ),
            },
      );
      const next = assistantMessage();
      branch = [
        ...branch,
        messageEntry("u4", "a3", "user", "2020-01-01T00:05:00.000Z"),
        messageEntry("a4", "u4", "assistant", "2020-01-01T00:05:01.000Z", next),
      ];
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: next, toolResults: [] }, ctx);
      expect(seeds[1]!.parentGenerationIds).toEqual([
        stablePiGenerationId("fork-of-fork", "a3"),
      ]);
      branch = [
        ...copied,
        messageEntry("un", parentId, "user", "2020-01-01T00:06:00.000Z"),
        messageEntry("an", "un", "assistant", "2020-01-01T00:06:01.000Z", next),
      ];
      await pi.emit("session_tree", { newLeafId: parentId }, ctx);
      await pi.emit("turn_start", {}, ctx);
      await pi.emit("turn_end", { message: next, toolResults: [] }, ctx);
      expect(seeds[2]!.parentGenerationIds).toBeUndefined();
      expect(seeds[2]!.metadata).toEqual(seeds[0]!.metadata);
      expect(loggerMock.error).not.toHaveBeenCalled();
    });

    it("never associates a fork with another public manager", async () => {
      const { seeds } = setupForkClient();
      const msg = assistantMessage();
      const pi = new FakePi();
      registerExtension(pi as any);
      const trunk = ctxWithBranch(TRUNK_ID, forkBranch(msg));
      await pi.emit("session_start", { reason: "startup" }, trunk);
      await pi.emit("session_shutdown", {}, trunk);
      const fork = ctxWithBranch(FORK_ID, forkBranch(msg));
      fork.sessionManager.getHeader = () => ({
        type: "session",
        id: FORK_ID,
        timestamp: FORKED_AT,
      });
      await pi.emit("session_start", { reason: "fork" }, fork);
      await pi.emit("turn_start", {}, fork);
      await pi.emit("turn_end", { message: msg, toolResults: [] }, fork);
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toBeUndefined();
    });

    it("suppresses the edge for a compaction taken before the fork's first turn", async () => {
      // The summary's parent is the inherited assistant entry, so it sits on
      // the trunk side of the fork just as a turn's parent would.
      const { seeds } = setupForkClient();
      const compaction = {
        type: "compaction",
        id: "c1",
        parentId: "a1",
        timestamp: AFTER_FORK,
        summary: "Earlier: we forked and compacted straight away.",
      };
      const ctx = {
        sessionManager: {
          getSessionFile: () => forkFile,
          getSessionId: () => FORK_ID,
          getBranch: () => [
            messageEntry("u1", null, "user", BEFORE_FORK),
            messageEntry("a1", "u1", "assistant", BEFORE_FORK),
            compaction,
          ],
        },
        model: defaultModel,
      };

      const pi = new FakePi();
      registerExtension(pi as any);
      await pi.emit("session_start", {}, ctx);
      await pi.emit("session_before_compact", { reason: "manual" }, ctx);
      await pi.emit(
        "session_compact",
        { compactionEntry: compaction, fromExtension: false },
        ctx,
      );

      expect(seeds).toHaveLength(1);
      expect(seeds[0]!.id).toBe(stablePiGenerationId(FORK_ID, "c1"));
      expect(seeds[0]!.parentGenerationIds).toBeUndefined();
      expect(seeds[0]!.metadata).toMatchObject({
        "pi.fork.parent_session_id": TRUNK_ID,
        "pi.fork.parent_generation_id": stablePiGenerationId(TRUNK_ID, "a1"),
      });
    });
  });
});

// --- Unit tests for emitToolSpans ---

function makePiMsg(
  overrides?: Partial<PiAssistantMessage>,
): PiAssistantMessage {
  return {
    role: "assistant",
    content: [{ type: "text", text: "Hello" }],
    provider: "anthropic",
    model: "claude-sonnet-4-20250514",
    usage: {
      input: 100,
      output: 50,
      cacheRead: 0,
      cacheWrite: 0,
      totalTokens: 150,
      cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0, total: 0 },
    },
    stopReason: "toolUse",
    timestamp: 1700000001000,
    ...overrides,
  };
}

function makePiTiming(overrides?: Partial<ToolObservation>): ToolObservation {
  return {
    occurrence: 0,
    proposalSafe: false,
    postExecutionInputSafe: true,
    toolCallId: "call-1",
    toolName: "bash",
    startedAt: 1700000000500,
    completedAt: 1700000001500,
    isError: false,
    ...overrides,
  };
}

function makePiToolResult(overrides?: Partial<PiToolResult>): PiToolResult {
  return {
    role: "toolResult",
    toolCallId: "call-1",
    toolName: "bash",
    content: [{ type: "text", text: "output" }],
    isError: false,
    timestamp: 1700000002000,
    ...overrides,
  };
}

function mockAgento11yClient() {
  const recorders: Array<{
    start: Record<string, unknown>;
    result: Record<string, unknown> | undefined;
    callError: unknown;
    ended: boolean;
  }> = [];

  const client = {
    startToolExecution: vi.fn((start: Record<string, unknown>) => {
      const rec = {
        start,
        result: undefined as Record<string, unknown> | undefined,
        callError: undefined as unknown,
        ended: false,
      };
      recorders.push(rec);
      return {
        startToolExecution: client.startToolExecution,
        setResult: vi.fn((r: Record<string, unknown>) => {
          rec.result = r;
        }),
        setCallError: vi.fn((e: unknown) => {
          rec.callError = e;
        }),
        end: vi.fn(() => {
          rec.ended = true;
        }),
        getError: vi.fn(() => undefined),
      };
    }),
  } as unknown as Agento11yClient;

  return { client, recorders };
}

describe("skill catalog and tool lifecycle", () => {
  let cwd: string;
  let pi: FakePi;
  let ctx: any;
  let client: Agento11yLike;
  let startTool: ReturnType<typeof vi.fn>;
  let evaluateHook: ReturnType<typeof vi.fn>;

  beforeEach(async () => {
    loadConfigMock.mockReset();
    createAgento11yClientMock.mockReset();
    createTelemetryProvidersMock.mockReset();
    resolveGitBranchMock.mockReturnValue(undefined);
    cwd = mkdtempSync(join(tmpdir(), "pi-skill-lifecycle-"));
    ctx = { ...defaultCtx, cwd };
    startTool = vi.fn(() => ({
      setResult: vi.fn(),
      setCallError: vi.fn(),
      end: vi.fn(),
      getError: vi.fn(),
    }));
    evaluateHook = vi.fn().mockResolvedValue({ action: "allow" });
    client = {
      startStreamingGeneration: vi.fn(async (_seed, run) => {
        await run({
          setResult: vi.fn(),
          setCallError: vi.fn(),
          startToolExecution: startTool,
        });
      }),
      startToolExecution: vi.fn(() => {
        throw new Error("must use generation recorder");
      }),
      shutdown: vi.fn(async () => {}),
      ...{ evaluateHook },
    };
    loadConfigMock.mockResolvedValue({
      endpoint: "http://127.0.0.1:1",
      auth: { mode: "none" },
      agentName: "pi",
      contentCapture: "metadata_only",
      guards: { enabled: false, failOpen: true, timeoutMs: 1500 },
    });
    createAgento11yClientMock.mockReturnValue(client);
    pi = new FakePi();
    registerExtension(pi as any);
    await pi.emit("session_start", {}, ctx);
  });

  afterEach(async () => {
    await pi.emit("session_shutdown", {}, ctx);
    rmSync(cwd, { recursive: true, force: true });
    vi.restoreAllMocks();
  });

  async function catalog(
    skills: unknown = [{ name: "org:review", filePath: "guide.md" }],
  ) {
    await pi.emit(
      "before_agent_start",
      { systemPromptOptions: { skills } },
      ctx,
    );
    await pi.emit("agent_start", {}, ctx);
  }
  async function start(id = "call", path = "guide.md") {
    await pi.emit(
      "tool_execution_start",
      { toolCallId: id, toolName: "read", args: { path } },
      ctx,
    );
  }
  async function call(id = "call", path = "guide.md") {
    await pi.emit(
      "tool_call",
      { toolCallId: id, toolName: "read", input: { path } },
      ctx,
    );
  }
  async function end(id = "call", isError = false) {
    await pi.emit(
      "tool_execution_end",
      { toolCallId: id, toolName: "read", isError },
      ctx,
    );
  }
  async function flush() {
    await pi.emit(
      "turn_end",
      { message: assistantMessage(), toolResults: [] },
      ctx,
    );
    expect(client.startToolExecution).not.toHaveBeenCalled();
  }
  async function read() {
    await pi.emit("turn_start", {}, ctx);
    await start();
    await call();
    await end();
    await flush();
    return startTool.mock.calls.at(-1)![0];
  }

  it("snapshots the final catalog in metadata_only and retains it until settlement", async () => {
    const options = { skills: [{ name: "old", filePath: "old.md" }] };
    await pi.emit("before_agent_start", { systemPromptOptions: options }, ctx);
    options.skills = [{ name: " org:review ", filePath: "guide.md" }];
    await pi.emit("agent_start", {}, ctx);
    options.skills[0]!.name = "changed-after-snapshot";
    expect(await read()).toMatchObject({
      executionKind: "load_skill",
      skillName: "org:review",
      toolName: "read",
      toolCallId: "call",
    });
    await pi.emit("turn_start", {}, ctx);
    await start("removed", "old.md");
    await call("removed", "old.md");
    await end("removed");
    await flush();
    expect(startTool.mock.calls.at(-1)![0].skillName).toBeUndefined();
    await pi.emit("agent_end", {}, ctx);
    // Additional low-level loops do not run before_agent_start.
    await pi.emit("agent_start", {}, ctx);
    expect(await read()).toMatchObject({ skillName: "org:review" });
    await pi.emit("agent_before_settle", {}, ctx);
    await pi.emit("agent_start", {}, ctx);
    expect((await read()).skillName).toBe("org:review");
    await pi.emit("agent_end", {}, ctx);
    await pi.emit("agent_settled", {}, ctx);
    await pi.emit("agent_start", {}, ctx);
    expect((await read()).skillName).toBeUndefined();
    await catalog();
    expect((await read()).skillName).toBe("org:review");
  });

  it.each([
    ["empty", (): unknown => ({ skills: [] })],
    ["missing skills", (): unknown => ({})],
    ["unavailable options", (): unknown => undefined],
    ["invalid skills", (): unknown => ({ skills: null })],
    [
      "throwing API",
      (): unknown => ({
        get skills(): unknown {
          throw new Error("unavailable");
        },
      }),
    ],
  ] as const)("replaces the previous catalog when final options are %s", async (_label, options) => {
    await catalog();
    expect((await read()).skillName).toBe("org:review");
    await pi.emit(
      "before_agent_start",
      { systemPromptOptions: options() },
      ctx,
    );
    await pi.emit("agent_start", {}, ctx);
    expect((await read()).skillName).toBeUndefined();
  });

  it("observes a later handler removing all skills and does not retain an older catalog", async () => {
    await catalog();
    const options = { skills: [{ name: "org:review", filePath: "guide.md" }] };
    await pi.emit("before_agent_start", { systemPromptOptions: options }, ctx);
    options.skills.length = 0;
    await pi.emit("agent_start", {}, ctx);
    expect((await read()).skillName).toBeUndefined();
  });

  it("fails safe when the prompt options API throws before agent_start", async () => {
    await catalog();
    await pi.emit(
      "before_agent_start",
      {
        get systemPromptOptions() {
          throw new Error("unavailable");
        },
      },
      ctx,
    );
    await pi.emit("agent_start", {}, ctx);
    expect((await read()).skillName).toBeUndefined();
  });

  it("does not infer a catalog from command discovery, prompts, or SKILL.md names", async () => {
    const getCommands = vi.fn(() => [
      { name: "skill:review", filePath: join(cwd, "guide.md") },
    ]);
    Object.assign(pi, { getCommands });
    await pi.emit(
      "before_agent_start",
      { systemPrompt: "skill review at guide.md" },
      ctx,
    );
    await pi.emit("agent_start", {}, ctx);
    expect((await read()).skillName).toBeUndefined();
    expect(getCommands).not.toHaveBeenCalled();
  });

  it("uses ctx.cwd for exact standalone Markdown paths, not process.cwd", async () => {
    await catalog([{ name: "standalone", filePath: join(cwd, "guide.md") }]);
    expect((await read()).skillName).toBe("standalone");
    await pi.emit("turn_start", {}, ctx);
    await start("resource", "guide.md/resource.md");
    await call("resource", "guide.md/resource.md");
    await end("resource");
    await start("different-directory", join(process.cwd(), "guide.md"));
    await call("different-directory", join(process.cwd(), "guide.md"));
    await end("different-directory");
    await flush();
    expect(
      startTool.mock.calls.slice(-2).map(([seed]) => seed.skillName),
    ).toEqual([undefined, undefined]);
  });

  it.each([
    ["guide.md", "ordinary.md", undefined],
    ["ordinary.md", "guide.md", "org:review"],
  ])("updates candidates at tool_call with guards disabled: %s -> %s", async (initial, latest, expected) => {
    await catalog();
    await pi.emit("turn_start", {}, ctx);
    await start("call", initial);
    await pi.emit(
      "tool_call",
      { toolCallId: "call", toolName: "read", input: { path: latest } },
      ctx,
    );
    await end();
    await flush();
    expect(startTool.mock.calls[0]![0].skillName).toBe(expected);
    expect(evaluateHook).not.toHaveBeenCalled();
  });

  it.each([
    [{ path: "ordinary.md" }, undefined],
    [{ path: "guide.md" }, "org:review"],
    [undefined, undefined],
    [null, undefined],
  ])("prefers the observed tool_result.input and clears stale matches: %s", async (input, expected) => {
    await catalog();
    await pi.emit("turn_start", {}, ctx);
    await start();
    await call();
    await pi.emit(
      "tool_result",
      { toolCallId: "call", toolName: "read", input },
      ctx,
    );
    await end();
    await flush();
    expect(startTool.mock.calls[0]![0].skillName).toBe(expected);
  });

  it.each([
    "blocked",
    "legacy result",
  ] as const)("retains the latest candidate when weak input is collected: %s", async (completion) => {
    const config = await loadConfigMock();
    loadConfigMock.mockResolvedValue({
      ...config,
      guards: { ...config.guards, enabled: true },
    });
    await pi.emit("session_start", {}, ctx);
    await catalog();
    if (completion === "blocked") {
      evaluateHook.mockResolvedValue({ action: "deny", reason: "blocked" });
    }
    await pi.emit("turn_start", {}, ctx);
    await start();
    const verdict = await pi.handlers.get("tool_call")!(
      { toolCallId: "call", toolName: "read", input: { path: "guide.md" } },
      ctx,
    );
    if (completion === "blocked") {
      expect(verdict).toMatchObject({ block: true });
      // Pi skips tool_result for blocked calls.
    } else {
      await pi.emit(
        "tool_result",
        { toolCallId: "call", toolName: "read" },
        ctx,
      );
    }
    // Simulate collection without depending on garbage-collector timing.
    const deref = vi
      .spyOn(WeakRef.prototype, "deref")
      .mockReturnValue(undefined);
    await end("call", completion === "blocked");
    expect(deref).toHaveBeenCalledOnce();
    await flush();
    expect(startTool).toHaveBeenCalledOnce();
    expect(startTool.mock.calls[0]![0]).toMatchObject({
      executionKind: "load_skill",
      skillName: "org:review",
    });
  });

  it.each([
    ["ordinary.md", undefined],
    [undefined, undefined],
    ["other.md", "other"],
  ])("rechecks readable input after a later handler rewrites and blocks: %s", async (path, expected) => {
    await catalog([
      { name: "org:review", filePath: "guide.md" },
      { name: "other", filePath: "other.md" },
    ]);
    await pi.emit("turn_start", {}, ctx);
    await start();
    const input: { path?: string } = { path: "guide.md" };
    await pi.emit(
      "tool_call",
      { toolCallId: "call", toolName: "read", input },
      ctx,
    );
    // A later tool_call handler mutates the shared input and blocks execution.
    input.path = path;
    await end("call", true);
    await flush();
    expect(startTool).toHaveBeenCalledOnce();
    expect(startTool.mock.calls[0]![0].skillName).toBe(expected);
  });

  it("retains the latest candidate when older runtimes omit tool_result.input", async () => {
    await catalog();
    await pi.emit("turn_start", {}, ctx);
    await start();
    await call();
    await pi.emit("tool_result", { toolCallId: "call", toolName: "read" }, ctx);
    await end();
    await flush();
    expect(startTool.mock.calls[0]![0].skillName).toBe("org:review");
  });

  it.each([
    ["ordinary.md", "guide.md", "org:review"],
    ["guide.md", "ordinary.md", undefined],
  ])("recomputes after its own guard transform: %s -> %s", async (initial, transformed, expected) => {
    const config = await loadConfigMock();
    loadConfigMock.mockResolvedValue({
      ...config,
      guards: { ...config.guards, enabled: true },
    });
    await pi.emit("session_start", {}, ctx);
    await catalog();
    evaluateHook.mockResolvedValue({
      action: "allow",
      transformedInput: {
        output: [
          {
            role: "assistant",
            parts: [
              {
                type: "tool_call",
                toolCall: {
                  id: "call",
                  name: "read",
                  inputJSON: JSON.stringify({ path: transformed }),
                },
              },
            ],
          },
        ],
      },
    });
    await pi.emit("turn_start", {}, ctx);
    await start("call", initial);
    const input = { path: initial };
    await pi.emit(
      "tool_call",
      { toolCallId: "call", toolName: "read", input },
      ctx,
    );
    expect(input.path).toBe(transformed);
    await end();
    await flush();
    expect(startTool.mock.calls[0]![0].skillName).toBe(expected);
  });

  it("uses tool_result.input after a later tool_call handler mutates a guard transform", async () => {
    await catalog();
    await pi.emit("turn_start", {}, ctx);
    await start();
    const input = { path: "guide.md" };
    await pi.emit(
      "tool_call",
      { toolCallId: "call", toolName: "read", input },
      ctx,
    );
    input.path = "ordinary.md";
    await pi.emit(
      "tool_result",
      { toolCallId: "call", toolName: "read", input },
      ctx,
    );
    await end();
    await flush();
    expect(startTool.mock.calls[0]![0].skillName).toBeUndefined();
  });

  it.each([
    "full",
    "full_with_metadata_spans",
    "no_tool_content",
    "metadata_only",
  ] as const)("redacts only exported tool copies after guards in %s", async (contentCapture) => {
    const config = await loadConfigMock();
    loadConfigMock.mockResolvedValue({
      ...config,
      contentCapture,
      guards: { ...config.guards, enabled: true },
    });
    const spans = mockAgento11yClient();
    const setResult = vi.fn();
    client.startStreamingGeneration = async (_seed, run) => {
      await run({
        setResult,
        setCallError: vi.fn(),
        startToolExecution: spans.client.startToolExecution,
      });
    };
    await pi.emit("session_start", {}, ctx);
    await pi.emit("turn_start", {}, ctx);
    const parent = { toolCallId: "call-1", toolName: "bash" };
    const child = {
      toolCallId: "child",
      toolName: "read",
      parentToolCallId: "call-1",
    };
    const input = {
      authorization: { value: "opaque" },
      email: "test@example.org",
      input_tokens: 123,
    };
    const original = structuredClone(input);
    for (const call of [parent, child]) {
      await pi.emit("tool_execution_start", { ...call, args: input }, ctx);
      await pi.emit("tool_call", { ...call, input }, ctx);
      expect(JSON.stringify(evaluateHook.mock.calls.at(-1)![0])).toContain(
        "opaque",
      );
    }
    const content = [
      { type: "text", text: String.raw`{"coo\u006bie":"split` },
      { type: "image" },
      { type: "text", text: `-credential","ok":true}` },
    ];
    const finalized = makePiToolResult({ content, isError: true });
    const before = structuredClone(finalized);
    const nested = [
      '{"authorization":["private"]}',
      "between",
      String.raw`{"value":"gl\u0063_abcdefghijklmnopqrstuvwxyz"}`,
    ];
    for (const call of [child, parent]) {
      await pi.emit("tool_result", { ...call, input }, ctx);
      await pi.emit(
        "tool_execution_end",
        {
          ...call,
          isError: call === parent,
          result: {
            content: (call === child ? nested : ["superseded"]).map((text) => ({
              type: "text",
              text,
            })),
          },
        },
        ctx,
      );
    }
    await pi.emit(
      "turn_end",
      {
        message: makePiMsg({
          content: [
            {
              type: "toolCall",
              id: parent.toolCallId,
              name: parent.toolName,
              arguments: input,
            },
          ],
        }),
        toolResults: [finalized],
      },
      ctx,
    );
    expect(input).toEqual(original);
    expect(finalized).toEqual(before);
    expect(mapAgentMessagesForHook([finalized])[0]?.parts?.[0]).toMatchObject({
      toolResult: { content: `${content[0]!.text}\n${content[2]!.text}` },
    });
    const { output } = setResult.mock.calls[0]![0] as GenerationResult;
    const bodies =
      contentCapture === "full" ||
      contentCapture === "full_with_metadata_spans";
    const marker = "[REDACTED:json-secret-field]";
    const safeInput = {
      authorization: marker,
      email: "[REDACTED:email]",
      input_tokens: 123,
    };
    const safeResult = { cookie: marker, ok: true };
    const call = output?.[0]?.parts?.[0];
    const result = output?.[1]?.parts?.[0];
    if (call?.type !== "tool_call" || result?.type !== "tool_result") {
      throw new Error("missing tool parts");
    }
    expect(result.toolResult.isError).toBe(true);
    if (bodies) {
      expect(JSON.parse(call.toolCall.inputJSON!)).toEqual(safeInput);
      expect(JSON.parse(result.toolResult.content!)).toEqual(safeResult);
    } else {
      expect(call.toolCall.inputJSON).toBe("");
      expect(result.toolResult.content).toBe("");
    }
    const sanitize = createSecretRedactionSanitizer();
    expect(
      sanitize({
        id: "turn",
        mode: "STREAM",
        operationName: "streamText",
        model: { provider: "pi", name: "test" },
        startedAt: new Date(),
        completedAt: new Date(),
        output,
      }).output,
    ).toEqual(output);
    expect(spans.recorders).toHaveLength(2);
    for (const span of spans.recorders) {
      if (contentCapture !== "full") {
        expect(span.result?.arguments).toBeUndefined();
        expect(span.result?.result).toBeUndefined();
        continue;
      }
      expect(JSON.parse(span.result?.arguments as string)).toEqual({
        observation: "tool_result.input",
        input: safeInput,
      });
      if (span.start.toolCallId === parent.toolCallId) {
        expect(JSON.parse(span.result?.result as string)).toEqual(safeResult);
      } else {
        expect(span.result?.result).toBe(
          `{"authorization":"${marker}"}\nbetween\n{"value":"[REDACTED:grafana-cloud-token]"}`,
        );
      }
    }
  });

  it("preserves blocked and failed timings without adding spans for missing boundaries", async () => {
    const config = await loadConfigMock();
    loadConfigMock.mockResolvedValue({
      ...config,
      guards: { ...config.guards, enabled: true },
    });
    await pi.emit("session_start", {}, ctx);
    await catalog();
    evaluateHook.mockResolvedValue({ action: "deny", reason: "blocked" });
    await pi.emit("turn_start", {}, ctx);
    await start("blocked");
    const verdict = await pi.handlers.get("tool_call")!(
      { toolCallId: "blocked", toolName: "read", input: { path: "guide.md" } },
      ctx,
    );
    expect(verdict).toMatchObject({ block: true });
    await end("blocked", true);
    await end("no-start", true);
    await start("no-end");
    await pi.emit(
      "tool_result",
      { toolCallId: "no-start", toolName: "read", input: { path: "guide.md" } },
      ctx,
    );
    await flush();
    expect(startTool).toHaveBeenCalledTimes(1);
    expect(startTool.mock.calls[0]![0]).toMatchObject({
      toolCallId: "blocked",
      skillName: "org:review",
    });
    expect(
      startTool.mock.results[0]!.value.setCallError,
    ).toHaveBeenCalledOnce();
    await pi.emit("turn_start", {}, ctx);
    await end("no-end");
    await flush();
    expect(startTool).toHaveBeenCalledTimes(1);
  });

  it("keeps parallel tool identities and timestamps by ID in reverse completion order", async () => {
    await catalog([
      { name: "first", filePath: "one.md" },
      { name: "second", filePath: "two.md" },
    ]);
    let now = 1000;
    vi.spyOn(Date, "now").mockImplementation(() => now);
    await pi.emit("turn_start", {}, ctx);
    await start("one", "one.md");
    await call("one", "one.md");
    now = 2000;
    await start("two", "two.md");
    await call("two", "two.md");
    now = 3000;
    await end("two", true);
    now = 4000;
    await end("one");
    await flush();
    expect(
      startTool.mock.calls.map(([seed]) => [
        seed.toolCallId,
        seed.skillName,
        seed.startedAt,
      ]),
    ).toEqual([
      ["one", "first", new Date(1000)],
      ["two", "second", new Date(2000)],
    ]);
    expect(
      startTool.mock.results.map(
        (result) => result.value.setResult.mock.calls[0][0].completedAt,
      ),
    ).toEqual([new Date(4000), new Date(3000)]);
  });

  it("keeps catalogs across cancelled switches but clears on actual replacement and shutdown", async () => {
    await catalog();
    await pi.emit("session_before_switch", { reason: "new" }, ctx);
    // A later extension cancels; pi emits no session_start or shutdown.
    expect((await read()).skillName).toBe("org:review");
    const priorExecutions = startTool.mock.calls.length;
    await pi.emit("turn_start", {}, ctx);
    await start("pending");
    await pi.emit(
      "session_start",
      { reason: "new" },
      { ...ctx, sessionManager: { getSessionId: () => "replacement" } },
    );
    await end("pending");
    await flush();
    expect(startTool).toHaveBeenCalledTimes(priorExecutions);
    expect((await read()).skillName).toBeUndefined();
    await catalog();
    await pi.emit(
      "before_agent_start",
      {
        systemPromptOptions: {
          skills: [{ name: "pending", filePath: "guide.md" }],
        },
      },
      ctx,
    );
    await pi.emit("session_shutdown", {}, ctx);
    await pi.emit("session_start", {}, ctx);
    await pi.emit("agent_start", {}, ctx);
    expect((await read()).skillName).toBeUndefined();
  });
});

describe("emitToolSpans", () => {
  it("does nothing when no timings", () => {
    const { client, recorders } = mockAgento11yClient();
    emitToolSpans(
      (start) => client.startToolExecution(start),
      makePiMsg(),
      [],
      [],
      {
        agentName: "pi",
        contentCapture: "metadata_only",
      },
    );
    expect(recorders).toHaveLength(0);
  });

  it("creates a span per tool timing", () => {
    const { client, recorders } = mockAgento11yClient();
    const msg = makePiMsg({
      content: [
        { type: "toolCall", id: "c1", name: "bash", arguments: { cmd: "ls" } },
        {
          type: "toolCall",
          id: "c2",
          name: "read",
          arguments: { path: "a.go" },
        },
      ],
    });

    emitToolSpans(
      (start) => client.startToolExecution(start),
      msg,
      [],
      [
        makePiTiming({ toolCallId: "c1", toolName: "bash" }),
        makePiTiming({ toolCallId: "c2", toolName: "read" }),
      ],
      { agentName: "pi", contentCapture: "metadata_only" },
    );

    expect(recorders).toHaveLength(2);
    expect(recorders[0]!.start).toMatchObject({
      toolName: "bash",
      toolCallId: "c1",
      toolType: "function",
    });
    expect(recorders[1]!.start).toMatchObject({
      toolName: "read",
      toolCallId: "c2",
      toolType: "function",
    });
    expect(recorders.every((r) => r.ended)).toBe(true);
  });

  it("passes model and agent context", () => {
    const { client, recorders } = mockAgento11yClient();
    emitToolSpans(
      (start) => client.startToolExecution(start),
      makePiMsg(),
      [],
      [makePiTiming({ toolCallId: "c1" })],
      {
        conversationId: "conv-42",
        agentName: "pi",
        agentVersion: "2.0.0",
        contentCapture: "metadata_only",
      },
    );

    expect(recorders[0]!.start).toMatchObject({
      conversationId: "conv-42",
      agentName: "pi",
      agentVersion: "2.0.0",
      requestModel: "claude-sonnet-4-20250514",
      requestProvider: "anthropic",
    });
  });

  it("includes arguments and results with content capture", () => {
    const { client, recorders } = mockAgento11yClient();
    const msg = makePiMsg({
      content: [
        { type: "toolCall", id: "c1", name: "bash", arguments: { cmd: "ls" } },
      ],
    });
    const toolResults = [
      makePiToolResult({
        toolCallId: "c1",
        content: [{ type: "text", text: "file.txt" }],
      }),
    ];

    emitToolSpans(
      (start) => client.startToolExecution(start),
      msg,
      toolResults,
      [
        makePiTiming({
          toolCallId: "c1",
          postExecutionInputJSON: '{"cmd":"ls"}',
          resultBlocks: ["file.txt"],
        }),
      ],
      {
        agentName: "pi",
        contentCapture: "full",
      },
    );

    expect(recorders[0]!.result?.arguments).toBe(
      '{"observation":"tool_result.input","input":{"cmd":"ls"}}',
    );
    expect(recorders[0]!.result?.result).toBe("file.txt");
  });

  it.each([
    "metadata_only",
    "no_tool_content",
    "full_with_metadata_spans",
  ] as const)("omits span content in %s", (contentCapture) => {
    const { client, recorders } = mockAgento11yClient();
    const msg = makePiMsg({
      content: [
        { type: "toolCall", id: "c1", name: "bash", arguments: { cmd: "ls" } },
      ],
    });

    emitToolSpans(
      (start) => client.startToolExecution(start),
      msg,
      [makePiToolResult({ toolCallId: "c1" })],
      [
        makePiTiming({
          toolCallId: "c1",
          postExecutionInputJSON: '{"private":true}',
          resultBlocks: ["private"],
        }),
      ],
      {
        agentName: "pi",
        contentCapture,
      },
    );

    expect(recorders[0]!.result?.arguments).toBeUndefined();
    expect(recorders[0]!.result?.result).toBeUndefined();
  });

  it.each([
    {
      name: "replaced",
      content: [{ type: "text", text: "finalized" }],
      expected: "finalized",
    },
    { name: "removed", content: [], expected: "" },
    { name: "missing", content: undefined, expected: undefined },
    {
      name: "duplicate",
      content: [{ type: "text", text: "finalized" }],
      expected: undefined,
    },
    {
      name: "mismatched name",
      content: [{ type: "text", text: "finalized" }],
      expected: undefined,
    },
    {
      name: "duplicate observation",
      content: [{ type: "text", text: "finalized" }],
      expected: undefined,
    },
    {
      name: "unfinished duplicate",
      content: [{ type: "text", text: "finalized" }],
      expected: undefined,
    },
  ])("uses finalized top-level span bodies and live nested bodies: $name", ({
    name,
    content,
    expected,
  }) => {
    const { client, recorders } = mockAgento11yClient();
    const finalized = makePiToolResult({
      toolCallId: "parent",
      toolName: name === "mismatched name" ? "read" : "bash",
      content: content ?? [],
    });
    let parent = makePiTiming({
      toolCallId: "parent",
      occurrence: 0,
      resultBlocks: ["removed private content"],
    });
    if (name === "unfinished duplicate") {
      const state = new ToolExecutions();
      const call = { toolCallId: "parent", toolName: "bash" };
      state.start(call, 1000);
      state.end(
        { ...call, isError: false, result: { content: finalized.content } },
        [],
        2000,
      );
      state.start(call, 3000);
      expect(state.completed()).toHaveLength(1);
      parent = state.completed()[0]!;
      expect(parent.duplicateId).toBe(true);
    }
    emitToolSpans(
      (start) => client.startToolExecution(start),
      makePiMsg(),
      name === "missing"
        ? []
        : name === "duplicate"
          ? [finalized, finalized]
          : [finalized],
      [
        parent,
        ...(name === "duplicate observation"
          ? [
              makePiTiming({
                toolCallId: "parent",
                occurrence: 1,
                resultBlocks: ["other private content"],
              }),
            ]
          : []),
        makePiTiming({
          toolCallId: "child",
          occurrence: 2,
          parentToolCallId: "parent",
          resultBlocks: ["nested live result"],
        }),
      ],
      { agentName: "pi", contentCapture: "full" },
    );
    for (const recorder of recorders.filter(
      (item) => item.start.toolCallId === "parent",
    ))
      expect(recorder.result?.result).toBe(expected);
    expect(
      recorders.find((item) => item.start.toolCallId === "child")!.result
        ?.result,
    ).toBe("nested live result");
  });

  it("marks error tool executions", () => {
    const { client, recorders } = mockAgento11yClient();
    emitToolSpans(
      (start) => client.startToolExecution(start),
      makePiMsg(),
      [],
      [makePiTiming({ toolCallId: "c1", isError: true })],
      { agentName: "pi", contentCapture: "metadata_only" },
    );

    expect(recorders[0]!.callError).toBeInstanceOf(Error);
  });

  it.each([
    undefined,
    0,
    12.5,
  ])("anchors host duration to the observed start: %s", (durationMs) => {
    const { client, recorders } = mockAgento11yClient();
    emitToolSpans(
      (start) => client.startToolExecution(start),
      makePiMsg(),
      [],
      [makePiTiming({ startedAt: 1000, completedAt: 5000, durationMs })],
      { agentName: "pi", contentCapture: "metadata_only" },
    );

    expect(recorders[0]!.start).toMatchObject({
      startedAt: new Date(1000),
    });
    expect(recorders[0]!.result?.completedAt).toEqual(
      new Date(durationMs === undefined ? 5000 : 1000 + Math.round(durationMs)),
    );
  });

  // The SDK's generation sanitizer never sees a tool-execution span, so the
  // span needs its own redaction pass over the same bytes.
  it("redacts arguments and results", () => {
    const token = "glc_abcdefghijklmnopqrstuvwxyz";
    const { client, recorders } = mockAgento11yClient();
    const msg = makePiMsg({
      content: [
        {
          type: "toolCall",
          id: "c1",
          name: "bash",
          arguments: { cmd: "deploy.sh", env: "API_TOKEN=hunter2" },
        },
      ],
    });
    const toolResults = [
      makePiToolResult({
        toolCallId: "c1",
        content: [{ type: "text", text: `authenticated with ${token}` }],
      }),
    ];

    emitToolSpans(
      (start) => client.startToolExecution(start),
      msg,
      toolResults,
      [
        makePiTiming({
          toolCallId: "c1",
          postExecutionInputJSON: JSON.stringify({
            cmd: "deploy.sh",
            env: "API_TOKEN=hunter2",
          }),
          resultBlocks: [`authenticated with ${token}`],
        }),
      ],
      { agentName: "pi", contentCapture: "full" },
    );

    const args = recorders[0]!.result?.arguments as string;
    const result = recorders[0]!.result?.result as string;
    // Arguments get both tiers, so the env-style pair goes too, and the
    // argument that is not a secret survives.
    expect(args).not.toContain("hunter2");
    expect(args).toContain("[REDACTED:env-secret-value]");
    expect(args).toContain("deploy.sh");
    expect(result).not.toContain(token);
    expect(result).toBe("authenticated with [REDACTED:grafana-cloud-token]");
  });
});

// A saved AGENTO11Y_LOCAL=true reaches the plugin as a config whose endpoint
// is the machine's own receiver, or as a LocalReceiverError when no receiver
// answered. Neither case may end with a Cloud client.
describe("local mode session_start", () => {
  function localConfig() {
    return {
      endpoint: "http://127.0.0.1:8768",
      auth: {
        mode: "basic",
        basicUser: "local",
        basicPassword: "local",
        tenantId: "local",
      },
      agentName: "pi",
      contentCapture: "full",
      local: true,
    };
  }

  function uiCtx(hasUI: boolean) {
    return {
      ...makeCtx({ sessionId: "sess-local" }),
      hasUI,
      ui: { notify: vi.fn() },
    };
  }

  function fakeClient(): Agento11yLike {
    return {
      startStreamingGeneration: vi.fn(async () => {}),
      startToolExecution: vi.fn(),
      shutdown: vi.fn(async () => {}),
    };
  }

  beforeEach(() => {
    loadConfigMock.mockReset();
    createAgento11yClientMock.mockReset();
    createTelemetryProvidersMock.mockReset();
    resolveGitBranchMock.mockReset();
    resolveGitBranchMock.mockReturnValue(undefined);
    loggerMock.debug.mockReset();
    loggerMock.warn.mockReset();
    loggerMock.error.mockReset();
  });

  it.each(
    [
      "local",
      "config",
      "missing-endpoint",
      "client-null",
      "client-throw",
      "intent",
    ].flatMap((failure) =>
      [
        { enabled: false, failOpen: false },
        { enabled: true, failOpen: true },
        { enabled: true, failOpen: false },
      ].map((intent) => ({ failure, ...intent })),
    ),
  )("keeps guard policy after $failure failure (enabled=$enabled, failOpen=$failOpen)", async ({
    failure,
    enabled,
    failOpen,
  }) => {
    const intent = { enabled, failOpen, timeoutMs: 1500 };
    loadGuardIntentMock.mockReturnValue(intent);
    const config = { ...localConfig(), guards: intent };
    loadConfigMock.mockResolvedValue(config);
    const evaluateHook = vi.fn();
    createAgento11yClientMock.mockReturnValue({
      ...fakeClient(),
      evaluateHook,
    });
    const pi = new FakePi();
    registerExtension(pi as any);
    const ctx = { ...uiCtx(true), cwd: "/session/workspace" };
    if (failure === "intent") {
      await pi.emit("session_start", {}, ctx);
      loadGuardIntentMock.mockImplementation(() => {
        throw new Error("private config detail");
      });
    } else if (failure === "local") {
      loadConfigMock.mockRejectedValue(
        new LocalReceiverError("private receiver detail"),
      );
    } else if (failure === "config") {
      loadConfigMock.mockRejectedValue(new Error("private config detail"));
    } else if (failure === "missing-endpoint") {
      loadConfigMock.mockResolvedValue(null);
    } else if (failure === "client-null") {
      createAgento11yClientMock.mockReturnValue(null);
    } else {
      createAgento11yClientMock.mockImplementation(() => {
        throw new Error("private client detail");
      });
    }
    await pi.emit("session_start", {}, ctx);
    const summaryCtx = { ...ctx, ui: { notify: vi.fn() } };
    for (const { eventName, createEvent } of summaryGuardCases) {
      for (const aborted of [false, true]) {
        loggerMock.warn.mockClear();
        summaryCtx.ui.notify.mockClear();
        const event = createEvent();
        if (aborted) {
          const controller = new AbortController();
          controller.abort(new Error("private host reason"));
          event.signal = controller.signal;
        }
        const original = structuredClone(event.preparation);
        const result = await pi.handlers.get(eventName)!(event, summaryCtx);
        expect(result).toEqual(
          aborted || (enabled && !failOpen) ? { cancel: true } : undefined,
        );
        expect(event.preparation).toEqual(original);
        if (enabled && !aborted) {
          expect(loggerMock.warn).toHaveBeenCalledExactlyOnceWith(
            failOpen
              ? "Agent Observability: summary guards are unavailable; continuing with fail-open enabled."
              : "Agent Observability: summary cancelled because guards are unavailable.",
          );
        } else {
          expect(loggerMock.warn).not.toHaveBeenCalled();
          expect(summaryCtx.ui.notify).not.toHaveBeenCalled();
        }
      }
    }
    loggerMock.warn.mockClear();
    summaryCtx.ui.notify.mockClear();
    const navigation = treeGuardEvent();
    navigation.preparation.userWantsSummary = false;
    const originalNavigation = structuredClone(navigation.preparation);
    expect(
      await pi.handlers.get("session_before_tree")!(navigation, summaryCtx),
    ).toBeUndefined();
    expect(navigation.preparation).toEqual(originalNavigation);
    expect(loggerMock.warn).not.toHaveBeenCalled();
    expect(summaryCtx.ui.notify).not.toHaveBeenCalled();
    expect(evaluateHook).not.toHaveBeenCalled();

    const toolCall = pi.handlers.get("tool_call")!;
    const call = {
      toolCallId: "guard-not-ready",
      toolName: "bash",
      input: { command: "secret" },
    };
    const result = await toolCall(call, ctx);
    if (enabled && !failOpen) {
      expect(result).toEqual({
        block: true,
        reason: expect.stringContaining("could not evaluate"),
      });
      expect(JSON.stringify(result)).not.toMatch(/private|secret/);
    } else {
      expect(result).toBeUndefined();
    }
    if (enabled && failOpen) {
      const warning =
        "Agent Observability: guards are unavailable; tool calls are allowed by fail-open configuration.";
      expect(ctx.ui.notify).toHaveBeenCalledWith(warning, "warning");
      expect(loggerMock.warn).toHaveBeenCalledWith(warning);
      await toolCall(call, ctx);
      expect(
        ctx.ui.notify.mock.calls.filter(([, kind]) => kind === "warning"),
      ).toHaveLength(1);
    } else {
      expect(
        ctx.ui.notify.mock.calls.filter(([, kind]) => kind === "warning"),
      ).toHaveLength(0);
    }
    expect(createTelemetryProvidersMock).not.toHaveBeenCalled();
    expect(loadConfigMock).toHaveBeenCalledWith(ctx.cwd, intent);
    if (
      failure === "local" ||
      failure === "config" ||
      failure === "missing-endpoint"
    ) {
      expect(createAgento11yClientMock).not.toHaveBeenCalled();
    }
  });

  it("keeps a functioning guard client when OTLP setup fails", async () => {
    const intent = { enabled: true, failOpen: false, timeoutMs: 1500 };
    loadGuardIntentMock.mockReturnValue(intent);
    loadConfigMock.mockResolvedValue({
      ...localConfig(),
      guards: intent,
      otlp: { endpoint: "http://127.0.0.1:8768", headers: {} },
    });
    createTelemetryProvidersMock.mockImplementation(() => {
      throw new Error("private OTLP detail");
    });
    const evaluateHook = vi
      .fn()
      .mockResolvedValue({ decision: { verdict: "allow" } });
    createAgento11yClientMock.mockReturnValue({
      ...fakeClient(),
      evaluateHook,
    });
    const pi = new FakePi();
    registerExtension(pi as any);
    await pi.emit("session_start");
    await pi.handlers.get("tool_call")!(
      { toolCallId: "otel-failure", toolName: "bash", input: {} },
      defaultCtx,
    );
    expect(evaluateHook).toHaveBeenCalledTimes(1);
  });

  it("warns on stderr without leaking details when fail-open has no UI", async () => {
    const stderr = vi.spyOn(process.stderr, "write").mockReturnValue(true);
    try {
      loadGuardIntentMock.mockReturnValue({
        enabled: true,
        failOpen: true,
        timeoutMs: 1500,
      });
      loadConfigMock.mockRejectedValue(new Error("private configuration"));
      const pi = new FakePi();
      registerExtension(pi as any);
      const ctx = uiCtx(false);
      await pi.emit("session_start", {}, ctx);
      await pi.handlers.get("tool_call")!(
        {
          toolCallId: "headless",
          toolName: "bash",
          input: { secret: "hidden" },
        },
        ctx,
      );
      expect(stderr).toHaveBeenCalledWith(
        "Agent Observability: guards are unavailable; tool calls are allowed by fail-open configuration.\n",
      );
      expect(ctx.ui.notify).not.toHaveBeenCalled();
    } finally {
      stderr.mockRestore();
    }
  });

  it("names the receiver the session records to", async () => {
    loadConfigMock.mockResolvedValue(localConfig());
    createAgento11yClientMock.mockReturnValue(fakeClient());

    const pi = new FakePi();
    registerExtension(pi as any);
    const ctx = uiCtx(true);
    await pi.emit("session_start", {}, ctx);

    expect(ctx.ui.notify).toHaveBeenCalledWith(
      expect.stringContaining("http://127.0.0.1:8768"),
      "info",
    );
    expect(createAgento11yClientMock).toHaveBeenCalledTimes(1);
  });

  it("stays silent in a mode without a UI", async () => {
    // `pi -p` and JSON mode have no place to put a notice, and pi's own docs
    // say to gate notify on hasUI.
    loadConfigMock.mockResolvedValue(localConfig());
    createAgento11yClientMock.mockReturnValue(fakeClient());

    const pi = new FakePi();
    registerExtension(pi as any);
    const ctx = uiCtx(false);
    await pi.emit("session_start", {}, ctx);

    expect(ctx.ui.notify).not.toHaveBeenCalled();
    expect(createAgento11yClientMock).toHaveBeenCalledTimes(1);
  });

  it("captures nothing and never builds a Cloud client when no receiver answers", async () => {
    loadConfigMock.mockRejectedValue(
      new LocalReceiverError("no local receiver is running"),
    );

    const pi = new FakePi();
    registerExtension(pi as any);
    const ctx = uiCtx(true);
    await pi.emit("session_start", {}, ctx);

    expect(createAgento11yClientMock).not.toHaveBeenCalled();
    expect(createTelemetryProvidersMock).not.toHaveBeenCalled();
    expect(ctx.ui.notify).toHaveBeenCalledWith(
      expect.stringContaining("no local receiver is running"),
      "error",
    );
    expect(loggerMock.error).toHaveBeenCalledWith(
      "local capture unavailable",
      expect.any(LocalReceiverError),
    );

    // The session still runs; the turn path finds no client and exports
    // nothing.
    await pi.emit("turn_start", {}, ctx);
    await pi.emit(
      "turn_end",
      { message: assistantMessage(), toolResults: [] },
      ctx,
    );
  });

  it("leaves an unrelated config failure on the generic error path", async () => {
    loadConfigMock.mockRejectedValue(new Error("disk on fire"));

    const pi = new FakePi();
    registerExtension(pi as any);
    const ctx = uiCtx(true);
    await pi.emit("session_start", {}, ctx);

    expect(createAgento11yClientMock).not.toHaveBeenCalled();
    expect(ctx.ui.notify).not.toHaveBeenCalled();
    expect(loggerMock.error).toHaveBeenCalledWith(
      "session_start failed",
      expect.any(Error),
    );
  });
});
