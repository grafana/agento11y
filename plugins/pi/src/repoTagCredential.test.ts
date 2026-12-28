import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { createServer, type Server } from "node:http";
import { tmpdir } from "node:os";
import { join } from "node:path";
import type { Agento11yClient } from "@grafana/agento11y";
import { afterEach, describe, expect, it } from "vitest";
import { createAgento11yClient } from "./client.js";
import { loadConfig } from "./config.js";
import { resolveGitBranch } from "./git.js";
import { buildBuiltinTags } from "./tags.js";
import {
  createTelemetryProviders,
  type TelemetryProviders,
} from "./telemetry.js";
import { restoreEnv, snapshotAndClearTestEnv } from "./testEnv.js";

// Obvious placeholders. They stand in for a credential carried in the origin
// URL query or fragment; they are not a real token.
const QUERY_CREDENTIAL = "remote-query-credential";
const FRAGMENT_CREDENTIAL = "remote-fragment-credential";

const cases: Array<{ name: string; url: string; secrets: string[] }> = [
  {
    name: "https query",
    url: `https://git.example.com/group/subgroup/repo.git?token=${QUERY_CREDENTIAL}`,
    secrets: [QUERY_CREDENTIAL],
  },
  {
    name: "https fragment",
    url: `https://git.example.com/group/repo.git#${FRAGMENT_CREDENTIAL}`,
    secrets: [FRAGMENT_CREDENTIAL],
  },
  {
    name: "https fragment followed by a question mark",
    url: `https://git.example.com/group/repo.git#${FRAGMENT_CREDENTIAL}?next=${QUERY_CREDENTIAL}`,
    secrets: [QUERY_CREDENTIAL, FRAGMENT_CREDENTIAL],
  },
  {
    name: "ssh url with a port and a query",
    url: `ssh://git@git.example.com:2222/group/subgroup/repo.git?token=${QUERY_CREDENTIAL}`,
    secrets: [QUERY_CREDENTIAL],
  },
  {
    name: "ssh url fragment",
    url: `ssh://git@git.example.com/group/repo.git#${FRAGMENT_CREDENTIAL}`,
    secrets: [FRAGMENT_CREDENTIAL],
  },
  {
    name: "file url query and fragment",
    url: `file:///srv/git/repo.git?token=${QUERY_CREDENTIAL}#${FRAGMENT_CREDENTIAL}`,
    secrets: [QUERY_CREDENTIAL, FRAGMENT_CREDENTIAL],
  },
];

interface CapturedRequest {
  url: string;
  raw: Buffer;
}

function git(cwd: string, args: string[]): void {
  execFileSync("git", args, {
    cwd,
    stdio: ["ignore", "pipe", "pipe"],
    encoding: "utf-8",
    timeout: 5000,
  });
}

function initRepo(cwd: string): void {
  git(cwd, ["init", "-q", "-b", "main"]);
  git(cwd, ["config", "user.email", "test@example.com"]);
  git(cwd, ["config", "user.name", "test"]);
  git(cwd, ["config", "commit.gpgsign", "false"]);
  git(cwd, ["commit", "-q", "--allow-empty", "-m", "init"]);
}

async function listen(): Promise<{
  server: Server;
  endpoint: string;
  captured: CapturedRequest[];
}> {
  const captured: CapturedRequest[] = [];
  const server = createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on("data", (chunk: Buffer) => {
      chunks.push(chunk);
    });
    req.on("end", () => {
      const raw = Buffer.concat(chunks);
      captured.push({ url: req.url ?? "", raw });
      if ((req.url ?? "").includes("generations:export")) {
        let generations: Array<{ id?: string }> = [];
        try {
          const body = JSON.parse(raw.toString("utf8")) as {
            generations?: Array<{ id?: string }>;
          };
          generations = body.generations ?? [];
        } catch {
          generations = [];
        }
        res.setHeader("content-type", "application/json");
        res.end(
          JSON.stringify({
            results: generations.map((generation) => ({
              generation_id: generation.id ?? "",
              accepted: true,
            })),
          }),
        );
        return;
      }
      res.statusCode = 200;
      res.end();
    });
  });
  await new Promise<void>((resolve) => {
    server.listen(0, "127.0.0.1", resolve);
  });
  const address = server.address();
  if (!address || typeof address === "string") {
    server.close();
    throw new Error("missing loopback address");
  }
  return {
    server,
    endpoint: `http://127.0.0.1:${address.port}`,
    captured,
  };
}

