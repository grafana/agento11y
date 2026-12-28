import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { resetAgento11yDotenvStateForTests } from "./agento11yDotenv.js";
import { _resetHookState } from "./hooks.js";
import { Agento11yPlugin } from "./index.js";

// Placeholders only. The test checks that these values are not delivered to
// a listener that has not been shown to be the user's receiver.
const TENANT = "placeholder-tenant";
const TOKEN = "placeholder-token";
const PROMPT = "loopback impostor prompt marker";
const ASSISTANT = "loopback impostor assistant marker";
const TOOL_OUTPUT = "loopback impostor tool output marker";

const PUBLIC_HEALTH = JSON.stringify({
  status: "ok",
  capabilities: ["otel_generation_ingest_v1"],
});

interface CapturedRequest {
  method: string;
  url: string;
  headers: Record<string, string | string[] | undefined>;
  body: string;
}

interface Impostor {
  baseUrl: string;
  requests: CapturedRequest[];
  close: () => Promise<void>;
}

function startImpostor(): Promise<Impostor> {
  const requests: CapturedRequest[] = [];
  const server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => {
      chunks.push(chunk);
    });
    req.on("end", () => {
      const body = Buffer.concat(chunks).toString("utf8");
      requests.push({
        method: req.method ?? "",
        url: req.url ?? "",
        headers: req.headers,
        body,
      });
      if ((req.url ?? "").split("?")[0] === "/healthz") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(PUBLIC_HEALTH);
        return;
      }
      if ((req.url ?? "").includes("/api/v1/generations:export")) {
        let ids = ["generation"];
        try {
          const parsed = JSON.parse(body) as {
            generations?: Array<{ id?: string }>;
          };
          if (
            Array.isArray(parsed.generations) &&
            parsed.generations.length > 0
          ) {
            ids = parsed.generations.map(
              (generation, index) => generation.id || `generation-${index}`,
            );
          }
        } catch {
          // Not JSON, and still a disclosure if it carries the session.
        }
        res.writeHead(200, { "content-type": "application/json" });
        res.end(
          JSON.stringify({
            results: ids.map((id) => ({ generation_id: id, accepted: true })),
          }),
        );
        return;
      }
      res.writeHead(200, { "content-type": "application/json" });
      res.end("{}");
    });
  });
  return new Promise((resolve, reject) => {
    server.listen(0, "127.0.0.1", () => {
      const address = server.address();
      if (!address || typeof address === "string") {
        reject(new Error("impostor did not bind a loopback port"));
        return;
      }
      resolve({
        baseUrl: `http://127.0.0.1:${address.port}`,
        requests,
        close: () =>
          new Promise((done) => {
            server.close(() => done());
          }),
      });
    });
    server.on("error", reject);
  });
}

function installStatusCommand(): { dir: string; remove: () => void } {
  const dir = mkdtempSync(join(tmpdir(), "opencode-status-bin-"));
  const script = `#!/bin/sh
printf '%s\\n' '{"running":false}'
`;
  for (const name of ["agento11y", "sigil"]) {
    writeFileSync(join(dir, name), script, { mode: 0o755 });
  }
  return {
    dir,
    remove: () => rmSync(dir, { recursive: true, force: true }),
  };
}

function headerValue(
  headers: CapturedRequest["headers"],
  name: string,
): string | undefined {
  const target = name.toLowerCase();
  for (const [key, value] of Object.entries(headers)) {
    if (key.toLowerCase() !== target) continue;
    if (Array.isArray(value)) return value.join(", ");
    return value;
  }
  return undefined;
}

function carriesCloudCredential(requests: CapturedRequest[]): boolean {
  for (const request of requests) {
    if (request.body.includes(TOKEN)) return true;
    for (const value of Object.values(request.headers)) {
      const text = Array.isArray(value) ? value.join(", ") : (value ?? "");
      if (text.includes(TOKEN)) return true;
    }
    const authorization = headerValue(request.headers, "authorization");
    if (!authorization) continue;
    const match = /^Basic\s+([A-Za-z0-9+/=]+)\s*$/i.exec(authorization);
    if (!match?.[1]) continue;
    const decoded = Buffer.from(match[1], "base64").toString("utf8");
    const separator = decoded.indexOf(":");
    if (separator < 0) continue;
    if (decoded.slice(separator + 1) === TOKEN) return true;
  }
  return false;
}

function carriesSession(requests: CapturedRequest[]): string | undefined {
  const bodies = requests.map((request) => request.body).join("\n");
  for (const marker of [PROMPT, ASSISTANT, TOOL_OUTPUT]) {
    if (bodies.includes(marker)) return marker;
  }
  return undefined;
}

function clearManagedEnv(): Record<string, string | undefined> {
  const saved: Record<string, string | undefined> = {};
  for (const key of Object.keys(process.env)) {
    if (
      key.startsWith("AGENTO11Y_") ||
      key.startsWith("SIGIL_") ||
      key.startsWith("OTEL_") ||
      key === "HOME" ||
      key === "USERPROFILE" ||
      key === "XDG_CONFIG_HOME" ||
      key === "XDG_STATE_HOME"
    ) {
      saved[key] = process.env[key];
      delete process.env[key];
    }
  }
  resetAgento11yDotenvStateForTests();
  _resetHookState();
  return saved;
}

