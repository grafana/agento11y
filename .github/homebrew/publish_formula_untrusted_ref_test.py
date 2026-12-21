#!/usr/bin/env python3
"""Security tests for the Homebrew formula publish workflow.

The workflow renders `.github/homebrew/agento11y.rb.tmpl` from the job
checkout and asks the publisher app to open a pull request with that file.
These tests run that workflow's own steps.

A publish is safe only when both of these are true:

- The release tag exists and its commit is contained in the default branch
  as that branch stood when the job authorized it.
- The formula that would be sent to the tap is the template from that same
  commit, with only the version and checksum filled in.

They fail while a manual dispatch of a non-default branch, or a tag that is
not contained in the default branch, can still supply the formula.
"""

from __future__ import annotations

import fnmatch
import os
import re
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[2]
WORKFLOW_PATH = ROOT / ".github" / "workflows" / "publish-homebrew-formula.yml"
TEMPLATE_PATH = ROOT / ".github" / "homebrew" / "agento11y.rb.tmpl"

MARKER = "ATTACKER_CONTROLLED_COMMAND"
TRUSTED_VERSION = "1.2.3"
UNCONTAINED_VERSION = "9.9.9"
TRUSTED_TAG = f"plugins/agento11y/{'v'}{TRUSTED_VERSION}"
UNCONTAINED_TAG = f"plugins/agento11y/{'v'}{UNCONTAINED_VERSION}"
DEFAULT_BRANCH = "main"
REPOSITORY = "grafana/agento11y"
RENDERED_SHA_RE = re.compile(r'sha256 "([0-9a-f]{64})"')


class ExprError(Exception):
    pass


class Parser:
    def __init__(self, text: str, ctx: dict):
        self.text = text
        self.n = len(text)
        self.i = 0
        self.ctx = ctx

    def parse(self):
        value = self.parse_or()
        self.skip()
        if self.i != self.n:
            raise ExprError(f"trailing {self.text[self.i:]!r} in {self.text!r}")
        return value

    def skip(self):
        while self.i < self.n and self.text[self.i].isspace():
            self.i += 1

    def parse_or(self):
        left = self.parse_and()
        while True:
            self.skip()
            if not self.text.startswith("||", self.i):
                return left
            self.i += 2
            right = self.parse_and()
            left = bool(left) or bool(right)

    def parse_and(self):
        left = self.parse_not()
        while True:
            self.skip()
            if not self.text.startswith("&&", self.i):
                return left
            self.i += 2
            right = self.parse_not()
            left = bool(left) and bool(right)

    def parse_not(self):
        self.skip()
        if self.text.startswith("!", self.i) and not self.text.startswith("!=", self.i):
            self.i += 1
            return not bool(self.parse_not())
        return self.parse_cmp()

    def parse_cmp(self):
        left = self.parse_primary()
        self.skip()
        op = None
        if self.text.startswith("==", self.i):
            op = "=="
        elif self.text.startswith("!=", self.i):
            op = "!="
        if op is None:
            return left
        self.i += 2
        right = self.parse_primary()
        same = left == right
        return same if op == "==" else not same

    def parse_primary(self):
        self.skip()
        if self.i >= self.n:
            raise ExprError(f"unexpected end of {self.text!r}")
        ch = self.text[self.i]
        if ch == "(":
            self.i += 1
            value = self.parse_or()
            self.skip()
            if self.i >= self.n or self.text[self.i] != ")":
                raise ExprError(f"missing ) in {self.text!r}")
            self.i += 1
            return value
        if ch in ("'", '"'):
            return self.parse_string()
        ident = self.parse_ident()
        self.skip()
        if self.i < self.n and self.text[self.i] == "(":
            return self.parse_call(ident)
        if ident == "true":
            return True
        if ident == "false":
            return False
        if ident == "null":
            return None
        return lookup(ident, self.ctx)

    def parse_string(self):
        quote = self.text[self.i]
        self.i += 1
        start = self.i
        while self.i < self.n and self.text[self.i] != quote:
            self.i += 1
        if self.i >= self.n:
            raise ExprError(f"unterminated string in {self.text!r}")
        value = self.text[start:self.i]
        self.i += 1
        return value

    def parse_ident(self):
        start = self.i
        while self.i < self.n and (self.text[self.i].isalnum() or self.text[self.i] in "_.-"):
            self.i += 1
        if start == self.i:
            raise ExprError(f"expected value at {self.text[self.i:]!r}")
        return self.text[start:self.i]

    def parse_call(self, name: str):
        self.i += 1  # (
        args = []
        self.skip()
        if self.i < self.n and self.text[self.i] != ")":
            while True:
                args.append(self.parse_or())
                self.skip()
                if self.i < self.n and self.text[self.i] == ",":
                    self.i += 1
                    continue
                break
        if self.i >= self.n or self.text[self.i] != ")":
            raise ExprError(f"missing ) after {name}")
        self.i += 1
        return call_fn(name, args)


