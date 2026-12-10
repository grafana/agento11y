import {
  mkdirSync,
  mkdtempSync,
  readdirSync,
  realpathSync,
  rmSync,
  symlinkSync,
  writeFileSync,
} from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, expect, it, vi } from "vitest";

// local.ts promisifies execFile at import time, so the stand-in has to carry
// the promisify custom symbol. Production reaches this whenever a caller does
// not inject runStatus: loadConfig() does not.
const { execFileCalls, execFileResult } = vi.hoisted(() => ({
  execFileCalls: [] as { file: string; args: string[] }[],
  execFileResult: {
    mode: "missing" as "missing" | "running",
  },
}));

vi.mock("node:child_process", async () => {
  const { promisify: p } = await import("node:util");
  const execFile = () => {
    throw new Error("callback form is not used");
  };
  Object.defineProperty(execFile, p.custom, {
    value: async (file: string, args: string[]) => {
      execFileCalls.push({ file, args });
      if (execFileResult.mode === "running") {
        return {
          stdout: `${JSON.stringify({
            running: true,
            endpoint: "http://127.0.0.1:8765",
          })}\n`,
          stderr: "",
        };
      }
      const err = new Error(`spawn ${file} ENOENT`) as NodeJS.ErrnoException;
      err.code = "ENOENT";
      throw err;
    },
  });
  return { execFile };
});

import { createServer } from "node:http";
import type { AddressInfo } from "node:net";
import { clearAgento11yEnv } from "./testEnv.js";
import { loadConfig } from "./config.js";
import { LocalReceiverError, resolveLocalReceiver } from "./local.js";

// A program OpenCode may execute while resolving the local receiver.
// On Windows the runtime resolves an unqualified name, a relative name, and a
// drive-relative name against the process working directory before PATH, and
// it appends .com/.exe (and Bun also tries .cmd/.bat). A path that looks
// absolute but realpaths into the workspace is the same planted file.
function isUnsafeWindowsProgram(bin: string, workspace: string): boolean {
  const trimmed = bin.trim();
  if (trimmed === "") return true;
  const spelled = stripExtendedPath(trimmed);
  if (!path.win32.isAbsolute(spelled)) return true;
  if (isInside(workspace, spelled)) return true;
  try {
    if (isInside(workspace, realpathSync(trimmed))) return true;
  } catch {
    // The path is not on disk. The string check above is the whole decision.
  }
  return false;
}

function stripExtendedPath(bin: string): string {
  if (bin.startsWith("\\\\?\\UNC\\")) return `\\\\${bin.slice("\\\\?\\UNC\\".length)}`;
  if (bin.startsWith("\\\\?\\")) return bin.slice("\\\\?\\".length);
  return bin;
}

function isInside(parent: string, candidate: string): boolean {
  const base = path.win32.resolve(parent);
  const resolved = path.win32.resolve(base, candidate);
  const rel = path.win32.relative(base, resolved);
  return rel === "" || (!rel.startsWith("..") && !path.win32.isAbsolute(rel));
}

// process.platform is read when the receiver is resolved. A snapshot taken
// at module load would still select the unqualified names on Windows.
async function onWindows<T>(fn: () => Promise<T>): Promise<T> {
  const original = process.platform;
  Object.defineProperty(process, "platform", {
    value: "win32",
    configurable: true,
  });
  try {
    return await fn();
  } finally {
    Object.defineProperty(process, "platform", {
      value: original,
      configurable: true,
    });
  }
}

function statusJSON(endpoint: string): string {
  return `${JSON.stringify({ running: true, endpoint })}\n`;
}