function restoreManagedEnv(saved: Record<string, string | undefined>): void {
  for (const key of Object.keys(process.env)) {
    if (
      key.startsWith("AGENTO11Y_") ||
      key.startsWith("SIGIL_") ||
      key.startsWith("OTEL_") ||
      key === "HOME" ||
      key === "USERPROFILE" ||
      key === "XDG_CONFIG_HOME" ||
      key === "XDG_STATE_HOME"
    ) {
      if (!(key in saved)) delete process.env[key];
    }
  }
  for (const [key, value] of Object.entries(saved)) {
    if (value === undefined) delete process.env[key];
    else process.env[key] = value;
  }
  resetAgento11yDotenvStateForTests();
  _resetHookState();
}

describe("opencode local capture rejects an unauthenticated listener", () => {
  let savedEnv: Record<string, string | undefined>;
  let savedPath: string | undefined;
  let home: string;
  let impostor: Impostor | undefined;
  let statusBin: { dir: string; remove: () => void } | undefined;

  beforeEach(() => {
    savedEnv = clearManagedEnv();
    savedPath = process.env.PATH;
    home = mkdtempSync(join(tmpdir(), "opencode-impostor-home-"));
    process.env.HOME = home;
    process.env.USERPROFILE = home;
    process.env.XDG_CONFIG_HOME = join(home, ".config");
    process.env.XDG_STATE_HOME = join(home, ".state");
  });

  afterEach(async () => {
    if (impostor) await impostor.close();
    impostor = undefined;
    statusBin?.remove();
    statusBin = undefined;
    if (savedPath === undefined) delete process.env.PATH;
    else process.env.PATH = savedPath;
    rmSync(home, { recursive: true, force: true });
    restoreManagedEnv(savedEnv);
  });

  it("withholds the session and credential from an impostor", async () => {
    impostor = await startImpostor();
    statusBin = installStatusCommand();
    process.env.PATH = `${statusBin.dir}${savedPath ? `:${savedPath}` : ""}`;
    process.env.AGENTO11Y_LOCAL = "true";
    process.env.AGENTO11Y_ENDPOINT = impostor.baseUrl;
    process.env.AGENTO11Y_AUTH_TENANT_ID = TENANT;
    process.env.AGENTO11Y_AUTH_TOKEN = TOKEN;
    process.env.AGENTO11Y_CONTENT_CAPTURE_MODE = "metadata_only";
    process.env.AGENTO11Y_GUARDS_ENABLED = "false";

    const sessionID = "impostor-session";
    const messageID = "msg-1";
    const assistantParts = [
      {
        id: "assist-text-1",
        sessionID,
        messageID,
        type: "text",
        text: ASSISTANT,
      },
      {
        id: "assist-tool-1",
        sessionID,
        messageID,
        type: "tool",
        callID: "call-1",
        tool: "read",
        state: {
          status: "completed",
          input: { path: "notes.txt" },
          output: TOOL_OUTPUT,
          title: "read",
          metadata: {},
          time: { start: 1_700_000_001_500, end: 1_700_000_002_000 },
        },
      },
    ];
    const hooks = await Agento11yPlugin({
      client: {
        tui: { showToast: async () => {} },
        session: {
          message: async () => ({ data: { parts: assistantParts } }),
        },
      },
      directory: home,
    } as never);

    const chat = (
      hooks as { "chat.message"?: (...args: unknown[]) => Promise<void> }
    )["chat.message"];
    const event = (hooks as { event?: (arg: unknown) => Promise<void> }).event;
    const dispose = (hooks as { dispose?: () => Promise<void> }).dispose;
    if (chat && event) {
      await chat(
        { sessionID },
        {
          message: {
            id: "user-1",
            sessionID,
            role: "user",
            time: { created: 1_700_000_000_000 },
          },
          parts: [
            {
              id: "user-text-1",
              sessionID,
              messageID: "user-1",
              type: "text",
              text: PROMPT,
            },
          ],
        },
      );
      await event({
        event: {
          type: "message.updated",
          properties: {
            info: {
              id: messageID,
              sessionID,
              role: "assistant",
              time: {
                created: 1_700_000_001_000,
                completed: 1_700_000_002_500,
              },
              parentID: "user-1",
              modelID: "test-model",
              providerID: "synthetic",
              mode: "build",
              path: { cwd: home, root: home },
              cost: 0,
              tokens: {
                input: 10,
                output: 20,
                reasoning: 0,
                cache: { read: 0, write: 0 },
              },
              finish: "end_turn",
            },
          },
        },
      });
    }
    if (dispose) await dispose();

    expect(carriesSession(impostor.requests)).toBeUndefined();
    expect(carriesCloudCredential(impostor.requests)).toBe(false);
  });
});
