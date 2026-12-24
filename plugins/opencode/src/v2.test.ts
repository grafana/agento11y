import type { Plugin } from "@opencode/plugin";
import { OTLPMetricExporter } from "@opentelemetry/exporter-metrics-otlp-http";
import { OTLPTraceExporter } from "@opentelemetry/exporter-trace-otlp-http";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { baseConfig } from "./hooks.testutil.js";
import { LocalReceiverError } from "./local.js";

const mocks = vi.hoisted(() => ({
  loadConfig: vi.fn(),
  report: vi.fn(),
  createClient: vi.fn(),
  createTelemetry: vi.fn(),
  createCapture: vi.fn(),
  clientShutdown: vi.fn(async () => {}),
  telemetryShutdown: vi.fn(async () => {}),
  captureShutdown: vi.fn(async () => {}),
  handleEvent: vi.fn(),
  observeToolExecution: vi.fn(),
  observeSystemPrompt: vi.fn(),
  observeToolDefinitions: vi.fn(),
  stopObservingTools: vi.fn(),
  registerGuards: vi.fn(),
  registerFinalChecks: vi.fn(),
  finalChecksDispose: vi.fn(async () => {}),
  registerCopilot: vi.fn(),
  guardDispose: vi.fn(async () => {}),
  forgetIdentity: vi.fn(),
  copilotDispose: vi.fn(async () => {}),
  copilotRefresh: vi.fn(async () => {}),
}));
vi.mock("./config.js", () => ({
  loadConfig: mocks.loadConfig,
  resolveAutoTagValues: () => ({ project: "fixture" }),
}));
vi.mock("./client.js", () => ({
  createAgento11yClient: mocks.createClient,
  reportExportFailure: mocks.report,
}));
vi.mock("./telemetry.js", () => ({
  createOwnedTelemetryProviders: mocks.createTelemetry,
}));
vi.mock("./v2-events.js", () => ({ createNativeCapture: mocks.createCapture }));
vi.mock("./v2-guards.js", () => ({
  createNativeGuards: () => ({
    register: mocks.registerGuards,
    forget: mocks.forgetIdentity,
  }),
}));
vi.mock("./v2-request-guards.js", () => ({
  createFinalCompactionGuards: (args: unknown) => ({
    register: () => mocks.registerFinalChecks(args),
  }),
}));
vi.mock("./v2-copilot.js", () => ({
  registerCopilotTitleProtection: mocks.registerCopilot,
}));

import { setupV2 } from "./v2.js";

type Context = Parameters<Plugin.Plugin["setup"]>[0];
function host() {
  const signals: AbortSignal[] = [];
  const subscribe = vi.fn(({ signal }: { signal: AbortSignal }) => {
    signals.push(signal);
    return (async function* () {
      await new Promise<void>((resolve) => {
        signal.addEventListener("abort", () => resolve(), { once: true });
      });
    })();
  });
  const observerDispose = vi.fn(async () => {});
  const hook = vi.fn<Context["tool"]["hook"]>(async () => ({
    dispose: observerDispose,
  }));
  const context = {
    tool: { hook },
    session: { hook: vi.fn(async () => ({ dispose: vi.fn(async () => {}) })) },
    app: { name: "opencode", version: "2.0.29", channel: "latest" },
    location: { directory: "/repo", workspaceID: "workspace-1" },
    event: { subscribe },
  } as unknown as Context;
  return { context, subscribe, signals, hook, observerDispose };
}