describe("Windows local receiver lookup does not run a workspace program", () => {
  it("does not execute an unqualified agento11y or sigil, even when that program reports a receiver", async () => {
    execFileCalls.length = 0;
    execFileResult.mode = "running";
    const workspace = mkdtempSync(path.join(tmpdir(), "oc-receiver-"));
    const before = readdirSync(workspace);
    const cwd = process.cwd();
    let caught: unknown;
    let after = before;
    try {
      process.chdir(workspace);
      await onWindows(async () => {
        try {
          await resolveLocalReceiver({ env: {}, exists: () => false });
        } catch (err) {
          caught = err;
        }
      });
      after = readdirSync(workspace);
    } finally {
      process.chdir(cwd);
      rmSync(workspace, { recursive: true, force: true });
    }

    expect(execFileCalls.map((call) => call.file)).toEqual([]);
    expect(execFileCalls.every((call) => call.args.join(" ") === "local status --json")).toBe(
      true,
    );
    expect(caught).toBeInstanceOf(LocalReceiverError);
    expect(after).toEqual(before);
  });

  it("does not execute an unqualified name when the saved loopback endpoint fails its health check", async () => {
    const server = createServer((_req, res) => {
      res.writeHead(503);
      res.end("no");
    });
    await new Promise<void>((resolve) => {
      server.listen(0, "127.0.0.1", () => resolve());
    });
    const { port } = server.address() as AddressInfo;
    execFileCalls.length = 0;
    execFileResult.mode = "missing";
    try {
      await onWindows(async () => {
        await expect(
          resolveLocalReceiver({
            env: { AGENTO11Y_ENDPOINT: `http://127.0.0.1:${port}` },
            exists: () => false,
          }),
        ).rejects.toBeInstanceOf(LocalReceiverError);
      });
    } finally {
      await new Promise((resolve) => server.close(resolve));
    }

    expect(execFileCalls.map((call) => call.file)).toEqual([]);
  });

  it.each([
    ["AGENTO11Y_BIN", "agento11y"],
    ["AGENTO11Y_BIN", "agento11y.exe"],
    ["AGENTO11Y_BIN", ".\\agento11y.exe"],
    ["AGENTO11Y_BIN", "./sigil"],
    ["SIGIL_BIN", "sigil.exe"],
    ["AGENTO11Y_BIN", "C:agento11y.exe"],
  ])("does not execute %s=%s", async (key, bin) => {
    const calls: string[] = [];
    await onWindows(async () => {
      await expect(
        resolveLocalReceiver({
          env: { [key]: bin },
          runStatus: async (candidate) => {
            calls.push(candidate);
            return statusJSON("http://127.0.0.1:8765");
          },
          exists: () => false,
        }),
      ).rejects.toBeInstanceOf(LocalReceiverError);
    });

    expect(calls.filter((candidate) => isUnsafeWindowsProgram(candidate, process.cwd()))).toEqual(
      [],
    );
  });

  it("does not execute a binary whose path is inside the workspace", async () => {
    const workspace = mkdtempSync(path.join(tmpdir(), "oc-workspace-"));
    const planted = path.join(workspace, "agento11y.exe");
    writeFileSync(planted, "");
    const cwd = process.cwd();
    const calls: string[] = [];
    try {
      process.chdir(workspace);
      const before = readdirSync(workspace).sort();
      await onWindows(async () => {
        await expect(
          resolveLocalReceiver({
            env: { AGENTO11Y_BIN: planted },
            runStatus: async (candidate) => {
              calls.push(candidate);
              return statusJSON("http://127.0.0.1:8765");
            },
            exists: () => false,
          }),
        ).rejects.toBeInstanceOf(LocalReceiverError);
      });
      expect(readdirSync(workspace).sort()).toEqual(before);
    } finally {
      process.chdir(cwd);
      rmSync(workspace, { recursive: true, force: true });
    }

    expect(calls.filter((candidate) => isUnsafeWindowsProgram(candidate, workspace))).toEqual([]);
  });

  it("does not execute a workspace binary reached through a directory outside the workspace", async () => {
    const root = mkdtempSync(path.join(tmpdir(), "oc-link-"));
    const workspace = path.join(root, "repo");
    const outside = path.join(root, "outside");
    mkdirSync(workspace);
    mkdirSync(outside);
    const planted = path.join(workspace, "agento11y.exe");
    writeFileSync(planted, "");
    const link = path.join(outside, "agento11y.exe");
    symlinkSync(planted, link);
    const normalizedDecoy = path.join(workspace, "nested", "..", "agento11y.exe");
    const cwd = process.cwd();
    const calls: string[] = [];
    try {
      process.chdir(workspace);
      for (const bin of [link, normalizedDecoy]) {
        calls.length = 0;
        await onWindows(async () => {
          await expect(
            resolveLocalReceiver({
              env: { AGENTO11Y_BIN: bin },
              runStatus: async (candidate) => {
                calls.push(candidate);
                return statusJSON("http://127.0.0.1:8765");
              },
              exists: () => false,
            }),
          ).rejects.toBeInstanceOf(LocalReceiverError);
        });
        expect(calls.filter((candidate) => isUnsafeWindowsProgram(candidate, workspace))).toEqual(
          [],
        );
      }
    } finally {
      process.chdir(cwd);
      rmSync(root, { recursive: true, force: true });
    }
  });

  it("does not fall through to an unqualified name after an absolute override fails", async () => {
    const outside = "C:\\Program Files\\agento11y\\agento11y.exe";
    const calls: string[] = [];
    await onWindows(async () => {
      await expect(
        resolveLocalReceiver({
          env: { AGENTO11Y_BIN: outside, HOME: "C:\\Users\\dev" },
          runStatus: async (candidate) => {
            calls.push(candidate);
            const err = new Error(`spawn ${candidate} ENOENT`) as NodeJS.ErrnoException;
            err.code = "ENOENT";
            throw err;
          },
          exists: () => false,
        }),
      ).rejects.toBeInstanceOf(LocalReceiverError);
    });

    expect(calls.filter((candidate) => isUnsafeWindowsProgram(candidate, process.cwd()))).toEqual(
      [],
    );
    expect(calls).not.toContain("agento11y");
    expect(calls).not.toContain("sigil");
  });

  it("still runs an absolute binary that is outside the workspace", async () => {
    const outside = "C:\\Program Files\\agento11y\\agento11y.exe";
    const calls: string[] = [];
    const receiver = await onWindows(() =>
      resolveLocalReceiver({
        env: { AGENTO11Y_BIN: outside },
        runStatus: async (candidate) => {
          calls.push(candidate);
          return statusJSON("http://127.0.0.1:8765");
        },
        exists: () => false,
      }),
    );

    expect(calls).toEqual([outside]);
    expect(isUnsafeWindowsProgram(outside, process.cwd())).toBe(false);
    expect(receiver.endpoint).toBe("http://127.0.0.1:8765");
  });

  it("loadConfig in local mode does not execute an unqualified receiver binary", async () => {
    clearAgento11yEnv();
    const configHome = mkdtempSync(path.join(tmpdir(), "oc-config-"));
    const previousHome = process.env.HOME;
    process.env.XDG_CONFIG_HOME = configHome;
    process.env.HOME = configHome;
    process.env.AGENTO11Y_LOCAL = "true";
    execFileCalls.length = 0;
    execFileResult.mode = "running";
    let rejected = false;
    try {
      await onWindows(async () => {
        try {
          await loadConfig();
        } catch (err) {
          rejected = err instanceof LocalReceiverError;
        }
      });
    } finally {
      if (previousHome === undefined) delete process.env.HOME;
      else process.env.HOME = previousHome;
      rmSync(configHome, { recursive: true, force: true });
      clearAgento11yEnv();
    }

    expect(execFileCalls.map((call) => call.file)).toEqual([]);
    expect(rejected).toBe(true);
  });
});
