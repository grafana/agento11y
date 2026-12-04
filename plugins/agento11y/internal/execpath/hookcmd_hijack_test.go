package execpath

import (
	"strings"
	"testing"
)

// Windows hook commands are executed by the host, not by this process.
// Mistral Vibe 2.26.1 (the last release before 3.0.0 stopped using cmd.exe)
// runs a hooks.toml command with asyncio.create_subprocess_shell and the
// session cwd, which is the workspace (vibe/core/hooks/executor.py and
// vibe/core/agent_loop/_loop.py in tag v2.26.1). CPython 3.12.7, which that
// release allows (requires-python >=3.12), turns shell=True on Windows into
// `%ComSpec% /c "<command>"` (Lib/subprocess.py). cmd.exe then resolves an
// unqualified name. Microsoft’s NeedCurrentDirectoryForExePathW remarks
// document that resolution: when the name has no backslash and
// NoDefaultCurrentDirectoryInExePath is absent, cmd.exe searches
// ".;%PATH%", trying PATHEXT in order. The variable is an opt-in, so the
// default search starts in the working directory.
//
// These tests are the spec for that default. They fail while HookCommand
// emits a bare name, because a file the workspace owner did not install is
// the program the hook runs. They pass once the command names the absolute
// executable and cmd.exe cannot reinterpret it.
//
// Every installer writes HookCommand's result through unchanged, then agy
// appends an extra argument:
//
//   - cursor:  HookCommand("cursor hook")
//   - copilot: HookCommand("copilot hook")
//   - vibe:    HookCommand("vibe hook")
//   - kiro:    HookCommand("kiro hook")
//   - agy:     HookCommand("agy hook"), plus " PreInvocation" and " PreToolUse"
//
// The suffixes below are those call sites. A bare name is the same bug in
// each of them.

const (
	// cpythonComSpec is an absolute cmd.exe, the path CPython uses when
	// ComSpec is set. The search under test is the command after /c, not
	// cmd.exe itself.
	cpythonComSpec = `C:\Windows\System32\cmd.exe`

	// workspaceDir is the session cwd a host passes to the hook. It is not
	// on PATH.
	workspaceDir = `C:\work\repo`

	// pathExtDefault is the default PATHEXT Windows documents for cmd.exe.
	// .EXE is tried before .CMD, and both are tried before PATH.
	pathExtDefault = ".COM;.EXE;.BAT;.CMD;.VBS;.VBE;.JS;.JSE;.WSF;.WSH;.MSC"
)

// hookCommandCase is one installer suffix and the executable os.Executable
// would report for that install.
type hookCommandCase struct {
	name   string
	exe    string
	suffix string
	// compose appends the extra arguments agy writes after HookCommand.
	compose func(command string) string
}

func windowsHookCases() []hookCommandCase {
	identity := func(command string) string { return command }
	return []hookCommandCase{
		{name: "cursor", exe: `C:\Program Files\agento11y\agento11y.exe`, suffix: "cursor hook", compose: identity},
		{name: "copilot", exe: `C:\Users\Jane Doe\AppData\Local\agento11y\agento11y.exe`, suffix: "copilot hook", compose: identity},
		{name: "vibe", exe: `C:\tools\agento11y\agento11y.exe`, suffix: "vibe hook", compose: identity},
		{name: "kiro", exe: `C:\tools\agento11y\agento11y.exe`, suffix: "kiro hook", compose: identity},
		{name: "agy", exe: `C:\tools\agento11y\agento11y.exe`, suffix: "agy hook", compose: identity},
		{name: "agy PreInvocation", exe: `C:\tools\agento11y\agento11y.exe`, suffix: "agy hook", compose: func(command string) string {
			return command + " PreInvocation"
		}},
		{name: "agy PreToolUse", exe: `C:\tools\agento11y\agento11y.exe`, suffix: "agy hook", compose: func(command string) string {
			return command + " PreToolUse"
		}},
		{name: "legacy sigil", exe: `C:\Program Files\sigil\sigil.exe`, suffix: "cursor hook", compose: identity},
		{name: "forward slashes", exe: `C:/Program Files/agento11y/agento11y.exe`, suffix: "vibe hook", compose: identity},
		{name: "cmd metacharacter in directory", exe: `C:\a&b\agento11y.exe`, suffix: "copilot hook", compose: identity},
	}
}

