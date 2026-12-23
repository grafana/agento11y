import { Console } from "node:console";
import { Agento11yClient } from "@grafana/agento11y";
import type { Meter, Tracer } from "@opentelemetry/api";
import { type Agento11yOpencodeConfig, EXPORT_PATH } from "./config.js";
import { pluginUserAgent } from "./version.js";

export interface Agento11yClientOptions {
  tracer?: Tracer;
  meter?: Meter;
  onExportFailure?: (message: string) => unknown;
}

const warning =
  "Agent Observability could not export some generations. Check your connection and export settings.";
const reporters = new WeakMap<Agento11yClient, () => void>();
const failures = [
  "agento11y generation enqueue failed",
  "agento11y generation validation failed",
  "agento11y generation rejected",
  "agento11y generation export failed",
  "agento11y generation export flush on shutdown failed",
  "agento11y generation exporter shutdown failed",
];

export function reportExportFailure(client: Agento11yClient): void {
  reporters.get(client)?.();
}

const diagnostics = new Console({ stdout: process.stderr, ignoreErrors: true });

function writeDiagnostic(message: string) {
  diagnostics.error(message);
}

export function createAgento11yClient(
  config: Agento11yOpencodeConfig,
  options?: Agento11yClientOptions,
): Agento11yClient | null {
  try {
    const guards = config.guards ?? {
      enabled: false,
      timeoutMs: 1500,
      failOpen: true,
    };
    let reported = false;
    function report() {
      if (reported) return;
      reported = true;
      writeDiagnostic(warning);
      // OpenCode can wait for the plugin before serving TUI requests.
      void Promise.resolve()
        .then(() => options?.onExportFailure?.(warning))
        .catch(() => {});
    }
    function diagnostic(message: string) {
      const category = failures.find(
        (prefix) =>
          message === prefix ||
          message.startsWith(`${prefix}:`) ||
          message.startsWith(`${prefix} `),
      );
      if (category) report();
      if (config.debug) writeDiagnostic(category ?? "agento11y SDK diagnostic");
    }
    const client = new Agento11yClient({
      logger: { debug: diagnostic, warn: diagnostic, error: diagnostic },
      generationExport: {
        protocol: "http",
        endpoint: appendExportPath(config.endpoint),
        auth: config.auth,
        headers: { "User-Agent": pluginUserAgent() },
      },
      api: { endpoint: config.endpoint },
      hooks: {
        enabled: guards.enabled,
        phases: ["postflight"],
        timeoutMs: guards.timeoutMs,
        failOpen: guards.failOpen,
      },
      contentCapture: config.contentCapture,
      // Client tags, so AGENTO11Y_AUTO_CODING_AGENT_TAGS values reach OTel
      // metrics as well as the export. config.ts already dropped any key AGENTO11Y_TAGS sets,
      // because the SDK lets these caller tags win over the env ones.
      ...(config.autoTags ? { tags: config.autoTags } : {}),
      ...(options?.tracer ? { tracer: options.tracer } : {}),
      ...(options?.meter ? { meter: options.meter } : {}),
    });
    reporters.set(client, report);
    return client;
  } catch {
    writeDiagnostic("[sigil-opencode] failed to create Agento11yClient");
    return null;
  }
}

/**
 * Append `/api/v1/generations:export` to a bare Agent Observability base URL. The SDK's
 * own normalizer only appends when the URL has no path, which breaks
 * prefix-mounted Agent Observability deployments (`https://host/prefix`) — so we do it
 * here unconditionally.
 */
function appendExportPath(endpoint: string): string {
  if (!endpoint) return "";
  try {
    const url = new URL(endpoint);
    url.pathname = url.pathname.replace(/\/+$/, "") + EXPORT_PATH;
    return url.toString();
  } catch {
    return endpoint.replace(/\/+$/, "") + EXPORT_PATH;
  }
}
