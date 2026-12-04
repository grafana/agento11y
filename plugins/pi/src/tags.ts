import type { ContentCaptureMode } from "@grafana/agento11y";

// Build per-generation built-in tags for the pi plugin.
//
// Mirrors the Go side in plugins/agento11y/internal/agents/cursor/tags/tags.go
// `Build`: only emits keys whose values are non-empty, returns `undefined`
// when no inputs are populated. User-supplied `SIGIL_TAGS` is layered in by
// the SDK at the client level; the seed/built-in tags merged here take
// precedence on collisions because the SDK merges per-generation Tags atop
// client-level Tags.

export function effectiveTags(
  config: {
    autoTags?: Record<string, string>;
    configuredTags?: Record<string, string>;
  },
  builtins?: Record<string, string>,
): Record<string, string> {
  return { ...config.autoTags, ...config.configuredTags, ...builtins };
}

export interface BuiltinTagInputs {
  cwd?: string;
  gitBranch?: string;
  /**
   * The mode the generation is exported with. `metadata_only`, and `default`,
   * which the plugin's config resolves to `metadata_only`, leave out `cwd`:
   * the absolute path usually holds the OS account name. A local session
   * records with full capture, and the agento11y daemon drops `cwd` from the
   * copy it forwards.
   * A guard request leaves it unset and keeps `cwd`, because a guard rule
   * can match on `tags.cwd`.
   */
  contentCapture?: ContentCaptureMode;
}

export function buildBuiltinTags(
  in_: BuiltinTagInputs,
): Record<string, string> | undefined {
  const out: Record<string, string> = {};
  if (in_.gitBranch) {
    out["git.branch"] = in_.gitBranch;
  }
  if (in_.cwd && keepsCwd(in_.contentCapture)) {
    out.cwd = in_.cwd;
  }
  if (Object.keys(out).length === 0) {
    return undefined;
  }
  return out;
}

// `metadata_only` keeps the working directory on the machine. `default` is
// treated the same way: config.ts already resolves it to `metadata_only`, and
// a caller that passes it unresolved must not export the path either. An
// unset mode, as a guard request passes, keeps it.
function keepsCwd(mode: ContentCaptureMode | undefined): boolean {
  return mode !== "metadata_only" && mode !== "default";
}
