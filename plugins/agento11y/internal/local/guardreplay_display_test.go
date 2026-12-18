package local

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/require"
)

func TestReplayDisplayText(t *testing.T) {
	secret := "glc_" + strings.Repeat("a", 24)
	for _, prefix := range []string{"Inspect ", "/workspace/", "tool-"} {
		require.Equal(t, prefix+"[REDACTED:grafana-cloud-token]", replayText(prefix+secret))
	}
	require.Equal(t, "TOKEN=[REDACTED:env-secret-value]", replayText("TOKEN=synthetic"))
	require.NotContains(t, replayText("Review MRN: A1B2C3D4"), "A1B2C3D4")
	require.Equal(t, strings.Repeat("界", 200), replayText(strings.Repeat("界", 201)))

	prefix := strings.Repeat("界", 190)
	require.Equal(t, prefix, replayText(prefix+" "+secret))
	input := json.RawMessage(`{"command":"` + prefix + ` ` + secret + `"}`)
	require.Equal(t, []replaySegment{{Text: prefix}}, replayAttempt(input, true, prefix+" "+secret, 0, 3))
}

func TestReplayDisplayIdentifier(t *testing.T) {
	for _, id := range []string{"session-1", "msg_0123", "pack.git", "5ad44d78-f405-416e-860f-d4fdf6622006"} {
		require.Equal(t, id, replayIdentifier(id))
	}
	for _, id := range []string{
		"", ".", "..", "../session", `a\b`, "a#b", "a%2fb", "a?b", "a b", "a\nb", "a.", "NUL",
		"[REDACTED]", "patient-example-diagnosis", "TOKEN=synthetic", "glc_" + strings.Repeat("x", 24), strings.Repeat("x", 201),
	} {
		require.Empty(t, replayIdentifier(id), "%q", id)
	}
}

func TestReplayDisplayAttemptPrivacy(t *testing.T) {
	const secret = "ghp_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	command := "git push -f " + secret
	input := json.RawMessage(`{"command":"git push -f ghp\u005f` + strings.Repeat("a", 36) + `","authorization":"private","body":"private"}`)
	got := replayAttempt(input, true, command, 0, 11)
	require.Equal(t, []replaySegment{{Text: "git push -f [REDACTED:github-pat]"}}, got)
	require.Empty(t, replayAttempt(input, false, "", 0, 0))
	require.Empty(t, replayAttempt(json.RawMessage(`{"path":"/patient/1234"}`), true, "", 0, 0))

	for _, key := range []string{"file_path", "filePath", "filename", "path", "TargetFile", "AbsolutePath"} {
		args := json.RawMessage(`{"` + key + `":"/repo/` + secret + `/config","contents":"private","token":"private"}`)
		require.Equal(t, []replaySegment{{Text: "/repo/[REDACTED:github-pat]/config"}}, replayAttempt(args, false, "", 0, 0))
	}
	for _, args := range []string{
		`{"body":"private","contents":"private","payload":{"command":"private"},"prompt":"private"}`,
		`{"query":"private","url":"private","content":"private","input":"private"}`,
		`{"authorization":{"path":"private"}}`, `{"command":["private"]}`, `{"cmd":{"text":"private"}}`,
		`{"command":"first","command":"private"}`, `{"command":"first","cmd":"private"}`,
		`{"path":"first","file_path":"private"}`, `{"command":"private"} {}`, `{"command":"private"`,
		`"private"`, `["private"]`, `null`, `{}`, ``,
	} {
		require.Empty(t, replayAttempt(json.RawMessage(args), false, "", 0, 0), args)
		require.Empty(t, replayAttempt(json.RawMessage(args), true, "private", 0, 7), args)
	}
}

func TestReplayDisplayPatchCommand(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	now := time.Now().UTC()
	patch := `{"command":"*** Begin Patch\n*** Update File: .env\n@@\n-SESSION_COOKIE=old-value\n+SESSION_COOKIE=new-value\n*** End Patch"}`
	output := packRequest("apply_patch", patch).Input.Output
	output = append(output, packRequest("exec_command", `{"cmd":"cat .env"}`).Input.Output...)
	writeGen(t, s.storage, "session", "generation", agento11y.Generation{AgentName: "codex", Output: output}, now.Add(-time.Hour).Format(time.RFC3339))
	run := cachedReplay(t, s, now, map[string]guardEdit{packFiles: {Enabled: true}})
	require.Len(t, run.rows, 2)
	for _, row := range run.rows {
		require.Equal(t, packRuleID(packFiles), row.Guard)
		if row.Tool == "apply_patch" {
			require.Empty(t, row.Attempt)
		} else {
			require.Equal(t, []replaySegment{{Text: "cat .env"}}, row.Attempt)
		}
	}
	for _, value := range []string{"old-value", "new-value"} {
		page, err := run.page(value, "", "")
		require.NoError(t, err)
		require.Zero(t, page.Total)
	}
}

func TestReplayDisplayAttemptProjection(t *testing.T) {
	const command = "git -C 界 push -f origin"
	start := strings.Index(command, "push")
	end := start + len("push -f")
	for _, key := range []string{"command", "cmd", "script", "CommandLine"} {
		args := json.RawMessage(`{"` + key + `":"git -C \u754c push -f origin"}`)
		segments := replayAttempt(args, true, command, start, end)
		data, err := json.Marshal(segments)
		require.NoError(t, err)
		require.JSONEq(t, `[{"text":"git -C 界 "},{"text":"push -f","match":true},{"text":" origin"}]`, string(data))
		require.Equal(t, []replaySegment{{Text: command, Match: true}}, replayAttempt(args, true, command, 0, len(command)))
	}

	long := command + strings.Repeat("x", 200)
	args := json.RawMessage(`{"cmd":"` + long + `"}`)
	require.Equal(t, []replaySegment{{Text: string([]rune(long)[:200])}}, replayAttempt(args, true, long, start, end))

	for _, tc := range []struct {
		name, raw, subject string
		start, end         int
	}{
		{"no match", command, "", 0, 3},
		{"unquoted", `git push "-f"`, "git push -f", 0, 11},
		{"split", "echo ok && git push -f", "git push -f", 0, 11},
		{"nested", `sh -c 'git push -f'`, "git push -f", 0, 11},
		{"trimmed", " git push -f", "git push -f", 0, 11},
		{"pre-masked", "echo [REDACTED]", "echo [REDACTED]", 0, 4},
		{"rewritten", "echo [rewritten]", "echo [rewritten]", 0, 4},
		{"negative", command, command, -1, 3},
		{"empty", command, command, 3, 3},
		{"reversed", command, command, 4, 3},
		{"past end", command, command, 0, len(command) + 1},
		{"inside rune at start", command, command, 8, end},
		{"inside rune at end", command, command, 0, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := json.Marshal(map[string]string{"command": tc.raw})
			require.NoError(t, err)
			require.Equal(t, []replaySegment{{Text: strings.TrimSpace(tc.raw)}}, replayAttempt(args, true, tc.subject, tc.start, tc.end))
		})
	}
}
