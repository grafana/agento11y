import { createServer } from "node:http";
import type { ContentCaptureMode } from "@grafana/agento11y";
import { Agento11yClient } from "@grafana/agento11y";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { type Agento11yOpencodeConfig, resolveLocalConfig } from "./config.js";
import { _resetHookState, createAgento11yHooks } from "./hooks.js";
import {
  assistantMessage,
  baseConfig,
  emitMessageUpdated,
} from "./hooks.testutil.js";
import { createRedactor } from "./redaction.js";
import { createTelemetryProviders } from "./telemetry.js";
import { createNativeCapture } from "./v2-events.js";
import type {
  NativeEvent,
  NativeEventOf,
  NativeLocation,
} from "./v2-mappers.js";

// Obvious placeholder. It matches the shared grafana-cloud-token pattern and
// is not a credential. A failed tool quotes it; neither the generation export
// nor the trace export may keep it.
const QUOTED_TOOL_SECRET = "glc_placeholderplaceholder";
const TOOL_ERROR = `command failed before the request was sent (${QUOTED_TOOL_SECRET})`;

const CAPTURE_MODES = [
  "full",
  "no_tool_content",
  "full_with_metadata_spans",
  "metadata_only",
] as const satisfies readonly ContentCaptureMode[];

interface CapturedRequest {
  body: string;
}

interface Loopback {
  baseUrl: string;
  requests: CapturedRequest[];
  close: () => Promise<void>;
}

const savedEnv: Record<string, string | undefined> = {};

async function listen(handler: (body: string) => void): Promise<Loopback> {
  const requests: CapturedRequest[] = [];
  const server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => chunks.push(chunk));
    req.on("end", () => {
      const body = Buffer.concat(chunks).toString("utf8");
      requests.push({ body });
      handler(body);
      res.writeHead(200, { "content-type": "application/json" });
      res.end('{"results":[{"generation_id":"g","accepted":true}]}');
    });
  });
  await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
  const address = server.address();
  if (address === null || typeof address === "string") {
    throw new Error("loopback server did not bind");
  }
  return {
    baseUrl: `http://127.0.0.1:${address.port}`,
    requests,
    close: () =>
      new Promise<void>((resolve, reject) =>
        server.close((err) => (err ? reject(err) : resolve())),
      ),
  };
}

function collectStrings(value: unknown, out: string[]): void {
  if (typeof value === "string") {
    out.push(value);
    return;
  }
  if (Array.isArray(value)) {
    for (const item of value) collectStrings(item, out);
    return;
  }
  if (value !== null && typeof value === "object") {
    for (const item of Object.values(value)) collectStrings(item, out);
  }
}

function exportedStrings(requests: CapturedRequest[]): string[] {
  const out: string[] = [];
  for (const request of requests) {
    try {
      collectStrings(JSON.parse(request.body), out);
    } catch {
      out.push(request.body);
    }
  }
  return out;
}

type OtlpSpan = {
  attributes?: Array<{ key?: string; value?: { stringValue?: string } }>;
  status?: { code?: number; message?: string };
  events?: Array<{
    name?: string;
    attributes?: Array<{ key?: string; value?: { stringValue?: string } }>;
  }>;
};

function spansFrom(requests: CapturedRequest[]): OtlpSpan[] {
  const spans: OtlpSpan[] = [];
  for (const request of requests) {
    let payload: {
      resourceSpans?: Array<{
        scopeSpans?: Array<{ spans?: OtlpSpan[] }>;
      }>;
    };
    try {
      payload = JSON.parse(request.body);
    } catch {
      continue;
    }
    for (const resource of payload.resourceSpans ?? []) {
      for (const scope of resource.scopeSpans ?? []) {
        spans.push(...(scope.spans ?? []));
      }
    }
  }
  return spans;
}

function attribute(span: OtlpSpan, key: string): string | undefined {
  return span.attributes?.find((entry) => entry.key === key)?.value
    ?.stringValue;
}

