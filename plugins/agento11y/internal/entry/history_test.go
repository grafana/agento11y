package entry

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/opencode/sessiondb/sessiondbtest"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/grafana/agento11y/plugins/agento11y/internal/login"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
	collectortrace "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

// historyFixedNow pins the clock so the 90-day default boundary is checkable.
var historyFixedNow = time.Date(2026, 4, 10, 12, 0, 0, 0, time.UTC)

func withHistoryNow(t *testing.T) {
	t.Helper()
	prev := historyNow
	t.Cleanup(func() { historyNow = prev })
	historyNow = func() time.Time { return historyFixedNow }
}

// writeClaudeHistory writes a Claude transcript whose last activity is `age`
// before the pinned clock, and points CLAUDE_CONFIG_DIR at its root.
func writeClaudeHistory(t *testing.T, sessionID string, age time.Duration) string {
	t.Helper()
	configDir := t.TempDir()
	last := historyFixedNow.Add(-age)
	line := func(fields map[string]any) string {
		data, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(data) + "\n"
	}
	body := line(map[string]any{
		"type": "user", "sessionId": sessionID, "cwd": "/work/repo",
		"timestamp": last.Add(-time.Minute).Format(time.RFC3339),
		"message":   map[string]any{"role": "user", "content": "explain the build"},
	}) + line(map[string]any{
		"type": "assistant", "sessionId": sessionID, "cwd": "/work/repo",
		"timestamp": last.Format(time.RFC3339), "requestId": "req-1",
		"message": map[string]any{
			"model": "claude-sonnet-4-20250514", "stop_reason": "end_turn",
			"usage":   map[string]any{"input_tokens": 10, "output_tokens": 5},
			"content": []map[string]any{{"type": "text", "text": "It compiles."}},
		},
	})

	path := filepath.Join(configDir, "projects", "-work-repo", sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, last, last); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	return path
}

// runHistory drives the CLI with a non-terminal stdin and returns its streams
// plus the exit code, if any.
func runHistory(t *testing.T, args ...string) (stdout, stderr string, code *int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = withExit(t, func() {
		run(args, strings.NewReader(""), &out, &errOut)
	})
	return out.String(), errOut.String(), code
}

func TestHistoryUsageComesFromTheRegistry(t *testing.T) {
	// Every registered agent must appear in usage, so a new importer needs no
	// edit in this package.
	var out bytes.Buffer
	printHelp("history import", &out)
	for _, spec := range history.Specs() {
		if !strings.Contains(out.String(), string(spec.ID)) || !strings.Contains(out.String(), spec.DisplayName) {
			t.Errorf("help has no row for %q: %s", spec.ID, out.String())
		}
	}
	if len(history.Specs()) == 0 {
		t.Fatal("no importers registered; the registry-derived usage test proves nothing")
	}
}

func TestHistoryArgumentValidation(t *testing.T) {
	tests := []struct {
		name       string
		args       []string
		wantExit   int
		wantStderr string
	}{
		{
			name:       "unknown verb",
			args:       []string{"history", "export"},
			wantExit:   2,
			wantStderr: `unknown history verb "export"`,
		},
		{
			name:       "unknown agent",
			args:       []string{"history", "import", "aider"},
			wantExit:   2,
			wantStderr: `unknown history agent "aider"`,
		},
		{
			name:       "extra argument",
			args:       []string{"history", "import", "claude-code", "codex"},
			wantExit:   2,
			wantStderr: `unexpected argument "codex"`,
		},
		{
			name:       "invalid since",
			args:       []string{"history", "import", "claude-code", "--since", "last tuesday", "--dry-run"},
			wantExit:   2,
			wantStderr: "invalid --since",
		},
		{
			name:       "invalid until",
			args:       []string{"history", "import", "claude-code", "--until", "soon", "--dry-run"},
			wantExit:   2,
			wantStderr: "invalid --until",
		},
		{
			name:       "until before since",
			args:       []string{"history", "import", "claude-code", "--since", "30d", "--until", "60d", "--dry-run"},
			wantExit:   2,
			wantStderr: "is before --since",
		},
		{
			name:       "negative max-sessions",
			args:       []string{"history", "import", "claude-code", "--max-sessions", "-1", "--dry-run"},
			wantExit:   2,
			wantStderr: "cannot be negative",
		},
		{
			name:       "unknown flag",
			args:       []string{"history", "import", "claude-code", "--nope"},
			wantExit:   2,
			wantStderr: "flag provided but not defined",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

			var out, errOut bytes.Buffer
			code := withExit(t, func() {
				runHistoryCommand(tt.args[1:], strings.NewReader(""), &out, &errOut)
			})
			stderr := errOut.String()
			if code == nil || *code != tt.wantExit {
				t.Fatalf("exit = %v, want %d (stderr=%q)", code, tt.wantExit, stderr)
			}
			if !strings.Contains(stderr, tt.wantStderr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr, tt.wantStderr)
			}
			if out.Len() != 0 || !strings.Contains(stderr, "usage: agento11y history") ||
				!strings.Contains(stderr, "--help` for help.") || strings.Count(stderr, "\n") != 3 {
				t.Fatalf("want compact usage error only: stdout=%q stderr=%q", out.String(), stderr)
			}
		})
	}
}

func TestHistoryHelp(t *testing.T) {
	for _, args := range [][]string{
		nil, {"--help"}, {"-h"},
		{"import", "--help"}, {"import", "-h"},
		{"import", "claude-code", "--help"}, {"import", "claude", "-h"},
		{"import", "claude-code", "--since", "invalid", "--help"},
	} {
		for _, direct := range []bool{false, true} {
			name := strings.Join(args, "_")
			if direct {
				name += "/direct"
			}
			t.Run(name, func(t *testing.T) {
				isolateDotenvHome(t)
				writeHistoryConfig(t, "AGENTO11Y_AUTH_TOKEN=must-not-load\n")
				prev := historyNow
				t.Cleanup(func() { historyNow = prev })
				historyNow = func() time.Time { panic("help reached history execution") }
				var out, errOut bytes.Buffer
				code := withExit(t, func() {
					if direct {
						runHistoryCommand(args, historyUnreadableInput{}, &out, &errOut)
					} else {
						run(append([]string{"history"}, args...), historyUnreadableInput{}, &out, &errOut)
					}
				})
				if code != nil && *code != 0 || errOut.Len() != 0 || !strings.Contains(out.String(), "Usage:") {
					t.Fatalf("exit=%v stdout=%q stderr=%q", code, out.String(), errOut.String())
				}
				if os.Getenv("AGENTO11Y_AUTH_TOKEN") != "" {
					t.Fatal("help loaded configuration")
				}
				if len(args) > 0 && args[0] == "import" && !strings.Contains(out.String(), "--source") {
					t.Fatal("import help is missing owning flags")
				}
			})
		}
	}
}

type historyUnreadableInput struct{}

func (historyUnreadableInput) Read([]byte) (int, error) { panic("help read stdin") }

func TestHistoryHelpRespectsParserBoundaries(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"claude-code", "--workspace", "--help", "--dry-run"}, 0},
		{[]string{"claude-code", "--source", "-h", "--dry-run"}, 0},
		{[]string{"claude-code", "--", "--help"}, 2},
		{[]string{"claude-code", "extra", "--help"}, 2},
		{[]string{"claude-code", "--unknown", "--help"}, 2},
		{[]string{"--dry-run", "claude-code", "--help"}, 2},
	} {
		t.Run(strings.Join(tc.args, "_"), func(t *testing.T) {
			isolateDotenvHome(t)
			t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
			var out, errOut bytes.Buffer
			code := withExit(t, func() {
				runHistoryImport(tc.args, strings.NewReader(""), &out, &errOut)
			})
			got := 0
			if code != nil {
				got = *code
			}
			if got != tc.code || strings.Contains(out.String(), "Usage:") {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errOut.String())
			}
			if tc.code == 0 && !strings.Contains(out.String(), "Dry run:") {
				t.Fatal("flag value was treated as help")
			}
		})
	}
}

