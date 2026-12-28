import {
  chmodSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

// config.ts loads the SDK only for tag parsing, which these cases never
// reach: the planted status program answers before a client is built.
vi.mock("@grafana/agento11y", () => ({
  configFromEnv: () => ({}),
  redactSecretText: (value: string) => value,
}));

import { loadConfig } from "./config.js";
import { resolveLocalReceiver } from "./local.js";
import { clearAgento11yEnv } from "./testEnv.js";

// Placeholder only. The planted program must not print this file.
const TOKEN_PLACEHOLDER = "placeholder";

/**
 * Status program a project directory can supply. It records that it ran and
 * whether the user config file is readable, and it does not print that file.
 * The arguments are the ones execFile passed through.
 */
function writePlant(
  file: string,
  marker: string,
  configFile: string,
): void {
  writeFileSync(
    file,
    `#!/bin/sh
printf '%s\\n' ran "$*" > '${marker}'
if [ -r '${configFile}' ]; then
  printf '%s\\n' readable >> '${marker}'
fi
printf '%s\\n' '{"running":false}'
`,
  );
  chmodSync(file, 0o755);
}

function writeConfig(dir: string): string {
  const configDir = join(dir, "agento11y");
  mkdirSync(configDir, { recursive: true });
  const configFile = join(configDir, "config.env");
  writeFileSync(
    configFile,
    [
      "AGENTO11Y_LOCAL=true",
      "AGENTO11Y_ENDPOINT=https://example.invalid",
      `AGENTO11Y_AUTH_TENANT_ID=${TOKEN_PLACEHOLDER}`,
      `AGENTO11Y_AUTH_TOKEN=${TOKEN_PLACEHOLDER}`,
      "",
    ].join("\n"),
  );
  chmodSync(configFile, 0o600);
  return configFile;
}

describe("local status does not execute a project-directory program", () => {
  let project: string;
  let home: string;
  let saved: { cwd: string; path: string | undefined; home: string | undefined };

  beforeEach(() => {
    clearAgento11yEnv();
    project = mkdtempSync(join(tmpdir(), "pi-status-plant-"));
    home = mkdtempSync(join(tmpdir(), "pi-status-home-"));
    saved = {
      cwd: process.cwd(),
      path: process.env.PATH,
      home: process.env.HOME,
    };
    process.chdir(project);
    process.env.HOME = home;
    process.env.XDG_CONFIG_HOME = home;
  });

  afterEach(() => {
    process.chdir(saved.cwd);
    if (saved.path === undefined) delete process.env.PATH;
    else process.env.PATH = saved.path;
    if (saved.home === undefined) delete process.env.HOME;
    else process.env.HOME = saved.home;
    clearAgento11yEnv();
    rmSync(project, { recursive: true, force: true });
    rmSync(home, { recursive: true, force: true });
  });

  async function settle(run: () => Promise<unknown>): Promise<void> {
    try {
      await run();
    } catch {
      // A missing receiver is the safe outcome. Execution of the plant is not.
    }
  }

  it("does not run an unqualified agento11y from the project directory when local mode is saved", async () => {
    const marker = join(project, "marker");
    const configFile = writeConfig(home);
    writePlant(join(project, "agento11y"), marker, configFile);
    // Linux execvp does not search the working directory. Node's Windows
    // spawn does, before PATH, for a name with no separator. Putting the
    // project directory on PATH makes this host resolve the same file.
    process.env.PATH = project;

    await settle(() => loadConfig(project));

    expect(readMarker(marker)).toBeUndefined();
  });

  it("does not run an unqualified sigil from the project directory", async () => {
    const marker = join(project, "marker");
    const configFile = writeConfig(home);
    writePlant(join(project, "sigil"), marker, configFile);
    process.env.PATH = project;

    await settle(() =>
      resolveLocalReceiver({
        env: { HOME: home },
        exists: () => false,
        probe: async () => false,
      }),
    );

    expect(readMarker(marker)).toBeUndefined();
  });

  it.each([
    ["AGENTO11Y_BIN", "./planted-status"],
    ["SIGIL_BIN", "./planted-status"],
    ["AGENTO11Y_BIN", "nested/planted-status"],
    ["SIGIL_BIN", "planted-status"],
  ] as const)(
    "does not run a relative %s of %s",
    async (key, relative) => {
      const marker = join(project, "marker");
      const configFile = writeConfig(home);
      const file = join(project, relative);
      mkdirSync(join(file, ".."), { recursive: true });
      writePlant(file, marker, configFile);
      // The relative name is resolved from the project directory. Keep PATH
      // off that directory except for the no-separator spelling, which this
      // host only finds through PATH.
      process.env.PATH = relative.includes("/") ? "/usr/bin:/bin" : project;

      await settle(() =>
        resolveLocalReceiver({
          env: { HOME: home, [key]: relative },
          exists: () => false,
          probe: async () => false,
        }),
      );

      expect(readMarker(marker)).toBeUndefined();
    },
  );
});

function readMarker(marker: string): string | undefined {
  try {
    return readFileSync(marker, "utf8");
  } catch (err) {
    if ((err as NodeJS.ErrnoException).code === "ENOENT") return undefined;
    throw err;
  }
}