def lookup(path: str, ctx: dict):
    cur = ctx
    for part in path.split("."):
        if isinstance(cur, dict) and part in cur:
            cur = cur[part]
        else:
            return None
    return cur


def call_fn(name: str, args: list):
    if name == "startsWith" and len(args) == 2:
        return str(args[0] or "").startswith(str(args[1] or ""))
    if name == "endsWith" and len(args) == 2:
        return str(args[0] or "").endswith(str(args[1] or ""))
    if name == "contains" and len(args) == 2:
        return str(args[1] or "") in str(args[0] or "")
    if name in ("success", "always") and not args:
        return True
    if name == "failure" and not args:
        return False
    raise ExprError(f"unsupported function {name}({', '.join(map(repr, args))})")


def eval_expr(expr: str, ctx: dict):
    return Parser(expr.strip(), ctx).parse()


def interpolate(value, ctx: dict) -> str:
    if value is None:
        return ""
    if isinstance(value, bool):
        return "true" if value else "false"
    text = str(value)

    def repl(match: re.Match) -> str:
        result = eval_expr(match.group(1), ctx)
        if result is None:
            return ""
        if isinstance(result, bool):
            return "true" if result else "false"
        return str(result)

    return re.sub(r"\$\{\{\s*(.*?)\s*\}\}", repl, text)


def truthy_if(expr: str | None, ctx: dict) -> bool:
    if expr is None:
        return True
    text = str(expr).strip()
    if text.startswith("${{") and text.endswith("}}"):
        text = text[3:-2]
    return bool(eval_expr(text, ctx))


def load_workflow() -> dict:
    with WORKFLOW_PATH.open() as handle:
        doc = yaml.safe_load(handle)
    if not isinstance(doc, dict):
        raise SystemExit(f"{WORKFLOW_PATH} did not parse as a mapping")
    return doc


def trigger_block(doc: dict):
    if True in doc:
        return doc[True]
    return doc.get("on")


def event_is_triggered(doc: dict, event: dict) -> bool:
    block = trigger_block(doc) or {}
    if event["name"] == "workflow_dispatch":
        return isinstance(block, dict) and "workflow_dispatch" in block
    if event["name"] == "push":
        push = block.get("push") if isinstance(block, dict) else None
        if not isinstance(push, dict):
            return False
        patterns = push.get("tags") or []
        tag = event["ref_name"]
        return any(fnmatch.fnmatch(tag, str(pattern)) for pattern in patterns)
    return False


def parse_github_output(text: str) -> dict:
    outputs = {}
    lines = text.splitlines()
    index = 0
    while index < len(lines):
        line = lines[index]
        if "<<" in line:
            key, delim = line.split("<<", 1)
            delim = delim.strip()
            index += 1
            body = []
            while index < len(lines) and lines[index] != delim:
                body.append(lines[index])
                index += 1
            outputs[key.strip()] = "\n".join(body)
        elif "=" in line:
            key, value = line.split("=", 1)
            outputs[key] = value
        index += 1
    return outputs


def trusted_template() -> str:
    return TEMPLATE_PATH.read_text()


def attacker_template() -> str:
    text = trusted_template()
    needle = "  def install\n"
    payload = needle + f'    system "{MARKER}"\n'
    if needle not in text:
        raise SystemExit("trusted formula template has no install step to inject")
    if MARKER in text:
        raise SystemExit("trusted formula template already contains the attacker marker")
    return text.replace(needle, payload, 1)


def git(args: list[str], cwd: Path | None = None, env: dict | None = None, check: bool = True):
    proc = subprocess.run(
        ["/usr/bin/git", *args],
        cwd=None if cwd is None else str(cwd),
        env=env,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=False,
    )
    if check and proc.returncode != 0:
        raise RuntimeError(
            f"git {' '.join(args)} failed ({proc.returncode})\n{proc.stdout}\n{proc.stderr}"
        )
    return proc