function assertSecretStaysOffTheWire(
  generation: CapturedRequest[],
  traces: CapturedRequest[],
  toolCallId: string,
): void {
  const leaked = [
    ...exportedStrings(generation),
    ...exportedStrings(traces),
  ].filter((text) => text.includes(QUOTED_TOOL_SECRET));
  expect(leaked).toEqual([]);

  const toolSpans = spansFrom(traces).filter(
    (span) => attribute(span, "gen_ai.tool.call.id") === toolCallId,
  );
  expect(toolSpans.length).toBeGreaterThan(0);
  expect(toolSpans.some((span) => span.status?.code === 2)).toBe(true);
  expect(generation.length).toBeGreaterThan(0);
}

describe("OpenCode tool error export", () => {
  let generations: Loopback;
  let traces: Loopback;

  beforeEach(async () => {
    _resetHookState();
    for (const key of Object.keys(process.env)) {
      if (/^(?:AGENTO11Y_|SIGIL_|OTEL_)/.test(key) && !(key in savedEnv)) {
        savedEnv[key] = process.env[key];
        delete process.env[key];
      }
    }
    generations = await listen(() => {});
    traces = await listen(() => {});
  });

  afterEach(async () => {
    await generations.close();
    await traces.close();
    for (const [key, value] of Object.entries(savedEnv)) {
      if (value === undefined) delete process.env[key];
      else process.env[key] = value;
    }
    for (const key of Object.keys(savedEnv)) delete savedEnv[key];
    _resetHookState();
  });

  async function exportLegacyToolFailure(
    config: Agento11yOpencodeConfig,
    assistantFailed: boolean,
    toolCallId: string,
  ): Promise<void> {
    const sessionID = `sess-${toolCallId}`;
    const messageID = `msg-${toolCallId}`;
    const parts = [
      {
        id: `part-${toolCallId}`,
        sessionID,
        messageID,
        type: "tool",
        callID: toolCallId,
        tool: "bash",
        state: {
          status: "error",
          input: { command: "echo hello" },
          error: TOOL_ERROR,
          time: { start: 1_700_000_001_200, end: 1_700_000_001_800 },
        },
      },
    ];
    const hooks = await createAgento11yHooks(
      config,
      { session: { message: async () => ({ data: { parts } }) } } as any,
      { projectDir: "/tmp" },
    );
    if (!hooks) throw new Error("expected OpenCode hooks");
    try {
      await hooks.toolExecuteBefore(
        { sessionID, callID: toolCallId, tool: "bash" },
        { args: { command: "echo hello" } },
      );
      await emitMessageUpdated(
        hooks,
        assistantMessage(
          sessionID,
          messageID,
          assistantFailed
            ? {
                error: {
                  name: "APIError",
                  data: {
                    message: "provider failure",
                    statusCode: 500,
                    isRetryable: false,
                  },
                },
              }
            : {},
        ),
      );
    } finally {
      await hooks.dispose();
    }
  }

  function captureConfig(
    contentCapture: ContentCaptureMode,
  ): Agento11yOpencodeConfig {
    return baseConfig({
      endpoint: generations.baseUrl,
      contentCapture,
      otlp: { endpoint: `${traces.baseUrl}/otlp`, headers: {} },
    });
  }

  it.each(
    CAPTURE_MODES,
  )("keeps a quoted tool secret out of the %s trace and generation export", async (contentCapture) => {
    const toolCallId = `tool-${contentCapture}`;
    await exportLegacyToolFailure(
      captureConfig(contentCapture),
      false,
      toolCallId,
    );
    assertSecretStaysOffTheWire(
      generations.requests,
      traces.requests,
      toolCallId,
    );
  });

  it.each([
    "full",
    "no_tool_content",
  ] as const)("keeps a quoted tool secret out of the %s export when the assistant message also failed", async (contentCapture) => {
    const toolCallId = `tool-${contentCapture}-assistant-error`;
    await exportLegacyToolFailure(
      captureConfig(contentCapture),
      true,
      toolCallId,
    );
    assertSecretStaysOffTheWire(
      generations.requests,
      traces.requests,
      toolCallId,
    );
  });

  it("keeps a quoted tool secret out of an export configured by local capture", async () => {
    const resolved = resolveLocalConfig({
      endpoint: "http://127.0.0.1:9",
      otlpEndpoint: "http://127.0.0.1:9/otlp",
    });
    const toolCallId = "tool-local";
    await exportLegacyToolFailure(
      {
        ...resolved,
        endpoint: generations.baseUrl,
        otlp: {
          endpoint: `${traces.baseUrl}/otlp`,
          headers: resolved.otlp?.headers ?? {},
        },
      },
      false,
      toolCallId,
    );
    assertSecretStaysOffTheWire(
      generations.requests,
      traces.requests,
      toolCallId,
    );
  });

  it.each(
    CAPTURE_MODES,
  )("keeps a native tool failure message out of the %s export", async (contentCapture) => {
    const toolCallId = `native-${contentCapture}`;
    const telemetry = createTelemetryProviders(
      { endpoint: `${traces.baseUrl}/otlp`, headers: {} },
      "tool-error-redaction",
    );
    const client = new Agento11yClient({
      contentCapture,
      hooks: { enabled: false },
      generationExport: {
        protocol: "http",
        endpoint: `${generations.baseUrl}/api/v1/generations:export`,
        auth: { mode: "none" },
      },
      tracer: telemetry.tracer,
      meter: telemetry.meter,
    });
    const directory = "/tmp/opencode-tool-error-redaction";
    const location: NativeLocation = {
      directory,
      workspaceID: "tool-error-redaction",
    };
    const capture = createNativeCapture({
      client,
      config: baseConfig({
        endpoint: generations.baseUrl,
        contentCapture,
      }),
      redactor: createRedactor(),
      directory,
      workspaceID: location.workspaceID,
      hostVersion: "test",
      debugLog: () => {},
    });
    const sessionID = `native-sess-${contentCapture}`;
    const assistantMessageID = `native-msg-${contentCapture}`;
    try {
      for (const nativeEvent of nativeFailure(
        location,
        sessionID,
        assistantMessageID,
        toolCallId,
      )) {
        capture.handleEvent(nativeEvent);
      }
      await capture.drain();
    } finally {
      await capture.shutdown();
      await client.shutdown();
      await telemetry.shutdown();
    }
    assertSecretStaysOffTheWire(
      generations.requests,
      traces.requests,
      toolCallId,
    );
  });
});