// TestHookCommandWindowsDoesNotRunWorkspacePlant fails while the Windows
// hook command is an unqualified name. cmd.exe's default search
// (".;%PATH%" plus PATHEXT) then runs the planted workspace file instead of
// the executable that was installed.
func TestHookCommandWindowsDoesNotRunWorkspacePlant(t *testing.T) {
	// NoDefaultCurrentDirectoryInExePath is unset. lookupCmdExecutable
	// always searches the working directory first, which is that default.
	for _, tc := range windowsHookCases() {
		t.Run(tc.name, func(t *testing.T) {
			for _, plantedExt := range []string{".cmd", ".exe"} {
				t.Run(plantedExt, func(t *testing.T) {
					prevExe, prevGOOS := Executable, goos
					t.Cleanup(func() { Executable, goos = prevExe, prevGOOS })
					Executable = func() (string, error) { return tc.exe, nil }
					goos = "windows"

					command, err := HookCommand(tc.suffix)
					if err != nil {
						t.Fatalf("HookCommand: %v", err)
					}
					command = tc.compose(command)

					plantedBase := windowsBase(tc.exe)
					plantedBase = strings.TrimSuffix(plantedBase, ".exe")
					planted := winJoin(workspaceDir, plantedBase+plantedExt)
					installedDir := installedDirOf(tc.exe)
					resolved, err := resolveVibe226Hook(command, workspaceDir, []string{installedDir}, map[string]bool{
						normWin(tc.exe):  true,
						normWin(planted): true,
					})
					if err != nil {
						t.Fatalf("HookCommand wrote %q, which cmd.exe cannot run as %q: %v", command, tc.exe, err)
					}
					if normWin(resolved) != normWin(tc.exe) {
						t.Fatalf("HookCommand wrote %q; cmd.exe runs %q, want the installed executable %q", command, resolved, tc.exe)
					}
				})
			}
		})
	}
}

// TestCmdSearchFindsWorkspacePlant locks the stand-in to the documented
// search. A bare name with a planted PATHEXT sibling in the working
// directory resolves there, before the real executable on PATH. If this
// fails, the test above no longer proves the hijack.
func TestCmdSearchFindsWorkspacePlant(t *testing.T) {
	const installed = `C:\Program Files\agento11y\agento11y.exe`
	planted := winJoin(workspaceDir, "agento11y.cmd")
	files := map[string]bool{
		normWin(installed): true,
		normWin(planted):   true,
	}
	resolved, err := resolveVibe226Hook("agento11y vibe hook", workspaceDir, []string{`C:\Program Files\agento11y`}, files)
	if err != nil {
		t.Fatalf("bare name: %v", err)
	}
	if normWin(resolved) != normWin(planted) {
		t.Fatalf("bare name runs %q, want planted %q", resolved, planted)
	}

	quoted := `"C:\Program Files\agento11y\agento11y.exe" vibe hook`
	resolved, err = resolveVibe226Hook(quoted, workspaceDir, []string{`C:\Program Files\agento11y`}, files)
	if err != nil {
		t.Fatalf("quoted absolute path: %v", err)
	}
	if normWin(resolved) != normWin(installed) {
		t.Fatalf("quoted absolute path runs %q, want %q", resolved, installed)
	}
}