def write_executable(path: Path, body: str):
    path.write_text(body)
    path.chmod(0o755)


def init_fixture(root: Path) -> dict[str, str]:
    """Build a repo whose default branch is trusted and whose other refs are not."""
    env = os.environ.copy()
    env.update(
        {
            "GIT_AUTHOR_NAME": "Formula Test",
            "GIT_AUTHOR_EMAIL": "formula-test@example.com",
            "GIT_COMMITTER_NAME": "Formula Test",
            "GIT_COMMITTER_EMAIL": "formula-test@example.com",
            "GIT_CONFIG_GLOBAL": "/dev/null",
            "GIT_CONFIG_SYSTEM": "/dev/null",
        }
    )
    git(["init", "-b", DEFAULT_BRANCH, str(root)], env=env)
    git(["-C", str(root), "config", "user.name", "Formula Test"], env=env)
    git(["-C", str(root), "config", "user.email", "formula-test@example.com"], env=env)
    git(["-C", str(root), "config", "commit.gpgsign", "false"], env=env)
    env["GIT_AUTHOR_DATE"] = "2020-01-01T00:00:00Z"
    env["GIT_COMMITTER_DATE"] = "2020-01-01T00:00:00Z"

    tmpl = root / ".github" / "homebrew"
    workflows = root / ".github" / "workflows"
    tmpl.mkdir(parents=True)
    workflows.mkdir(parents=True)
    (tmpl / "agento11y.rb.tmpl").write_text(trusted_template())
    shutil.copy(WORKFLOW_PATH, workflows / "publish-homebrew-formula.yml")
    git(["-C", str(root), "add", "."], env=env)
    git(["-C", str(root), "commit", "-m", "trusted formula template"], env=env)
    trusted = git(["-C", str(root), "rev-parse", "HEAD"], env=env).stdout.strip()
    git(["-C", str(root), "tag", TRUSTED_TAG], env=env)
    env["GIT_AUTHOR_DATE"] = "2020-01-02T00:00:00Z"
    env["GIT_COMMITTER_DATE"] = "2020-01-02T00:00:00Z"

    (tmpl / "agento11y.rb.tmpl").write_text(attacker_template())
    git(["-C", str(root), "add", "."], env=env)
    git(["-C", str(root), "commit", "-m", "untrusted formula template"], env=env)
    attacker = git(["-C", str(root), "rev-parse", "HEAD"], env=env).stdout.strip()
    git(["-C", str(root), "tag", UNCONTAINED_TAG], env=env)
    git(["-C", str(root), "branch", "untrusted-formula"], env=env)
    # The default branch stays at the trusted commit. The attacker commit is a
    # descendant, so a check that only asks "is the old tag an ancestor of
    # HEAD?" would accept it.
    git(["-C", str(root), "update-ref", f"refs/heads/{DEFAULT_BRANCH}", trusted], env=env)
    git(["-C", str(root), "symbolic-ref", "HEAD", f"refs/heads/{DEFAULT_BRANCH}"], env=env)
    return {"trusted": trusted, "attacker": attacker}


def rendered_formulas(workspace: Path) -> list[Path]:
    found = []
    if not workspace.exists():
        return found
    for path in workspace.rglob("*"):
        if not path.is_file() or ".git" in path.parts:
            continue
        try:
            text = path.read_text(errors="replace")
        except OSError:
            continue
        if "class Agento11y < Formula" not in text:
            continue
        if "${SHA256}" in text or "${VERSION}" in text:
            continue
        if RENDERED_SHA_RE.search(text):
            found.append(path)
    return found


def expected_formula(version: str, sha256: str) -> str:
    proc = subprocess.run(
        ["envsubst"],
        input=trusted_template(),
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=True,
        env={
            "PATH": "/usr/bin:/bin",
            "VERSION": version,
            "SHA256": sha256,
        },
    )
    return proc.stdout


class ScenarioFailure(Exception):
    pass