function closeServer(server: Server | undefined): Promise<void> {
  if (!server) return Promise.resolve();
  return new Promise((resolve) => {
    server.close(() => resolve());
  });
}

describe("origin credentials stay out of exported Pi repo tags", () => {
  const cleanups: Array<() => Promise<void> | void> = [];

  afterEach(async () => {
    const pending = cleanups.splice(0);
    for (const cleanup of pending.reverse()) {
      await cleanup();
    }
  });

  it.each(cases)("$name", async (tc) => {
    const saved = snapshotAndClearTestEnv();
    const home = mkdtempSync(join(tmpdir(), "pi-repo-tag-"));
    const checkout = join(home, "checkout");
    mkdirSync(checkout);
    let server: Server | undefined;
    let telemetry: TelemetryProviders | undefined;
    let client: Agento11yClient | null = null;
    cleanups.push(async () => {
      if (client) {
        await client.shutdown().catch(() => undefined);
      }
      if (telemetry) {
        await telemetry.shutdown().catch(() => undefined);
      }
      await closeServer(server);
      restoreEnv(saved);
      rmSync(home, { recursive: true, force: true });
    });

    initRepo(checkout);
    git(checkout, ["config", "remote.origin.url", tc.url]);

    const listener = await listen();
    server = listener.server;
    process.env.HOME = home;
    process.env.USERPROFILE = home;
    process.env.XDG_CONFIG_HOME = join(home, ".config");
    process.env.AGENTO11Y_ENDPOINT = listener.endpoint;
    process.env.AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT = listener.endpoint;
    // Switch on, with no allowlist, so repo is one of the resolved names.
    process.env.AGENTO11Y_AUTO_CODING_AGENT_TAGS = "true";

    const config = await loadConfig(checkout);
    if (!config?.otlp) {
      throw new Error("session config did not enable export");
    }
    telemetry = createTelemetryProviders(config.otlp, "repo-tag-credential");
    client = createAgento11yClient(config, {
      tracer: telemetry.tracer,
      meter: telemetry.meter,
    });
    if (!client) {
      throw new Error("session did not build a client");
    }

    const builtinTags = buildBuiltinTags({
      cwd: checkout,
      gitBranch: resolveGitBranch(checkout),
      contentCapture: config.contentCapture,
    });
    await client.startGeneration(
      {
        model: { provider: "example", name: "example-model" },
        ...(builtinTags ? { tags: builtinTags } : {}),
      },
      async (recorder) => {
        recorder.setResult({});
      },
    );
    await telemetry.forceFlush();
    await client.shutdown();
    client = null;

    const generationBodies = listener.captured.filter((request) =>
      request.url.includes("generations:export"),
    );
    const metricBodies = listener.captured.filter((request) =>
      request.url.includes("/v1/metrics"),
    );
    expect(generationBodies.length).toBeGreaterThan(0);
    expect(metricBodies.length).toBeGreaterThan(0);

    const generation = JSON.parse(
      generationBodies[0]!.raw.toString("utf8"),
    ) as {
      generations?: Array<{ tags?: Record<string, string> }>;
    };
    const repoTag = generation.generations?.[0]?.tags?.repo ?? "";
    expect(repoTag).not.toBe("");
    for (const secret of tc.secrets) {
      expect(repoTag).not.toContain(secret);
      for (const request of listener.captured) {
        expect(request.raw.includes(secret)).toBe(false);
      }
    }
  }, 20_000);
});