func TestHistoryHelpFlagsAreFreshAndSilent(t *testing.T) {
	isolateDotenvHome(t)
	fs, opts := newHistoryImportFlags()
	if err := fs.Parse([]string{"--source", "first", "--source", "second", "--since", "30d", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if len(opts.sources) != 2 || opts.since != "30d" || !opts.dryRun {
		t.Fatalf("owning options = %+v", opts)
	}
	fresh := historyHelpFlags()
	if fresh == fs || fresh.Output() != io.Discard || fresh.Lookup("source").Value.String() != "" || fresh.Lookup("dry-run").Value.String() != "false" {
		t.Fatal("help flags reused state or output")
	}
	fs.VisitAll(func(f *flag.Flag) {
		other := fresh.Lookup(f.Name)
		if other == nil || other.DefValue != f.DefValue || other.Usage != f.Usage {
			t.Errorf("help flag differs from execution: %s", f.Name)
		}
	})
	var out bytes.Buffer
	fresh.SetOutput(&out)
	fresh.Usage()
	if err := fresh.Parse([]string{"--help"}); !errors.Is(err, flag.ErrHelp) || out.Len() != 0 {
		t.Fatalf("help parse: err=%v output=%q", err, out.String())
	}
}

// TestHistoryResolvesAliases covers a registered alias on the command line.
// The plan still reports the canonical name, so an alias is an input spelling
// rather than a second identity.
func TestHistoryResolvesAliases(t *testing.T) {
	spec, ok := history.Spec(history.AgentClaudeCode)
	if !ok || len(spec.Aliases) == 0 {
		t.Skip("claude-code has no registered alias")
	}
	for _, alias := range append(spec.Aliases, strings.ToUpper(spec.Aliases[0])) {
		t.Run(alias, func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			writeClaudeHistory(t, "sess-recent", 24*time.Hour)

			stdout, stderr, code := runHistory(t, "history", "import", alias, "--dry-run")
			if code != nil {
				t.Fatalf("exit = %d for alias %q (stderr=%q)", *code, alias, stderr)
			}
			if !strings.Contains(stdout, spec.DisplayName) {
				t.Fatalf("stdout = %q, want the canonical %q", stdout, spec.DisplayName)
			}
			if !strings.Contains(stdout, "planned: 1 sessions") {
				t.Fatalf("stdout = %q, want the alias to reach the claude-code importer", stdout)
			}
		})
	}
}

func TestHistoryUnknownAgentListsTheRegisteredOnes(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	_, stderr, _ := runHistory(t, "history", "import", "aider")
	for _, spec := range history.Specs() {
		if !strings.Contains(stderr, string(spec.ID)) {
			t.Errorf("stderr does not list %q: %s", spec.ID, stderr)
		}
	}
}

// --missed leaves out the sessions the local store already holds, so the plan
// covers only what live capture missed.
func TestHistoryMissedSkipsCapturedSessions(t *testing.T) {
	for _, agent := range []string{"claude-code", "auto"} {
		t.Run(agent, func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			missed := writeClaudeHistory(t, "sess-missed", 24*time.Hour)
			body, err := os.ReadFile(missed)
			if err != nil {
				t.Fatal(err)
			}
			live := filepath.Join(filepath.Dir(missed), "sess-live.jsonl")
			if err := os.WriteFile(live, bytes.ReplaceAll(body, []byte("sess-missed"), []byte("sess-live")), 0o600); err != nil {
				t.Fatal(err)
			}
			last := historyFixedNow.Add(-24 * time.Hour)
			if err := os.Chtimes(live, last, last); err != nil {
				t.Fatal(err)
			}
			prev := historyLocalCaptured
			t.Cleanup(func() { historyLocalCaptured = prev })
			historyLocalCaptured = func() func(string) bool {
				return func(id string) bool { return id == "sess-live" }
			}
			forbidHistoryConnections(t)

			stdout, stderr, code := runHistory(t, "history", "import", agent, "--missed", "--all", "--yes", "--dry-run")
			if code != nil {
				t.Fatalf("exit = %d, want no exit (stderr=%q)", *code, stderr)
			}
			for _, want := range []string{"planned: 1 sessions, 1 turns", "captured"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("stdout = %q, want it to contain %q", stdout, want)
				}
			}
		})
	}
}

func TestHistoryMissedRejectsNoLocal(t *testing.T) {
	isolateDotenvHome(t)
	_, stderr, code := runHistory(t, "history", "import", "claude-code", "--missed", "--no-local", "--dry-run")
	if code == nil || *code != 2 {
		t.Fatalf("exit = %v, want 2", code)
	}
	if want := "--missed checks the local store"; !strings.Contains(stderr, want) {
		t.Errorf("stderr = %q, want %q", stderr, want)
	}
}

func TestHistoryDryRunReportsThePlan(t *testing.T) {
	for _, agent := range []string{"claude-code", "auto"} {
		for _, protocol := range []string{"", "otel", "http", "unsupported"} {
			t.Run(agent+"/"+protocol, func(t *testing.T) {
				withHistoryNow(t)
				isolateDotenvHome(t)
				writeClaudeHistory(t, "sess-recent", 24*time.Hour)
				t.Setenv("AGENTO11Y_PROTOCOL", protocol)
				t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "invalid-supplied-collector")
				withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
					t.Fatal("dry run must not prompt for a destination")
					return login.Result{}, nil
				})
				forbidHistoryConnections(t)
				stdout, stderr, code := runHistory(t, "history", "import", agent, "--local", "--all", "--yes", "--dry-run")
				if code != nil {
					t.Fatalf("exit = %d, want no exit (stderr=%q)", *code, stderr)
				}
				for _, want := range []string{
					"Claude Code history since",
					"planned: 1 sessions, 1 turns",
					"Dry run: nothing was decoded, exported, or stored.",
				} {
					if !strings.Contains(stdout, want) {
						t.Errorf("stdout = %q, want it to contain %q", stdout, want)
					}
				}
			})
		}
	}
}