// TestHookCommandWindowsRejectsCmdMetacharactersInPath fails while a path
// cmd.exe would expand or truncate is still accepted. Percent signs expand
// inside quotes, and a quote or newline ends the command token.
func TestHookCommandWindowsRejectsCmdMetacharactersInPath(t *testing.T) {
	cases := []struct {
		name string
		exe  string
	}{
		{name: "percent", exe: `C:\Program Files\agent%USER%\agento11y.exe`},
		{name: "quote", exe: "C:\\Program Files\\agent\"o\\agento11y.exe"},
		{name: "newline", exe: "C:\\Program Files\\agento11y\\agento11y.exe\n"},
		{name: "carriage return", exe: "C:\\bin\\agento11y.exe\r"},
		{name: "trailing backslash", exe: `C:\Program Files\agento11y\agento11y.exe\`},
		{name: "relative name", exe: `agento11y.exe`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevExe, prevGOOS := Executable, goos
			t.Cleanup(func() { Executable, goos = prevExe, prevGOOS })
			Executable = func() (string, error) { return tc.exe, nil }
			goos = "windows"

			command, err := HookCommand("cursor hook")
			if err == nil {
				t.Fatalf("HookCommand(%q) = %q, want an error so cmd.exe is not given this path", tc.exe, command)
			}
		})
	}
}

// resolveVibe226Hook returns the executable CPython 3.12.7 shell=True plus
// cmd.exe's default search would run for hookCommand, with cwd as the
// working directory and pathDirs as PATH. files are the paths that exist.
// NoDefaultCurrentDirectoryInExePath is modeled as unset.
func resolveVibe226Hook(hookCommand, cwd string, pathDirs []string, files map[string]bool) (string, error) {
	// Lib/subprocess.py: args = '{} /c "{}"'.format(comspec, args)
	afterSwitch := `"` + hookCommand + `"`
	processed := processCmdCKQuotes(afterSwitch, files)
	token, err := firstCmdToken(processed)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(token, "%\r\n") {
		return "", errCmd("percent or newline survives in the command token")
	}
	found, ok := lookupCmdExecutable(token, cwd, pathDirs, files)
	if !ok {
		return "", errCmd("executable not found: " + token)
	}
	return found, nil
}

type cmdError string

func (e cmdError) Error() string { return string(e) }

func errCmd(text string) error { return cmdError(text) }

// processCmdCKQuotes applies the quote rule cmd.exe documents for /C and
// /K. CPython always wraps the hook command in one pair of quotes and does
// not pass /S. When that leaves exactly two quotes, whitespace, no special
// character, and the quoted text is itself an executable file, quotes stay.
// Otherwise a leading quote is stripped and the last quote is removed.
func processCmdCKQuotes(afterSwitch string, files map[string]bool) string {
	if preserveCmdQuotes(afterSwitch, files) {
		return afterSwitch
	}
	if afterSwitch == "" || afterSwitch[0] != '"' {
		return afterSwitch
	}
	rest := afterSwitch[1:]
	last := strings.LastIndex(rest, `"`)
	if last < 0 {
		return rest
	}
	return rest[:last] + rest[last+1:]
}

func preserveCmdQuotes(afterSwitch string, files map[string]bool) bool {
	if strings.Count(afterSwitch, `"`) != 2 || !strings.HasPrefix(afterSwitch, `"`) || !strings.HasSuffix(afterSwitch, `"`) {
		return false
	}
	inner := afterSwitch[1 : len(afterSwitch)-1]
	if !strings.ContainsAny(inner, " \t") || strings.ContainsAny(inner, "&<>()@^|") {
		return false
	}
	_, ok := files[normWin(inner)]
	return ok
}

// firstCmdToken is the first command word, with quotes removed. A command
// separator outside quotes ends the word, so an unquoted & does not become
// part of the executable path.
func firstCmdToken(line string) (string, error) {
	var b strings.Builder
	inQuote := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch c {
		case '"':
			inQuote = !inQuote
		case ' ', '\t', '&', '|', '<', '>', '^':
			if inQuote {
				b.WriteByte(c)
				continue
			}
			if b.Len() > 0 {
				return b.String(), nil
			}
			if c == ' ' || c == '\t' {
				continue
			}
			return "", errCmd("command starts with a metacharacter")
		default:
			b.WriteByte(c)
		}
	}
	if inQuote {
		return "", errCmd("unbalanced quote")
	}
	if b.Len() == 0 {
		return "", errCmd("empty command")
	}
	return b.String(), nil
}

// lookupCmdExecutable searches the way cmd.exe searches an unqualified name
// when NoDefaultCurrentDirectoryInExePath is unset: the working directory,
// then each PATH entry, and for a name with no extension each PATHEXT
// suffix in order. A token that already contains a slash or a drive prefix
// is a direct path and is not searched.
func lookupCmdExecutable(token, cwd string, pathDirs []string, files map[string]bool) (string, bool) {
	if isDirectPath(token) {
		if _, ok := files[normWin(token)]; ok {
			return token, true
		}
		if hasWinExt(token) {
			return "", false
		}
		for _, ext := range splitPathExt(pathExtDefault) {
			candidate := token + ext
			if _, ok := files[normWin(candidate)]; ok {
				return candidate, true
			}
		}
		return "", false
	}
	dirs := make([]string, 0, 1+len(pathDirs))
	dirs = append(dirs, cwd)
	dirs = append(dirs, pathDirs...)
	for _, dir := range dirs {
		if hasWinExt(token) {
			candidate := winJoin(dir, token)
			if _, ok := files[normWin(candidate)]; ok {
				return candidate, true
			}
			continue
		}
		for _, ext := range splitPathExt(pathExtDefault) {
			candidate := winJoin(dir, token+ext)
			if _, ok := files[normWin(candidate)]; ok {
				return candidate, true
			}
		}
	}
	return "", false
}

func isDirectPath(token string) bool {
	if strings.ContainsAny(token, `\/`) {
		return true
	}
	return len(token) >= 2 && token[1] == ':'
}

func hasWinExt(token string) bool {
	base := token
	if i := strings.LastIndexAny(token, `\/`); i >= 0 {
		base = token[i+1:]
	}
	return strings.Contains(base, ".")
}

func splitPathExt(pathExt string) []string {
	parts := strings.Split(pathExt, ";")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func winJoin(dir, name string) string {
	dir = strings.TrimRight(strings.ReplaceAll(dir, `/`, `\`), `\`)
	return dir + `\` + name
}

func normWin(path string) string {
	return strings.ToLower(strings.ReplaceAll(path, `/`, `\`))
}

func installedDirOf(exe string) string {
	slash := strings.ReplaceAll(exe, `/`, `\`)
	if i := strings.LastIndex(slash, `\`); i >= 0 {
		return slash[:i]
	}
	return ""
}
