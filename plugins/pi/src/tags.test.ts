import { describe, expect, it } from "vitest";
import { buildBuiltinTags, effectiveTags } from "./tags.js";

describe("buildBuiltinTags", () => {
  it("uses generation-equivalent tag precedence for guards", () => {
    expect(
      effectiveTags(
        {
          autoTags: { owner: "auto", cwd: "auto", auto: "yes" },
          configuredTags: { owner: "config", cwd: "config" },
        },
        { cwd: "/session", "git.branch": "main" },
      ),
    ).toEqual({
      owner: "config",
      cwd: "/session",
      auto: "yes",
      "git.branch": "main",
    });
    expect(effectiveTags({})).toEqual({});
  });
  const cases: {
    name: string;
    in: Parameters<typeof buildBuiltinTags>[0];
    want: ReturnType<typeof buildBuiltinTags>;
  }[] = [
    {
      name: "both keys populated",
      in: { cwd: "/repo", gitBranch: "main" },
      want: { "git.branch": "main", cwd: "/repo" },
    },
    {
      name: "branch only",
      in: { gitBranch: "main" },
      want: { "git.branch": "main" },
    },
    {
      name: "cwd only",
      in: { cwd: "/repo" },
      want: { cwd: "/repo" },
    },
    {
      name: "empty inputs return undefined",
      in: {},
      want: undefined,
    },
    {
      name: "empty-string inputs return undefined",
      in: { cwd: "", gitBranch: "" },
      want: undefined,
    },
  ];

  it.each(cases)("$name", ({ in: input, want }) => {
    expect(buildBuiltinTags(input)).toEqual(want);
  });
});

describe("buildBuiltinTags capture modes", () => {
  it.each([
    ["full", true],
    ["no_tool_content", true],
    ["full_with_metadata_spans", true],
    ["metadata_only", false],
    ["default", false],
  ] as const)("%s keeps cwd: %s", (contentCapture, keepsCwd) => {
    const tags = buildBuiltinTags({
      cwd: "/Users/robin.example/src/nordwind",
      gitBranch: "main",
      contentCapture,
    });
    expect(tags?.cwd !== undefined).toBe(keepsCwd);
    expect(tags?.["git.branch"]).toBe("main");
  });

  it("returns undefined when cwd was the only tag", () => {
    expect(
      buildBuiltinTags({ cwd: "/repo", contentCapture: "metadata_only" }),
    ).toBeUndefined();
  });

  it("keeps cwd when no mode is given, as a guard request does", () => {
    expect(buildBuiltinTags({ cwd: "/repo" })).toEqual({ cwd: "/repo" });
  });
});
