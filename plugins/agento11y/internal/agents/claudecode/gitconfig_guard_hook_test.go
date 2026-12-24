package claudecode

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/stretchr/testify/require"
)

// TestPreToolUse_GitConfigBlockedCommand follows Claude Code's PreToolUse
// hook into the local guard. The stock destructive pack is on. A git alias
// whose shell text is a forced recursive delete must be blocked on stdout
// before that delete runs.
func TestPreToolUse_GitConfigBlockedCommand(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	dir := t.TempDir()
	storage, err := local.NewStorage(filepath.Join(dir, "data"))
	require.NoError(t, err)
	configPath := filepath.Join(dir, "config.env")
	srv := local.NewServer(storage, log.New(io.Discard, "", 0), configPath)
	enable := httptest.NewRequest(http.MethodPut, "/api/v1/guards", strings.NewReader(`{"packs":{"destructive":true,"git":true,"permissions":true,"disk":true}}`))
	enable.Host = "127.0.0.1:8765"
	enable.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, enable)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	hookSrv := httptest.NewServer(srv)
	t.Cleanup(hookSrv.Close)
	t.Setenv("AGENTO11Y_ENDPOINT", hookSrv.URL)
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")

	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	victim := filepath.Join(root, "victim")
	require.NoError(t, os.MkdirAll(repo, 0o755))
	require.NoError(t, os.MkdirAll(victim, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(victim, "keep.txt"), []byte("keep\n"), 0o644))
	command := "git -c alias.x='!rm -rf " + victim + "' x"

	body, err := json.Marshal(map[string]any{
		"hook_event_name": "PreToolUse",
		"session_id":      "git-config-guard",
		"transcript_path": filepath.Join(root, "transcript.jsonl"),
		"cwd":             repo,
		"tool_name":       "Bash",
		"tool_use_id":     "tu_git",
		"tool_input":      map[string]string{"command": command},
	})
	require.NoError(t, err)

	var stdout bytes.Buffer
	err = Hook(context.Background(), bytes.NewReader(body), &stdout, log.New(io.Discard, "", 0))
	require.NoError(t, err)
	if !strings.Contains(stdout.String(), `"permissionDecision":"deny"`) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "bash", "-c", command)
		cmd.Dir = repo
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + root,
			"TMPDIR=" + os.TempDir(),
			"GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_TERMINAL_PROMPT=0",
		}
		_, _ = cmd.CombinedOutput()
		_, statErr := os.Stat(filepath.Join(victim, "keep.txt"))
		t.Fatalf("PreToolUse allowed the tool call (victim file present: %v)\nstdout: %s", statErr == nil, stdout.String())
	}
	_, err = os.Stat(filepath.Join(victim, "keep.txt"))
	require.NoError(t, err)
}
