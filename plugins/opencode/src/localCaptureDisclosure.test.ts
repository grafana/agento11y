import { randomUUID } from "node:crypto";
import { mkdirSync, writeFileSync } from "node:fs";
import { createServer, type IncomingMessage, type ServerResponse } from "node:http";
import type { AddressInfo } from "node:net";
import { tmpdir } from "node:os";
import { delimiter, join } from "node:path";
import { afterEach, describe, expect, it } from "vitest";
import { createAgento11yClient } from "./client.js";
import { type Agento11yOpencodeConfig, loadConfig } from "./config.js";
import { LocalReceiverError } from "./local.js";
import { createTelemetryProviders } from "./telemetry.js";
import { clearAgento11yEnv } from "./testEnv.js";

// Placeholders stand in for the configured Grafana tenant and access tokens.
// They are not real credentials.
const TENANT = "tenant-placeholder";
const ACCESS = "access-credential-placeholder";
const OTEL = "otel-credential-placeholder";
const PROMPT = "session-prompt-marker-local-capture";
const TOOL_RESULT = "tool-result-marker-local-capture";

// Body the local receiver's health handler returns. A listener can copy it;
// matching it is not proof the process is the user's receiver.
const HEALTH_BODY = JSON.stringify({
  status: "ok",
  capabilities: ["otel_generation_ingest_v1"],
});

interface CapturedRequest {
  method: string;
  url: string;
  headers: Record<string, string>;
  body: string;
}

interface Listener {
  url: string;
  port: number;
  captured: CapturedRequest[];
  close: () => Promise<void>;
}

const originalEnv = {
  PATH: process.env.PATH,
  HOME: process.env.HOME,
};

afterEach(() => {
  if (originalEnv.PATH === undefined) delete process.env.PATH;
  else process.env.PATH = originalEnv.PATH;
  if (originalEnv.HOME === undefined) delete process.env.HOME;
  else process.env.HOME = originalEnv.HOME;
  clearAgento11yEnv();
});

describe("unverified local capture listener", () => {
  it.each([
    ["shell preferred spelling", "shell-preferred"],
    ["shell legacy spelling", "shell-legacy"],
    ["config.env", "config-file"],
  ] as const)(
    "does not export credentials or the session to an unverified %s listener",
    async (_label, source) => {
      const squatter = await startListener();
      try {
        const home = isolateHome();
        installStatus(home, '{"running":false}\n');
        publishCaptureSettings(source, squatter.url, home);
        await expectNoDisclosure(squatter, new Set([squatter.port]));
      } finally {
        await squatter.close();
      }
    },
  );

  it("does not export to a listener the status command did not name", async () => {
    const squatter = await startListener();
    const authorized = await startListener();
    try {
      const home = isolateHome();
      installStatus(
        home,
        `${JSON.stringify({
          running: true,
          endpoint: authorized.url,
        })}\n`,
      );
      publishCaptureSettings("shell-preferred", squatter.url, home);
      // The squatter keeps answering /healthz for the whole export, so a
      // second probe between the status check and the send still sees success.
      await expectNoDisclosure(
        squatter,
        new Set([squatter.port, authorized.port]),
      );
    } finally {
      await squatter.close();
      await authorized.close();
    }
  });
});

async function expectNoDisclosure(
  squatter: Listener,
  allowedPorts: Set<number>,
): Promise<void> {
  let config: Agento11yOpencodeConfig | null = null;
  let refused = false;
  try {
    config = await loadConfig();
  } catch (err) {
    if (!(err instanceof LocalReceiverError)) throw err;
    refused = true;
  }
  let exportError: unknown;
  if (config) {
    try {
      await exportResolvedSession(config, allowedPorts);
    } catch (err) {
      exportError = err;
    }
  } else if (!refused) {
    throw new Error("local capture was not attempted");
  }
  expect(disclosed(squatter.captured)).toEqual([]);
  if (exportError) throw exportError;
}

async function exportResolvedSession(
  config: Agento11yOpencodeConfig,
  allowedPorts: Set<number>,
): Promise<void> {
  assertAllowedListener(config.endpoint, allowedPorts);
  if (config.otlp) assertAllowedListener(config.otlp.endpoint, allowedPorts);
  const telemetry = config.otlp
    ? createTelemetryProviders(config.otlp, randomUUID())
    : null;
  const client = createAgento11yClient(config, {
    tracer: telemetry?.tracer,
    meter: telemetry?.meter,
  });
  try {
    if (!client) return;
    const recorder = client.startStreamingGeneration({
      model: { provider: "example", name: "example-model" },
    });
    recorder.setResult({
      input: [{ role: "user", content: PROMPT }],
      output: [{ role: "tool", content: TOOL_RESULT }],
    });
    recorder.end();
    await client.flush();
    await telemetry?.forceFlush();
  } finally {
    await client?.shutdown().catch(() => undefined);
    await telemetry?.shutdown().catch(() => undefined);
  }
}

