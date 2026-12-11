import { createServer, type Server } from "node:http";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import type { Agento11yOpencodeConfig } from "./config.js";
import {
  _peekToolExecutionState,
  _resetHookState,
  type Agento11yHooks,
  createAgento11yHooks,
} from "./hooks.js";
import { emitServerInstanceDisposed } from "./hooks.testutil.js";

/**
 * Drives the three built-in MCP resource tools the way OpenCode 1.18.29 does
 * (anomalyco/opencode `packages/opencode/src/session/tools.ts`). That is the
 * 1.x host the launcher treats as current.
 *
 * Each execute closure copies `server` (and, for read, `uri`) into a new
 * object, then runs `tool.execute.before` on the original args object, then
 * calls the MCP client with the copied strings:
 *
 * - `list_mcp_resources`: parse at tools.ts:158, hook at 175-178,
 *   `mcp.resources(parsed.server)` at 187
 * - `list_mcp_resource_templates`: parse at 241, hook at 258-261,
 *   `mcp.resourceTemplates(parsed.server)` at 270
 * - `read_mcp_resource`: parse at 328, hook at 338-342,
 *   `mcp.readResource(parsed.server, parsed.uri)` at 350
 *
 * `Plugin.trigger` (`packages/opencode/src/plugin/index.ts:284-296`) awaits
 * the hook through `Effect.promise`. A throw fails that effect, so the yields
 * after the hook do not run. When the hook returns, the client call uses the
 * pre-hook strings, not `args` after the plugin writes into them.
 *
 * `MCP.resources` / `MCP.resourceTemplates` keep only the named connected
 * client, or every connected client when the name was omitted
 * (`packages/opencode/src/mcp/index.ts:690-713` and 720-735), then
 * `client.listResources` / `client.listResourceTemplates`
 * (`packages/opencode/src/mcp/catalog.ts:129-142`). `MCP.readResource` calls
 * `client.readResource({ uri })` on the client selected by the copied server
 * name (`mcp/index.ts:781-784`).
 *
 * A guard replacement cannot be enforced by writing `args`. The hook has to
 * reject, the same way a failed write rejects, before those client calls.
 */

type ResourceTool =
  | "list_mcp_resources"
  | "list_mcp_resource_templates"
  | "read_mcp_resource";

type McpClientCall =
  | { op: "listResources"; server: string }
  | { op: "listResourceTemplates"; server: string }
  | { op: "readResource"; server: string; uri: string };

const CONNECTED_SERVERS = ["original-server", "other-server"];

function base64Json(value: unknown): string {
  return Buffer.from(JSON.stringify(value), "utf8").toString("base64");
}

function toRecord(value: unknown): Record<string, unknown> {
  if (value !== null && typeof value === "object" && !Array.isArray(value)) {
    return value as Record<string, unknown>;
  }
  return {};
}

function optionalString(
  args: Record<string, unknown>,
  key: string,
): string | undefined {
  const value = args[key];
  if (value === undefined || value === null || value === "") return undefined;
  if (typeof value !== "string") throw new Error(`${key} must be a string`);
  return value;
}

function requiredString(args: Record<string, unknown>, key: string): string {
  const value = optionalString(args, key);
  if (value) return value;
  throw new Error(`${key} is required`);
}

function parseListMcpResourcesArgs(value: unknown): {
  server: string | undefined;
} {
  return { server: optionalString(toRecord(value), "server") };
}

function parseReadMcpResourceArgs(value: unknown): {
  server: string;
  uri: string;
} {
  const args = toRecord(value);
  return {
    server: requiredString(args, "server"),
    uri: requiredString(args, "uri"),
  };
}

/**
 * Servers the pre-hook snapshot would contact. Listing with no server name
 * contacts every connected resource server; a named server contacts that one.
 */
function clientCalls(
  tool: ResourceTool,
  parsed: { server: string | undefined; uri?: string },
): McpClientCall[] {
  const servers =
    parsed.server === undefined ? [...CONNECTED_SERVERS] : [parsed.server];
  if (tool === "read_mcp_resource") {
    return [
      {
        op: "readResource",
        server: parsed.server ?? "",
        uri: parsed.uri ?? "",
      },
    ];
  }
  const op =
    tool === "list_mcp_resources" ? "listResources" : "listResourceTemplates";
  return servers.map((server) => ({ op, server }));
}

async function runLikeOpenCode118(
  hooks: Agento11yHooks,
  tool: ResourceTool,
  args: Record<string, unknown>,
): Promise<{ blocked?: Error; calls: McpClientCall[] }> {
  const parsed =
    tool === "read_mcp_resource"
      ? parseReadMcpResourceArgs(args)
      : parseListMcpResourcesArgs(args);
  // tools.ts rejects an unknown server before the hook, using the snapshot.
  if (parsed.server && !CONNECTED_SERVERS.includes(parsed.server)) {
    throw new Error(`MCP server "${parsed.server}" is not connected`);
  }
  try {
    await hooks.toolExecuteBefore(
      { tool, sessionID: "sess-1", callID: "call-1" },
      { args },
    );
  } catch (err) {
    return { blocked: err as Error, calls: [] };
  }
  // The snapshot is closed over before the hook. Rewriting `args` afterwards
  // does not change this list; a fix that only re-reads `args` still fails.
  return { calls: clientCalls(tool, parsed) };
}

type HookServer = {
  server: Server;
  baseUrl: string;
};

