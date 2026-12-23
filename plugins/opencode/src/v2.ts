import { randomUUID } from "node:crypto";
import type { Plugin } from "@opencode/plugin";
import { createAgento11yClient, reportExportFailure } from "./client.js";
import { loadConfig, resolveAutoTagValues } from "./config.js";
import { LocalReceiverError } from "./local.js";
import { createRedactor } from "./redaction.js";
import { detectSkillName } from "./skills.js";
import {
  createOwnedTelemetryProviders,
  type TelemetryProviders,
} from "./telemetry.js";
import { registerCopilotTitleProtection } from "./v2-copilot.js";
import { createNativeCapture } from "./v2-events.js";
import { createNativeGuards } from "./v2-guards.js";
import { createGuardRedactions } from "./v2-redactions.js";
import { createFinalCompactionGuards } from "./v2-request-guards.js";

export const setupV2: Plugin.Plugin["setup"] = async (context) => {
  let config: Awaited<ReturnType<typeof loadConfig>>;
  try {
    config = await loadConfig();
  } catch (error) {
    if (!(error instanceof LocalReceiverError)) throw error;
    console.warn(
      "[agento11y-opencode] local capture is off: receiver unavailable",
    );
    return;
  }
  if (!config) return;

  let telemetry: TelemetryProviders | undefined;
  let client: ReturnType<typeof createAgento11yClient>;
  let capture: ReturnType<typeof createNativeCapture> | undefined;
  let intake: Promise<void> | undefined;
  const registrations: (() => Promise<void>)[] = [];
  const abort = new AbortController();
  let stopped = false;
  let cleanupPromise: Promise<void> | undefined;
  const cleanup = (): Promise<void> => {
    cleanupPromise ??= (async () => {
      stopped = true;
      capture?.stopObservingTools();
      abort.abort();
      await intake;
      try {
        await Promise.allSettled(
          registrations
            .splice(0)
            .reverse()
            .map((dispose) => Promise.resolve().then(dispose)),
        );
        await capture?.shutdown();
      } finally {
        const [clientDrain, telemetryDrain] = await Promise.allSettled([
          Promise.resolve().then(() => client?.shutdown()),
          Promise.resolve().then(() => telemetry?.shutdown()),
        ]);
        if (client && clientDrain.status === "rejected")
          reportExportFailure(client);
        if (telemetryDrain.status === "rejected") {
          console.warn(
            "[agento11y-opencode] final OTLP drain failed; telemetry may be lost",
          );
        }
      }
    })();
    return cleanupPromise;
  };

  try {
    if (config.otlp) {
      telemetry = await createOwnedTelemetryProviders(
        config.otlp,
        randomUUID(),
      );
    }
    client = createAgento11yClient(
      {
        ...config,
        autoTags: resolveAutoTagValues(context.location.directory),
      },
      { tracer: telemetry?.tracer, meter: telemetry?.meter },
    );
    if (!client) {
      await cleanup();
      return;
    }
    // Guards record the redactions they apply; capture exports with them.
    const redactions = createGuardRedactions();
    capture = createNativeCapture({
      client,
      config,
      redactor: createRedactor(),
      redactions,
      directory: context.location.directory,
      workspaceID: context.location.workspaceID,
      hostVersion: context.app.version,
      debugLog: (message) => {
        if (config.debug) console.error(`[agento11y-opencode] ${message}`);
      },
    });

    const observer = await context.tool.hook("execute.after", (payload) => {
      if (stopped) return;
      try {
        const { sessionID, messageID, id, tool, agent } = payload;
        if (
          ![sessionID, messageID, id, tool, agent].every(
            (value) => typeof value === "string" && value.length > 0,
          )
        )
          return;
        let skillName: string | null = null;
        try {
          // v2's built-in skill takes an id; durable called.input predates before hooks.
          skillName = detectSkillName(tool, payload.input, "id") ?? null;
        } catch {
          // Malformed final input must also clear an earlier match.
        }
        capture?.observeToolExecution({
          sessionID,
          messageID,
          id,
          tool,
          agent,
          skillName,
        });
      } catch {
        // Observation must never change the host tool's outcome.
      }
    });
    registrations.push(() => observer.dispose());

    const titles = config.guards?.enabled
      ? await registerCopilotTitleProtection(context)
      : undefined;
    if (titles) registrations.push(() => titles.dispose());
    const guards = createNativeGuards({ client, config, context, redactions });
    registrations.push(await guards.register());
    const contextObserver = await context.session.hook("context", (event) => {
      if (stopped) return;
      try {
        // Register after guards to capture their rewritten request, even with guards off.
        capture?.observeSystemPrompt(
          event.sessionID,
          (event.system ?? [])
            .map((part) => part?.text)
            .filter(
              (text): text is string =>
                typeof text === "string" && text.length > 0,
            )
            .join("\n\n"),
        );
      } catch {
        // Observation must never fail the host request.
      }
      try {
        capture?.observeToolDefinitions(event.sessionID, event.tools);
      } catch {
        // Observation must never fail the host request.
      }
    });
    registrations.push(() => contextObserver.dispose());
    registrations.push(
      await createFinalCompactionGuards({
        client,
        config,
        context,
        agentVersion: config.agentVersion || context.app.version,
        redactions,
      }).register(),
    );

    const events = context.event.subscribe({ signal: abort.signal });
    // The host finishes initialization before serving the subscription.
    intake = (async () => {
      try {
        for await (const event of events) {
          if (stopped) break;
          if (event.type === "plugin.updated") void titles?.refresh();
          if (event.type === "session.deleted")
            guards.forget(event.data.sessionID);
          capture?.handleEvent(event);
        }
      } catch {
        if (!stopped) {
          console.warn(
            "[agento11y-opencode] native event subscription stopped",
          );
        }
      }
    })();
    return cleanup;
  } catch (error) {
    await cleanup();
    throw error;
  }
};