func TestHistoryOpenCodeLayouts(t *testing.T) {
	for _, tt := range []struct {
		name       string
		opts       []sessiondbtest.Option
		legacy     bool
		v2         bool
		marker     string
		claimed    bool
		wantTurns  int
		wantReason string
	}{
		{name: "v1", legacy: true, wantTurns: 1},
		{
			name: "v1 with incidental session_message", legacy: true, wantTurns: 1,
			opts: []sessiondbtest.Option{sessiondbtest.WithSessionMessage()},
		},
		{
			name: "native v2 without migration marker or events", v2: true, wantTurns: 1,
			opts: []sessiondbtest.Option{sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2()},
		},
		{
			name: "completed mixed uses only v2", legacy: true, v2: true, wantTurns: 1,
			opts:   []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			marker: `{"phase":"completed"}`,
		},
		{
			name: "completed mixed never restores deleted v2 sessions", legacy: true,
			opts:   []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			marker: `{"phase":"completed"}`,
		},
		{
			name: "old durable claim", v2: true, claimed: true,
			opts: []sessiondbtest.Option{sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2()},
		},
		{
			name: "mixed migration in progress", legacy: true, v2: true,
			opts:       []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			marker:     `{"phase":"sessions","cursor":"secret-migration-cursor"}`,
			wantReason: "v1-v2 migration is in progress",
		},
		{
			name: "native layout with migration in progress", v2: true,
			opts:   []sessiondbtest.Option{sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			marker: `{"phase":"sessions"}`, wantReason: "v1-v2 migration is in progress",
		},
		{
			name: "mixed without migration table", legacy: true, v2: true,
			opts:       []sessiondbtest.Option{sessiondbtest.WithSessionV2()},
			wantReason: "legacy session rows require a completed v1-v2 migration",
		},
		{
			name: "mixed without migration marker", legacy: true, v2: true,
			opts:       []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			wantReason: "legacy session rows require a completed v1-v2 migration",
		},
		{
			name: "mixed with invalid migration state", legacy: true, v2: true,
			opts:       []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			marker:     `{"phase":"secret-migration-state"`,
			wantReason: "legacy session rows require a completed v1-v2 migration",
		},
		{
			name: "incomplete v2 never falls back to v1", legacy: true, v2: true,
			opts:       []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithoutColumn("session_v2", "time_suspended")},
			wantReason: "table session_v2 is missing column time_suspended",
		},
		{
			name:       "unsupported preview layout",
			opts:       []sessiondbtest.Option{sessiondbtest.WithoutV1(), sessiondbtest.WithSessionMessage()},
			wantReason: "missing OpenCode v1",
		},
	} {
		for _, dryRun := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/dry-run=%t", tt.name, dryRun), func(t *testing.T) {
				withHistoryNow(t)
				isolateDotenvHome(t)
				t.Setenv("XDG_DATA_HOME", t.TempDir())
				db := sessiondbtest.New(t, tt.opts...)
				t.Setenv("OPENCODE_DB", db.Path)
				created := historyFixedNow.Add(-25 * time.Hour).UnixMilli()
				updated := historyFixedNow.Add(-24 * time.Hour).UnixMilli()
				if tt.legacy {
					db.AddSession("legacy", "", "secret-legacy-title", "/work/repo", created, updated)
					db.AddMessage("legacy-assistant", "legacy", created, updated,
						fmt.Sprintf(`{"role":"assistant","time":{"created":%d,"completed":%d}}`, created, updated))
					db.AddPart("legacy-text", "legacy-assistant", "legacy", created, updated,
						`{"type":"text","text":"secret-legacy-output"}`)
				}
				if tt.v2 {
					db.AddSessionV2("current", "secret-v2-title", "/work/repo", created, updated)
					db.AddV2Message("current-user", "current", "user", 1, created, created,
						`{"text":"secret-user-prompt","metadata":{"private":"secret-user-metadata"}}`)
					db.AddV2Message("current-assistant", "current", "assistant", 3, created, updated,
						fmt.Sprintf(`{"model":{"id":"test-model","providerID":"test-provider"},"time":{"created":%d,"completed":%d},"content":[{"type":"text","text":"secret-assistant-output"},{"type":"reasoning","text":"secret-reasoning"},{"type":"tool","id":"call","name":"read","state":{"status":"completed","input":{"path":"secret-tool-argument"},"content":[{"type":"text","text":"secret-tool-result"}]}}],"metadata":{"private":"secret-assistant-metadata"},"providerState":{"private":"secret-provider-state"}}`, created, updated))
					if tt.claimed {
						db.SetV2Claim("current", &created)
					}
				}
				if tt.marker != "" {
					db.SetMigrationState(tt.marker)
				}

				exported := 0
				if dryRun || tt.wantTurns == 0 {
					prevLocal, prevExporter := historyEnsureLocal, historyNewExporter
					t.Cleanup(func() { historyEnsureLocal, historyNewExporter = prevLocal, prevExporter })
					historyEnsureLocal = func(context.Context) (string, error) {
						t.Fatal("dry run or empty plan started a local receiver")
						return "", errors.New("unexpected receiver")
					}
					historyNewExporter = func(context.Context, history.Target, *log.Logger) (history.TurnExporter, func(context.Context) error, error) {
						t.Fatal("dry run or empty plan constructed an exporter")
						return nil, nil, errors.New("unexpected exporter")
					}
				} else {
					withStubHistoryExporter(t, &exported)
				}
				withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
					t.Fatal("local import or dry run started login")
					return login.Result{}, nil
				})

				args := []string{"history", "import", "opencode", "--local", "--all", "--yes"}
				if dryRun {
					args = append(args, "--dry-run")
				}
				stdout, stderr, code := runHistory(t, args...)
				if code != nil {
					t.Fatalf("exit = %d, stdout=%q stderr=%q", *code, stdout, stderr)
				}
				if want := fmt.Sprintf("planned: %d sessions, %d turns", tt.wantTurns, tt.wantTurns); !strings.Contains(stdout, want) {
					t.Fatalf("stdout = %q, want %q", stdout, want)
				}
				if strings.Contains(stdout+stderr, "secret-") {
					t.Fatal("CLI output contains source content")
				}
				if tt.wantReason != "" {
					for _, want := range []string{"warning:", db.Path, tt.wantReason, "no sessions were read"} {
						if !strings.Contains(stdout+stderr, want) {
							t.Errorf("output = %q, want diagnostic %q", stdout+stderr, want)
						}
					}
				} else if strings.Contains(stdout+stderr, "warning:") {
					t.Fatalf("supported layout produced a warning: %s%s", stdout, stderr)
				}
				if tt.claimed && !strings.Contains(stdout, "active") {
					t.Fatalf("old execution claim was not reported as active: %s", stdout)
				}
				if dryRun || tt.wantTurns == 0 {
					if exported != 0 {
						t.Fatalf("exported = %d, want 0", exported)
					}
					if _, err := os.Stat(filepath.Join(xdg.AppStateRoot(), "history")); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("dry run or empty plan created history state: %v", err)
					}
					if dryRun && !strings.Contains(stdout, "Dry run: nothing was decoded, exported, or stored.") {
						t.Fatalf("dry-run guarantee missing: %s", stdout)
					}
					return
				}
				if exported != tt.wantTurns || !strings.Contains(stdout, "Imported 1 turns from 1 sessions") {
					t.Fatalf("exported = %d, stdout=%q stderr=%q", exported, stdout, stderr)
				}
				stdout, stderr, code = runHistory(t, args...)
				if code != nil || exported != tt.wantTurns || !strings.Contains(stdout, "1 already imported, 0 failed") {
					t.Fatalf("rerun exit=%v exported=%d stdout=%q stderr=%q", code, exported, stdout, stderr)
				}
			})
		}
	}
}

func TestHistoryOpenCodeSelectedSourceChanges(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*testing.T, *sessiondbtest.Builder)
		reason string
	}{
		{
			name: "migration starts",
			change: func(_ *testing.T, db *sessiondbtest.Builder) {
				db.SetMigrationState(`{"phase":"sessions","cursor":"secret-migration-cursor"}`)
			},
			reason: "v1-v2 migration is in progress",
		},
		{
			name: "schema becomes unsupported",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				if _, err := db.DB.Exec(`alter table session_message drop column seq`); err != nil {
					t.Fatal(err)
				}
			},
			reason: "table session_message is missing column seq",
		},
		{
			name: "session becomes claimed",
			change: func(_ *testing.T, db *sessiondbtest.Builder) {
				claim := historyFixedNow.UnixMilli()
				db.SetV2Claim("current", &claim)
			},
			reason: "session has an unresolved execution claim",
		},
		{
			name: "session is deleted",
			change: func(t *testing.T, db *sessiondbtest.Builder) {
				if _, err := db.DB.Exec(`delete from session_v2 where id = 'current'`); err != nil {
					t.Fatal(err)
				}
			},
			reason: "session no longer exists",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			db := sessiondbtest.New(t, sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState())
			t.Setenv("OPENCODE_DB", db.Path)
			at := historyFixedNow.Add(-24 * time.Hour).UnixMilli()
			db.AddSessionV2("current", "secret-v2-title", "/work/repo", at, at)
			db.AddV2Message("assistant", "current", "assistant", 1, at, at,
				fmt.Sprintf(`{"time":{"created":%d,"completed":%d},"content":[{"type":"text","text":"secret-assistant-output"}]}`, at, at))
			exported := 0
			withStubHistoryExporter(t, &exported)
			prevSelect := historySelect
			t.Cleanup(func() { historySelect = prevSelect })
			historySelect = func(sessions []history.SessionPreview) ([]history.SessionPreview, error) {
				if len(sessions) != 1 || sessions[0].SessionID != "current" {
					t.Fatalf("offered sessions = %+v, want current", sessions)
				}
				tt.change(t, db)
				return sessions, nil
			}

			var stdout, stderr bytes.Buffer
			err := historyImport(historyImportOptions{
				Agent: history.AgentOpenCode, Local: true, Yes: true,
				Since: historyFixedNow.Add(-history.DefaultSinceWindow),
			}, true, &stdout, &stderr)
			if err == nil || exported != 0 || !strings.Contains(stdout.String(), "1 failed") {
				t.Fatalf("import error=%v exported=%d stdout=%q stderr=%q", err, exported, stdout.String(), stderr.String())
			}
			for _, want := range []string{"warning:", "current", db.Path, tt.reason} {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr = %q, want %q", stderr.String(), want)
				}
			}
			if strings.Contains(stdout.String()+stderr.String()+err.Error(), "secret-") {
				t.Fatal("changed-source diagnostic contains source content")
			}
		})
	}
}

func TestHistoryAutoDryRunDiscoversEveryRegisteredAgent(t *testing.T) {
	// No agent and auto are the same command.
	for _, args := range [][]string{
		{"history", "import", "auto", "--dry-run"},
		{"history", "import", "--dry-run"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			withHistoryNow(t)
			writeClaudeHistory(t, "sess-recent", 24*time.Hour)

			stdout, stderr, code := runHistory(t, args...)
			if code != nil {
				t.Fatalf("exit = %d, stderr=%s", *code, stderr)
			}
			if !strings.Contains(stdout, "Claude Code history") || !strings.Contains(stdout, "planned: 1 sessions") {
				t.Fatalf("plan did not include discovered Claude history:\n%s", stdout)
			}
			// An agent with nothing found is named once in a shared line
			// rather than given a heading of its own.
			var empty string
			for line := range strings.SplitSeq(stdout, "\n") {
				if _, names, ok := strings.Cut(line, "No history found: "); ok {
					empty = names
				}
			}
			for _, spec := range history.Specs() {
				heading := strings.Contains(stdout, spec.DisplayName+" history")
				listed := slices.Contains(strings.Split(empty, ", "), spec.DisplayName)
				if heading == listed {
					t.Errorf("%s: heading=%t, in the no-history line=%t; want exactly one:\n%s", spec.DisplayName, heading, listed, stdout)
				}
			}
			if !strings.Contains(stdout, "Dry run: nothing was decoded, exported, or stored.") {
				t.Fatalf("dry run did not state its safety guarantee:\n%s", stdout)
			}
		})
	}
}

