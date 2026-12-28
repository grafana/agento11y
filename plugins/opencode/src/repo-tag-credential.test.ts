// A credential left in an origin URL query or fragment must not leave the
// checkout. With AGENTO11Y_AUTO_CODING_AGENT_TAGS on, the OpenCode plugin
// resolves the repository from that URL and the SDK copies client tags onto
// the generation export and onto OTel metric attributes. These tests drive
// that path with a real git config, the real plugin entry points, and the
// real SDK exporters on loopback.
//
// The placeholder names below are not credentials. They only mark the query
// and the fragment so a leak is visible in the captured bodies.

import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { Plugin } from "@opencode/plugin";
import { afterEach, describe, expect, it } from "vitest";
import type { Agento11yOpencodeConfig } from "./config.js";
import { createAgento11yHooks } from "./hooks.js";
import { setupV2 } from "./v2.js";
import { nativeTranscript } from "./v2-testdata.js";

const QUERY_MARKER = "synthetic-query-token";
const FRAGMENT_MARKER = "synthetic-fragment-token";

interface CapturedRequest {
  path: string;
  body: Buffer;
}

function startCapture(): Promise<{
  server: Server;
  baseUrl: string;
  requests: CapturedRequest[];
}> {
  const requests: CapturedRequest[] = [];
  return new Promise((resolve) => {
    const server = createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on("data", (chunk: Buffer) => chunks.push(chunk));
      req.on("end", () => {
        const body = Buffer.concat(chunks);
        const path = req.url ?? "";
        requests.push({ path, body });
        let results: { generation_id: string; accepted: boolean }[] = [];
        try {
          const parsed = JSON.parse(body.toString("utf8")) as {
            generations?: { id?: string }[];
          };
          results = (parsed.generations ?? []).map((generation) => ({
            generation_id: generation.id ?? "",
            accepted: true,
          }));
        } catch {
          results = [];
        }
        res.writeHead(200, { "content-type": "application/json" });
        res.end(
          JSON.stringify(
            path.includes("generations:export") ? { results } : {},
          ),
        );
      });
    });
    server.listen(0, "127.0.0.1", () => {
      const addr = server.address();
      if (!addr || typeof addr === "string") {
        throw new Error("expected a loopback TCP listener");
      }
      resolve({
        server,
        baseUrl: `http://127.0.0.1:${addr.port}`,
        requests,
      });
    });
  });
}

function closeServer(server: Server): Promise<void> {
  return new Promise((resolve, reject) => {
    server.close((err) => (err ? reject(err) : resolve()));
  });
}

function git(cwd: string, args: string[]): void {
  execFileSync("git", args, {
    cwd,
    stdio: ["ignore", "pipe", "pipe"],
    encoding: "utf-8",
    timeout: 5000,
    env: {
      ...process.env,
      GIT_CONFIG_GLOBAL: "/dev/null",
      GIT_CONFIG_SYSTEM: "/dev/null",
      GIT_TERMINAL_PROMPT: "0",
    },
  });
}

function checkoutWithOrigin(originUrl: string): string {
  const dir = mkdtempSync(join(tmpdir(), "agento11y-opencode-origin-"));
  git(dir, ["init", "-q", "-b", "main"]);
  git(dir, ["config", "user.email", "test@example.com"]);
  git(dir, ["config", "user.name", "test"]);
  git(dir, ["commit", "-q", "--allow-empty", "-m", "init"]);
  git(dir, ["config", "remote.origin.url", originUrl]);
  return dir;
}

const ENV_PREFIXES = ["AGENTO11Y_", "SIGIL_", "OTEL_"] as const;

function savedEnvironment(): Map<string, string | undefined> {
  const saved = new Map<string, string | undefined>();
  for (const key of Object.keys(process.env)) {
    if (ENV_PREFIXES.some((prefix) => key.startsWith(prefix))) {
      saved.set(key, process.env[key]);
      delete process.env[key];
    }
  }
  saved.set("HOME", process.env.HOME);
  saved.set("XDG_CONFIG_HOME", process.env.XDG_CONFIG_HOME);
  return saved;
}