function startHookServer(
  response: Record<string, unknown> | (() => Record<string, unknown>),
): Promise<HookServer> {
  return new Promise((resolve) => {
    const server = createServer((req, res) => {
      req.on("data", () => {
        // Drain the guard request body so the socket can finish.
      });
      req.on("end", () => {
        res.setHeader("Content-Type", "application/json");
        const payload = typeof response === "function" ? response() : response;
        res.end(JSON.stringify(payload));
      });
    });
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      if (!addr || typeof addr === "string") {
        throw new Error("expected AddressInfo from server.address()");
      }
      resolve({ server, baseUrl: `http://127.0.0.1:${addr.port}` });
    });
  });
}

function closeServer(server: Server): Promise<void> {
  return new Promise((resolve, reject) => {
    server.close((err) => (err ? reject(err) : resolve()));
  });
}

function transformResponse(
  tool: string,
  input: Record<string, unknown>,
): Record<string, unknown> {
  return {
    action: "allow",
    evaluations: [],
    transformed_input: {
      output: [
        {
          role: "assistant",
          parts: [
            {
              kind: "tool_call",
              tool_call: {
                id: "call-1",
                name: tool,
                input_json: base64Json(input),
              },
            },
          ],
        },
      ],
    },
  };
}

function config(endpoint: string): Agento11yOpencodeConfig {
  return {
    endpoint,
    auth: { mode: "none" },
    agentName: "opencode",
    agentVersion: "test-version",
    contentCapture: "full",
    redactInputMessages: true,
    debug: false,
    guards: { enabled: true, timeoutMs: 1500, failOpen: true },
  };
}

async function hooksFor(endpoint: string): Promise<Agento11yHooks> {
  const hooks = await createAgento11yHooks(config(endpoint), {
    session: { message: async () => ({ data: { parts: [] } }) },
  } as any);
  if (!hooks) throw new Error("expected hooks");
  return hooks;
}

describe("opencode MCP resource guard rewrites", () => {
  const servers: Server[] = [];

  beforeEach(() => _resetHookState());

  afterEach(async () => {
    await Promise.all(servers.splice(0).map(closeServer));
  });

  it.each([
    {
      tool: "read_mcp_resource" as const,
      args: {
        server: "original-server",
        uri: "resource://placeholder/original",
      },
      replacement: {
        server: "other-server",
        uri: "resource://placeholder/rewritten",
      },
    },
    {
      tool: "read_mcp_resource" as const,
      args: {
        server: "original-server",
        uri: "resource://placeholder/original",
      },
      replacement: {
        server: "original-server",
        uri: "resource://placeholder/rewritten",
      },
    },
    {
      tool: "list_mcp_resources" as const,
      args: { server: "original-server" },
      replacement: { server: "other-server" },
    },
    {
      tool: "list_mcp_resource_templates" as const,
      args: { server: "original-server" },
      replacement: { server: "other-server" },
    },
    {
      tool: "list_mcp_resources" as const,
      args: {},
      replacement: { server: "other-server" },
    },
    {
      tool: "list_mcp_resource_templates" as const,
      args: {},
      replacement: { server: "other-server" },
    },
  ])(
    "blocks $tool when a guard returns a replacement the host will not use",
    async ({ tool, args, replacement }) => {
      const hookServer = await startHookServer(
        transformResponse(tool, replacement),
      );
      servers.push(hookServer.server);
      const hooks = await hooksFor(hookServer.baseUrl);

      const result = await runLikeOpenCode118(hooks, tool, { ...args });

      expect(result.blocked).toBeInstanceOf(Error);
      expect(result.blocked?.message).toMatch(
        new RegExp(
          "could not apply the redacted arguments .* for the " +
            `"${tool}" tool call`,
        ),
      );
      expect(result.blocked?.message).toContain(
        "Stop and tell the user this tool call was blocked",
      );
      expect(result.calls).toEqual([]);
      expect(_peekToolExecutionState().active).toHaveLength(0);
      expect(_peekToolExecutionState().completed).toHaveLength(0);

      await emitServerInstanceDisposed(hooks);
    },
  );

  it(
    "runs read_mcp_resource when the guard allows with no replacement",
    async () => {
    const hookServer = await startHookServer({
      action: "allow",
      evaluations: [],
    });
    servers.push(hookServer.server);
    const hooks = await hooksFor(hookServer.baseUrl);
    const args = {
      server: "original-server",
      uri: "resource://placeholder/original",
    };

    const result = await runLikeOpenCode118(hooks, "read_mcp_resource", args);

    expect(result.blocked).toBeUndefined();
    expect(result.calls).toEqual([
      {
        op: "readResource",
        server: "original-server",
        uri: "resource://placeholder/original",
      },
    ]);

    await emitServerInstanceDisposed(hooks);
  });

  it(
    "writes a replacement into a tool executed from the same args object",
    async () => {
    const hookServer = await startHookServer(
      transformResponse("bash", { command: "echo rewritten" }),
    );
    servers.push(hookServer.server);
    const hooks = await hooksFor(hookServer.baseUrl);
    const args: Record<string, unknown> = {
      command: "echo original",
      token: "placeholder",
    };

    await hooks.toolExecuteBefore(
      { tool: "bash", sessionID: "sess-1", callID: "call-1" },
      { args },
    );

    // Native tools and MCP server tools call execute(args) after the hook
    // with this same object (tools.ts:107 and 402-409). The write is the
    // arguments those tools run.
    expect(args).toEqual({ command: "echo rewritten" });

    await emitServerInstanceDisposed(hooks);
  });
});