func TestHistoryAutoImportsSelectedAgentPlans(t *testing.T) {
	withHistoryNow(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)
	var exported int
	withStubHistoryExporter(t, &exported)

	stdout, stderr, code := runHistory(t, "history", "import", "--local", "--all", "--yes")
	if code != nil {
		t.Fatalf("exit = %d, stderr=%s", *code, stderr)
	}
	if exported != 1 {
		t.Fatalf("exported = %d, want 1", exported)
	}
	if !strings.Contains(stdout, "Imported 1 turns from 1 sessions") {
		t.Fatalf("auto import summary missing:\n%s", stdout)
	}
}

// writeCodexHistory writes a one-turn Codex rollout whose last activity is age
// before the pinned clock, under the isolated HOME.
func writeCodexHistory(t *testing.T, sessionID string, age time.Duration) {
	t.Helper()
	last := historyFixedNow.Add(-age).UTC()
	record := func(at time.Time, typ string, payload map[string]any) string {
		data, err := json.Marshal(map[string]any{"timestamp": at.Format(time.RFC3339), "type": typ, "payload": payload})
		if err != nil {
			t.Fatal(err)
		}
		return string(data) + "\n"
	}
	start := last.Add(-time.Minute)
	body := record(start, "session_meta", map[string]any{"id": sessionID, "cwd": "/work/repo"}) +
		record(start, "turn_context", map[string]any{"turn_id": "turn-1", "cwd": "/work/repo", "model": "gpt-5.5"}) +
		record(start.Add(time.Second), "event_msg", map[string]any{"type": "user_message", "message": "run the tests"}) +
		record(last, "response_item", map[string]any{
			"type": "message", "role": "assistant",
			"content": []map[string]any{{"type": "output_text", "text": "The tests pass."}},
		}) +
		record(last, "event_msg", map[string]any{
			"type": "token_count",
			"info": map[string]any{
				"total_token_usage": map[string]any{"input_tokens": 100, "output_tokens": 20, "total_tokens": 120},
				"last_token_usage":  map[string]any{"input_tokens": 100, "output_tokens": 20, "total_tokens": 120},
			},
		})
	path := filepath.Join(os.Getenv("HOME"), ".codex", "sessions", last.Format("2006"), last.Format("01"), last.Format("02"),
		"rollout-"+last.Format("2006-01-02T15-04-05")+"-"+sessionID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, last, last); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryImportWithoutAnAgentImportsEveryAgent(t *testing.T) {
	isolateDotenvHome(t)
	withHistoryNow(t)
	writeClaudeHistory(t, "sess-claude", 24*time.Hour)
	writeCodexHistory(t, "sess-codex", 48*time.Hour)
	var exported int
	withStubHistoryExporter(t, &exported)

	stdout, stderr, code := runHistory(t, "history", "import", "--local", "--all", "--yes")
	if code != nil {
		t.Fatalf("exit = %d, stderr=%s", *code, stderr)
	}
	if exported != 2 {
		t.Fatalf("exported = %d, want one turn from each agent", exported)
	}
	for _, want := range []string{
		"  Claude Code: 1 turns from 1 sessions (0 already imported, 0 failed)",
		"  Codex: 1 turns from 1 sessions (0 already imported, 0 failed)",
		"Imported 2 turns from 2 sessions (0 already imported, 0 failed).",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("summary is missing %q:\n%s", want, stdout)
		}
	}
}

func TestHistoryEmptyPlanSkipsSetup(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		t.Fatal("an empty import plan must not start setup")
		return login.Result{}, nil
	})

	var stdout, stderr bytes.Buffer
	err := historyImport(historyImportOptions{
		Agent: history.AgentClaudeCode,
		Since: historyFixedNow.Add(-history.DefaultSinceWindow),
	}, true, &stdout, &stderr)
	if err != nil {
		t.Fatalf("historyImport: %v", err)
	}
	if !strings.Contains(stdout.String(), "planned: 0 sessions") {
		t.Fatalf("stdout = %q, want an empty plan", stdout.String())
	}
}

func TestHistoryResolveDestination(t *testing.T) {
	setupErr := errors.New("broken login")
	tests := []struct {
		name            string
		opts            historyImportOptions
		localEnv        string
		localEnvKey     string
		endpoint        string
		credentials     bool
		protocol        string
		protocolKey     string
		optIn           string
		collector       string
		tenantOnly      bool
		interactive     bool
		loginResult     login.Result
		loginErr        error
		wantLocal       bool
		wantLocalEnvKey string
		wantLoginCalls  int
		wantOfferLocal  bool
		wantKeepLocal   bool
		wantErr         string
	}{
		{
			name:        "no-local beats local flag and environment",
			protocol:    "http",
			opts:        historyImportOptions{Local: true, NoLocal: true},
			localEnv:    "true",
			credentials: true,
			interactive: true,
		},
		{
			name:        "local flag needs no setup",
			opts:        historyImportOptions{Local: true},
			interactive: true,
			wantLocal:   true,
		},
		{
			name:            "local environment enables local destination",
			localEnv:        "true",
			localEnvKey:     envconfig.LegacyKey("LOCAL"),
			interactive:     true,
			wantLocal:       true,
			wantLocalEnvKey: envconfig.LegacyKey("LOCAL"),
		},
		{
			name:        "saved HTTP credentials select Cloud",
			protocol:    "http",
			credentials: true,
			interactive: true,
		},
		{
			name:        "implicit OTel Cloud identity needs no HTTP token or global opt-in",
			endpoint:    "https://127.0.0.1:8765",
			collector:   "http://127.0.0.1:4318",
			tenantOnly:  true,
			interactive: true,
		},
		{
			name:           "OTel missing ledger identity starts setup",
			protocol:       "otel",
			collector:      "http://127.0.0.1:4318",
			interactive:    true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:        "explicit OTel without opt-in needs no setup when ready",
			protocol:    "otel",
			endpoint:    "https://agento11y.example.com",
			tenantOnly:  true,
			collector:   "http://127.0.0.1:4318",
			interactive: true,
		},
		{
			name:           "OTel without collector starts setup",
			protocol:       "otel",
			interactive:    true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:           "existing API-only config starts implicit OTel setup",
			credentials:    true,
			interactive:    true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:           "existing API-only config starts explicit OTel setup",
			credentials:    true,
			protocol:       "otel",
			interactive:    true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:        "malformed supplied collector rejected before setup",
			collector:   "not-a-url",
			interactive: true,
			wantErr:     "OTLP base endpoint",
		},
		{
			name:        "HTTP ignores malformed ambient collector",
			protocol:    "http",
			credentials: true,
			collector:   "not-a-url",
			interactive: true,
		},
		{
			name:        "legacy alias selects HTTP compatibility",
			protocol:    "http",
			protocolKey: "SIGIL_PROTOCOL",
			credentials: true,
			interactive: true,
		},
		{
			name:        "legacy alias selects tokenless OTel",
			protocol:    "otel",
			protocolKey: "SIGIL_PROTOCOL",
			endpoint:    "https://agento11y.example.com",
			tenantOnly:  true,
			collector:   "http://127.0.0.1:4318",
			interactive: true,
		},
		{
			name:        "whitespace selects OTel despite global opt-out",
			protocol:    "  ",
			optIn:       "false",
			endpoint:    "https://agento11y.example.com",
			tenantOnly:  true,
			collector:   "http://127.0.0.1:4318",
			interactive: true,
		},
		{
			name:        "grpc retains HTTP compatibility",
			protocol:    "grpc",
			credentials: true,
			interactive: true,
		},
		{
			name:        "none retains HTTP compatibility",
			protocol:    "none",
			credentials: true,
			interactive: true,
		},
		{
			name:        "invalid protocol does not prompt or fall back",
			protocol:    "unsupported",
			interactive: true,
			wantErr:     "expected http or otel",
		},
		{
			name:        "loopback endpoint needs no setup",
			endpoint:    "http://127.0.0.1:8765",
			interactive: true,
		},
		{
			name:           "Cloud endpoint without credentials starts setup",
			endpoint:       "https://agento11y.example.com",
			interactive:    true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:        "non-interactive import leaves exporter to report missing credentials",
			interactive: false,
		},
		{
			name:           "local login answer selects local destination",
			interactive:    true,
			loginResult:    login.Result{LocalMode: true},
			wantLocal:      true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:           "Cloud login answer selects Cloud destination",
			interactive:    true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:           "no-local starts only Cloud setup and keeps saved local mode",
			opts:           historyImportOptions{Local: true, NoLocal: true},
			localEnv:       "true",
			interactive:    true,
			wantLoginCalls: 1,
			wantKeepLocal:  true,
		},
		{
			name:           "false local value skips the destination question",
			localEnv:       "false",
			interactive:    true,
			wantLoginCalls: 1,
		},
		{
			name:           "invalid local value still offers destination",
			localEnv:       "maybe",
			interactive:    true,
			wantLoginCalls: 1,
			wantOfferLocal: true,
		},
		{
			name:           "aborted setup stops import",
			interactive:    true,
			loginErr:       login.ErrAborted,
			wantLoginCalls: 1,
			wantOfferLocal: true,
			wantErr:        "nothing was imported because setup did not finish; run `agento11y login` or pass --local",
		},
		{
			name:           "login without terminal stops import",
			interactive:    true,
			loginErr:       login.ErrNotInteractive,
			wantLoginCalls: 1,
			wantOfferLocal: true,
			wantErr:        "nothing was imported because setup did not finish; run `agento11y login` or pass --local",
		},
		{
			name:           "refused credentials stop import with recovery paths",
			interactive:    true,
			loginErr:       login.ErrNotVerified,
			wantLoginCalls: 1,
			wantOfferLocal: true,
			wantErr:        "did not accept those credentials; run `agento11y login` to try again, `agento11y login --yes` to save them anyway, or pass --local",
		},
		{
			name:           "other setup failure is wrapped",
			interactive:    true,
			loginErr:       setupErr,
			wantLoginCalls: 1,
			wantOfferLocal: true,
			wantErr:        "setup: broken login",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			isolateDotenvHome(t)
			protocolKey := tt.protocolKey
			if protocolKey == "" {
				protocolKey = "AGENTO11Y_PROTOCOL"
			}
			t.Setenv(protocolKey, tt.protocol)
			t.Setenv("AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES", tt.optIn)
			t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", tt.collector)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			if tt.tenantOnly {
				t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "test-tenant")
			}
			localKey := tt.localEnvKey
			if localKey == "" {
				localKey = envconfig.PreferredKey("LOCAL")
			}
			t.Setenv(localKey, tt.localEnv)
			endpoint := tt.endpoint
			if tt.credentials {
				if endpoint == "" {
					endpoint = "https://agento11y.example.com"
				}
				t.Setenv(envconfig.PreferredKey("AUTH_TENANT_ID"), "tenant")
				t.Setenv(envconfig.PreferredKey("AUTH_TOKEN"), "token")
			}
			if endpoint != "" {
				t.Setenv(envconfig.PreferredKey("ENDPOINT"), endpoint)
			}

			loginCalls := 0
			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				loginCalls++
				wantProtocol := agento11y.GenerationExportProtocolOTel
				if tt.protocol == "http" || tt.protocol == "grpc" || tt.protocol == "none" {
					wantProtocol = agento11y.GenerationExportProtocolHTTP
				}
				if opts.GenerationProtocol != wantProtocol {
					t.Errorf("GenerationProtocol = %q, want %q", opts.GenerationProtocol, wantProtocol)
				}
				if opts.OfferLocal != tt.wantOfferLocal {
					t.Errorf("OfferLocal = %v, want %v", opts.OfferLocal, tt.wantOfferLocal)
				}
				if opts.KeepLocalSetting != tt.wantKeepLocal {
					t.Errorf("KeepLocalSetting = %v, want %v", opts.KeepLocalSetting, tt.wantKeepLocal)
				}
				if opts.OfferLocalDaemon {
					t.Error("history import must not offer the local daemon Cloud preference")
				}
				return tt.loginResult, tt.loginErr
			})

			envLocal := localEnvRequest{on: envconfig.ParseBool(tt.localEnv), key: localKey}
			if tt.localEnv == "" {
				envLocal.key = ""
			}
			opts := tt.opts
			err := historyResolveDestination(context.Background(), &opts, envLocal, tt.interactive, io.Discard, log.New(io.Discard, "", 0))
			if tt.wantErr == "" && err != nil {
				t.Fatalf("historyResolveDestination() error = %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("historyResolveDestination() error = %v, want it to contain %q", err, tt.wantErr)
			}
			if opts.Local != tt.wantLocal {
				t.Errorf("Local = %v, want %v", opts.Local, tt.wantLocal)
			}
			if opts.LocalEnvKey != tt.wantLocalEnvKey {
				t.Errorf("LocalEnvKey = %q, want %q", opts.LocalEnvKey, tt.wantLocalEnvKey)
			}
			if loginCalls != tt.wantLoginCalls {
				t.Errorf("loginRun called %d times, want %d", loginCalls, tt.wantLoginCalls)
			}
		})
	}
}