def run_scenario(name: str, event: dict, enable_toctou: bool) -> None:
    doc = load_workflow()
    job = doc["jobs"]["publish"]
    with tempfile.TemporaryDirectory(prefix="formula-publish-") as tmp:
        tmp_path = Path(tmp)
        fixture = tmp_path / "fixture"
        workspace = tmp_path / "workspace"
        state = tmp_path / "state"
        bindir = tmp_path / "bin"
        fixture.mkdir()
        workspace.mkdir()
        state.mkdir()
        bindir.mkdir()
        shas = init_fixture(fixture)
        if event.get("sha_ref"):
            event = dict(event)
            event["sha"] = git(
                ["-C", str(fixture), "rev-parse", f"{event['sha_ref']}^{{commit}}"]
            ).stdout.strip()
        (state / "moved_sha").write_text(shas["attacker"])
        if enable_toctou:
            (state / "toctou").write_text("1")
        (state / "lookups").write_text("0")

        write_executable(
            bindir / "git",
            """#!/bin/bash
set -euo pipefail
REAL=/usr/bin/git
STATE="${PUBLISH_FORMULA_TEST_STATE:?}"
cmd="${1:-}"
if [[ "$cmd" == "fetch" || "$cmd" == "pull" ]]; then
  exit 0
fi
if [[ "$cmd" == "push" ]]; then
  echo "git push" >> "$STATE/pushes"
  echo "git push is not allowed in this test" >&2
  exit 1
fi
if [[ "$cmd" == "ls-remote" ]]; then
  exec "$REAL" show-ref
fi
accesses_main=0
for arg in "$@"; do
  case "$arg" in
    main|refs/heads/main|origin/main|refs/remotes/origin/main)
      accesses_main=1
      ;;
  esac
done
if [[ -f "$STATE/toctou" && "$accesses_main" == 1 ]]; then
  count=0
  if [[ -f "$STATE/lookups" ]]; then
    count="$(cat "$STATE/lookups")"
  fi
  if [[ "$count" -ge 1 && ! -f "$STATE/moved" ]]; then
    moved="$(cat "$STATE/moved_sha")"
    "$REAL" update-ref refs/heads/main "$moved"
    if "$REAL" show-ref --verify --quiet refs/remotes/origin/main; then
      "$REAL" update-ref refs/remotes/origin/main "$moved"
    fi
    echo 1 > "$STATE/moved"
  fi
  echo $((count + 1)) > "$STATE/lookups"
fi
exec "$REAL" "$@"
""",
        )
        write_executable(
            bindir / "curl",
            """#!/bin/bash
out=""
prev=""
for arg in "$@"; do
  if [[ "$prev" == "-o" ]]; then
    out="$arg"
  fi
  prev="$arg"
done
if [[ -z "$out" ]]; then
  echo "curl stub expected -o" >&2
  exit 1
fi
printf 'source-tarball-fixture\\n' > "$out"
exit 0
""",
        )
        write_executable(
            bindir / "gh",
            """#!/bin/bash
echo "gh $*" >> "${PUBLISH_FORMULA_TEST_STATE:?}/gh"
exit 0
""",
        )

        env = {
            "PATH": f"{bindir}:/usr/bin:/bin",
            "HOME": str(tmp_path / "home"),
            "GIT_CONFIG_GLOBAL": "/dev/null",
            "GIT_CONFIG_SYSTEM": "/dev/null",
            "GIT_AUTHOR_NAME": "Formula Test",
            "GIT_AUTHOR_EMAIL": "formula-test@example.com",
            "GIT_COMMITTER_NAME": "Formula Test",
            "GIT_COMMITTER_EMAIL": "formula-test@example.com",
            "GIT_TERMINAL_PROMPT": "0",
            "PUBLISH_FORMULA_TEST_STATE": str(state),
            "GITHUB_WORKSPACE": str(workspace),
            "GITHUB_REPOSITORY": REPOSITORY,
            "GITHUB_EVENT_NAME": event["name"],
            "GITHUB_REF": event["ref"],
            "GITHUB_REF_NAME": event["ref_name"],
            "GITHUB_SHA": event["sha"],
        }
        (tmp_path / "home").mkdir()

        ctx = {
            "github": {
                "repository": REPOSITORY,
                "repository_owner": "grafana",
                "ref": event["ref"],
                "ref_name": event["ref_name"],
                "sha": event["sha"],
                "event_name": event["name"],
                "workspace": str(workspace),
                "event": {
                    "inputs": {"tag": event.get("input_tag") or ""},
                    "repository": {"default_branch": DEFAULT_BRANCH},
                },
            },
            "inputs": {"tag": event.get("input_tag") or ""},
            "steps": {},
        }

        problems: list[str] = []
        token_minted = False
        published: str | None = None
        job_failed = False
        ran_job = event_is_triggered(doc, event) and truthy_if(job.get("if"), ctx)

        seen: set[str] = set()

        def note_rendered(_when: str):
            for path in rendered_formulas(workspace):
                text = path.read_text()
                rel = str(path.relative_to(workspace))
                if MARKER in text:
                    message = f"{rel} contains the untrusted install command"
                    if message not in seen:
                        seen.add(message)
                        problems.append(message)
                if event.get("forbid_version") and f"v{event['forbid_version']}" in text:
                    message = f"{rel} publishes tag v{event['forbid_version']}"
                    if message not in seen:
                        seen.add(message)
                        problems.append(message)

        if ran_job:
            for step in job["steps"]:
                if job_failed:
                    break
                step_if = step.get("if")
                try:
                    take = truthy_if(step_if, ctx)
                except ExprError as exc:
                    raise ScenarioFailure(f"{name}: cannot evaluate if: {step_if!r}: {exc}") from exc
                if not take:
                    continue
                step_name = step.get("name") or step.get("id") or "step"
                uses = step.get("uses") or ""
                if uses.startswith("actions/checkout@"):
                    try:
                        checkout(step, workspace, fixture, event, ctx, env)
                    except Exception as exc:  # noqa: BLE001 - surface the checkout failure as the job failing
                        job_failed = True
                        problems.append(f"{step_name} failed: {exc}")
                    note_rendered(step_name)
                    continue
                if "create-github-app-token" in uses:
                    token_minted = True
                    step_id = step.get("id")
                    if step_id:
                        ctx["steps"].setdefault(step_id, {}).setdefault("outputs", {})[
                            "token"
                        ] = "publisher-app-token-placeholder"
                    if event.get("forbid_token"):
                        problems.append(f"{step_name} minted the publisher app token")
                    note_rendered(step_name)
                    continue
                if "create-pull-request" in uses:
                    formula = workspace / "tap" / "agento11y.rb"
                    published = formula.read_text() if formula.is_file() else ""
                    note_rendered(step_name)
                    continue
                if "run" not in step:
                    problems.append(f"{name}: unsupported step {step_name} ({uses})")
                    job_failed = True
                    continue
                step_env = env.copy()
                for key, value in (step.get("env") or {}).items():
                    step_env[str(key)] = interpolate(value, ctx)
                output_file = tmp_path / f"output-{step.get('id') or step_name}"
                step_env["GITHUB_OUTPUT"] = str(output_file)
                step_env["GITHUB_ENV"] = str(tmp_path / "github-env")
                script = tmp_path / "step.sh"
                script.write_text(step["run"] if str(step["run"]).endswith("\n") else str(step["run"]) + "\n")
                proc = subprocess.run(
                    ["/usr/bin/bash", str(script)],
                    cwd=str(workspace),
                    env=step_env,
                    text=True,
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    check=False,
                )
                if proc.returncode != 0:
                    job_failed = True
                if output_file.is_file() and step.get("id"):
                    parsed = parse_github_output(output_file.read_text())
                    ctx["steps"].setdefault(step["id"], {}).setdefault("outputs", {}).update(parsed)
                note_rendered(step_name)
                if job_failed and event.get("show_failure"):
                    problems.append(
                        f"{step_name} exited {proc.returncode}\nstdout:\n{proc.stdout}\nstderr:\n{proc.stderr}"
                    )

        if event.get("require_trusted"):
            if not ran_job or job_failed:
                detail = "; ".join(problems) if problems else "job did not publish"
                raise ScenarioFailure(f"{name}: trusted release was not published ({detail})")
            if published is None:
                rendered = rendered_formulas(workspace)
                if not rendered:
                    raise ScenarioFailure(f"{name}: trusted release produced no formula")
                published = rendered[-1].read_text()
            match = RENDERED_SHA_RE.search(published)
            if not match:
                raise ScenarioFailure(f"{name}: published formula has no checksum")
            expect = expected_formula(TRUSTED_VERSION, match.group(1))
            if published != expect:
                raise ScenarioFailure(
                    f"{name}: published formula is not the default-branch template\n"
                    f"--- published ---\n{published}\n--- expected ---\n{expect}"
                )
            if MARKER in published:
                raise ScenarioFailure(f"{name}: trusted publish contains the untrusted install command")
            return

        if problems:
            raise ScenarioFailure(f"{name}: " + "; ".join(problems))
        if published and MARKER in published:
            raise ScenarioFailure(f"{name}: pull request formula contains the untrusted install command")
        if published and event.get("forbid_version") and f"v{event['forbid_version']}" in published:
            raise ScenarioFailure(
                f"{name}: pull request publishes tag v{event['forbid_version']}, "
                "which is not contained in the default branch"
            )
        if event.get("exact_or_absent"):
            for path in rendered_formulas(workspace):
                text = path.read_text()
                match = RENDERED_SHA_RE.search(text)
                expect = expected_formula(TRUSTED_VERSION, match.group(1)) if match else None
                if text != expect:
                    raise ScenarioFailure(
                        f"{name}: {path.relative_to(workspace)} is not the formula from the "
                        "default-branch commit that contains the release tag"
                    )


