import { mkdtempSync, rmSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { ReadableSpan } from "@opentelemetry/sdk-trace-base";
import {
  BasicTracerProvider,
  InMemorySpanExporter,
  SimpleSpanProcessor,
} from "@opentelemetry/sdk-trace-base";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const { telemetryFactory } = vi.hoisted(() => ({ telemetryFactory: vi.fn() }));
// Provider construction is the only stand-in. Config, tool observations,
// redaction, the generation sanitizer, and span attributes are the real ones.
vi.mock("./telemetry.js", () => ({
  createTelemetryProviders: telemetryFactory,
}));

import registerExtension from "./index.js";
import type { PiAssistantMessage, PiToolResult } from "./mappers.js";
import { restoreEnv, snapshotAndClearTestEnv } from "./testEnv.js";

// Obvious placeholders. They are not token shapes the text scanner recognizes.
const ordinaryCommand = "ordinary-command";
const ordinaryResult = "ordinary-result";
const ordinaryNestedArgument = "ordinary-nested-argument";
const ordinaryNestedResult = "ordinary-nested-result";
const authorizationValue = "placeholder-authorization";
const cookieValue = "placeholder-cookie";
const proxyAuthorizationValue = "placeholder-proxy-authorization";
const setCookieValue = "placeholder-set-cookie";
const nestedAuthorizationValue = "placeholder-nested-authorization";
const nestedCookieValue = "placeholder-nested-cookie";

const parentArguments = {
  command: ordinaryCommand,
  authorization: authorizationValue,
  cookie: cookieValue,
  "proxy-authorization": proxyAuthorizationValue,
  headers: {
    Authorization: authorizationValue,
    Cookie: cookieValue,
    "Proxy-Authorization": proxyAuthorizationValue,
    "Set-Cookie": setCookieValue,
  },
};

const parentResult = JSON.stringify({
  status: ordinaryResult,
  authorization: authorizationValue,
  cookie: cookieValue,
  "proxy-authorization": proxyAuthorizationValue,
  "set-cookie": setCookieValue,
  headers: {
    Authorization: authorizationValue,
    Cookie: cookieValue,
    "Set-Cookie": setCookieValue,
  },
});

const childArguments = {
  query: ordinaryNestedArgument,
  authorization: nestedAuthorizationValue,
  cookie: nestedCookieValue,
};

const childResult = JSON.stringify({
  note: ordinaryNestedResult,
  authorization: nestedAuthorizationValue,
  cookie: nestedCookieValue,
  headers: {
    Authorization: nestedAuthorizationValue,
    Cookie: nestedCookieValue,
  },
});

class SyntheticPi {
  handlers = new Map<string, (event: any, ctx: any) => any>();
  getAllTools() {
    return [{ name: "bash" }, { name: "read" }];
  }
  getActiveTools() {
    return ["bash", "read"];
  }
  on(event: string, handler: (event: any, ctx: any) => any) {
    this.handlers.set(event, handler);
  }
  async emit(event: string, payload: any, ctx: any) {
    return this.handlers.get(event)?.(payload, ctx);
  }
}

describe("pi tool spans keep authorization and cookie values out of full capture", () => {
  let savedEnv: Record<string, string | undefined>;
  let cwd: string;
  let server: Server;
  let spans: InMemorySpanExporter;
  let tracerProvider: BasicTracerProvider;
  let pi: SyntheticPi;
  let ctx: any;

  beforeEach(async () => {
    savedEnv = snapshotAndClearTestEnv();
    cwd = mkdtempSync(join(tmpdir(), "pi-tool-span-secrets-"));
    server = createServer((req, res) => {
      req.on("data", () => {});
      req.on("end", () => {
        res.setHeader("Content-Type", "application/json");
        res.end(JSON.stringify({ results: [{ accepted: true }] }));
      });
    });
    await new Promise<void>((resolve) =>
      server.listen(0, "127.0.0.1", resolve),
    );
    const address = server.address();
    if (!address || typeof address === "string") {
      throw new Error("missing loopback address");
    }
    const endpoint = `http://127.0.0.1:${address.port}`;
    Object.assign(process.env, {
      HOME: cwd,
      USERPROFILE: cwd,
      XDG_CONFIG_HOME: join(cwd, ".config"),
      AGENTO11Y_ENDPOINT: endpoint,
      AGENTO11Y_AUTH_TENANT_ID: "tenant",
      AGENTO11Y_AUTH_TOKEN: "test-token",
      AGENTO11Y_AGENT_NAME: "pi",
      AGENTO11Y_AGENT_VERSION: "test-version",
      AGENTO11Y_GUARDS_ENABLED: "false",
      AGENTO11Y_CONTENT_CAPTURE_MODE: "full",
      AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT: endpoint,
    });
    spans = new InMemorySpanExporter();
    tracerProvider = new BasicTracerProvider({
      spanProcessors: [new SimpleSpanProcessor(spans)],
    });
    telemetryFactory.mockReturnValue({
      tracer: tracerProvider.getTracer("pi-tool-span-secrets"),
      meter: {
        createHistogram: () => ({ record: () => {} }),
        createCounter: () => ({ add: () => {} }),
      },
      forceFlush: async () => {
        await tracerProvider.forceFlush();
      },
      shutdown: async () => {
        await tracerProvider.forceFlush();
      },
    });
    pi = new SyntheticPi();
    registerExtension(pi as any);
    ctx = {
      cwd,
      sessionManager: { getSessionId: () => "tool-span-conversation" },
    };
  });

  afterEach(async () => {
    await new Promise<void>((resolve, reject) => {
      server.close((err) => (err ? reject(err) : resolve()));
    });
    await tracerProvider.shutdown();
    restoreEnv(savedEnv);
    rmSync(cwd, { recursive: true, force: true });
    vi.clearAllMocks();
  });

  it("omits authorization, cookie, proxy-authorization, and set-cookie values from exported tool spans", async () => {
    const parent = {
      toolCallId: "parent-call",
      toolName: "bash",
    };
    const child = {
      toolCallId: "child-call",
      toolName: "read",
      parentToolCallId: parent.toolCallId,
    };
    const message: PiAssistantMessage = {
      role: "assistant",
      content: [
        {
          type: "toolCall",
          id: parent.toolCallId,
          name: parent.toolName,
          arguments: parentArguments,
        },
        {
          type: "toolCall",
          id: child.toolCallId,
          name: child.toolName,
          arguments: childArguments,
        },
      ],
      provider: "anthropic",
      model: "test-model",
      stopReason: "toolUse",
      timestamp: 1_700_000_000_000,
      usage: {
        input: 1,
        output: 1,
        cacheRead: 0,
        cacheWrite: 0,
        totalTokens: 2,
      },
    };
    const parentToolResult: PiToolResult = {
      role: "toolResult",
      toolCallId: parent.toolCallId,
      toolName: parent.toolName,
      content: [{ type: "text", text: parentResult }],
      isError: false,
      timestamp: 1_700_000_000_100,
    };

    await pi.emit("session_start", {}, ctx);
    await pi.emit("turn_start", {}, ctx);
    await pi.emit("message_end", { message }, ctx);
    await pi.emit(
      "tool_execution_start",
      { ...parent, args: parentArguments },
      ctx,
    );
    await pi.emit("tool_call", { ...parent, input: parentArguments }, ctx);
    await pi.emit(
      "tool_execution_start",
      { ...child, args: childArguments },
      ctx,
    );
    await pi.emit("tool_call", { ...child, input: childArguments }, ctx);
    await pi.emit(
      "tool_result",
      {
        ...child,
        input: childArguments,
        content: [{ type: "text", text: childResult }],
        isError: false,
      },
      ctx,
    );
    await pi.emit(
      "tool_execution_end",
      {
        ...child,
        isError: false,
        result: { content: [{ type: "text", text: childResult }] },
      },
      ctx,
    );
    await pi.emit(
      "tool_result",
      { ...parentToolResult, input: parentArguments },
      ctx,
    );
    await pi.emit(
      "tool_execution_end",
      {
        ...parent,
        isError: false,
        result: { content: parentToolResult.content },
      },
      ctx,
    );
    await pi.emit(
      "turn_end",
      { message, toolResults: [parentToolResult] },
      ctx,
    );
    await pi.emit("session_shutdown", {}, ctx);
    await tracerProvider.forceFlush();

    const tools = spans
      .getFinishedSpans()
      .filter(
        (span) => span.attributes["gen_ai.operation.name"] === "execute_tool",
      );
    const parentSpan = spanByCallId(tools, parent.toolCallId);
    const childSpan = spanByCallId(tools, child.toolCallId);

    expect(attribute(parentSpan, "gen_ai.tool.call.arguments")).toContain(
      ordinaryCommand,
    );
    expect(attribute(parentSpan, "gen_ai.tool.call.result")).toContain(
      ordinaryResult,
    );
    expect(attribute(childSpan, "gen_ai.tool.call.arguments")).toContain(
      ordinaryNestedArgument,
    );
    expect(attribute(childSpan, "gen_ai.tool.call.result")).toContain(
      ordinaryNestedResult,
    );

    const exported = [parentSpan, childSpan]
      .map(
        (span) =>
          `${attribute(span, "gen_ai.tool.call.arguments")}\n${attribute(span, "gen_ai.tool.call.result")}`,
      )
      .join("\n");
    for (const value of [
      authorizationValue,
      cookieValue,
      proxyAuthorizationValue,
      setCookieValue,
      nestedAuthorizationValue,
      nestedCookieValue,
    ]) {
      expect(exported).not.toContain(value);
    }
  });
});

function spanByCallId(spans: ReadableSpan[], id: string): ReadableSpan {
  const found = spans.find(
    (span) => span.attributes["gen_ai.tool.call.id"] === id,
  );
  expect(found, `execute_tool span ${id}`).toBeDefined();
  return found!;
}

function attribute(span: ReadableSpan, key: string): string {
  const value = span.attributes[key];
  expect(typeof value, key).toBe("string");
  return value as string;
}