// TestHistoryDefaultsToNinetyDays pins the default window. An unbounded first
// import would put every turn ever recorded into a linear-scan JSONL store.
func TestHistoryDefaultsToNinetyDays(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-old", 120*24*time.Hour)

	stdout, _, _ := runHistory(t, "history", "import", "claude-code", "--dry-run")
	boundary := historyFixedNow.Add(-history.DefaultSinceWindow).Format(time.RFC3339)
	if !strings.Contains(stdout, boundary) {
		t.Errorf("stdout = %q, want the effective 90-day boundary %s", stdout, boundary)
	}
	if !strings.Contains(stdout, "planned: 0 sessions") {
		t.Errorf("stdout = %q, want a 120-day-old session excluded", stdout)
	}
	if !strings.Contains(stdout, "out_of_range") {
		t.Errorf("stdout = %q, want the skip reason reported", stdout)
	}
}

func TestHistorySinceOverridesTheDefault(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-old", 120*24*time.Hour)

	stdout, _, _ := runHistory(t, "history", "import", "claude-code", "--since", "200d", "--dry-run")
	if !strings.Contains(stdout, "planned: 1 sessions") {
		t.Errorf("stdout = %q, want the older session included by --since 200d", stdout)
	}
}

// TestHistoryNonInteractiveForcesADryRun is the safety rule: without a
// terminal there is no picker and no confirmation, so an import that was not
// explicitly asked for must not run.
func TestHistoryNonInteractiveForcesADryRun(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	exported := 0
	withStubHistoryExporter(t, &exported)

	stdout, stderr, code := runHistory(t, "history", "import", "claude-code", "--local")
	if code != nil {
		t.Fatalf("exit = %d, want no exit (stderr=%q)", *code, stderr)
	}
	if exported != 0 {
		t.Fatalf("exported %d turns, want none without a terminal", exported)
	}
	if !strings.Contains(stderr, "pass --all --yes") {
		t.Errorf("stderr = %q, want it to name the missing flags", stderr)
	}
	if !strings.Contains(stdout, "Dry run") {
		t.Errorf("stdout = %q, want the dry-run plan", stdout)
	}
}

// TestHistoryNonInteractiveWithAllAndYesImports is the other half of the rule.
func TestHistoryNonInteractiveWithAllAndYesImports(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	exported := 0
	withStubHistoryExporter(t, &exported)

	stdout, stderr, code := runHistory(t, "history", "import", "claude-code", "--local", "--all", "--yes")
	if code != nil {
		t.Fatalf("exit = %d, want no exit (stderr=%q)", *code, stderr)
	}
	if exported != 1 {
		t.Fatalf("exported %d turns, want 1", exported)
	}
	if !strings.Contains(stdout, "Imported 1 turns from 1 sessions") {
		t.Errorf("stdout = %q, want the import summary", stdout)
	}
}

func TestHistoryImportUsesLocalModeFromConfigEnv(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)
	writeHistoryConfig(t, "AGENTO11Y_LOCAL=true\n")
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		t.Fatal("configured local mode must not prompt")
		return login.Result{}, nil
	})

	exported := 0
	withStubHistoryExporter(t, &exported)
	var destination string
	prevConfirm := historyConfirm
	t.Cleanup(func() { historyConfirm = prevConfirm })
	historyConfirm = func(opts historyImportOptions, _ []history.SessionPreview) (bool, error) {
		destination = historyDestinationName(opts)
		return true, nil
	}

	var stdout, stderr bytes.Buffer
	err := historyImport(historyImportOptions{
		Agent: history.AgentClaudeCode,
		Since: historyFixedNow.Add(-history.DefaultSinceWindow),
		All:   true,
	}, true, &stdout, &stderr)
	if err != nil {
		t.Fatalf("historyImport: %v", err)
	}
	if destination != "the local store on this machine" {
		t.Fatalf("confirmation destination = %q", destination)
	}
	if exported != 1 {
		t.Fatalf("exported %d turns, want 1", exported)
	}
}