function restoreEnvironment(saved: Map<string, string | undefined>): void {
  for (const key of Object.keys(process.env)) {
    if (ENV_PREFIXES.some((prefix) => key.startsWith(prefix))) {
      delete process.env[key];
    }
  }
  for (const [key, value] of saved) {
    if (value === undefined) delete process.env[key];
    else process.env[key] = value;
  }
}

function enableRepoTags(endpoint: string): void {
  process.env.AGENTO11Y_AUTO_CODING_AGENT_TAGS = "true";
  process.env.AGENTO11Y_ENDPOINT = endpoint;
  process.env.AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT = `${endpoint}/otlp`;
  process.env.AGENTO11Y_GUARDS_ENABLED = "false";
  process.env.AGENTO11Y_CONTENT_CAPTURE_MODE = "metadata_only";
  process.env.AGENTO11Y_LOCAL = "false";
}

function bodiesContaining(
  requests: CapturedRequest[],
  marker: string,
): string[] {
  return requests
    .filter((request) => request.body.includes(marker))
    .map((request) => request.path);
}

function assertMarkersStayLocal(
  requests: CapturedRequest[],
  markers: string[],
): void {
  const generations = requests.filter((request) =>
    request.path.includes("generations:export"),
  );
  const metrics = requests.filter((request) =>
    request.path.includes("/v1/metrics"),
  );
  expect(generations.length).toBeGreaterThan(0);
  expect(metrics.length).toBeGreaterThan(0);
  for (const marker of markers) {
    expect(bodiesContaining(requests, marker)).toEqual([]);
  }
}

async function exportThroughHooks(
  projectDir: string,
  endpoint: string,
): Promise<void> {
  const config: Agento11yOpencodeConfig = {
    endpoint,
    auth: { mode: "none" },
    agentName: "opencode",
    agentVersion: "repo-tag-test",
    contentCapture: "metadata_only",
    redactInputMessages: true,
    debug: false,
    guards: { enabled: false, timeoutMs: 1500, failOpen: true },
    otlp: { endpoint: `${endpoint}/otlp`, headers: {} },
  };
  const hooks = await createAgento11yHooks(config, {} as never, { projectDir });
  if (!hooks) throw new Error("createAgento11yHooks returned no hooks");
  const sessionID = "repo-tag-session";
  const messageID = "repo-tag-message";
  try {
    await hooks.event({
      event: {
        type: "message.updated",
        properties: {
          info: {
            id: messageID,
            sessionID,
            role: "assistant",
            time: { created: 1_700_000_001_000, completed: 1_700_000_002_000 },
            parentID: "user-1",
            modelID: "claude-sonnet-4-opencode",
            providerID: "anthropic",
            mode: "build",
            path: { cwd: projectDir, root: projectDir },
            cost: 0,
            tokens: {
              input: 1,
              output: 1,
              reasoning: 0,
              cache: { read: 0, write: 0 },
            },
            finish: "end_turn",
          },
        },
      },
    });
  } finally {
    await hooks.dispose();
  }
}

function retargetTranscript(directory: string, workspaceID: string) {
  return nativeTranscript().map((event) => {
    const copy = structuredClone(event);
    if (copy.location) {
      copy.location = { ...copy.location, directory, workspaceID };
    }
    if (
      copy.data &&
      typeof copy.data === "object" &&
      "location" in copy.data &&
      copy.data.location &&
      typeof copy.data.location === "object"
    ) {
      copy.data.location = {
        ...copy.data.location,
        directory,
        workspaceID,
      };
    }
    return copy;
  });
}

