import { spawn } from "node:child_process";
import { once } from "node:events";
import { buildSync } from "esbuild";
import { beforeEach, describe, expect, it, vi } from "vitest";
import type { Agento11yOpencodeConfig } from "./config.js";

const { Agento11yClientMock } = vi.hoisted(() => ({
  Agento11yClientMock: vi.fn(),
}));

vi.mock("@grafana/agento11y", () => ({
  Agento11yClient: Agento11yClientMock,
  userAgent: () => "agento11y-sdk-js/0.0.0-test",
}));

import { createAgento11yClient, reportExportFailure } from "./client.js";

function makeConfig(
  overrides?: Partial<Agento11yOpencodeConfig>,
): Agento11yOpencodeConfig {
  return {
    endpoint: "http://localhost:8080",
    auth: { mode: "none" },
    agentName: "opencode",
    contentCapture: "metadata_only",
    redactInputMessages: true,
    debug: false,
    ...overrides,
  };
}

describe("createAgento11yClient", () => {
  beforeEach(() => {
    Agento11yClientMock.mockReset();
    // biome-ignore lint/complexity/useArrowFunction: must be a regular function for `new` to work
    Agento11yClientMock.mockImplementation(function () {
      return {};
    });
  });

  it.each([
    undefined,
    () => {
      throw Error("private");
    },
    async () => {
      throw Error("private");
    },
    () => new Promise(() => {}),
  ])("isolates notification sinks and reports once per client: %s", async (sink) => {
    const stderr = vi.spyOn(process.stderr, "write").mockReturnValue(true);
    const stdout = vi.spyOn(process.stdout, "write").mockReturnValue(true);
    try {
      for (const suffix of [
        "enqueue failed",
        "validation failed",
        "rejected id=private",
        "export failed",
        "export flush on shutdown failed",
        "exporter shutdown failed",
      ]) {
        const notify = vi.fn(sink);
        const client = createAgento11yClient(makeConfig({ debug: true }), {
          onExportFailure: sink && notify,
        });
        const logger = Agento11yClientMock.mock.calls.at(-1)?.[0].logger;
        logger.debug("private: agento11y generation export failed");
        expect(stderr.mock.calls.at(-1)?.[0]).toBe(
          "agento11y SDK diagnostic\n",
        );
        logger.warn(
          `agento11y generation ${suffix}: private`,
          Error("private"),
        );
        await Promise.resolve();
        if (sink) expect(notify).toHaveBeenCalledTimes(1);
        if (client) reportExportFailure(client);
        logger.error("agento11y generation rejected: private");
      }
      expect(
        stderr.mock.calls.filter(([text]) =>
          String(text).startsWith("Agent Observability could not export"),
        ),
      ).toHaveLength(6);
      expect(JSON.stringify(stderr.mock.calls)).not.toContain("private");
      expect(stdout).not.toHaveBeenCalled();
    } finally {
      stderr.mockRestore();
      stdout.mockRestore();
    }
  });

  it("survives an asynchronous stderr failure", async () => {
    const bundle = buildSync({
      entryPoints: ["src/client.ts"],
      bundle: true,
      platform: "node",
      packages: "external",
      format: "esm",
      write: false,
    });
    const host = spawn(process.execPath, ["--input-type=module", "-"]);
    const closed = once(host, "close");
    host.stderr.destroy();
    host.stdin.end(`${bundle.outputFiles[0]!.text}
      const client = createAgento11yClient(${JSON.stringify(makeConfig())});
      if (!client) process.exit(2);
      reportExportFailure(client);
      await client.shutdown();
    `);
    expect(await closed).toEqual([0, null]);
  });

  it("passes contentCapture to the SDK client", () => {
    createAgento11yClient(makeConfig({ contentCapture: "full" }));

    expect(Agento11yClientMock).toHaveBeenCalledWith(
      expect.objectContaining({ contentCapture: "full" }),
    );
  });

  it("creates SDK client with export config", () => {
    const client = createAgento11yClient(makeConfig());

    expect(client).toEqual({});
    expect(Agento11yClientMock).toHaveBeenCalledTimes(1);
    expect(Agento11yClientMock).toHaveBeenCalledWith({
      logger: expect.any(Object),
      generationExport: {
        protocol: "http",
        endpoint: "http://localhost:8080/api/v1/generations:export",
        auth: { mode: "none" },
        headers: {
          "User-Agent": expect.stringMatching(
            /^agento11y-plugin-opencode\/.+ agento11y-sdk-js\/0\.0\.0-test$/,
          ),
        },
      },
      api: { endpoint: "http://localhost:8080" },
      hooks: {
        enabled: false,
        phases: ["postflight"],
        timeoutMs: 1500,
        failOpen: true,
      },
      contentCapture: "metadata_only",
    });
  });

  it("passes resolved auto-tags as client tags", () => {
    createAgento11yClient(
      makeConfig({
        autoTags: { user: "alice@example.com", repo: "grafana/agento11y" },
      }),
    );

    expect(Agento11yClientMock).toHaveBeenCalledWith(
      expect.objectContaining({
        tags: { user: "alice@example.com", repo: "grafana/agento11y" },
      }),
    );
  });

  it("leaves tags unset when no auto-tag resolved", () => {
    createAgento11yClient(makeConfig());

    const [arg] = Agento11yClientMock.mock.calls[0];
    expect("tags" in arg).toBe(false);
  });

  it("sets the plugin User-Agent on the generation export", () => {
    createAgento11yClient(makeConfig());

    const [arg] = Agento11yClientMock.mock.calls[0];
    const ua = arg.generationExport.headers["User-Agent"];
    expect(ua.startsWith("agento11y-plugin-opencode/")).toBe(true);
    expect(ua.endsWith("agento11y-sdk-js/0.0.0-test")).toBe(true);
  });

  it("passes guard config to the SDK client", () => {
    createAgento11yClient(
      makeConfig({
        guards: { enabled: true, timeoutMs: 2500, failOpen: false },
      }),
    );

    expect(Agento11yClientMock).toHaveBeenCalledWith(
      expect.objectContaining({
        hooks: {
          enabled: true,
          phases: ["postflight"],
          timeoutMs: 2500,
          failOpen: false,
        },
      }),
    );
  });

  it("appends the export path for a prefix-mounted endpoint", () => {
    createAgento11yClient(
      makeConfig({ endpoint: "https://sigil.example.com/sigil" }),
    );

    expect(Agento11yClientMock).toHaveBeenCalledWith(
      expect.objectContaining({
        generationExport: expect.objectContaining({
          endpoint: "https://sigil.example.com/sigil/api/v1/generations:export",
        }),
      }),
    );
  });

  it("returns null when SDK constructor throws", () => {
    Agento11yClientMock.mockImplementationOnce(() => {
      throw new Error("boom");
    });

    const client = createAgento11yClient(makeConfig());

    expect(client).toBeNull();
  });
});