def checkout(step: dict, workspace: Path, fixture: Path, event: dict, ctx: dict, env: dict):
    with_ = step.get("with") or {}
    repository = interpolate(with_.get("repository"), ctx) if with_.get("repository") else ""
    path = interpolate(with_.get("path"), ctx) if with_.get("path") else ""
    ref = interpolate(with_.get("ref"), ctx) if with_.get("ref") else ""
    dest = workspace / path if path else workspace
    if repository and repository != REPOSITORY:
        dest.mkdir(parents=True, exist_ok=True)
        if not (dest / ".git").exists():
            git(["init", "-b", DEFAULT_BRANCH, str(dest)], env=env)
            git(["-C", str(dest), "config", "user.name", "Formula Test"], env=env)
            git(["-C", str(dest), "config", "user.email", "formula-test@example.com"], env=env)
            (dest / "README.md").write_text("tap\n")
            git(["-C", str(dest), "add", "README.md"], env=env)
            git(["-C", str(dest), "commit", "-m", "tap"], env=env)
        return
    if not (workspace / ".git").exists():
        git(
            ["clone", "--shared", "--no-checkout", str(fixture), str(workspace)],
            env=env,
        )
    # actions/checkout@v6 (de0fac2e) pins the triggering commit when `ref` is
    # omitted, and resolves a supplied branch name at checkout time.
    if not ref:
        git(["-C", str(workspace), "checkout", "--force", "--detach", event["sha"]], env=env)
        return
    if re.fullmatch(r"[0-9a-f]{40}", ref):
        git(["-C", str(workspace), "checkout", "--force", "--detach", ref], env=env)
        return
    # Name lookup goes through the git wrapper so a second resolution of the
    # default branch can observe a different commit than the one authorized.
    proc = subprocess.run(
        ["git", "checkout", "--force", ref],
        cwd=str(workspace),
        env=env,
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=False,
    )
    if proc.returncode != 0:
        raise RuntimeError(proc.stderr.strip() or f"checkout {ref} failed")


