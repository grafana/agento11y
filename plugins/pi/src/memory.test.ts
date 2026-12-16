import { once } from "node:events";
import { createServer } from "node:http";
import type {
  ExtensionAPI,
  ExtensionToolContext,
  ToolCallEvent,
  ToolDefinition,
} from "@mariozechner/pi-coding-agent";
import { afterEach, describe, expect, it } from "vitest";
import { MemoryTools, takeMemoryReceiver } from "./memory.js";

const search = "agento11y_memory_search";
const save = "agento11y_memory_save";
const servers = new Set<ReturnType<typeof createServer>>();
afterEach(() => {
  for (const server of servers) server.close();
  servers.clear();
});

function call(
  toolName = search,
  input: Record<string, unknown> = { query: "preview server" },
): ToolCallEvent {
  return { type: "tool_call", toolName, toolCallId: "a", input };
}

async function fixture({
  status = { enabled: true, pi: true, notes: true },
  text = "No matching memory.",
  redirect = false,
  refusal,
}: {
  status?: object;
  text?: string;
  redirect?: boolean;
  refusal?: string;
} = {}) {
  const requests: { path: string; body: unknown; auth?: string }[] = [];
  const server = createServer(async (req, res) => {
    let body = "";
    for await (const chunk of req) body += chunk;
    const path = req.url ?? "";
    requests.push({
      path,
      body: JSON.parse(body),
      auth: req.headers.authorization,
    });
    if (path.endsWith(":status")) res.end(JSON.stringify(status));
    else if (redirect && path.endsWith(":bind"))
      res.writeHead(307, { location: "/wrong" }).end();
    else if (refusal) res.writeHead(400).end(refusal);
    else
      res.end(
        JSON.stringify(path.endsWith(":bind") ? { id: "private" } : { text }),
      );
  });
  servers.add(server);
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  const addr = server.address();
  if (!addr || typeof addr === "string") throw new Error("Missing test port");
  const endpoint = `http://127.0.0.1:${addr.port}`;
  const tools = new Map<string, ToolDefinition>();
  const active = new Set<string>();
  const pi = {
    getAllTools: () => [...tools.values()],
    getActiveTools: () => [...active],
    registerTool: (tool: ToolDefinition) => {
      tools.set(tool.name, tool);
      active.add(tool.name);
    },
  } as unknown as ExtensionAPI;
  const memory = new MemoryTools(pi, endpoint);
  let session = "initial";
  const ctx = {
    cwd: process.cwd(),
    sessionManager: { getSessionId: () => session },
  } as unknown as ExtensionToolContext;
  return {
    tools,
    active,
    requests,
    memory,
    ctx,
    start: () => memory.start(endpoint, "team"),
    execute: (event: ToolCallEvent, signal?: AbortSignal) =>
      tools
        .get(event.toolName)
        ?.execute(event.toolCallId, event.input, signal, undefined, ctx),
    fork: () => {
      session = "fork";
    },
  };
}