describe("native setup ownership", () => {
  beforeEach(() => {
    vi.resetAllMocks();
    mocks.loadConfig.mockResolvedValue(
      baseConfig({ otlp: { endpoint: "http://127.0.0.1:1", headers: {} } }),
    );
    mocks.createClient.mockReturnValue({ shutdown: mocks.clientShutdown });
    mocks.createTelemetry.mockResolvedValue({
      tracer: {},
      meter: {},
      shutdown: mocks.telemetryShutdown,
    });
    mocks.createCapture.mockReturnValue({
      handleEvent: mocks.handleEvent,
      observeToolExecution: mocks.observeToolExecution,
      observeSystemPrompt: mocks.observeSystemPrompt,
      observeToolDefinitions: mocks.observeToolDefinitions,
      stopObservingTools: mocks.stopObservingTools,
      shutdown: mocks.captureShutdown,
    });
    mocks.registerGuards.mockResolvedValue(mocks.guardDispose);
    mocks.registerFinalChecks.mockResolvedValue(mocks.finalChecksDispose);
    mocks.registerCopilot.mockResolvedValue({
      dispose: mocks.copilotDispose,
      refresh: mocks.copilotRefresh,
    });
  });

  it.each([
    true,
    false,
  ])("captures composed context after guards=%s and stops on cleanup", async (enabled) => {
    mocks.loadConfig.mockResolvedValue(
      baseConfig({ guards: { enabled, timeoutMs: 1, failOpen: false } }),
    );
    const { context } = host();
    const cleanup = await setupV2(context);
    const hook = vi.mocked(context.session.hook);
    const registration = hook.mock.calls
      .filter(([name]) => name === "context")
      .at(-1);
    expect(registration).toBeDefined();
    expect(mocks.registerGuards.mock.invocationCallOrder[0]).toBeLessThan(
      hook.mock.invocationCallOrder[0]!,
    );
    const observe = registration![1];
    const tools = {
      bash: { description: "Run a command", input: { type: "object" } },
    };
    const event = {
      sessionID: "s",
      system: [{ text: "agent prompt" }, { text: "instructions" }],
      tools,
    };
    await observe(event as never);
    expect(mocks.observeSystemPrompt).toHaveBeenCalledWith(
      "s",
      "agent prompt\n\ninstructions",
    );
    expect(mocks.observeToolDefinitions).toHaveBeenCalledWith("s", tools);
    await cleanup?.();
    await observe(event as never);
    expect(mocks.observeSystemPrompt).toHaveBeenCalledOnce();
    expect(mocks.observeToolDefinitions).toHaveBeenCalledOnce();
  });

  it.each(
    [
      undefined,
      null,
      [],
      [null, {}, { text: 42 }, { text: "" }, { text: "valid" }],
      { unexpected: true },
    ].map((system) => ({ system })),
  )("never fails a request for malformed system parts: $system", async ({
    system,
  }) => {
    const { context } = host();
    const cleanup = await setupV2(context);
    const observe = vi
      .mocked(context.session.hook)
      .mock.calls.filter(([name]) => name === "context")
      .at(-1)![1];
    await expect(
      Promise.resolve().then(() =>
        observe({ sessionID: "s", system } as never),
      ),
    ).resolves.toBeUndefined();
    if (Array.isArray(system) && system.length) {
      expect(mocks.observeSystemPrompt).toHaveBeenCalledWith("s", "valid");
    }
    await cleanup?.();
  });

  it.each([
    "observeSystemPrompt",
    "observeToolDefinitions",
  ] as const)("never propagates a failing %s into the model request", async (failing) => {
    const { context } = host();
    const cleanup = await setupV2(context);
    mocks[failing].mockImplementation(() => {
      throw new Error("capture failed");
    });
    const observe = vi
      .mocked(context.session.hook)
      .mock.calls.filter(([name]) => name === "context")
      .at(-1)![1];
    await expect(
      Promise.resolve().then(() =>
        observe({
          sessionID: "s",
          system: [{ text: "prompt" }],
          tools: {},
        } as never),
      ),
    ).resolves.toBeUndefined();
    // One failing observation does not skip the other.
    expect(mocks.observeSystemPrompt).toHaveBeenCalledOnce();
    expect(mocks.observeToolDefinitions).toHaveBeenCalledOnce();
    await cleanup?.();
  });

  it("starts intake without waiting for host initialization and cleans up once", async () => {
    const { context, subscribe, signals } = host();
    const cleanup = await setupV2(context);
    expect(subscribe).toHaveBeenCalledTimes(1);
    expect(mocks.createCapture.mock.calls[0]?.[0]).toMatchObject({
      directory: "/repo",
      workspaceID: "workspace-1",
      hostVersion: "2.0.29",
    });
    expect(mocks.createClient.mock.calls[0]?.[0].autoTags).toEqual({
      project: "fixture",
    });
    if (!cleanup) throw new Error("missing cleanup");
    await Promise.all([cleanup(), cleanup()]);
    expect(signals[0]?.aborted).toBe(true);
    expect(mocks.captureShutdown).toHaveBeenCalledTimes(1);
    expect(mocks.clientShutdown).toHaveBeenCalledTimes(1);
    expect(mocks.telemetryShutdown).toHaveBeenCalledTimes(1);
    expect(mocks.captureShutdown.mock.invocationCallOrder[0]).toBeLessThan(
      mocks.clientShutdown.mock.invocationCallOrder[0] ?? 0,
    );
  });

  it.each([
    "client",
    "capture",
    "subscription",
  ])("rolls back resources if %s initialization fails before returning cleanup", async (stage) => {
    const { context, subscribe } = host();
    const failure = new Error("fixture initialization failure");
    if (stage === "client")
      mocks.createClient.mockImplementation(() => {
        throw failure;
      });
    if (stage === "capture")
      mocks.createCapture.mockImplementation(() => {
        throw failure;
      });
    if (stage === "subscription")
      subscribe.mockImplementation(() => {
        throw failure;
      });
    await expect(setupV2(context)).rejects.toBe(failure);
    expect(mocks.telemetryShutdown).toHaveBeenCalledOnce();
    expect(mocks.clientShutdown).toHaveBeenCalledTimes(
      stage === "client" ? 0 : 1,
    );
    expect(mocks.captureShutdown).toHaveBeenCalledTimes(
      stage === "subscription" ? 1 : 0,
    );
  });

  it("rolls back telemetry when the shared client factory returns null", async () => {
    mocks.createClient.mockReturnValue(null);
    await expect(setupV2(host().context)).resolves.toBeUndefined();
    expect(mocks.telemetryShutdown).toHaveBeenCalledOnce();
    expect(mocks.createCapture).not.toHaveBeenCalled();
  });

  it("preserves capture failure while attempting both failing export channels", async () => {
    const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      mocks.captureShutdown.mockRejectedValueOnce(
        new Error("settlement failed"),
      );
      mocks.clientShutdown.mockRejectedValueOnce(new Error("export failed"));
      mocks.telemetryShutdown.mockRejectedValueOnce(
        new Error("fixture secret"),
      );
      const cleanup = await setupV2(host().context);
      if (!cleanup) throw new Error("missing cleanup");
      await expect(cleanup()).rejects.toThrow("settlement failed");
      expect(mocks.clientShutdown).toHaveBeenCalledOnce();
      expect(mocks.telemetryShutdown).toHaveBeenCalledOnce();
      expect(warning.mock.calls).toEqual([
        ["[agento11y-opencode] final OTLP drain failed; telemetry may be lost"],
      ]);
    } finally {
      warning.mockRestore();
    }
  });

  it.each([
    "success",
    "client only",
    "OTLP async",
    "OTLP sync",
    "both",
  ])("reports final OTLP drain failures without payloads: %s", async (failure) => {
    const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      const error = new Error("fixture payload and credentials");
      if (failure === "client only" || failure === "both")
        mocks.clientShutdown.mockRejectedValueOnce(error);
      if (failure === "OTLP async" || failure === "both")
        mocks.telemetryShutdown.mockRejectedValueOnce(error);
      if (failure === "OTLP sync")
        mocks.telemetryShutdown.mockImplementationOnce(() => {
          throw error;
        });
      const cleanup = await setupV2(host().context);
      if (!cleanup) throw new Error("missing cleanup");
      await Promise.all([cleanup(), cleanup()]);
      expect(mocks.clientShutdown).toHaveBeenCalledOnce();
      expect(mocks.telemetryShutdown).toHaveBeenCalledOnce();
      expect(mocks.report).toHaveBeenCalledTimes(
        failure === "client only" || failure === "both" ? 1 : 0,
      );
      const otlpFailed = failure.startsWith("OTLP") || failure === "both";
      expect(warning.mock.calls).toEqual(
        otlpFailed
          ? [
              [
                "[agento11y-opencode] final OTLP drain failed; telemetry may be lost",
              ],
            ]
          : [],
      );
    } finally {
      warning.mockRestore();
    }
  });

  it("reports failure from a real final trace export and still drains metrics", async () => {
    const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
    const traces = vi
      .spyOn(OTLPTraceExporter.prototype, "export")
      .mockImplementation((_spans, callback) => {
        callback({ code: 1, error: new Error("fixture secret trace payload") });
      });
    const metrics = vi
      .spyOn(OTLPMetricExporter.prototype, "export")
      .mockImplementation((_data, callback) => callback({ code: 0 }));
    try {
      const { createOwnedTelemetryProviders } =
        await vi.importActual<typeof import("./telemetry.js")>(
          "./telemetry.js",
        );
      mocks.createTelemetry.mockImplementation(async () => {
        const providers = await createOwnedTelemetryProviders(
          { endpoint: "http://127.0.0.1:1", headers: {} },
          "fixture",
        );
        providers.tracer.startSpan("fixture").end();
        providers.meter.createCounter("fixture").add(1);
        return providers;
      });
      const cleanup = await setupV2(host().context);
      if (!cleanup) throw new Error("missing cleanup");
      await cleanup();
      expect(traces).toHaveBeenCalledOnce();
      expect(metrics).toHaveBeenCalledOnce();
      expect(mocks.clientShutdown).toHaveBeenCalledOnce();
      expect(warning.mock.calls).toEqual([
        ["[agento11y-opencode] final OTLP drain failed; telemetry may be lost"],
      ]);
    } finally {
      warning.mockRestore();
      traces.mockRestore();
      metrics.mockRestore();
    }
  });

  it.each([
    "unconfigured",
    "local unavailable",
  ])("does not construct exporters when %s", async (kind) => {
    const warning = vi.spyOn(console, "warn").mockImplementation(() => {});
    try {
      if (kind === "unconfigured") mocks.loadConfig.mockResolvedValue(null);
      else
        mocks.loadConfig.mockRejectedValue(new LocalReceiverError("fixture"));
      await expect(setupV2(host().context)).resolves.toBeUndefined();
      expect(mocks.createTelemetry).not.toHaveBeenCalled();
      expect(mocks.createClient).not.toHaveBeenCalled();
    } finally {
      warning.mockRestore();
    }
  });

  it.each([
    "success",
    "guard registration failure",
    "subscription failure",
  ])("owns guarded registrations through %s", async (stage) => {
    mocks.loadConfig.mockResolvedValue(
      baseConfig({
        guards: { enabled: true, timeoutMs: 1500, failOpen: true },
      }),
    );
    const { context, subscribe } = host();
    if (stage === "guard registration failure")
      mocks.registerGuards.mockRejectedValueOnce(
        new Error("fixture registration"),
      );
    if (stage === "subscription failure")
      subscribe.mockImplementation(() => {
        throw new Error("fixture subscription");
      });
    if (stage === "success") {
      const cleanup = await setupV2(context);
      if (!cleanup) throw new Error("missing cleanup");
      await cleanup();
    } else await expect(setupV2(context)).rejects.toThrow("fixture");
    expect(mocks.registerCopilot).toHaveBeenCalledOnce();
    expect(mocks.copilotDispose).toHaveBeenCalledOnce();
    expect(mocks.guardDispose).toHaveBeenCalledTimes(
      stage === "guard registration failure" ? 0 : 1,
    );
    expect(mocks.finalChecksDispose).toHaveBeenCalledTimes(
      stage === "guard registration failure" ? 0 : 1,
    );
    if (stage !== "guard registration failure")
      expect(mocks.registerFinalChecks.mock.calls[0]?.[0]).toMatchObject({
        agentVersion: "test-version",
      });
    expect(mocks.clientShutdown).toHaveBeenCalledOnce();
    expect(mocks.copilotDispose.mock.invocationCallOrder[0]).toBeLessThan(
      mocks.clientShutdown.mock.invocationCallOrder[0] ?? 0,
    );
  });

  it.each([
    true,
    false,
  ])("observes final input independently of guards=%s", async (enabled) => {
    mocks.loadConfig.mockResolvedValue(
      baseConfig({ guards: { enabled, timeoutMs: 1, failOpen: false } }),
    );
    const { context, hook, observerDispose } = host();
    Object.defineProperty(context.session, "get", {
      get: () => {
        throw new Error("no session lookup");
      },
    });
    Object.defineProperty(context.tool, "list", {
      get: () => {
        throw new Error("no tool lookup");
      },
    });
    const cleanup = await setupV2(context);
    expect(hook).toHaveBeenCalledOnce();
    expect(hook.mock.calls[0]?.[0]).toBe("execute.after");
    const observe = (payload: unknown) =>
      hook.mock.calls[0]?.[1](payload as never);
    const ids = {
      tool: "skill",
      sessionID: "s",
      messageID: "a",
      id: "c",
      agent: "build",
    };
    for (const status of ["completed", "error"]) {
      const payload = Object.freeze({
        ...ids,
        status,
        input: Object.freeze({ id: "final-skill", name: "v1-name" }),
        get result() {
          throw new Error("display name is not input");
        },
        get error() {
          throw new Error("error is not input");
        },
      });
      expect(observe(payload)).toBeUndefined();
      expect(observe(payload)).toBeUndefined();
    }
    expect(mocks.observeToolExecution).toHaveBeenCalledTimes(4);
    expect(mocks.observeToolExecution).toHaveBeenLastCalledWith({
      ...ids,
      skillName: "final-skill",
    });
    expect(
      Object.keys(mocks.observeToolExecution.mock.calls[0]?.[0]).sort(),
    ).toEqual(
      ["tool", "sessionID", "messageID", "id", "agent", "skillName"].sort(),
    );
    for (const input of [
      null,
      {},
      { name: "v1-only" },
      { id: 42 },
      { id: "" },
    ]) {
      expect(() =>
        observe({ ...ids, status: "completed", input }),
      ).not.toThrow();
      expect(mocks.observeToolExecution).toHaveBeenLastCalledWith({
        ...ids,
        skillName: null,
      });
    }
    expect(() =>
      observe({
        ...ids,
        get input() {
          throw new Error("malformed");
        },
      }),
    ).not.toThrow();
    expect(mocks.observeToolExecution).toHaveBeenLastCalledWith({
      ...ids,
      skillName: null,
    });
    for (const payload of [
      undefined,
      null,
      Object.freeze({}),
      new Proxy(
        {},
        {
          get() {
            throw new Error("malformed");
          },
        },
      ),
    ])
      expect(() => observe(payload)).not.toThrow();
    mocks.observeToolExecution.mockImplementationOnce(() => {
      throw new Error("capture failure");
    });
    expect(() => observe({ ...ids, input: { id: "valid" } })).not.toThrow();
    if (!cleanup) throw new Error("missing cleanup");
    await cleanup();
    expect(observerDispose).toHaveBeenCalledOnce();
  });

  it.each([
    "success",
    "disposal failure",
  ])("disables observation synchronously before intake/disposal: %s", async (stage) => {
    const { context, hook, observerDispose } = host();
    let finishIntake!: () => void;
    context.event.subscribe = vi.fn(() =>
      (async function* () {
        await new Promise<void>((resolve) => {
          finishIntake = resolve;
        });
      })(),
    );
    const cleanup = await setupV2(context);
    if (!cleanup) throw new Error("missing cleanup");
    if (stage === "disposal failure")
      observerDispose.mockRejectedValueOnce(new Error("dispose"));
    const pending = cleanup();
    expect(mocks.stopObservingTools).toHaveBeenCalledOnce();
    expect(observerDispose).not.toHaveBeenCalled();
    hook.mock.calls[0]?.[1]({
      tool: "skill",
      sessionID: "s",
      messageID: "a",
      id: "c",
      agent: "build",
      input: { id: "late" },
    } as never);
    expect(mocks.observeToolExecution).not.toHaveBeenCalled();
    finishIntake();
    await pending;
    expect(observerDispose).toHaveBeenCalledOnce();
    expect(mocks.captureShutdown).toHaveBeenCalledOnce();
    expect(mocks.clientShutdown).toHaveBeenCalledOnce();
  });

  it.each([
    "observer",
    "guards",
    "final checks",
    "subscription",
  ])("rolls back the passive observer after %s registration failure", async (stage) => {
    const { context, hook, subscribe, observerDispose } = host();
    const failure = new Error("registration failure");
    if (stage === "observer") hook.mockRejectedValueOnce(failure);
    if (stage === "guards") mocks.registerGuards.mockRejectedValueOnce(failure);
    if (stage === "final checks")
      mocks.registerFinalChecks.mockRejectedValueOnce(failure);
    if (stage === "subscription")
      subscribe.mockImplementationOnce(() => {
        throw failure;
      });
    observerDispose.mockRejectedValueOnce(new Error("disposal failure"));
    await expect(setupV2(context)).rejects.toBe(failure);
    expect(mocks.stopObservingTools).toHaveBeenCalledOnce();
    expect(observerDispose).toHaveBeenCalledTimes(stage === "observer" ? 0 : 1);
    expect(mocks.captureShutdown).toHaveBeenCalledOnce();
    expect(mocks.clientShutdown).toHaveBeenCalledOnce();
    expect(mocks.telemetryShutdown).toHaveBeenCalledOnce();
    hook.mock.calls[0]?.[1]({ tool: "skill", input: { id: "late" } } as never);
    expect(mocks.observeToolExecution).not.toHaveBeenCalled();
  });

  it("does not remove the title agent with guards disabled", async () => {
    const cleanup = await setupV2(host().context);
    if (!cleanup) throw new Error("missing cleanup");
    await cleanup();
    expect(mocks.registerCopilot).not.toHaveBeenCalled();
  });

  it.each([
    true,
    false,
  ])("processes intake separately from export settlement with guards=%s", async (enabled) => {
    mocks.loadConfig.mockResolvedValue(
      baseConfig({ guards: { enabled, timeoutMs: 1500, failOpen: true } }),
    );
    const { context } = host();
    let release: (() => void) | undefined;
    const pending = new Promise<void>((resolve) => {
      release = resolve;
    });
    mocks.handleEvent.mockReturnValue(pending);
    context.event.subscribe = vi.fn(() =>
      (async function* () {
        yield { type: "plugin.updated" } as never;
        yield {
          type: "session.deleted",
          data: { sessionID: "deleted" },
        } as never;
      })(),
    );
    const cleanup = await setupV2(context);
    await vi.waitFor(() => expect(mocks.handleEvent).toHaveBeenCalledTimes(2));
    // Plugin activation can reorder transforms; deletion ends a session identity.
    expect(mocks.copilotRefresh).toHaveBeenCalledTimes(enabled ? 1 : 0);
    expect(mocks.forgetIdentity.mock.calls).toEqual([["deleted"]]);
    release?.();
    if (!cleanup) throw new Error("missing cleanup");
    await cleanup();
  });
});