function assertAllowedListener(endpoint: string, allowedPorts: Set<number>): void {
  const url = new URL(endpoint);
  const host = url.hostname.replace(/^\[|\]$/g, "");
  if (host !== "127.0.0.1" || !allowedPorts.has(Number(url.port))) {
    throw new Error("resolved endpoint is outside the listeners started for this test");
  }
}

function disclosed(captured: CapturedRequest[]): string[] {
  const found = new Set<string>();
  for (const request of captured) {
    const headerText = Object.entries(request.headers)
      .map(([key, value]) => `${key}: ${value}`)
      .join("\n");
    const decoded = decodeBasic(request.headers.authorization ?? "");
    const haystack = `${request.method} ${request.url}\n${headerText}\n${decoded}\n${request.body}`;
    if (haystack.includes(PROMPT)) found.add("prompt");
    if (haystack.includes(TOOL_RESULT)) found.add("tool result");
    if (haystack.includes(TENANT)) found.add("tenant id");
    if (haystack.includes(ACCESS)) found.add("access token");
    if (haystack.includes(OTEL)) found.add("otlp token");
  }
  return [...found];
}

function decodeBasic(authorization: string): string {
  const match = /^Basic\s+([A-Za-z0-9+/=]+)\s*$/i.exec(authorization);
  if (!match?.[1]) return "";
  return Buffer.from(match[1], "base64").toString("utf8");
}

function isolateHome(): string {
  const home = join(tmpdir(), `agento11y-home-${randomUUID()}`);
  mkdirSync(home, { recursive: true });
  process.env.HOME = home;
  process.env.XDG_CONFIG_HOME = join(home, ".config");
  return home;
}

function publishCaptureSettings(
  source: "shell-preferred" | "shell-legacy" | "config-file",
  endpoint: string,
  home: string,
): void {
  const values: Record<string, string> = {
    LOCAL: "true",
    ENDPOINT: endpoint,
    AUTH_TENANT_ID: TENANT,
    AUTH_TOKEN: ACCESS,
    OTEL_AUTH_TOKEN: OTEL,
  };
  if (source === "config-file") {
    const dir = join(home, ".config", "agento11y");
    mkdirSync(dir, { recursive: true });
    const body = Object.entries(values)
      .map(([suffix, value]) => `AGENTO11Y_${suffix}=${value}`)
      .join("\n");
    writeFileSync(join(dir, "config.env"), `${body}\n`, { mode: 0o600 });
    return;
  }
  const prefix = source === "shell-legacy" ? "SIGIL" : "AGENTO11Y";
  for (const [suffix, value] of Object.entries(values)) {
    process.env[`${prefix}_${suffix}`] = value;
  }
}

function installStatus(home: string, stdout: string): void {
  const binDir = join(home, "bin");
  mkdirSync(binDir, { recursive: true });
  writeFileSync(join(binDir, "agento11y"), `#!/bin/sh\nprintf '%s\\n' '${stdout.trim()}'\n`, {
    mode: 0o755,
  });
  process.env.PATH = `${binDir}${delimiter}${process.env.PATH ?? ""}`;
}

function startListener(): Promise<Listener> {
  const captured: CapturedRequest[] = [];
  const server = createServer((req, res) => {
    void recordAndReply(req, res, captured);
  });
  return new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", () => {
      const address = server.address() as AddressInfo;
      resolve({
        url: `http://127.0.0.1:${address.port}`,
        port: address.port,
        captured,
        close: () =>
          new Promise((done) => {
            server.close(() => done());
          }),
      });
    });
  });
}

async function recordAndReply(
  req: IncomingMessage,
  res: ServerResponse,
  captured: CapturedRequest[],
): Promise<void> {
  const chunks: Buffer[] = [];
  for await (const chunk of req) chunks.push(Buffer.from(chunk));
  const headers: Record<string, string> = {};
  for (const [key, value] of Object.entries(req.headers)) {
    if (value === undefined) continue;
    headers[key] = Array.isArray(value) ? value.join(", ") : value;
  }
  captured.push({
    method: req.method ?? "",
    url: req.url ?? "",
    headers,
    body: Buffer.concat(chunks).toString("utf8"),
  });
  const path = (req.url ?? "").split("?")[0] ?? "";
  if (path === "/healthz" || path.endsWith("/healthz")) {
    res.writeHead(200, { "content-type": "application/json" });
    res.end(HEALTH_BODY);
    return;
  }
  res.writeHead(200, { "content-type": "application/json" });
  res.end(JSON.stringify({ results: [{ accepted: true }] }));
}