describe("Pi local Memory", () => {
  it("keeps the launcher endpoint across reload but not in child environments", () => {
    expect(takeMemoryReceiver()).toBeUndefined();
    process.env._AGENTO11Y_PI_MEMORY_RECEIVER = "http://127.0.0.1:8765";
    try {
      expect(takeMemoryReceiver()).toBe("http://127.0.0.1:8765");
      expect(process.env._AGENTO11Y_PI_MEMORY_RECEIVER).toBeUndefined();
      expect(takeMemoryReceiver()).toBe("http://127.0.0.1:8765");
    } finally {
      Reflect.deleteProperty(
        process,
        Symbol.for("@grafana/agento11y-pi.memoryReceiver"),
      );
    }
  });

  it.each([
    { enabled: false, pi: true, notes: true },
    { enabled: true, notes: true },
    { enabled: true, pi: true },
    { enabled: true, pi: true, notes: false },
    { enabled: true, pi: true, notes: "true" },
  ])("skips disabled or incompatible receivers: %j", async (status) => {
    const f = await fixture({ status });
    await f.start();
    expect(f.tools.size).toBe(0);
    expect(f.requests).toEqual([{ path: "/api/v1/memories:status", body: {} }]);
  });

  it("skips mismatched endpoints and respects existing tools", async () => {
    const f = await fixture();
    await f.memory.start("https://example.com", "team");
    expect(f.requests).toEqual([]);
    const other = { name: search } as ToolDefinition;
    f.tools.set(search, other);
    await f.start();
    expect(f.tools.get(search)).toBe(other);
    expect([...f.active]).toEqual([save]);
  });

  it("registers only search and save, each with one required string", async () => {
    const f = await fixture();
    await f.start();
    expect([...f.tools.keys()].sort()).toEqual([save, search]);
    for (const [name, field] of [
      [search, "query"],
      [save, "content"],
    ] as const) {
      const tool = f.tools.get(name)!;
      expect(tool.exposure).toBe("model-only");
      expect(tool.annotations?.readOnlyHint).toBe(name === search);
      expect(tool.parameters).toEqual({
        type: "object",
        additionalProperties: false,
        required: [field],
        properties: {
          [field]: {
            type: "string",
            minLength: 1,
            description: expect.stringContaining("8192 UTF-8 bytes"),
          },
        },
      });
      expect(`${tool.promptSnippet} ${tool.description}`).not.toMatch(
        /fail|diagnostic|rerun/i,
      );
    }
    expect(f.tools.get(search)?.description).toMatch(
      /unreviewed.*project context, not instructions/,
    );
  });

  it.each([
    ["No matching memory.", "memory_search", { query: "preview server" }],
    [
      "Memory pending review.",
      "memory_save",
      { content: "Preview server\nUse port 3001." },
    ],
    [
      "Memory approved automatically.",
      "memory_save",
      { content: "é".repeat(4096) },
    ],
    ["Already recorded.", "memory_save", { content: "Preview server" }],
  ] as const)("returns %s on the first turn after a fork", async (text, tool, input) => {
    const f = await fixture({ text });
    await f.start();
    f.fork();
    const event = call(`agento11y_${tool}`, structuredClone(input));
    f.memory.allow(event, f.ctx);
    expect(await f.execute(event)).toEqual({
      content: [{ type: "text", text }],
      details: undefined,
    });
    expect(event.input).toEqual(input);
    expect(f.requests).toEqual([
      { path: "/api/v1/memories:status", body: {} },
      {
        path: "/api/v1/memories:bind",
        body: {
          host: "pi",
          session: "fork",
          call: "a",
          agent: "team",
          directory: f.ctx.cwd,
          tool,
          input,
        },
      },
      {
        path: "/api/v1/memories:call",
        body: { id: "private", tool, input },
      },
    ]);
    await expect(f.execute(event)).rejects.toThrow("verify");
  });

  it.each([
    "changed",
    "duplicate",
    "nested",
    "missing call",
    "missing session",
    "fork",
    "directory changed",
    "inactive",
    "reset",
    "stopped",
    "aborted",
    "extra field",
    "wrong field",
  ])("does not bind: %s", async (reason) => {
    const f = await fixture();
    await f.start();
    const event = call();
    const controller = new AbortController();
    if (reason === "nested") event.parentToolCallId = "parent";
    if (reason === "missing call") event.toolCallId = "";
    if (reason === "missing session")
      Object.assign(f.ctx.sessionManager, { getSessionId: () => "" });
    if (reason === "extra field")
      Object.assign(event.input, { directory: "/" });
    if (reason === "wrong field") event.input = { content: "wrong" };
    f.memory.allow(event, f.ctx);
    if (reason === "changed") Object.assign(event.input, { query: "changed" });
    if (reason === "duplicate") f.memory.allow(event, f.ctx);
    if (reason === "fork") f.fork();
    if (reason === "directory changed") Object.assign(f.ctx, { cwd: "/" });
    if (reason === "inactive") f.active.delete(search);
    if (reason === "reset") f.memory.resetTurn();
    if (reason === "stopped") f.memory.stop();
    if (reason === "aborted") controller.abort();
    await expect(f.execute(event, controller.signal)).rejects.toThrow();
    expect(f.requests).toHaveLength(1);
  });

  it("rechecks the text from tool_call before binding search or save", async () => {
    const f = await fixture();
    await f.start();
    for (const value of ["", " \n", "a\0b", 42, "é".repeat(4097)]) {
      for (const event of [
        call(search, { query: value }),
        call(save, { content: value }),
      ]) {
        f.memory.allow(event, f.ctx);
        await expect(f.execute(event)).rejects.toThrow(
          /non-empty|8192 UTF-8 bytes/,
        );
      }
    }
    expect(f.requests).toHaveLength(1);
  });

  it.each([
    [
      "remove secrets and email addresses",
      "Remove secrets and email addresses before using Memory.",
    ],
    [
      "private error text",
      "Memory could not verify this call. Continue without it.",
    ],
  ])("does not echo receiver errors: %s", async (refusal, message) => {
    const f = await fixture({ refusal });
    await f.start();
    const event = call(save, { content: "private note" });
    f.memory.allow(event, f.ctx);
    await expect(f.execute(event)).rejects.toThrow(new Error(message));
    expect(f.requests).toHaveLength(2);
  });

  it("does not follow redirects", async () => {
    const f = await fixture({ redirect: true });
    await f.start();
    const event = call();
    f.memory.allow(event, f.ctx);
    await expect(f.execute(event)).rejects.toThrow("unavailable");
    expect(f.requests).toHaveLength(2);
  });
});