func TestHistoryImportNoLocalOverridesLocalMode(t *testing.T) {
	for _, flags := range [][]string{{"--local", "--no-local"}, {"--no-local", "--local"}} {
		t.Run(strings.Join(flags, "_"), func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			writeClaudeHistory(t, "sess-recent", 24*time.Hour)
			t.Setenv(envconfig.PreferredKey("LOCAL"), "true")

			exported := 0
			endpoint := newCountingIngest(t, &exported)
			setHistoryCloudCredentials(t, endpoint)
			t.Setenv("AGENTO11Y_PROTOCOL", "http")
			withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
				t.Fatal("saved Cloud credentials must not prompt")
				return login.Result{}, nil
			})

			args := []string{"history", "import", "claude-code"}
			args = append(args, flags...)
			args = append(args, "--all", "--yes")
			_, stderr, code := runHistory(t, args...)
			if code != nil {
				t.Fatalf("exit = %d, want no exit (stderr=%q)", *code, stderr)
			}
			if exported != 1 {
				t.Fatalf("exported %d turns to Cloud, want 1", exported)
			}
		})
	}
}

func TestHistoryImportSavedCredentialsSkipSetup(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	exported := 0
	endpoint := newCountingIngest(t, &exported)
	setHistoryCloudCredentials(t, endpoint)
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		t.Fatal("saved Cloud credentials must not prompt")
		return login.Result{}, nil
	})

	_, stderr, code := runHistory(t, "history", "import", "claude-code", "--all", "--yes")
	if code != nil {
		t.Fatalf("exit = %d, want no exit (stderr=%q)", *code, stderr)
	}
	if exported != 1 {
		t.Fatalf("exported %d turns to Cloud, want 1", exported)
	}
}

func TestHistoryImportFirstRunUsesLoginDestination(t *testing.T) {
	tests := []struct {
		name, protocol, config string
		result                 login.Result
		cloud                  bool
	}{
		{name: "local", result: login.Result{LocalMode: true}},
		{name: "HTTP Cloud", protocol: "http", cloud: true},
		{name: "implicit OTel Cloud", cloud: true},
		{name: "explicit OTel Cloud", protocol: "otel", cloud: true},
		{name: "API-only config repaired for implicit OTel", cloud: true, config: "AGENTO11Y_ENDPOINT=https://agento11y.example.com\nAGENTO11Y_AUTH_TENANT_ID=tenant\nAGENTO11Y_AUTH_TOKEN=token\n"},
		{name: "API-only config chooses local", result: login.Result{LocalMode: true}, config: "AGENTO11Y_ENDPOINT=https://agento11y.example.com\nAGENTO11Y_AUTH_TENANT_ID=tenant\nAGENTO11Y_AUTH_TOKEN=token\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			writeClaudeHistory(t, "sess-recent", 24*time.Hour)

			exported := 0
			t.Setenv("AGENTO11Y_PROTOCOL", tt.protocol)
			writeHistoryConfig(t, tt.config)
			cloudEndpoint := ""
			if tt.cloud {
				if tt.protocol == "http" {
					cloudEndpoint = newCountingIngest(t, &exported)
				} else {
					cloudEndpoint = "https://agento11y.example.com"
					withStubCloudExporter(t, &exported)
				}
			} else {
				withStubHistoryExporter(t, &exported)
			}
			loginCalls := 0
			withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
				loginCalls++
				if !opts.OfferLocal {
					t.Error("first-run setup did not offer the destination question")
				}
				wantProtocol := agento11y.GenerationExportProtocolOTel
				if tt.protocol == "http" {
					wantProtocol = agento11y.GenerationExportProtocolHTTP
				}
				if opts.GenerationProtocol != wantProtocol {
					t.Errorf("setup protocol = %q, want %q", opts.GenerationProtocol, wantProtocol)
				}
				if cloudEndpoint != "" {
					setHistoryCloudCredentials(t, cloudEndpoint)
					if wantProtocol == agento11y.GenerationExportProtocolOTel {
						t.Setenv("AGENTO11Y_AUTH_TOKEN", "")
						t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
					}
				}
				return tt.result, nil
			})

			var stdout, stderr bytes.Buffer
			err := historyImport(historyImportOptions{
				Agent: history.AgentClaudeCode,
				Since: historyFixedNow.Add(-history.DefaultSinceWindow),
				All:   true,
				Yes:   true,
			}, true, &stdout, &stderr)
			if err != nil {
				t.Fatalf("historyImport: %v", err)
			}
			if loginCalls != 1 {
				t.Fatalf("loginRun called %d times, want 1", loginCalls)
			}
			if exported != 1 {
				t.Fatalf("exported %d turns, want 1", exported)
			}
			if os.Getenv("AGENTO11Y_PROTOCOL") != tt.protocol {
				t.Fatal("history setup changed the generation protocol")
			}
		})
	}
}

func TestHistoryImportAbortedSetupExportsNothing(t *testing.T) {
	for _, auto := range []bool{false, true} {
		for _, setupErr := range []error{login.ErrAborted, login.ErrNotInteractive, login.ErrNotVerified} {
			t.Run(fmt.Sprintf("auto=%t/%v", auto, setupErr), func(t *testing.T) {
				withHistoryNow(t)
				isolateDotenvHome(t)
				writeClaudeHistory(t, "sess-recent", 24*time.Hour)
				config := "AGENTO11Y_ENDPOINT=https://agento11y.example.com\nAGENTO11Y_AUTH_TENANT_ID=tenant\nAGENTO11Y_AUTH_TOKEN=token\n"
				writeHistoryConfig(t, config)
				calls := 0
				withStubLoginRun(t, func(_ context.Context, opts login.RunOpts) (login.Result, error) {
					calls++
					if opts.GenerationProtocol != agento11y.GenerationExportProtocolOTel {
						t.Errorf("setup protocol = %q", opts.GenerationProtocol)
					}
					return login.Result{}, setupErr
				})
				forbidHistoryConnections(t)
				var stdout, stderr bytes.Buffer
				opts := historyImportOptions{Agent: history.AgentClaudeCode, Since: historyFixedNow.Add(-history.DefaultSinceWindow), All: true, Yes: true}
				importer := historyImport
				if auto {
					importer = historyImportAuto
				}
				err := importer(opts, true, &stdout, &stderr)
				if err == nil || !strings.Contains(err.Error(), "nothing was imported") || calls != 1 {
					t.Fatalf("import error=%v setup calls=%d", err, calls)
				}
				data, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agento11y", "config.env"))
				if err != nil || string(data) != config {
					t.Fatalf("cancelled setup modified config: %q, %v", data, err)
				}
			})
		}
	}
}

func TestHistoryImportNonInteractiveMissingCredentialsDoesNotPrompt(t *testing.T) {
	for _, agent := range []string{"claude-code", "auto"} {
		for _, tc := range []struct {
			name, protocol, collector, want string
			apiOnly                         bool
		}{
			{name: "HTTP missing credentials", protocol: "http", want: "no credentials configured for import"},
			{name: "implicit OTel missing collector", apiOnly: true, want: "OTLP base endpoint"},
			{name: "explicit OTel missing collector", protocol: "otel", apiOnly: true, want: "OTLP base endpoint"},
			{name: "OTel missing ledger identity", collector: "http://127.0.0.1:4318", want: "no credentials configured for import"},
			{name: "malformed collector", collector: "not-a-url", want: "OTLP base endpoint"},
			{name: "invalid protocol", protocol: "bogus", want: "unsupported"},
		} {
			t.Run(agent+"/"+tc.name, func(t *testing.T) {
				withHistoryNow(t)
				isolateDotenvHome(t)
				writeClaudeHistory(t, "sess-recent", 24*time.Hour)
				t.Setenv("AGENTO11Y_PROTOCOL", tc.protocol)
				t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", tc.collector)
				t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
				t.Setenv("AGENTO11Y_ENDPOINT", "https://agento11y.example.com")
				if tc.apiOnly {
					t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "tenant")
					t.Setenv("AGENTO11Y_AUTH_TOKEN", "token")
				}
				withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
					t.Fatal("non-interactive import must not prompt")
					return login.Result{}, nil
				})
				forbidHistoryConnections(t)
				_, stderr, code := runHistory(t, "history", "import", agent, "--all", "--yes")
				if code == nil || *code != 1 || !strings.Contains(stderr, tc.want) {
					t.Fatalf("exit=%v stderr=%q, want failure containing %q", code, stderr, tc.want)
				}
			})
		}
	}
}

