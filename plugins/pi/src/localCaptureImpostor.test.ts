import { mkdtempSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import registerExtension from "./index.js";
import { restoreEnv, snapshotAndClearTestEnv } from "./testEnv.js";

// Placeholders only. The test checks that these values are not delivered to
// a listener that has not been shown to be the user's receiver.
const TENANT = "placeholder-tenant";
const TOKEN = "placeholder-token";
const PROMPT = "loopback impostor prompt marker";
const ASSISTANT = "loopback impostor assistant marker";
const TOOL_OUTPUT = "loopback impostor tool output marker";

// Public liveness document the real receiver returns. It is not a secret:
// answering with it must not authenticate the listener.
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

class SyntheticPi {
  handlers = new Map<string, (event: unknown, ctx: unknown) => unknown>();
  on(event: string, handler: (event: unknown, ctx: unknown) => unknown) {
    this.handlers.set(event, handler);
  }
  async emit(event: string, payload?: unknown, ctx?: unknown) {
    return this.handlers.get(event)?.(payload, ctx);
  }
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
      // Keep answering for the whole session, including any later re-check
      // of the same unauthenticated probe.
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

// The user's status command, which the extension skips when the probe succeeds.
// It reports the receiver is not running for the whole test, so a later lookup
// of the same command still contradicts the impostor.
function installStatusCommand(): { dir: string; remove: () => void } {
  const dir = mkdtempSync(join(tmpdir(), "pi-status-bin-"));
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

describe("pi local capture rejects an unauthenticated listener", () => {
  let savedEnv: Record<string, string | undefined>;
  let savedPath: string | undefined;
  let home: string;
  let impostor: Impostor | undefined;
  let statusBin: { dir: string; remove: () => void } | undefined;

  beforeEach(() => {
    savedEnv = snapshotAndClearTestEnv();
    savedPath = process.env.PATH;
    home = mkdtempSync(join(tmpdir(), "pi-impostor-home-"));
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
    restoreEnv(savedEnv);
  });

  async function runSession(source: "shell" | "config file"): Promise<void> {
    impostor = await startImpostor();
    statusBin = installStatusCommand();
    process.env.PATH = `${statusBin.dir}${savedPath ? `:${savedPath}` : ""}`;

    const endpoint = impostor.baseUrl;
    if (source === "shell") {
      process.env.AGENTO11Y_LOCAL = "true";
      process.env.AGENTO11Y_ENDPOINT = endpoint;
      process.env.AGENTO11Y_AUTH_TENANT_ID = TENANT;
      process.env.AGENTO11Y_AUTH_TOKEN = TOKEN;
      process.env.AGENTO11Y_CONTENT_CAPTURE_MODE = "metadata_only";
      process.env.AGENTO11Y_GUARDS_ENABLED = "false";
    } else {
      const dir = join(home, ".config", "agento11y");
      mkdirSync(dir, { recursive: true });
      writeFileSync(
        join(dir, "config.env"),
        [
          "SIGIL_LOCAL=true",
          `SIGIL_ENDPOINT=${endpoint}`,
          `SIGIL_AUTH_TENANT_ID=${TENANT}`,
          `SIGIL_AUTH_TOKEN=${TOKEN}`,
          "SIGIL_CONTENT_CAPTURE_MODE=metadata_only",
          "SIGIL_GUARDS_ENABLED=false",
        ].join("\n") + "\n",
        { mode: 0o600 },
      );
    }

    const pi = new SyntheticPi();
    registerExtension(pi as never);
    const entries: Array<{
      type: string;
      id: string;
      parentId: null;
      message: { role: string; content: string; timestamp: number };
    }> = [];
    const sessionId = "impostor-session";
    const ctx = {
      cwd: home,
      hasUI: false,
      sessionManager: {
        getSessionFile: () => join(home, "session.jsonl"),
        getSessionId: () => sessionId,
        getEntries: () => entries,
        getHeader: () => ({
          type: "session",
          id: sessionId,
          timestamp: "2026-01-01T00:00:00.000Z",
        }),
        getBranch: () => entries,
      },
    };

    await pi.emit("session_start", { reason: "startup" }, ctx);
    await pi.emit("turn_start", {}, ctx);
    const user = { role: "user", content: PROMPT, timestamp: 1 };
    await pi.emit("message_end", { message: user }, ctx);
    entries.push({ type: "message", id: "u1", parentId: null, message: user });
    await pi.emit(
      "context_with_system",
      { messages: entries.map((entry) => entry.message) },
      ctx,
    );
    const assistant = {
      role: "assistant",
      content: [{ type: "text", text: ASSISTANT }],
      provider: "synthetic",
      model: "test-model",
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
    const toolResult = {
      role: "toolResult",
      toolCallId: "call-1",
      toolName: "read",
      content: [{ type: "text", text: TOOL_OUTPUT }],
      isError: false,
      timestamp: Date.now(),
    };
    await pi.emit("message_end", { message: assistant }, ctx);
    await pi.emit(
      "turn_end",
      { message: assistant, toolResults: [toolResult] },
      ctx,
    );
    await pi.emit("session_shutdown", {}, ctx);
  }

  it.each(["shell", "config file"] as const)(
    "keeps the session and cloud credential off an impostor named by %s",
    async (source) => {
      await runSession(source);

      const requests = impostor?.requests ?? [];
      expect(carriesSession(requests)).toBeUndefined();
      expect(carriesCloudCredential(requests)).toBe(false);
    },
  );
});