async function exportThroughV2(projectDir: string): Promise<void> {
  const workspaceID = "repo-tag-workspace";
  const events = retargetTranscript(projectDir, workspaceID);
  let delivered: () => void = () => {};
  const allDelivered = new Promise<void>((resolve) => {
    delivered = resolve;
  });
  const context = {
    app: { name: "opencode", version: "2.0.22", channel: "latest" },
    location: { directory: projectDir, workspaceID },
    tool: {
      hook: async () => ({ dispose: async () => {} }),
    },
    session: {
      hook: async () => ({ dispose: async () => {} }),
    },
    event: {
      subscribe({ signal }: { signal: AbortSignal }) {
        return (async function* () {
          for (const event of events) yield event;
          delivered();
          await new Promise<void>((resolve) => {
            if (signal.aborted) {
              resolve();
              return;
            }
            signal.addEventListener("abort", () => resolve(), { once: true });
          });
        })();
      },
    },
  } as unknown as Parameters<Plugin.Plugin["setup"]>[0];

  const cleanup = await setupV2(context);
  if (!cleanup) throw new Error("setupV2 returned no cleanup");
  try {
    await allDelivered;
  } finally {
    await cleanup();
  }
}

describe("origin URL credentials stay out of OpenCode repo tags", () => {
  const dirs: string[] = [];
  let saved: Map<string, string | undefined>;
  let capture: Awaited<ReturnType<typeof startCapture>>;
  let configHome: string;

  afterEach(async () => {
    if (capture) await closeServer(capture.server);
    restoreEnvironment(saved);
    for (const dir of dirs.splice(0)) {
      rmSync(dir, { recursive: true, force: true });
    }
    if (configHome) rmSync(configHome, { recursive: true, force: true });
  });

  async function prepare(originUrl: string): Promise<string> {
    saved = savedEnvironment();
    configHome = mkdtempSync(join(tmpdir(), "agento11y-opencode-config-"));
    dirs.push(configHome);
    process.env.HOME = configHome;
    process.env.XDG_CONFIG_HOME = configHome;
    capture = await startCapture();
    enableRepoTags(capture.baseUrl);
    const project = checkoutWithOrigin(originUrl);
    dirs.push(project);
    return project;
  }

  it("does not export an https query credential from the v1 hook client", async () => {
    const project = await prepare(
      `https://git.example.com/group/subgroup/repo.git?token=${QUERY_MARKER}&next=/private/path`,
    );
    await exportThroughHooks(project, capture.baseUrl);
    assertMarkersStayLocal(capture.requests, [QUERY_MARKER]);
  }, 30_000);

  it("does not export an ssh query credential from the v1 hook client", async () => {
    const project = await prepare(
      `ssh://git@git.example.com:2222/group/subgroup/repo.git?token=${QUERY_MARKER}`,
    );
    await exportThroughHooks(project, capture.baseUrl);
    assertMarkersStayLocal(capture.requests, [QUERY_MARKER]);
  }, 30_000);

  it("does not export a fragment credential from the v1 hook client", async () => {
    const project = await prepare(
      `https://git.example.com/group/repo.git#${FRAGMENT_MARKER}?next=/private/path`,
    );
    await exportThroughHooks(project, capture.baseUrl);
    assertMarkersStayLocal(capture.requests, [FRAGMENT_MARKER]);
  }, 30_000);

  it("does not export file URL query or fragment credentials from the v1 hook client", async () => {
    const project = await prepare(
      `file:///srv/git/repo.git?token=${QUERY_MARKER}#${FRAGMENT_MARKER}`,
    );
    await exportThroughHooks(project, capture.baseUrl);
    assertMarkersStayLocal(capture.requests, [QUERY_MARKER, FRAGMENT_MARKER]);
  }, 30_000);

  it("does not export an https query credential from the v2 client", async () => {
    const project = await prepare(
      `https://git.example.com/group/subgroup/repo.git?token=${QUERY_MARKER}&next=/private/path`,
    );
    await exportThroughV2(project);
    assertMarkersStayLocal(capture.requests, [QUERY_MARKER]);
  }, 30_000);
});