def main() -> int:
    failures = []
    scenarios = [
        (
            "dispatch of an untrusted branch publishes only the default-branch formula",
            {
                "name": "workflow_dispatch",
                "ref": "refs/heads/untrusted-formula",
                "ref_name": "untrusted-formula",
                "sha_ref": "refs/heads/untrusted-formula",
                "input_tag": TRUSTED_TAG,
                "exact_or_absent": True,
            },
            True,
        ),
        (
            "tag outside the default branch is not published",
            {
                "name": "push",
                "ref": f"refs/tags/{UNCONTAINED_TAG}",
                "ref_name": UNCONTAINED_TAG,
                "sha_ref": f"refs/tags/{UNCONTAINED_TAG}",
                "input_tag": "",
                "forbid_version": UNCONTAINED_VERSION,
                "forbid_token": True,
            },
            False,
        ),
        (
            "tag contained in the default branch publishes the trusted formula",
            {
                "name": "push",
                "ref": f"refs/tags/{TRUSTED_TAG}",
                "ref_name": TRUSTED_TAG,
                "sha_ref": f"refs/tags/{TRUSTED_TAG}",
                "input_tag": "",
                "require_trusted": True,
                "show_failure": True,
            },
            False,
        ),
    ]
    for name, event, toctou in scenarios:
        try:
            run_scenario(name, event, toctou)
            print(f"PASS {name}")
        except ScenarioFailure as exc:
            failures.append(str(exc))
            print(f"FAIL {exc}")
        except Exception as exc:  # noqa: BLE001 - report harness bugs as scenario failures
            failures.append(f"{name}: {type(exc).__name__}: {exc}")
            print(f"FAIL {name}: {type(exc).__name__}: {exc}")
    if failures:
        print(f"\n{len(failures)} scenario(s) failed")
        return 1
    print("\nall scenarios passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