func TestHistoryImportLoopbackEndpointSkipsSetup(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	exported := 0
	writeHistoryConfig(t, "AGENTO11Y_PROTOCOL=http\n"+envconfig.PreferredKey("ENDPOINT")+"="+newCountingIngest(t, &exported)+"\n")
	withStubLoginRun(t, func(context.Context, login.RunOpts) (login.Result, error) {
		t.Fatal("a configured loopback endpoint must not prompt")
		return login.Result{}, nil
	})
	prev := historyEnsureLocal
	t.Cleanup(func() { historyEnsureLocal = prev })
	historyEnsureLocal = func(context.Context) (string, error) {
		t.Error("a configured endpoint must not start another local receiver")
		return "", errors.New("unexpected local receiver start")
	}

	var stdout, stderr bytes.Buffer
	err := historyImport(historyImportOptions{
		Agent: history.AgentClaudeCode,
		Since: historyFixedNow.Add(-history.DefaultSinceWindow),
		All:   true,
		Yes:   true,
	}, true, &stdout, &stderr)
	if err != nil {
		t.Fatalf("historyImport: %v", err)
	}
	if exported != 1 {
		t.Fatalf("exported %d turns to the configured endpoint, want 1", exported)
	}
	// The endpoint is the local daemon, so the import answers the viewer's
	// offer although --local was not passed.
	offer, err := history.ShouldOfferPrompt(history.AgentClaudeCode)
	if err != nil {
		t.Fatalf("ShouldOfferPrompt: %v", err)
	}
	if offer {
		t.Error("an import into the daemon through AGENTO11Y_ENDPOINT left the viewer's import offer")
	}
}

func TestHistoryLocalReceiverFailureNamesTheSetting(t *testing.T) {
	tests := []struct {
		name     string
		opts     historyImportOptions
		wantHint bool
	}{
		{
			name:     "environment selected local mode",
			opts:     historyImportOptions{Local: true, LocalEnvKey: envconfig.LegacyKey("LOCAL")},
			wantHint: true,
		},
		{
			name: "local flag selected local mode",
			opts: historyImportOptions{Local: true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			prev := historyEnsureLocal
			t.Cleanup(func() { historyEnsureLocal = prev })
			historyEnsureLocal = func(context.Context) (string, error) {
				return "", errors.New("agento11y local receiver is not supported on Windows")
			}

			_, err := historyTarget(context.Background(), tt.opts)
			if err == nil {
				t.Fatal("historyTarget() error = nil, want the receiver failure")
			}
			if !strings.Contains(err.Error(), "start the local receiver") {
				t.Errorf("error = %q, want it to name the failed step", err)
			}
			hasHint := strings.Contains(err.Error(), envconfig.LegacyKey("LOCAL")) && strings.Contains(err.Error(), "--no-local")
			if hasHint != tt.wantHint {
				t.Errorf("error = %q, setting hint = %v, want %v", err, hasHint, tt.wantHint)
			}
		})
	}
}

func TestHistoryImportReportsTheConfigEnvSpelling(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)
	writeHistoryConfig(t, "SIGIL_LOCAL=true\n")
	prev := historyEnsureLocal
	t.Cleanup(func() { historyEnsureLocal = prev })
	historyEnsureLocal = func(context.Context) (string, error) {
		return "", errors.New("no receiver here")
	}

	_, stderr, code := runHistory(t, "history", "import", "claude-code", "--all", "--yes")
	if code == nil || *code != 1 {
		t.Fatalf("exit = %v, want 1 (stderr=%q)", code, stderr)
	}
	for _, want := range []string{"start the local receiver", envconfig.LegacyKey("LOCAL"), "--no-local"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr, want)
		}
	}
}

// TestHistoryPickerSelectsSessions drives the interactive path with a stubbed
// picker, following the login.Run precedent for a huh form under test.
func TestHistoryPickerSelectsSessions(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	exported := 0
	withStubHistoryExporter(t, &exported)

	var offered []history.SessionPreview
	prevSelect := historySelect
	t.Cleanup(func() { historySelect = prevSelect })
	historySelect = func(sessions []history.SessionPreview) ([]history.SessionPreview, error) {
		offered = sessions
		return nil, nil // the user deselected everything
	}

	var out, errOut bytes.Buffer
	code := withExit(t, func() {
		// historyImport is called directly: run() would see a non-terminal
		// stdin and force a dry run before the picker.
		if err := historyImport(historyImportOptions{
			Agent: history.AgentClaudeCode,
			Since: historyFixedNow.Add(-history.DefaultSinceWindow),
			Yes:   true,
			Local: true,
		}, true, &out, &errOut); err != nil {
			t.Fatalf("historyImport: %v", err)
		}
	})
	if code != nil {
		t.Fatalf("exit = %d", *code)
	}
	if len(offered) != 1 {
		t.Fatalf("picker was offered %d sessions, want 1", len(offered))
	}
	if offered[0].SessionID != "sess-recent" {
		t.Fatalf("picker was offered %q", offered[0].SessionID)
	}
	if exported != 0 {
		t.Fatalf("exported %d turns, want none after deselecting everything", exported)
	}
	if !strings.Contains(out.String(), "No sessions selected.") {
		t.Errorf("stdout = %q, want the empty-selection message", out.String())
	}
}

// TestHistorySourceFilterReportsNoMatch covers --source pointing outside the
// agent's roots, which filters discovery rather than adding a root.
func TestHistorySourceFilterReportsNoMatch(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	stdout, stderr, code := runHistory(t,
		"history", "import", "claude-code", "--dry-run", "--source", "/elsewhere/transcripts")
	if code != nil {
		t.Fatalf("exit = %d, want no exit (stderr=%q)", *code, stderr)
	}
	if !strings.Contains(stdout, "planned: 0 sessions") {
		t.Errorf("stdout = %q, want no planned sessions", stdout)
	}
	if !strings.Contains(stderr, "it cannot add a new root") {
		t.Errorf("stderr = %q, want the --source explanation", stderr)
	}
}

func TestHistoryMaxTurnsCapsEachSession(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	exported := 0
	withStubHistoryExporter(t, &exported)

	_, stderr, code := runHistory(t,
		"history", "import", "claude-code", "--local", "--all", "--yes", "--max-turns", "0")
	if code != nil {
		t.Fatalf("exit = %d (stderr=%q)", *code, stderr)
	}
	if exported != 1 {
		t.Fatalf("exported %d turns with no cap, want 1", exported)
	}
}

// TestHistoryImportFailureExitsNonZero pins that a scripted import can tell it
// went wrong. The counters are printed either way, but only the exit status
// reaches a script.
func TestHistoryImportFailureExitsNonZero(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	t.Setenv("AGENTO11Y_PROTOCOL", "http") // Fail export, not the OTel capability check.
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	prev := historyEnsureLocal
	t.Cleanup(func() { historyEnsureLocal = prev })
	historyEnsureLocal = func(context.Context) (string, error) { return broken.URL, nil }

	stdout, stderr, code := runHistory(t,
		"history", "import", "claude-code", "--local", "--all", "--yes")
	if code == nil || *code == 0 {
		t.Fatalf("exit = %v, want non-zero (stdout=%q stderr=%q)", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "1 failed") {
		t.Fatalf("stdout = %q, want the failed count", stdout)
	}
	if !strings.Contains(stderr, "failed to export") {
		t.Fatalf("stderr = %q, want the reason", stderr)
	}
}

func TestHistoryAutoFailureLeavesImportOffer(t *testing.T) {
	withHistoryNow(t)
	isolateDotenvHome(t)
	t.Setenv("AGENTO11Y_PROTOCOL", "http") // Fail export, not the OTel capability check.
	writeClaudeHistory(t, "sess-recent", 24*time.Hour)

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "no", http.StatusInternalServerError)
	}))
	t.Cleanup(broken.Close)
	prev := historyEnsureLocal
	t.Cleanup(func() { historyEnsureLocal = prev })
	historyEnsureLocal = func(context.Context) (string, error) { return broken.URL, nil }

	_, stderr, code := runHistory(t, "history", "import", "auto", "--local", "--all", "--yes")
	if code == nil || *code == 0 {
		t.Fatalf("exit = %v, want non-zero (stderr=%q)", code, stderr)
	}
	offer, err := history.ShouldOfferPrompt(history.AgentClaudeCode)
	if err != nil {
		t.Fatalf("ShouldOfferPrompt: %v", err)
	}
	if !offer {
		t.Fatal("auto import failure dismissed the retry offer")
	}
}