let nativeSerial = 0;

function nativeEvent<T extends NativeEvent["type"]>(
  type: T,
  data: NativeEventOf<T>["data"],
  location: NativeLocation,
  created: number,
): NativeEventOf<T> {
  nativeSerial += 1;
  return {
    type,
    data,
    location,
    created,
    id: `native-event-${nativeSerial}`,
    ...(!type.endsWith(".delta") &&
      !type.endsWith(".progress") &&
      type !== "location.shutdown" &&
      type !== "session.usage.updated" && {
        durable: {
          aggregateID: "sessionID" in data ? data.sessionID : "",
          seq: nativeSerial,
          version: [
            "session.deleted",
            "session.instructions.updated",
            "session.tool.success",
            "session.tool.failed",
          ].includes(type)
            ? 2
            : 1,
        },
      }),
  } as NativeEventOf<T>;
}

function nativeFailure(
  location: NativeLocation,
  sessionID: string,
  assistantMessageID: string,
  toolCallId: string,
): NativeEvent[] {
  const ids = { sessionID, assistantMessageID };
  return [
    nativeEvent(
      "session.step.started",
      {
        ...ids,
        agent: "build",
        model: { id: "model", providerID: "provider" },
        started: 50,
      },
      location,
      100,
    ),
    nativeEvent(
      "session.tool.input.started",
      { ...ids, id: toolCallId, name: "bash" },
      location,
      120,
    ),
    nativeEvent(
      "session.tool.called",
      {
        ...ids,
        id: toolCallId,
        input: { command: "echo hello" },
        executed: false,
      },
      location,
      140,
    ),
    nativeEvent(
      "session.tool.failed",
      {
        ...ids,
        id: toolCallId,
        executed: false,
        error: { type: "tool.execution", message: TOOL_ERROR },
      },
      location,
      180,
    ),
    nativeEvent(
      "session.step.ended",
      {
        ...ids,
        finish: "stop",
        cost: 0,
        tokens: {
          input: 1,
          output: 1,
          reasoning: 0,
          cache: { read: 0, write: 0 },
        },
      },
      location,
      200,
    ),
  ];
}