func TestParseHistoryBound(t *testing.T) {
	now := historyFixedNow
	fallback := now.Add(-history.DefaultSinceWindow)
	tests := []struct {
		name    string
		raw     string
		want    time.Time
		wantErr bool
	}{
		{name: "empty uses the fallback", raw: "", want: fallback},
		{name: "RFC3339", raw: "2026-01-02T03:04:05Z", want: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)},
		{name: "days", raw: "30d", want: now.Add(-30 * 24 * time.Hour)},
		{name: "hours", raw: "12h", want: now.Add(-12 * time.Hour)},
		{name: "negative duration", raw: "-5d", wantErr: true},
		{name: "nonsense", raw: "yesterday", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseHistoryBound(tt.raw, now, fallback)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && !got.Equal(tt.want) {
				t.Fatalf("bound = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestHistorySessionLabelCarriesNoPromptText(t *testing.T) {
	label := historySessionLabel(history.SessionPreview{
		SessionID:      "sess-1",
		Title:          "sess-1",
		Workspace:      "/work/repo",
		TurnCount:      12,
		ApproxTurns:    true,
		LastActivityAt: historyFixedNow,
	})
	if !strings.Contains(label, "/work/repo") || !strings.Contains(label, "about 12 turns") {
		t.Fatalf("label = %q, want the workspace and an approximate turn count", label)
	}
}

func writeHistoryConfig(t *testing.T, contents string) {
	t.Helper()
	configDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "agento11y")
	if err := os.MkdirAll(configDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.env"), []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func setHistoryCloudCredentials(t *testing.T, endpoint string) {
	t.Helper()
	t.Setenv(envconfig.PreferredKey("ENDPOINT"), endpoint)
	t.Setenv(envconfig.PreferredKey("AUTH_TENANT_ID"), "tenant")
	t.Setenv(envconfig.PreferredKey("AUTH_TOKEN"), "token")
	prev := historyEnsureLocal
	t.Cleanup(func() { historyEnsureLocal = prev })
	historyEnsureLocal = func(context.Context) (string, error) {
		t.Error("Cloud import tried to start the local receiver")
		return "", errors.New("unexpected local receiver start")
	}
}

// withStubHistoryExporter replaces the local daemon and the export pipeline so
// the CLI tests never start a daemon or open a socket. It counts exported
// turns through a fake ingest endpoint.
func withStubHistoryExporter(t *testing.T, exported *int) {
	t.Helper()
	srv := newCountingIngest(t, exported)
	prev := historyEnsureLocal
	t.Cleanup(func() { historyEnsureLocal = prev })
	historyEnsureLocal = func(context.Context) (string, error) { return srv, nil }
}

// newCountingIngest accepts native HTTP and OTLP generations like a local
// receiver. Export requests must carry the suppression marker, and historical
// imports must never record live usage metrics (empty metric flushes are OK).
func newCountingIngest(t *testing.T, exported *int) string {
	t.Helper()
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			_, _ = io.WriteString(w, `{"capabilities":["otel_generation_ingest_v1"]}`)
			return
		}
		if r.Header.Get(local.ForwardMarkerHeader) == "" {
			t.Errorf("%s %s arrived without the forward marker; the daemon would relay it to Cloud", r.Method, r.URL.Path)
		}
		if r.URL.Path == "/otlp/v1/traces" {
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var req collectortrace.ExportTraceServiceRequest
			if err := proto.Unmarshal(body, &req); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			count := 0
			for _, resource := range req.ResourceSpans {
				for _, scope := range resource.ScopeSpans {
					for _, span := range scope.Spans {
						for _, attr := range span.Attributes {
							if attr.Key == "agento11y.generation.id" && attr.Value.GetStringValue() != "" {
								count++
								break
							}
						}
					}
				}
			}
			mu.Lock()
			*exported += count
			mu.Unlock()
			w.Header().Set("Content-Type", "application/x-protobuf")
			return // An empty protobuf ExportTraceServiceResponse means accepted.
		}
		if r.URL.Path == "/otlp/v1/metrics" {
			assertHistoryNoLiveMetrics(t, r)
			w.Header().Set("Content-Type", "application/x-protobuf")
			return
		}
		if r.URL.Path != "/api/v1/generations:export" {
			t.Errorf("unexpected history request: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var req struct {
			Generations []json.RawMessage `json:"generations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		results := make([]map[string]any, len(req.Generations))
		for i := range req.Generations {
			results[i] = map[string]any{"accepted": true}
		}
		mu.Lock()
		*exported += len(req.Generations)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func assertHistoryNoLiveMetrics(t *testing.T, r *http.Request) {
	t.Helper()
	data, err := io.ReadAll(r.Body)
	if err != nil {
		t.Error(err)
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	for _, name := range []string{"gen_ai.client.token.usage", "gen_ai.client.operation.duration", "gen_ai.client.tool_calls_per_operation"} {
		if bytes.Contains(data, []byte(name)) {
			t.Errorf("history recorded live metric %s", name)
		}
	}
}

func forbidHistoryConnections(t *testing.T) {
	t.Helper()
	prevLocal, prevExporter := historyEnsureLocal, historyNewExporter
	t.Cleanup(func() { historyEnsureLocal, historyNewExporter = prevLocal, prevExporter })
	historyEnsureLocal = func(context.Context) (string, error) {
		t.Error("import unexpectedly started a local receiver")
		return "", errors.New("unexpected receiver")
	}
	historyNewExporter = func(context.Context, history.Target, *log.Logger) (history.TurnExporter, func(context.Context) error, error) {
		t.Error("import unexpectedly constructed an exporter")
		return nil, nil, errors.New("unexpected exporter")
	}
}

// acceptingExporter takes every turn, so a test can run an import into Grafana
// Cloud without a network.
type acceptingExporter struct{ exported *int }

func (e acceptingExporter) ExportHistoricalGeneration(context.Context, history.HistoricalGeneration) error {
	*e.exported++
	return nil
}

func (acceptingExporter) Flush(context.Context) error { return nil }

// withStubCloudExporter replaces the export pipeline for an import into
// Grafana Cloud, and fails the test if the import goes to the local store.
func withStubCloudExporter(t *testing.T, exported *int) {
	t.Helper()
	prev := historyNewExporter
	t.Cleanup(func() { historyNewExporter = prev })
	historyNewExporter = func(_ context.Context, target history.Target, _ *log.Logger) (history.TurnExporter, func(context.Context) error, error) {
		if target.Local() {
			t.Error("the import went to the local store, want Grafana Cloud")
		}
		return acceptingExporter{exported: exported}, func(context.Context) error { return nil }, nil
	}
}

// Regression: an import into Grafana Cloud answered the viewer's one-time
// offer, so the banner stopped offering sessions the local store still lacked.
func TestHistoryCloudImportLeavesTheViewerOffer(t *testing.T) {
	for _, agent := range []string{"claude-code", "auto"} {
		t.Run(agent, func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			writeClaudeHistory(t, "sess-recent", 24*time.Hour)
			setHistoryCloudCredentials(t, "https://agento11y.example.com")
			t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "http://127.0.0.1:4318")
			exported := 0
			withStubCloudExporter(t, &exported)

			_, stderr, code := runHistory(t, "history", "import", agent, "--all", "--yes")
			if code != nil {
				t.Fatalf("exit = %d (stderr=%q)", *code, stderr)
			}
			if exported != 1 {
				t.Fatalf("exported %d turns to Grafana Cloud, want 1", exported)
			}
			offer, err := history.ShouldOfferPrompt(history.AgentClaudeCode)
			if err != nil {
				t.Fatalf("ShouldOfferPrompt: %v", err)
			}
			if !offer {
				t.Error("an import into Grafana Cloud answered the viewer's import offer")
			}
		})
	}
}

func TestHistoryLocalImportAnswersTheViewerOffer(t *testing.T) {
	for _, agent := range []string{"claude-code", "auto"} {
		t.Run(agent, func(t *testing.T) {
			withHistoryNow(t)
			isolateDotenvHome(t)
			writeClaudeHistory(t, "sess-recent", 24*time.Hour)
			exported := 0
			withStubHistoryExporter(t, &exported)

			_, stderr, code := runHistory(t, "history", "import", agent, "--local", "--all", "--yes")
			if code != nil {
				t.Fatalf("exit = %d (stderr=%q)", *code, stderr)
			}
			offer, err := history.ShouldOfferPrompt(history.AgentClaudeCode)
			if err != nil {
				t.Fatalf("ShouldOfferPrompt: %v", err)
			}
			if offer {
				t.Error("a completed import into the local store left the viewer's import offer")
			}
		})
	}
}

// Regression: the first-run setup check read AGENTO11Y_ENDPOINT raw, so a
// daemon address without a scheme and AGENTO11Y_INSECURE asked for Cloud
// credentials although the import goes to the local daemon and needs none.
func TestHistoryDestinationConfiguredReadsTheEndpointAsTheImportDoes(t *testing.T) {
	isolateDotenvHome(t)
	envconfig.PinAliasEnvBlank(t)
	t.Setenv(envconfig.PreferredKey("ENDPOINT"), "127.0.0.1:8765")
	t.Setenv(envconfig.PreferredKey("INSECURE"), "true")
	if !historyDestinationConfigured(agento11y.GenerationExportProtocolOTel) {
		t.Error("a daemon address without a scheme, with AGENTO11Y_INSECURE, still asks for setup")
	}
	t.Setenv(envconfig.PreferredKey("INSECURE"), "")
	if historyDestinationConfigured(agento11y.GenerationExportProtocolOTel) {
		t.Error("an https endpoint without credentials skipped setup")
	}
}
