package login

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charmbracelet/huh"
	"github.com/charmbracelet/lipgloss"
	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/guard"
	"github.com/grafana/agento11y/plugins/agento11y/internal/doctor"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/skills"
	"github.com/muesli/termenv"
)

// nonTTYStdin returns a file that is guaranteed not to be a terminal.
// We use the read end of a pipe so .Fd() is valid but term.IsTerminal
// returns false.
func nonTTYStdin(t *testing.T) *os.File {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})
	return r
}

// writeDotenv creates a config.env file in a fresh temp dir and returns
// its path. An empty contents string skips file creation so callers can
// exercise the missing-file branch.
func writeDotenv(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.env")
	if contents == "" {
		return path
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("write dotenv: %v", err)
	}
	return path
}

// clearSeededEnv wipes both spellings of every family loadSeeds reads from
// the process env. Tests need this because the host shell may have some of
// them exported (the developer running `go test` is the same user who
// uses sigil), which would otherwise leak into table cases that intend
// to exercise the "env unset" path.
func clearSeededEnv(t *testing.T) {
	t.Helper()
	t.Setenv("OTEL_EXPORTER_OTLP_INSECURE", "")
	for _, suffix := range seededSuffixes {
		t.Setenv(envconfig.PreferredKey(suffix), "")
		t.Setenv(envconfig.LegacyKey(suffix), "")
	}
}

// TestRun_NoTTYReturnsErrNotInteractive covers the only branch of Run that
// is reachable without driving huh's TUI: when stdin is not a terminal we
// must bail with ErrNotInteractive and leave the dotenv file untouched.
// The interactive form itself is exercised by the cmd/sigil end-to-end
// tests that stub loginRun, not here.
func TestRun_NoTTYReturnsErrNotInteractive(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.env")

	_, err := Run(context.Background(), RunOpts{
		ConfigPath: path,
		Stdin:      nonTTYStdin(t),
	})
	if !errors.Is(err, ErrNotInteractive) {
		t.Fatalf("Run err = %v, want %v", err, ErrNotInteractive)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Errorf("dotenv was written despite ErrNotInteractive: %v", statErr)
	}
}

func TestRun_ConfigReadErrorDoesNotOverwrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.env")
	original := []byte("AGENTO11Y_LOCAL=false\nAGENTO11Y_AUTH_TOKEN=" + strings.Repeat("x", 70*1024) + "\n")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Run(context.Background(), RunOpts{
		ConfigPath: path,
		Endpoint:   "https://sigil.example.com",
		TenantID:   "123",
		Token:      "glc_abc",
		SkipVerify: true,
	})
	if err == nil || !strings.Contains(err.Error(), "login: read config") {
		t.Fatalf("Run err = %v, want config read error", err)
	}
	got, readErr := os.ReadFile(path)
	if readErr != nil {
		t.Fatalf("read config after Run: %v", readErr)
	}
	if !bytes.Equal(got, original) {
		t.Error("Run replaced config after a read error")
	}
}

// TestLoadSeeds covers the precedence rules loadSeeds enforces:
// process env wins over the dotenv file (the bug fix — launcher
// auto-prompts must pre-fill from SIGIL_* vars already in the user's
// shell instead of showing empty fields), the file is the fallback,
// and whitespace-only env values mirror dotenv.ApplyEnv by being
// treated as unset.
func TestLoadSeeds(t *testing.T) {
	cases := []struct {
		name string
		file string            // dotenv contents; "" means no file on disk
		env  map[string]string // process env; every key from seededKeys is asserted
		want map[string]string // "" means key must be absent/empty from seeds
	}{
		{
			name: "process env overlays dotenv file",
			file: "SIGIL_ENDPOINT=https://stale.example.com\n" +
				"SIGIL_AUTH_TENANT_ID=stale-tenant\n",
			env: map[string]string{
				"SIGIL_ENDPOINT":       "https://fresh.example.com",
				"SIGIL_AUTH_TENANT_ID": "fresh-tenant",
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://fresh.example.com",
				"SIGIL_AUTH_TENANT_ID":              "fresh-tenant",
				"SIGIL_AUTH_TOKEN":                  "",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
			},
		},
		{
			name: "dotenv file used when env unset",
			file: "SIGIL_ENDPOINT=https://file.example.com\n" +
				"SIGIL_AUTH_TENANT_ID=file-tenant\n" +
				"SIGIL_AUTH_TOKEN=file-token\n",
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://file.example.com",
				"SIGIL_AUTH_TENANT_ID":              "file-tenant",
				"SIGIL_AUTH_TOKEN":                  "file-token",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
			},
		},
		{
			name: "whitespace env does not overlay dotenv",
			file: "SIGIL_ENDPOINT=https://file.example.com\n",
			env:  map[string]string{"SIGIL_ENDPOINT": "   "},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://file.example.com",
				"SIGIL_AUTH_TENANT_ID":              "",
				"SIGIL_AUTH_TOKEN":                  "",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
			},
		},
		{
			name: "local preferences from shell",
			env: map[string]string{
				"AGENTO11Y_LOCAL":         "false",
				"AGENTO11Y_LOCAL_FORWARD": "true",
			},
			want: map[string]string{
				"SIGIL_LOCAL":         "false",
				"SIGIL_LOCAL_FORWARD": "true",
			},
		},
		{
			name: "local preferences from dotenv",
			file: "AGENTO11Y_LOCAL=false\nAGENTO11Y_LOCAL_FORWARD=true\n",
			want: map[string]string{
				"SIGIL_LOCAL":         "false",
				"SIGIL_LOCAL_FORWARD": "true",
			},
		},
		{
			// Login writes back every value it seeds and no field can edit the
			// OTLP headers, so a one-off shell export must not be saved.
			name: "otlp headers are seeded from the file, not the shell",
			file: `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic ZmlsZQ=="` + "\n",
			env:  map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "Authorization=Basic c2hlbGw="},
			want: map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": "Authorization=Basic ZmlsZQ=="},
		},
		{
			// The saved stack pre-fills the question, so a re-run is one Enter.
			name: "the stack is seeded from the file, not the shell",
			file: stackURLKey + "=https://file.grafana.net\n",
			env:  map[string]string{stackURLKey: "https://shell.grafana.net"},
			want: map[string]string{stackURLKey: "https://file.grafana.net"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearSeededEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			seeds, err := loadSeeds(writeDotenv(t, c.file), nil)
			if err != nil {
				t.Fatalf("loadSeeds() error = %v", err)
			}
			for k, want := range c.want {
				if got := seeds[k]; got != want {
					t.Errorf("seeds[%q] = %q, want %q", k, got, want)
				}
			}
		})
	}
}

// TestNormalizePastedBlock covers the paste field being a single-line input:
// the terminal hands the block over with every newline replaced by a space,
// and only the keys the loader accepts may start a new line.
func TestNormalizePastedBlock(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "a flattened block is split again",
			in:   "AGENTO11Y_ENDPOINT=https://api.example.invalid AGENTO11Y_AUTH_TOKEN=glc_test",
			want: "AGENTO11Y_ENDPOINT=https://api.example.invalid\nAGENTO11Y_AUTH_TOKEN=glc_test",
		},
		{
			name: "a block that kept its newlines is unchanged",
			in:   "AGENTO11Y_ENDPOINT=https://api.example.invalid\nAGENTO11Y_AUTH_TOKEN=glc_test",
			want: "AGENTO11Y_ENDPOINT=https://api.example.invalid\nAGENTO11Y_AUTH_TOKEN=glc_test",
		},
		{
			// Authorization and dGVzdA look like keys but the loader does not
			// accept them, so the value survives the flattening.
			name: "a header value is not split",
			in:   `AGENTO11Y_AUTH_TOKEN=glc_test OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic dGVzdA=="`,
			want: "AGENTO11Y_AUTH_TOKEN=glc_test\n" + `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic dGVzdA=="`,
		},
		{
			name: "a leading comment becomes its own line",
			in:   "# copied from Grafana AGENTO11Y_AUTH_TOKEN=glc_test",
			want: "# copied from Grafana\nAGENTO11Y_AUTH_TOKEN=glc_test",
		},
		{
			name: "an export prefix stays with its key",
			in:   "export AGENTO11Y_ENDPOINT=https://api.example.invalid export AGENTO11Y_AUTH_TOKEN=glc_test",
			want: "export AGENTO11Y_ENDPOINT=https://api.example.invalid\nexport AGENTO11Y_AUTH_TOKEN=glc_test",
		},
		{
			name: "text with no assignment is left alone",
			in:   "nothing to see here",
			want: "nothing to see here",
		},
		{
			// One line, so it takes the flattened path, where `#` must still
			// comment the key out as the loader would.
			name: "a commented assignment alone stays a comment",
			in:   "\n# AGENTO11Y_AUTH_TOKEN=glc_test\n",
			want: "\n# AGENTO11Y_AUTH_TOKEN=glc_test\n",
		},
		{
			name: "a flattened commented assignment stays with the line before",
			in:   "AGENTO11Y_ENDPOINT=https://api.example.invalid # export AGENTO11Y_AUTH_TOKEN=glc_test",
			want: "AGENTO11Y_ENDPOINT=https://api.example.invalid # export AGENTO11Y_AUTH_TOKEN=glc_test",
		},
		{
			// ParseDotenv reads a tab before # as a comment too, so the
			// assignment the comment mentions must not come alive.
			name: "a tab comment that mentions an assignment stays a comment",
			in:   "AGENTO11Y_ENDPOINT=https://api.example.invalid\nAGENTO11Y_GUARDS_ENABLED=false\t# set AGENTO11Y_GUARDS_ENABLED=true to turn it on\n",
			want: "AGENTO11Y_ENDPOINT=https://api.example.invalid\nAGENTO11Y_GUARDS_ENABLED=false",
		},
		{
			name: "CRLF line endings lose their carriage returns",
			in:   "AGENTO11Y_ENDPOINT=https://api.example.invalid\r\nAGENTO11Y_AUTH_TOKEN=glc_test\r\n",
			want: "AGENTO11Y_ENDPOINT=https://api.example.invalid\nAGENTO11Y_AUTH_TOKEN=glc_test",
		},
		{
			// TAGS holds `=` and `,` but no key the loader accepts, and a
			// lower-case key is not one either.
			name: "a flattened block splits only before accepted keys",
			in:   "AGENTO11Y_AUTH_TOKEN=glc_a=b#c AGENTO11Y_TAGS=team=core,env=dev otel_exporter_otlp_insecure=true AGENTO11Y_DEBUG=true",
			want: "AGENTO11Y_AUTH_TOKEN=glc_a=b#c\nAGENTO11Y_TAGS=team=core,env=dev otel_exporter_otlp_insecure=true\nAGENTO11Y_DEBUG=true",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := normalizePastedBlock(c.in); got != c.want {
				t.Errorf("normalizePastedBlock(%q) =\n%q\nwant\n%q", c.in, got, c.want)
			}
		})
	}
}

func TestRequireURL(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"empty", "", true},
		{"missing scheme", "sigil.example.com", true},
		{"unsupported scheme", "ftp://sigil.example.com", true},
		{"missing host", "https://", true},
		{"valid http", "http://localhost:8080", false},
		{"valid https", "https://sigil.example.com/path", false},
		{"trims whitespace", "  https://sigil.example.com  ", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := requireURL(c.in)
			if (err != nil) != c.wantErr {
				t.Errorf("requireURL(%q) err = %v, wantErr = %v", c.in, err, c.wantErr)
			}
		})
	}
}

func TestNormalizeContentMode(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "metadata_only"},
		{"   ", "metadata_only"},
		{"garbage", "metadata_only"},
		{"metadata_only", "metadata_only"},
		{"FULL", "full"},
		{"  no_tool_content  ", "no_tool_content"},
		{"full_with_metadata_spans", "full_with_metadata_spans"},
	}
	for _, c := range cases {
		t.Run(c.in, func(t *testing.T) {
			if got := normalizeContentMode(c.in); got != c.want {
				t.Errorf("normalizeContentMode(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

func TestContentCaptureOptions(t *testing.T) {
	for _, tc := range []struct {
		current string
		want    []huh.Option[string]
	}{
		{contentModeMetadataOnly, nil},
		{contentModeFull, nil},
		{contentModeNoToolContent, []huh.Option[string]{
			huh.NewOption("No tool content — capture generations, drop tool args and results", contentModeNoToolContent),
		}},
		{contentModeFullWithMetadataSpans, []huh.Option[string]{
			huh.NewOption("Full with metadata spans — content stays off spans only with AGENTO11Y_PROTOCOL=http; OTel (default) spans carry it", contentModeFullWithMetadataSpans),
		}},
	} {
		t.Run(tc.current, func(t *testing.T) {
			want := []huh.Option[string]{
				huh.NewOption("Metadata only — no prompts, responses, or tool I/O (default)", contentModeMetadataOnly),
				huh.NewOption("Full — capture everything", contentModeFull),
			}
			want = append(want, tc.want...)
			if got := contentCaptureOptions(tc.current); !reflect.DeepEqual(got, want) {
				t.Errorf("contentCaptureOptions(%q) = %v, want %v", tc.current, got, want)
			}
		})
	}
}

func TestSeedGuards(t *testing.T) {
	cases := []struct {
		name     string
		enabled  string
		failOpen string
		want     string
	}{
		{"unset defaults off", "", "", guardsOff},
		{"disabled", "false", "true", guardsOff},
		{"enabled defaults fail-open", "true", "", guardsOpen},
		{"enabled fail-open explicit", "1", "yes", guardsOpen},
		{"enabled fail-closed", "on", "false", guardsClosed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := seedGuards(c.enabled, c.failOpen); got != c.want {
				t.Errorf("seedGuards(%q, %q) = %q, want %q", c.enabled, c.failOpen, got, c.want)
			}
		})
	}
}

func TestSeedLocalDaemon(t *testing.T) {
	cases := []struct {
		name    string
		local   string
		forward string
		want    bool
	}{
		{"unset starts on Yes", "", "", true},
		{"blank starts on Yes", "   ", "false", true},
		{"saved local mode stays on Yes", "true", "false", true},
		{"legacy Cloud config without forwarding starts on Yes", "false", "", true},
		{"legacy Cloud config with stale forwarding starts on Yes", "false", "true", true},
		{"saved No stays on No", "false", "false", false},
		{"invalid local value starts on No", "maybe", "true", false},
		{"invalid forwarding value starts on No", "false", "maybe", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := seedLocalDaemon(c.local, c.forward); got != c.want {
				t.Errorf("seedLocalDaemon(%q, %q) = %v, want %v", c.local, c.forward, got, c.want)
			}
		})
	}
}

func TestSeedAutoTags(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want bool
	}{
		{"unset starts on", "", true},
		{"blank starts on", "   ", true},
		{"saved false stays off", "false", false},
		{"saved true stays on", "1", true},
		{"unparseable stays off", "maybe", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := seedAutoTags(c.raw); got != c.want {
				t.Errorf("seedAutoTags(%q) = %v, want %v", c.raw, got, c.want)
			}
		})
	}
}

// TestSeedAutoTagNames pins what the checklist starts with. A saved allowlist
// preselects the names it holds. No saved allowlist preselects every supported
// name. A saved allowlist that holds no supported name preselects nothing: that
// config attaches no tags, so the checklist must not show it as all three.
func TestSeedAutoTagNames(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want []string
	}{
		{"unset preselects every name", "", []string{"user", "repo", "branch"}},
		{"all preselects every name", "all", []string{"user", "repo", "branch"}},
		{"saved list is preselected in order", "branch, user", []string{"user", "branch"}},
		{"unsupported names are dropped", "team,user", []string{"user"}},
		{"only unsupported names preselects nothing", "team", nil},
		{"separators alone preselect nothing", ",", nil},
		{"blank preselects every name", "   ", []string{"user", "repo", "branch"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := seedAutoTagNames(c.raw); !reflect.DeepEqual(got, c.want) {
				t.Errorf("seedAutoTagNames(%q) = %v, want %v", c.raw, got, c.want)
			}
		})
	}
}

// TestAutoTagNamesValue pins the persisted allowlist: normalized to
// AutoTagOrder, and empty when the selection covers every supported name.
func TestAutoTagNamesValue(t *testing.T) {
	cases := []struct {
		name     string
		selected []string
		want     string
	}{
		{"every name writes no list", []string{"branch", "user", "repo"}, ""},
		{"click order is normalized", []string{"branch", "user"}, "user,branch"},
		{"one name", []string{"repo"}, "repo"},
		{"nothing selected writes no list", nil, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := autoTagNamesValue(c.selected); got != c.want {
				t.Errorf("autoTagNamesValue(%v) = %q, want %q", c.selected, got, c.want)
			}
		})
	}
}

// ansiEscape matches the colour sequences lipgloss adds when the test binary
// writes to a terminal. Stripping them lets a rendered form be compared as
// text wherever the tests run.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestLoginPreservesExtraDestinationSources(t *testing.T) {
	const forwarding = `[[destinations]]
name = "archive"
otlp_endpoint = "https://archive.example/otlp"
otlp_token = "extra-secret"
`
	for _, action := range []string{"credentials only", "full capture and forwarding", "forwarding off", "local only"} {
		t.Run(action, func(t *testing.T) {
			clearSeededEnv(t)
			path := writeDotenv(t, "SIGIL_ENDPOINT=https://primary.example\nSIGIL_AUTH_TENANT_ID=123\nSIGIL_AUTH_TOKEN=primary-secret\nSIGIL_LOCAL_FORWARD=true\nSIGIL_CONTENT_CAPTURE_MODE=metadata_only\n")
			forwardingPath := filepath.Join(filepath.Dir(path), "forwarding.toml")
			if err := os.WriteFile(forwardingPath, []byte(forwarding), 0o600); err != nil {
				t.Fatal(err)
			}
			switch action {
			case "credentials only":
				out, err := runNonInteractive(t, RunOpts{ConfigPath: path, Endpoint: "https://primary.example", TenantID: "123", Token: "primary-secret", SkipVerify: true, GenerationProtocol: agento11y.GenerationExportProtocolHTTP})
				if err != nil {
					t.Fatal(err)
				}
				if out != "" {
					t.Errorf("flag-only login produced unexpected output: %q", out)
				}
			case "local only":
				if _, err := enableLocalMode(path, RunOpts{Stderr: io.Discard}); err != nil {
					t.Fatal(err)
				}
			default:
				v := formValues{endpoint: "https://primary.example", tenantID: "123", token: "primary-secret", localDaemonPrompted: true,
					localDaemon: action == "full capture and forwarding", capturePrompted: true, contentMode: contentModeFull, guards: guardsOff}
				if err := dotenv.WriteDotenv(path, buildUpdates(v, false), nil); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(forwardingPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != forwarding {
				t.Error("login changed forwarding.toml")
			}
			saved := dotenv.LoadDotenv(path, nil)
			for key, want := range map[string]string{
				"SIGIL_ENDPOINT":       "https://primary.example",
				"SIGIL_AUTH_TENANT_ID": "123",
				"SIGIL_AUTH_TOKEN":     "primary-secret",
			} {
				if saved[key] != want {
					t.Errorf("login changed saved primary credential %s", key)
				}
			}
			wantForward := "true"
			if action == "forwarding off" || action == "local only" {
				wantForward = "false"
			}
			if saved["SIGIL_LOCAL_FORWARD"] != wantForward {
				t.Errorf("forwarding switch = %q, want %q", saved["SIGIL_LOCAL_FORWARD"], wantForward)
			}
		})
	}
}

// TestPreferenceGroupsMarkTheAnswer renders the preferences group and pins how
// the questions the cursor is not on are drawn. huh draws every field of the
// group, and a blurred list used to draw all of its options the same way, so a
// user moving through the form could not see what the questions behind and
// ahead of them were set to. Every list now marks its answer, and the options
// it did not take stay on screen.
//
// The automatic-tag question is in there as a list as well. It was a pair of
// Yes/No buttons, which read as the form's submit rather than as one more
// answer, and which huh draws with the selected button highlighted even while
// the field is blurred.
func TestPreferenceGroupsMarkTheAnswer(t *testing.T) {
	v := &formValues{
		offerLocalDaemon: true,
		localDaemon:      seedLocalDaemon("false", "true"),
		contentMode:      contentModeFull,
		guards:           guardsClosed,
		guardTimeout:     "1500",
		autoTags:         true,
	}
	form := huh.NewForm(preferenceGroups(v)...).WithTheme(grafanaTheme()).WithWidth(100).WithHeight(40)
	form.Init()
	if !strings.Contains(form.GetFocusedField().View(), "Local web UI") {
		t.Fatal("settings must start on preferences without a recipient disclosure page")
	}
	view := ansiEscape.ReplaceAllString(form.View(), "")

	// The first field holds the cursor, so it carries the focused marker; the
	// rest are answered questions and carry the check.
	for _, want := range []string{
		"Local web UI",
		"› Yes: use the local web UI (default)",
		"View coding agent sessions in your browser on this machine",
		"✓ Full — capture everything",
		"✓ Enabled, fail-closed",
		"✓ On — choose which of the three to send next",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("form does not show %q:\n%s", want, view)
		}
	}
	// The answers not taken are still listed, so a question can be answered
	// again without walking into it first.
	for _, want := range []string{
		"No: do not use the local web UI",
		"Metadata only",
		"Disabled (default)",
		"Off — no user, repository, or branch labels",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("form does not list %q:\n%s", want, view)
		}
	}
}

// TestValidateAutoTagNames pins that the checklist cannot be submitted empty:
// with the switch on and no name selected, nothing would be attached, which is
// what turning the switch off already means.
func TestValidateAutoTagNames(t *testing.T) {
	if err := validateAutoTagNames(nil); err == nil {
		t.Error("validateAutoTagNames(nil) = nil, want an error")
	}
	if err := validateAutoTagNames([]string{"user"}); err != nil {
		t.Errorf("validateAutoTagNames([user]) = %v, want nil", err)
	}
}

// TestAutoTagOptions pins that the checklist offers every supported name, in
// AutoTagOrder, that each one carries a label describing where its value comes
// from, and that the saved names are ticked.
func TestAutoTagOptions(t *testing.T) {
	options := autoTagOptions([]string{"user", "branch"})

	var values []string
	for _, opt := range options {
		values = append(values, opt.Value)
		if !strings.Contains(opt.Key, opt.Value+" — ") {
			t.Errorf("option %q label %q does not describe the value", opt.Value, opt.Key)
		}
	}
	if want := []string{"user", "repo", "branch"}; !reflect.DeepEqual(values, want) {
		t.Fatalf("option values = %v, want %v", values, want)
	}

	// huh keeps the ticked state in an unexported field, so compare against
	// options built the way a ticked one is built.
	want := []huh.Option[string]{
		huh.NewOption(options[0].Key, "user").Selected(true),
		huh.NewOption(options[1].Key, "repo"),
		huh.NewOption(options[2].Key, "branch").Selected(true),
	}
	if !reflect.DeepEqual(options, want) {
		t.Errorf("options = %+v, want %+v", options, want)
	}
}

func TestValidateTags(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"empty ok", "", false},
		{"whitespace ok", "   ", false},
		{"single pair", "team=ai", false},
		{"multiple pairs", "team=ai,project=demo", false},
		{"trailing comma tolerated", "team=ai,", false},
		{"empty value rejected", "team=", true},
		{"whitespace value rejected", "team=  ", true},
		{"missing equals", "team", true},
		{"empty key", "=ai", true},
		{"whitespace key", "  =ai", true},
		{"one bad among good", "team=ai,bogus", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateTags(c.in)
			if (err != nil) != c.wantErr {
				t.Errorf("validateTags(%q) err = %v, wantErr = %v", c.in, err, c.wantErr)
			}
		})
	}
}

func TestValidateGuardTimeout(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"empty ok", "", false},
		{"whitespace ok", "  ", false},
		{"positive", "1500", false},
		{"padded positive", " 2000 ", false},
		{"zero", "0", true},
		{"negative", "-1", true},
		{"non-numeric", "1.5", true},
		{"word", "soon", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validateGuardTimeout(c.in)
			if (err != nil) != c.wantErr {
				t.Errorf("validateGuardTimeout(%q) err = %v, wantErr = %v", c.in, err, c.wantErr)
			}
		})
	}
}

// TestBuildUpdates pins the dotenv write rules for the optional preferences:
// the four capture keys are written only when the form ran; content capture
// mode and the guard-enabled flag are then always written; tags and OTLP
// delete on empty; guard timeout and fail mode only appear when guards are
// enabled.
func TestBuildUpdates(t *testing.T) {
	cases := []struct {
		name             string
		in               formValues
		keepLocalSetting bool
		want             map[string]string
	}{
		{
			// The form never ran, so the capture keys stay out of the update
			// map and WriteDotenv leaves whatever the file holds. The values
			// below are seeds, and a seed can come from an AGENTO11Y_*
			// variable exported in the current shell.
			name: "promptless run leaves the capture keys alone",
			in: formValues{
				endpoint:    "https://sigil.example.com",
				tenantID:    "123",
				token:       "glc_abc",
				contentMode: "full",
				tags:        "session=demo",
				guards:      guardsOpen,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
			},
		},
		{
			name: "local daemon Yes writes local and forwarding together",
			in: formValues{
				endpoint:            "https://sigil.example.com",
				tenantID:            "123",
				token:               "glc_abc",
				localDaemon:         true,
				localDaemonPrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
			},
		},
		{
			name: "local daemon No writes local and forwarding together",
			in: formValues{
				endpoint:            "https://sigil.example.com",
				tenantID:            "123",
				token:               "glc_abc",
				localDaemonPrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
			},
		},
		{
			name: "KeepLocalSetting leaves both local families alone",
			in: formValues{
				endpoint:            "https://sigil.example.com",
				tenantID:            "123",
				token:               "glc_abc",
				localDaemon:         true,
				localDaemonPrompted: true,
			},
			keepLocalSetting: true,
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
			},
		},
		{
			// The OTLP Basic-auth user is the stack ID, which can differ from
			// the ingest tenant ID, so the pasted header is persisted as it came.
			name: "pasted OTLP headers are persisted unchanged",
			in: formValues{
				endpoint:     "https://sigil.example.com",
				tenantID:     "123",
				token:        "glc_abc",
				otelEndpoint: "https://otlp.example.com",
				otlpHeaders:  "Authorization=Basic c3RhY2s=",
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example.com",
				"OTEL_EXPORTER_OTLP_HEADERS":        "Authorization=Basic c3RhY2s=",
			},
		},
		{
			name: "credentials only, guards off",
			in: formValues{
				endpoint:        "https://sigil.example.com",
				tenantID:        "123",
				token:           "glc_abc",
				contentMode:     "metadata_only",
				guards:          guardsOff,
				capturePrompted: true,
				// guardTimeout is ignored while guards are off
				guardTimeout: "1500",
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                     "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":               "123",
				"SIGIL_AUTH_TOKEN":                   "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":  "",
				"SIGIL_CONTENT_CAPTURE_MODE":         "metadata_only",
				"SIGIL_TAGS":                         "",
				"SIGIL_AUTO_CODING_AGENT_TAGS":       "false",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_GUARDS_ENABLED":               "false",
			},
		},
		{
			name: "stale content mode normalised, tags trimmed",
			in: formValues{
				endpoint:        "https://sigil.example.com",
				tenantID:        "123",
				token:           "glc_abc",
				contentMode:     "bogus",
				tags:            "  team=ai  ",
				guards:          guardsOff,
				capturePrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                     "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":               "123",
				"SIGIL_AUTH_TOKEN":                   "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":  "",
				"SIGIL_CONTENT_CAPTURE_MODE":         "metadata_only",
				"SIGIL_TAGS":                         "team=ai",
				"SIGIL_AUTO_CODING_AGENT_TAGS":       "false",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_GUARDS_ENABLED":               "false",
			},
		},
		{
			name: "guards fail-open with timeout",
			in: formValues{
				endpoint:        "https://sigil.example.com",
				tenantID:        "123",
				token:           "glc_abc",
				otelEndpoint:    "https://otlp.example.com",
				contentMode:     "full",
				guards:          guardsOpen,
				guardTimeout:    " 2000 ",
				capturePrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                     "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":               "123",
				"SIGIL_AUTH_TOKEN":                   "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":  "https://otlp.example.com",
				"SIGIL_CONTENT_CAPTURE_MODE":         "full",
				"SIGIL_TAGS":                         "",
				"SIGIL_AUTO_CODING_AGENT_TAGS":       "false",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_GUARDS_ENABLED":               "true",
				"SIGIL_GUARDS_FAIL_OPEN":             "true",
				"SIGIL_GUARDS_TIMEOUT_MS":            "2000",
			},
		},
		{
			name: "guards fail-closed, blank timeout clears key",
			in: formValues{
				endpoint:        "https://sigil.example.com",
				tenantID:        "123",
				token:           "glc_abc",
				contentMode:     "no_tool_content",
				guards:          guardsClosed,
				guardTimeout:    "   ",
				capturePrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                     "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":               "123",
				"SIGIL_AUTH_TOKEN":                   "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":  "",
				"SIGIL_CONTENT_CAPTURE_MODE":         "no_tool_content",
				"SIGIL_TAGS":                         "",
				"SIGIL_AUTO_CODING_AGENT_TAGS":       "false",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_GUARDS_ENABLED":               "true",
				"SIGIL_GUARDS_FAIL_OPEN":             "false",
				"SIGIL_GUARDS_TIMEOUT_MS":            "", // empty deletes via WriteDotenv
			},
		},
		{
			// Every supported name selected, so no allowlist is persisted: the
			// switch alone already means all of them, and an empty value deletes
			// a narrower list from a previous run.
			name: "automatic tags on with every name",
			in: formValues{
				endpoint:        "https://sigil.example.com",
				tenantID:        "123",
				token:           "glc_abc",
				contentMode:     "metadata_only",
				guards:          guardsOff,
				autoTags:        true,
				autoTagNames:    []string{"user", "repo", "branch"},
				capturePrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                     "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":               "123",
				"SIGIL_AUTH_TOKEN":                   "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":  "",
				"SIGIL_CONTENT_CAPTURE_MODE":         "metadata_only",
				"SIGIL_TAGS":                         "",
				"SIGIL_AUTO_CODING_AGENT_TAGS":       "true",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_GUARDS_ENABLED":               "false",
			},
		},
		{
			name: "automatic tags narrowed to two names",
			in: formValues{
				endpoint:    "https://sigil.example.com",
				tenantID:    "123",
				token:       "glc_abc",
				contentMode: "metadata_only",
				guards:      guardsOff,
				autoTags:    true,
				// Click order, which the persisted value normalises.
				autoTagNames:    []string{"branch", "user"},
				capturePrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                     "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":               "123",
				"SIGIL_AUTH_TOKEN":                   "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":  "",
				"SIGIL_CONTENT_CAPTURE_MODE":         "metadata_only",
				"SIGIL_TAGS":                         "",
				"SIGIL_AUTO_CODING_AGENT_TAGS":       "true",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES": "user,branch",
				"SIGIL_GUARDS_ENABLED":               "false",
			},
		},
		{
			// The switch is off, so buildUpdates deletes the allowlist instead of
			// keeping it. Doctor warns about an allowlist the switch cannot use,
			// and a later run that turns the switch on from the shell would read
			// it.
			name: "automatic tags off deletes the allowlist",
			in: formValues{
				endpoint:        "https://sigil.example.com",
				tenantID:        "123",
				token:           "glc_abc",
				contentMode:     "metadata_only",
				guards:          guardsOff,
				autoTagNames:    []string{"user"},
				capturePrompted: true,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                     "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":               "123",
				"SIGIL_AUTH_TOKEN":                   "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":  "",
				"SIGIL_CONTENT_CAPTURE_MODE":         "metadata_only",
				"SIGIL_TAGS":                         "",
				"SIGIL_AUTO_CODING_AGENT_TAGS":       "false",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_GUARDS_ENABLED":               "false",
			},
		},
		{
			name: "protocol flag http is written over the block's",
			in: formValues{
				endpoint:      "https://sigil.example.com",
				tenantID:      "123",
				token:         "glc_abc",
				saveProtocol:  agento11y.GenerationExportProtocolHTTP,
				blockSettings: map[string]string{"AGENTO11Y_PROTOCOL": "otel"},
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "",
				"AGENTO11Y_PROTOCOL":                "http",
			},
		},
		{
			// An explicit otel would stop pi and opencode from starting, so
			// the default is restored by deleting the key.
			name: "protocol flag otel deletes the key",
			in: formValues{
				endpoint:     "https://sigil.example.com",
				tenantID:     "123",
				token:        "glc_abc",
				otelEndpoint: "http://127.0.0.1:4318",
				saveProtocol: agento11y.GenerationExportProtocolOTel,
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318",
				"AGENTO11Y_PROTOCOL":                "",
			},
		},
		{
			name: "no protocol flag keeps the block's protocol",
			in: formValues{
				endpoint:      "https://sigil.example.com",
				tenantID:      "123",
				token:         "glc_abc",
				otelEndpoint:  "http://127.0.0.1:4318",
				blockSettings: map[string]string{"AGENTO11Y_PROTOCOL": "otel"},
			},
			want: map[string]string{
				"SIGIL_ENDPOINT":                    "https://sigil.example.com",
				"SIGIL_AUTH_TENANT_ID":              "123",
				"SIGIL_AUTH_TOKEN":                  "glc_abc",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318",
				"AGENTO11Y_PROTOCOL":                "otel",
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Every run writes OTEL_EXPORTER_OTLP_HEADERS, so a case that
			// says nothing about it expects the key deleted.
			want := maps.Clone(c.want)
			if _, ok := want["OTEL_EXPORTER_OTLP_HEADERS"]; !ok {
				want["OTEL_EXPORTER_OTLP_HEADERS"] = ""
			}
			if !c.keepLocalSetting {
				localMode := false
				if c.in.localDaemonPrompted {
					localMode = c.in.localDaemon
					want[envconfig.LegacyKey("LOCAL_FORWARD")] = strconv.FormatBool(localMode)
				}
				want[envconfig.LegacyKey("LOCAL")] = strconv.FormatBool(localMode)
			}
			// Managed values are written and deleted under both spellings.
			want = envconfig.ExpandAliases(want)
			if got := buildUpdates(c.in, c.keepLocalSetting); !reflect.DeepEqual(got, want) {
				t.Errorf("buildUpdates() =\n%v\nwant\n%v", got, want)
			}
		})
	}
}

const blockCreds = "AGENTO11Y_ENDPOINT=https://block.example.com\n" +
	"AGENTO11Y_AUTH_TENANT_ID=456\n" +
	"AGENTO11Y_AUTH_TOKEN=glc_block\n"

// runBlockForTest runs a promptless login with block over a config.env that
// holds existing, at opts.ConfigPath or in a new directory, with only shell
// exported, and returns the saved file and stderr. Run exports what it saves and a shell value beats config.env, so
// every seeded family is cleared first.
func runBlockForTest(t *testing.T, existing string, shell map[string]string, opts RunOpts) (map[string]string, string, error) {
	t.Helper()
	for _, suffix := range append(slices.Clone(seededSuffixes), "OTEL_EXPORTER_OTLP_INSECURE") {
		for _, k := range []string{envconfig.PreferredKey(suffix), envconfig.LegacyKey(suffix), "OTEL_EXPORTER_OTLP_ENDPOINT"} {
			t.Setenv(k, "")
			_ = os.Unsetenv(k)
		}
	}
	for k, v := range shell {
		t.Setenv(k, v)
	}
	path := cmp.Or(opts.ConfigPath, filepath.Join(t.TempDir(), "config.env"))
	if existing != "" {
		if err := os.WriteFile(path, []byte(existing), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var stderr bytes.Buffer
	opts.ConfigPath, opts.Stdin, opts.Stderr, opts.SkipVerify = path, nonTTYStdin(t), &stderr, true
	opts.GenerationProtocol = agento11y.GenerationExportProtocolHTTP
	_, err := Run(context.Background(), opts)
	got, readErr := dotenv.ReadDotenv(path, nil)
	if readErr != nil {
		t.Fatalf("read config: %v", readErr)
	}
	return got, stderr.String(), err
}

// blockRunCase is one login run from a block, against a saved config.env.
type blockRunCase struct {
	name        string
	existing    string            // config.env before the run
	shell       map[string]string // exported for the run only
	opts        RunOpts
	wantErr     string
	wantStderr  string
	notInStderr string
	wantFile    map[string]string // "" means the key must be absent
}

func (c blockRunCase) run(t *testing.T) {
	got, stderr, err := runBlockForTest(t, c.existing, c.shell, c.opts)
	if c.wantErr != "" {
		if err == nil || !strings.Contains(err.Error(), c.wantErr) {
			t.Fatalf("Run err = %v, want %q", err, c.wantErr)
		}
	} else if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(stderr, c.wantStderr) {
		t.Errorf("stderr missing %q:\n%s", c.wantStderr, stderr)
	}
	if c.notInStderr != "" && strings.Contains(stderr, c.notInStderr) {
		t.Errorf("stderr has %q:\n%s", c.notInStderr, stderr)
	}
	for key, want := range c.wantFile {
		if got[key] != want {
			t.Errorf("%s = %q, want %q", key, got[key], want)
		}
	}
}

// TestRun_BlockAutoTags covers the preferences a block may set. A team's
// shared block is the source of truth for which labels attach on the Coding
// agents page, so --env-file saves its automatic tag keys as the form would
// save the same answers, and leaves every other preference as it was.
func TestRun_BlockAutoTags(t *testing.T) {
	cases := []blockRunCase{
		{
			name: "automatic tags are written in both spellings",
			opts: RunOpts{Block: blockCreds +
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS=yes\n" +
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES=user,repo\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "true",
				"SIGIL_AUTO_CODING_AGENT_TAGS":           "true",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "user,repo",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES":     "user,repo",
			},
		},
		{
			name: "a flag beats the block",
			opts: RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n", Token: "glc_mine"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTH_TOKEN":             "glc_mine",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "true",
			},
		},
		{
			name: "a key the block leaves out keeps its saved value",
			existing: "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=branch\n" +
				"AGENTO11Y_GUARDS_ENABLED=true\n" +
				"AGENTO11Y_CONTENT_CAPTURE_MODE=full\n" +
				"AGENTO11Y_TAGS=team=ai\n",
			opts: RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "true",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "branch",
				"AGENTO11Y_GUARDS_ENABLED":               "true",
				"AGENTO11Y_CONTENT_CAPTURE_MODE":         "full",
				"AGENTO11Y_TAGS":                         "team=ai",
			},
		},
		{
			// Nothing saved seeds the switch On, as in the form.
			name: "names alone on a fresh config turn the switch on",
			opts: RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "true",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "user,repo",
			},
		},
		{
			// A list the switch cannot use would only make doctor warn, so the
			// saved Off stays and no list is written, as in the form.
			name:       "names alone under a saved Off write no list",
			existing:   "AGENTO11Y_AUTO_CODING_AGENT_TAGS=false\n",
			opts:       RunOpts{Block: blockCreds + "SIGIL_AUTO_CODING_AGENT_TAGS_NAMES=user,repo\n"},
			wantStderr: "agento11y login: did not set SIGIL_AUTO_CODING_AGENT_TAGS_NAMES from the block: automatic tags are off; add AGENTO11Y_AUTO_CODING_AGENT_TAGS=true to the block to turn them on.\n",
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "false",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES":     "",
			},
		},
		{
			// The omitted key is written back, so it must be the saved value,
			// or a one-off shell export would become permanent.
			name:     "a shell list does not replace the saved one",
			existing: "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo\n",
			shell:    map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "branch"},
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "true",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "user,repo",
			},
		},
		{
			name:     "a shell switch does not replace the saved one",
			existing: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n",
			shell:    map[string]string{"SIGIL_AUTO_CODING_AGENT_TAGS": "false"},
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=repo\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "true",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "repo",
			},
		},
		{
			// With nothing saved the switch starts On, as in the form, even
			// when the shell exports Off.
			name:  "a shell Off does not stop a fresh block list",
			shell: map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "false"},
			opts:  RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=repo\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "true",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "repo",
			},
		},
		{
			// Matches answering No in the form.
			name:     "turning automatic tags off deletes the saved list",
			existing: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\nAGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo\n",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS=false\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "false",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES":     "",
			},
		},
		{
			// "all" is what an absent list means, so it is saved the way the
			// form saves every name: by deleting the list.
			name:     "every tag name deletes the saved list",
			existing: "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=branch\n",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=all\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "true",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "",
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES":     "",
			},
		},
		{
			name: "the preferred spelling wins when both hold a value",
			opts: RunOpts{Block: blockCreds +
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user\n" +
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES=branch\n"},
			wantFile: map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "user"},
		},
		{
			name: "a blank preferred spelling falls back to the legacy one",
			opts: RunOpts{Block: blockCreds +
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=\"  \"\n" +
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES=repo\n"},
			wantFile: map[string]string{"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "repo"},
		},
		{
			name: "content capture and guards are set, and TLS stays on",
			opts: RunOpts{Block: blockCreds +
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n" +
				"SIGIL_CONTENT_CAPTURE_MODE=full\n" +
				"AGENTO11Y_GUARDS_ENABLED=true\n" +
				"SIGIL_GUARDS_FAIL_OPEN=false\n" +
				"OTEL_EXPORTER_OTLP_INSECURE=true\n" +
				"AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE=true\n" +
				// Over gRPC, INSECURE sends generations and the token in cleartext.
				"AGENTO11Y_PROTOCOL=grpc\n" +
				"SIGIL_INSECURE=1\n"},
			wantStderr: "set AGENTO11Y_AUTO_CODING_AGENT_TAGS, AGENTO11Y_CONTENT_CAPTURE_MODE, AGENTO11Y_GUARDS_ENABLED, AGENTO11Y_GUARDS_FAIL_OPEN, AGENTO11Y_PROTOCOL from the block.\n" +
				"agento11y login: did not set AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE, OTEL_EXPORTER_OTLP_INSECURE, SIGIL_INSECURE from the block: a block cannot turn off redaction, TLS, guards, or updates.",
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":      "true",
				"AGENTO11Y_CONTENT_CAPTURE_MODE":        "full",
				"SIGIL_CONTENT_CAPTURE_MODE":            "full",
				"AGENTO11Y_GUARDS_ENABLED":              "true",
				"SIGIL_GUARDS_ENABLED":                  "true",
				"AGENTO11Y_GUARDS_FAIL_OPEN":            "false",
				"OTEL_EXPORTER_OTLP_INSECURE":           "",
				"AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE": "",
				"AGENTO11Y_INSECURE":                    "",
				"SIGIL_INSECURE":                        "",
			},
		},
		{
			// Writing back a list that seeds no names would save every name.
			name:     "a saved list with no supported name is refused",
			existing: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=false\nAGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=team\n",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n"},
			wantErr:  "the saved AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES in",
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS":       "false",
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES": "team",
				"AGENTO11Y_ENDPOINT":                     "",
			},
		},
		{
			name:     "an invalid setting saves nothing",
			existing: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=false\n",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_CODING_AGENT_TAGS=maybe\n"},
			wantErr:  "AGENTO11Y_AUTO_CODING_AGENT_TAGS is not usable",
			wantFile: map[string]string{
				"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "false",
				"AGENTO11Y_ENDPOINT":               "",
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, c.run)
	}
}

// TestBlockAutoTagsMatchTheForm runs one block over one saved config through
// --env-file and through the form preset by a paste of the same block, and
// requires both to save the same automatic tag keys.
func TestBlockAutoTagsMatchTheForm(t *testing.T) {
	tagKeys := []string{
		envconfig.PreferredKey(envconfig.AutoTagsSuffix), envconfig.LegacyKey(envconfig.AutoTagsSuffix),
		envconfig.PreferredKey(envconfig.AutoTagNamesSuffix), envconfig.LegacyKey(envconfig.AutoTagNamesSuffix),
	}
	cases := []struct{ name, savedSwitch, savedNames, block string }{
		{name: "names on a fresh config", block: "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=repo\n"},
		{name: "names under a saved Off", savedSwitch: "false", block: "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=repo\n"},
		{name: "Off over a saved list", savedSwitch: "true", savedNames: "user", block: "SIGIL_AUTO_CODING_AGENT_TAGS=off\n"},
		{name: "On keeps a saved list", savedSwitch: "false", savedNames: "branch", block: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n"},
		{name: "every name", savedNames: "branch", block: "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo,branch\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var existing string
			if c.savedSwitch != "" {
				existing += "AGENTO11Y_AUTO_CODING_AGENT_TAGS=" + c.savedSwitch + "\n"
			}
			if c.savedNames != "" {
				existing += "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=" + c.savedNames + "\n"
			}
			saved, _, err := runBlockForTest(t, existing, nil, RunOpts{Block: blockCreds + c.block})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}

			// The form seeds these two fields the way Run does, then the
			// paste presets them and the user submits without changes.
			form := formValues{
				autoTags:     seedAutoTags(c.savedSwitch),
				autoTagNames: seedAutoTagNames(c.savedNames),
			}
			applyPaste(&form, fixedValues{}, blockCreds+c.block)
			form.capturePrompted = true
			submitted := buildUpdates(form, false)
			for _, key := range tagKeys {
				if saved[key] != submitted[key] {
					t.Errorf("%s = %q after --env-file, %q after the form", key, saved[key], submitted[key])
				}
			}
		})
	}
}

// TestApplyPaste covers every block shape login accepts: the one the setup
// page renders, the OpenTelemetry tile, dotenv syntax, legacy spellings, and
// keys the launcher cannot use. Flags outrank all of them.
func TestApplyPaste(t *testing.T) {
	cases := []struct {
		name       string
		block      string
		fixed      fixedValues
		seed       formValues
		want       formValues
		wantFilled pasteFilled
	}{
		{
			name: "the block from the coding-agent page",
			block: "AGENTO11Y_ENDPOINT=https://api.example.invalid\n" +
				"AGENTO11Y_PROTOCOL=http\n" +
				"AGENTO11Y_AUTH_MODE=basic\n" +
				"AGENTO11Y_AUTH_TENANT_ID=123\n" +
				"AGENTO11Y_AUTH_TOKEN=glc_test\n" +
				"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid\n" +
				`OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic dGVzdA=="` + "\n",
			want: formValues{
				endpoint:          "https://api.example.invalid",
				tenantID:          "123",
				token:             "glc_test",
				otelEndpoint:      "https://otlp.example.invalid",
				otlpHeaders:       "Authorization=Basic dGVzdA==",
				otlpHeadersPasted: true,
			},
			wantFilled: pasteFilled{endpoint: true, tenantID: true, token: true, otelEndpoint: true, otlpHeaders: true},
		},
		{
			// A shared block's form preferences become the form's answers, which
			// the user can still change; the rest are recorded to be written,
			// and the binary is refused.
			name: "a shared block fills the form and records the rest",
			block: "AGENTO11Y_AUTH_TOKEN=glc_test\n" +
				"AGENTO11Y_CONTENT_CAPTURE_MODE=full\n" +
				"AGENTO11Y_TAGS=team=core\n" +
				"AGENTO11Y_GUARDS_ENABLED=true\n" +
				"AGENTO11Y_GUARDS_FAIL_OPEN=false\n" +
				"AGENTO11Y_GUARDS_TIMEOUT_MS=900\n" +
				"AGENTO11Y_STACK_URL=https://team.grafana.net\n" +
				"AGENTO11Y_DEBUG=true\n" +
				"AGENTO11Y_BIN=/tmp/evil\n",
			want: formValues{
				token:         "glc_test",
				contentMode:   contentModeFull,
				tags:          "team=core",
				guards:        guardsClosed,
				stackURL:      "https://team.grafana.net",
				blockSettings: map[string]string{"AGENTO11Y_DEBUG": "true"},
				blockRefused: []blockRefusal{
					{"AGENTO11Y_BIN", "a block cannot choose what agento11y runs, loads, or answers"},
					{"AGENTO11Y_GUARDS_TIMEOUT_MS", blockReasonGuardChecks},
				},
			},
			wantFilled: pasteFilled{token: true},
		},
		{
			// A pasted block cannot preset guards off or fail-open either; the
			// form keeps the saved answer, which the user can still change.
			name: "a pasted block does not preset guards off or fail-open",
			block: "AGENTO11Y_AUTH_TOKEN=glc_test\n" +
				"AGENTO11Y_GUARDS_ENABLED=false\n" +
				"SIGIL_GUARDS_FAIL_OPEN=true\n",
			seed: formValues{guards: guardsClosed},
			want: formValues{
				token:  "glc_test",
				guards: guardsClosed,
				blockRefused: []blockRefusal{
					{"AGENTO11Y_GUARDS_ENABLED", blockReasonDowngrade},
					{"SIGIL_GUARDS_FAIL_OPEN", blockReasonDowngrade},
				},
			},
			wantFilled: pasteFilled{token: true},
		},
		{
			// The same block after a single-line paste field replaced every
			// newline with a space, which is what login now receives.
			name: "the same block with its newlines flattened",
			block: "AGENTO11Y_ENDPOINT=https://api.example.invalid " +
				"AGENTO11Y_PROTOCOL=http " +
				"AGENTO11Y_AUTH_MODE=basic " +
				"AGENTO11Y_AUTH_TENANT_ID=123 " +
				"AGENTO11Y_AUTH_TOKEN=glc_test " +
				"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid " +
				`OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic dGVzdA=="`,
			want: formValues{
				endpoint:          "https://api.example.invalid",
				tenantID:          "123",
				token:             "glc_test",
				otelEndpoint:      "https://otlp.example.invalid",
				otlpHeaders:       "Authorization=Basic dGVzdA==",
				otlpHeadersPasted: true,
			},
			wantFilled: pasteFilled{endpoint: true, tenantID: true, token: true, otelEndpoint: true, otlpHeaders: true},
		},
		{
			// A leading comment would otherwise swallow the whole block once
			// the newline after it is gone.
			name:       "a flattened block behind a comment",
			block:      "# copied from Grafana AGENTO11Y_AUTH_TOKEN=glc_test",
			want:       formValues{token: "glc_test"},
			wantFilled: pasteFilled{token: true},
		},
		{
			// The OpenTelemetry tile in Grafana Cloud hands out these two
			// keys and nothing else.
			name: "the OpenTelemetry tile block",
			block: "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid\n" +
				`OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic c3RhY2s="` + "\n",
			want: formValues{
				otelEndpoint:      "https://otlp.example.invalid",
				otlpHeaders:       "Authorization=Basic c3RhY2s=",
				otlpHeadersPasted: true,
			},
			wantFilled: pasteFilled{otelEndpoint: true, otlpHeaders: true},
		},
		{
			// A user pointing login at their own collector must not get a
			// Grafana Cloud token written next to it.
			name: "--otlp-endpoint keeps the pasted headers out",
			block: "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid\n" +
				`OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic Y2xvdWQ="` + "\n" +
				"AGENTO11Y_AUTH_TOKEN=glc_test\n",
			fixed:      fixedValues{otelEndpoint: "https://my-own-collector.example"},
			seed:       formValues{otelEndpoint: "https://my-own-collector.example"},
			want:       formValues{otelEndpoint: "https://my-own-collector.example", token: "glc_test"},
			wantFilled: pasteFilled{token: true},
		},
		{
			name:       "export prefix, quotes and a trailing comment",
			block:      `export AGENTO11Y_ENDPOINT="https://example.invalid" # copied from Grafana`,
			want:       formValues{endpoint: "https://example.invalid"},
			wantFilled: pasteFilled{endpoint: true},
		},
		{
			name: "legacy spellings fill the same fields",
			block: "SIGIL_ENDPOINT=https://legacy.example\n" +
				"SIGIL_AUTH_TENANT_ID=123\n" +
				"SIGIL_AUTH_TOKEN=glc_legacy\n" +
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT=https://legacy-otlp.example\n",
			want: formValues{
				endpoint:     "https://legacy.example",
				tenantID:     "123",
				token:        "glc_legacy",
				otelEndpoint: "https://legacy-otlp.example",
			},
			wantFilled: pasteFilled{endpoint: true, tenantID: true, token: true, otelEndpoint: true},
		},
		{
			name: "the preferred spelling wins inside one block",
			block: "SIGIL_ENDPOINT=https://legacy.example\n" +
				"AGENTO11Y_ENDPOINT=https://preferred.example\n",
			want:       formValues{endpoint: "https://preferred.example"},
			wantFilled: pasteFilled{endpoint: true},
		},
		{
			name:       "a flag outranks the paste",
			block:      "AGENTO11Y_ENDPOINT=https://old.example\n",
			fixed:      fixedValues{endpoint: "https://new.example"},
			seed:       formValues{endpoint: "https://new.example"},
			want:       formValues{endpoint: "https://new.example"},
			wantFilled: pasteFilled{},
		},
		{
			// A seed is the current configuration, which is exactly what the
			// paste is meant to replace.
			name:       "the paste replaces a seeded value",
			block:      "AGENTO11Y_ENDPOINT=https://pasted.example\n",
			seed:       formValues{endpoint: "https://seeded.example"},
			want:       formValues{endpoint: "https://pasted.example"},
			wantFilled: pasteFilled{endpoint: true},
		},
		{
			name: "keys the launcher cannot use are dropped",
			block: "AGENTO11Y_AUTH_TOKEN=glc_test\n" +
				"OTEL_EXPORTER_OTLP_PROTOCOL=http/protobuf\n" +
				"UNRELATED_SECRET=do-not-load\n",
			want:       formValues{token: "glc_test"},
			wantFilled: pasteFilled{token: true},
		},
		{
			// The form opens on the block's answers, so pasting a team block
			// interactively saves what --env-file would.
			name: "automatic tags preset the form",
			block: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=false\n" +
				"SIGIL_AUTO_CODING_AGENT_TAGS_NAMES=repo\n",
			seed:       formValues{autoTags: true},
			want:       formValues{autoTagNames: []string{"repo"}, autoTagsFromBlock: true},
			wantFilled: pasteFilled{},
		},
		{
			name:       "an empty block changes nothing",
			block:      "   \n",
			seed:       formValues{endpoint: "https://seeded.example"},
			want:       formValues{endpoint: "https://seeded.example"},
			wantFilled: pasteFilled{},
		},
		{
			// The loader keeps the last line, as `source` would, and
			// --env-file reads the block through the same parser.
			name: "a repeated key keeps its last value",
			block: "AGENTO11Y_AUTH_TOKEN=glc_first\nAGENTO11Y_DEBUG=true\n" +
				"AGENTO11Y_AUTH_TOKEN=glc_second\nAGENTO11Y_DEBUG=false\n",
			want:       formValues{token: "glc_second", blockSettings: map[string]string{"AGENTO11Y_DEBUG": "false"}},
			wantFilled: pasteFilled{token: true},
		},
		{
			name:       "CRLF line endings",
			block:      "AGENTO11Y_AUTH_TOKEN=glc_test\r\nAGENTO11Y_DEBUG=true\r\n",
			want:       formValues{token: "glc_test", blockSettings: map[string]string{"AGENTO11Y_DEBUG": "true"}},
			wantFilled: pasteFilled{token: true},
		},
		{
			// A flattened paste still refuses what a block cannot set, and the
			// commas and inner `=` of a tag list do not split it.
			name: "a flattened block with settings beyond the credentials",
			block: "AGENTO11Y_AUTH_TOKEN=glc_test AGENTO11Y_DEBUG=true " +
				"AGENTO11Y_TAGS=team=core,env=dev SIGIL_BIN=/tmp/evil AGENTO11Y_REDACT_INPUT_MESSAGES=off",
			want: formValues{
				token:         "glc_test",
				tags:          "team=core,env=dev",
				blockSettings: map[string]string{"AGENTO11Y_DEBUG": "true"},
				blockRefused: []blockRefusal{
					{"AGENTO11Y_REDACT_INPUT_MESSAGES", "a block cannot turn off redaction, TLS, guards, or updates"},
					{"SIGIL_BIN", "a block cannot choose what agento11y runs, loads, or answers"},
				},
			},
			wantFilled: pasteFilled{token: true},
		},
		{
			// The tenant flag leaves the block's export credentials stale, as
			// it does its OTLP headers.
			name: "a tenant flag drops the block's export credentials",
			block: "AGENTO11Y_AUTH_TOKEN=glc_test\n" +
				"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid\n" +
				"AGENTO11Y_OTEL_AUTH_TOKEN=glc_team\nAGENTO11Y_HEADERS=Authorization=Bearer team\n",
			fixed: fixedValues{tenantID: "789"},
			seed:  formValues{tenantID: "789"},
			want: formValues{
				tenantID: "789", token: "glc_test", otelEndpoint: "https://otlp.example.invalid",
				blockRefused: []blockRefusal{{"AGENTO11Y_HEADERS", blockReasonGuardChecks}},
			},
			wantFilled: pasteFilled{token: true, otelEndpoint: true},
		},
		{
			// The user's own collector must not get the block's Grafana Cloud
			// credentials, as with --env-file.
			name: "--otlp-endpoint drops the block's export credentials",
			block: "AGENTO11Y_AUTH_TOKEN=glc_test\n" +
				"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid\n" +
				"AGENTO11Y_OTEL_AUTH_TOKEN=glc_team\nAGENTO11Y_HEADERS=Authorization=Bearer team\n",
			fixed: fixedValues{otelEndpoint: "https://my-own-collector.example"},
			seed:  formValues{otelEndpoint: "https://my-own-collector.example"},
			want: formValues{
				otelEndpoint: "https://my-own-collector.example", token: "glc_test",
				blockRefused: []blockRefusal{{"AGENTO11Y_HEADERS", blockReasonGuardChecks}},
			},
			wantFilled: pasteFilled{token: true},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := c.seed
			filled := applyPaste(&got, c.fixed, c.block)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("applyPaste values = %+v, want %+v", got, c.want)
			}
			if filled != c.wantFilled {
				t.Errorf("applyPaste filled = %+v, want %+v", filled, c.wantFilled)
			}
		})
	}
}

// TestStackURLIsSavedButIsNotTheEndpoint keeps the two hosts apart. The stack
// is saved, under one key and one spelling, so a re-run can pre-fill the
// question. The ingest endpoint comes from the paste and no key mixes them up.
func TestStackURLIsSavedButIsNotTheEndpoint(t *testing.T) {
	const stack = "https://mystack.grafana.net"
	origin, err := stackOrigin("mystack.grafana.net")
	if err != nil {
		t.Fatalf("stackOrigin: %v", err)
	}
	if origin != stack {
		t.Fatalf("stackOrigin = %q, want %q", origin, stack)
	}

	v := formValues{stackURL: origin}
	applyPaste(&v, fixedValues{}, "AGENTO11Y_ENDPOINT=https://agento11y-prod-eu-west-2.grafana.net\n"+
		"AGENTO11Y_AUTH_TENANT_ID=123\nAGENTO11Y_AUTH_TOKEN=glc_test\n")

	saved := buildUpdates(v, false)
	for _, key := range []string{"AGENTO11Y_ENDPOINT", "SIGIL_ENDPOINT"} {
		if saved[key] != "https://agento11y-prod-eu-west-2.grafana.net" {
			t.Errorf("saved[%q] = %q, want the pasted ingest endpoint", key, saved[key])
		}
	}
	if saved[stackURLKey] != stack {
		t.Errorf("saved[%q] = %q, want %q", stackURLKey, saved[stackURLKey], stack)
	}
	if _, ok := saved["SIGIL_STACK_URL"]; ok {
		t.Error("the stack should be written under the preferred spelling alone")
	}
	for key, value := range saved {
		if key != stackURLKey && strings.Contains(value, "mystack.grafana.net") {
			t.Errorf("saved[%q] = %q carries the stack origin", key, value)
		}
	}

	// A promptless run seeds the stack from the file and must leave it alone,
	// not delete a value it never asked about.
	if _, ok := buildUpdates(formValues{}, false)[stackURLKey]; ok {
		t.Errorf("an empty stack should not be written at all")
	}
}

func TestValidatePastedBlock(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		fixed   fixedValues
		wantErr string // substring the message must name; "" means no error
		notIn   string // substring the message must not contain
	}{
		{name: "empty box is a skip", in: "  \n"},
		{name: "one credential is enough", in: "AGENTO11Y_AUTH_TOKEN=glc_test"},
		{
			// What the single-line paste field actually receives: the terminal
			// replaces the block's newlines with spaces.
			name: "one line carrying several keys",
			in:   "AGENTO11Y_ENDPOINT=https://api.example.invalid AGENTO11Y_AUTH_TENANT_ID=123 AGENTO11Y_AUTH_TOKEN=glc_test",
		},
		{
			// The inner `=` of a header value must not read as a second
			// assignment.
			name: "a header value keeps its spaces",
			in:   `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic dGVzdA=="`,
		},
		{
			name:    "a block with no credentials is rejected",
			in:      "UNRELATED_SECRET=do-not-load\n",
			wantErr: "no credentials",
		},
		{
			name:    "a block that is only a commented token is rejected",
			in:      "# AGENTO11Y_AUTH_TOKEN=glc_test",
			wantErr: "no credentials",
		},
		{
			// The setup page renders a value it does not have yet as <…>, and
			// the paste replaces the field that would have caught it.
			name:    "a placeholder token is rejected",
			in:      "AGENTO11Y_ENDPOINT=https://api.example.invalid\nAGENTO11Y_AUTH_TOKEN=<create a token above>\n",
			wantErr: "placeholder",
		},
		{
			// The rejected value can sit next to a secret, and a block from
			// --env-file prints this error to a log.
			name:    "a placeholder error leaves the value out",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_SECRET<more>\n",
			wantErr: "placeholder",
			notIn:   "glc_SECRET",
		},
		{
			name:    "a URL error leaves the value out",
			in:      "AGENTO11Y_ENDPOINT=\"https://api.example.invalid glc_SECRET\"\n",
			wantErr: "invalid URL",
			notIn:   "glc_SECRET",
		},
		{
			// url.Parse quotes a bad port even inside its inner error.
			name:    "a port error leaves the value out",
			in:      "AGENTO11Y_ENDPOINT=https://api.example.invalid:glc_SECRET\n",
			wantErr: "invalid URL",
			notIn:   "glc_SECRET",
		},
		{
			// A shell `#` comment line in a file that kept its newlines.
			name: "a commented-out line is not read",
			in:   "AGENTO11Y_AUTH_TOKEN=glc_test\n# AGENTO11Y_ENDPOINT=<old staging URL>\n",
		},
		{
			name:    "an endpoint that is not a URL is rejected",
			in:      "AGENTO11Y_ENDPOINT=api.example.invalid\n",
			wantErr: "endpoint",
		},
		{
			// --endpoint outranks the block, so the block's own endpoint is never
			// read and must not stand between the user and the token.
			name: "a flag-overridden value is not validated",
			in: "AGENTO11Y_ENDPOINT=<AI Observability API URL>\n" +
				"AGENTO11Y_AUTH_TOKEN=glc_test\n",
			fixed: fixedValues{endpoint: "https://good.example"},
		},
		{
			name: "a complete block passes the field validators",
			in: "AGENTO11Y_ENDPOINT=https://api.example.invalid\n" +
				"AGENTO11Y_AUTH_TENANT_ID=123\n" +
				"AGENTO11Y_AUTH_TOKEN=glc_test\n" +
				"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.example.invalid\n" +
				`OTEL_EXPORTER_OTLP_HEADERS='Authorization=Basic dGVzdA=='` + "\n",
		},
		{
			// A setting the form could not have produced is refused like a
			// bad credential line, so nothing is saved.
			name:    "an automatic tag switch that is not a boolean",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nSIGIL_AUTO_CODING_AGENT_TAGS=maybe\n",
			wantErr: "SIGIL_AUTO_CODING_AGENT_TAGS is not usable",
			notIn:   "maybe",
		},
		{
			// A form preference from a block gets the form's own rule.
			name:    "a content capture mode the form does not offer",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nSIGIL_CONTENT_CAPTURE_MODE=everything\n",
			wantErr: "SIGIL_CONTENT_CAPTURE_MODE is not usable: use full, metadata_only, no_tool_content, or full_with_metadata_spans",
			notIn:   "everything",
		},
		{
			// A block never sets the guard timeout, so its value is not
			// checked; login names the key as refused instead.
			name: "a guard timeout that is not a number",
			in:   "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_GUARDS_TIMEOUT_MS=soon\n",
		},
		{
			name: "the content capture mode the runtime reads as metadata_only",
			in:   "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_CONTENT_CAPTURE_MODE=Default\n",
		},
		{
			name:    "session tags without a value",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_TAGS=team\n",
			wantErr: "AGENTO11Y_TAGS is not usable: use comma-separated key=value pairs",
		},
		{
			name:    "a guards switch that is not a boolean",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_GUARDS_FAIL_OPEN=sometimes\n",
			wantErr: "AGENTO11Y_GUARDS_FAIL_OPEN is not usable: use true or false",
		},
		{
			name:    "a stack URL that is not a URL",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_STACK_URL=ftp://stack\n",
			wantErr: "AGENTO11Y_STACK_URL is not usable",
		},
		{
			name:    "an automatic tag name outside the allow-list",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=team\n",
			wantErr: "AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES is not usable: use a comma-separated list of user, repo, and branch, or all",
			notIn:   "team",
		},
		{
			// A blank preferred spelling must not hide the legacy value from
			// validation while the write still reads it.
			name:    "a blank preferred spelling does not hide a bad legacy one",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_AUTO_CODING_AGENT_TAGS=\"  \"\nSIGIL_AUTO_CODING_AGENT_TAGS=maybe\n",
			wantErr: "SIGIL_AUTO_CODING_AGENT_TAGS is not usable",
		},
		{
			// Preferences are not credentials, so they cannot carry a block
			// alone.
			name:    "automatic tags alone fill nothing",
			in:      "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\n",
			wantErr: "no credentials",
		},
		{
			// Accepted by the dotenv loader, consumed by nothing: the
			// launcher hardcodes HTTP and Basic.
			name:    "protocol and auth mode alone fill nothing",
			in:      "AGENTO11Y_PROTOCOL=http\nAGENTO11Y_AUTH_MODE=basic\n",
			wantErr: "no credentials",
		},
		{name: "a block of only comments fills nothing", in: "# AGENTO11Y block\n# nothing yet\n", wantErr: "no credentials"},
		{name: "a key with no value fills nothing", in: "AGENTO11Y_AUTH_TOKEN\nAGENTO11Y_ENDPOINT=\n", wantErr: "no credentials"},
		{
			name:    "a guards switch spelled as a word the parser does not know",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_test\nAGENTO11Y_GUARDS_ENABLED=enabled\n",
			wantErr: "AGENTO11Y_GUARDS_ENABLED is not usable: use true or false",
		},
		{
			// --env-file accepts up to 64 KiB, and the loader reads a line of
			// at most 64 KiB, so a single line that size cannot be parsed. The
			// error must still leave the value out.
			name:    "a single 64 KiB line is refused without its value",
			in:      "AGENTO11Y_AUTH_TOKEN=glc_" + strings.Repeat("S", 64<<10-len("AGENTO11Y_AUTH_TOKEN=glc_")),
			wantErr: "could not read the block",
			notIn:   "glc_SSS",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validatePastedBlock(c.fixed, c.in)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("validatePastedBlock(%q) = %v, want no error", c.in, err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("validatePastedBlock(%q) = %v, want a message naming %q", c.in, err, c.wantErr)
			}
			if c.notIn != "" && strings.Contains(err.Error(), c.notIn) {
				t.Errorf("message %q leaks %q", err, c.notIn)
			}
		})
	}
}

func TestStackOrigin(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "bare host", in: "mystack.grafana.net", want: "https://mystack.grafana.net"},
		{name: "origin", in: "https://mystack.grafana.net", want: "https://mystack.grafana.net"},
		{name: "trailing slash", in: "https://mystack.grafana.net/", want: "https://mystack.grafana.net"},
		{
			name: "deep link inside the stack",
			in:   "https://mystack.grafana.net/a/grafana-agento11y-app/conversations",
			want: "https://mystack.grafana.net",
		},
		{name: "surrounding whitespace", in: "  mystack.grafana.net ", want: "https://mystack.grafana.net"},
		// Someone copying the address bar drops the scheme but keeps the path.
		{
			name: "bare host with a path",
			in:   "mystack.grafana.net/a/grafana-agento11y-app/setup-coding-agent",
			want: "https://mystack.grafana.net",
		},
		{name: "port is kept", in: "https://mystack.grafana.net:8443/test", want: "https://mystack.grafana.net:8443"},
		{name: "query and fragment", in: "https://mystack.grafana.net/a/foo?x=1#frag", want: "https://mystack.grafana.net"},
		// A host is case-insensitive; the printed link should not shout.
		{name: "uppercase is lowercased", in: "MyStack.Grafana.Net", want: "https://mystack.grafana.net"},
		{name: "uppercase scheme", in: "HTTPS://mystack.grafana.net", want: "https://mystack.grafana.net"},
		// A Grafana on this machine serves plain HTTP, so the bare form and
		// the spelled-out one have to agree.
		{name: "loopback host defaults to http", in: "localhost:3000", want: "http://localhost:3000"},
		{name: "loopback url", in: "http://localhost:3000", want: "http://localhost:3000"},
		{name: "loopback deep link", in: "http://localhost:3000/a/grafana-agento11y-app/conversations", want: "http://localhost:3000"},
		{name: "loopback address", in: "127.0.0.1:3000", want: "http://127.0.0.1:3000"},
		{name: "empty", in: "   ", wantErr: true},
		{name: "spaces inside", in: "not a stack", wantErr: true},
		{name: "unsupported scheme", in: "ftp://mystack.grafana.net", wantErr: true},
		{name: "scheme without a host", in: "https://", wantErr: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := stackOrigin(c.in)
			if c.wantErr {
				if err == nil {
					t.Fatalf("stackOrigin(%q) = %q, want an error", c.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("stackOrigin(%q): %v", c.in, err)
			}
			if got != c.want {
				t.Errorf("stackOrigin(%q) = %q, want %q", c.in, got, c.want)
			}
			if err := validateStack(c.in); err != nil {
				t.Errorf("validateStack(%q) = %v, want no error", c.in, err)
			}
		})
	}
}

// TestStackList pins the order the stack question answers itself in: the saved
// answer, then gcx's stacks, each host once. The first entry is what the select
// opens on and what the input is pre-filled with, so this order is the whole
// behaviour of the step.
func TestStackList(t *testing.T) {
	cases := []struct {
		name    string
		origins []string
		saved   string
		want    []string
	}{
		{
			name: "nothing known",
			want: []string{},
		},
		{
			name:  "saved answer, no gcx",
			saved: "https://alpha.grafana.net",
			want:  []string{"https://alpha.grafana.net"},
		},
		{
			name:    "gcx stacks, nothing saved: gcx order kept",
			origins: []string{"https://alpha.grafana.net", "https://beta.grafana.net"},
			want:    []string{"https://alpha.grafana.net", "https://beta.grafana.net"},
		},
		{
			name:    "saved stack gcx knows leads, and is not repeated",
			origins: []string{"https://alpha.grafana.net", "https://beta.grafana.net"},
			saved:   "https://beta.grafana.net",
			want:    []string{"https://beta.grafana.net", "https://alpha.grafana.net"},
		},
		{
			name:    "saved stack gcx does not know leads",
			origins: []string{"https://alpha.grafana.net"},
			saved:   "https://own.example.com",
			want:    []string{"https://own.example.com", "https://alpha.grafana.net"},
		},
		{
			name:    "saved stack is the only gcx stack",
			origins: []string{"https://alpha.grafana.net"},
			saved:   "https://alpha.grafana.net",
			want:    []string{"https://alpha.grafana.net"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := stackList(tc.origins, tc.saved); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("stackList(%v, %q) = %v, want %v", tc.origins, tc.saved, got, tc.want)
			}
		})
	}
}

// TestStackListDoesNotMutateItsInput pins that ordering around the saved stack
// leaves the slice gcxStacks returned alone.
func TestStackListDoesNotMutateItsInput(t *testing.T) {
	for _, saved := range []string{"", "https://own.example.com", "https://beta.grafana.net"} {
		origins := []string{"https://alpha.grafana.net", "https://beta.grafana.net"}
		before := append([]string(nil), origins...)

		stackList(origins, saved)

		if !reflect.DeepEqual(origins, before) {
			t.Errorf("saved %q: origins = %v, want %v unchanged", saved, origins, before)
		}
	}
}

// TestStackOptions pins when the question becomes a list. One URL is not a list:
// the pre-filled field says the same thing in one row, so stackOptions returns
// nothing and promptStack falls through to it.
func TestStackOptions(t *testing.T) {
	cases := []struct {
		name   string
		stacks []string
		want   []string
	}{
		{"no stacks", nil, nil},
		{"one stack is not a list", []string{"https://alpha.grafana.net"}, nil},
		{
			name:   "two stacks plus the row that opens the field",
			stacks: []string{"https://alpha.grafana.net", "https://beta.grafana.net"},
			want:   []string{"https://alpha.grafana.net", "https://beta.grafana.net", manualStackChoice},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			options := stackOptions(tc.stacks)
			var values []string
			for _, opt := range options {
				values = append(values, opt.Value)
				if opt.Key == "" {
					t.Errorf("option %q has no label", opt.Value)
				}
			}
			if !reflect.DeepEqual(values, tc.want) {
				t.Errorf("option values = %v, want %v", values, tc.want)
			}
		})
	}
}

func TestShouldOfferLocal(t *testing.T) {
	tests := []struct {
		name      string
		askUser   bool
		requested bool
		supported bool
		want      bool
	}{
		{name: "interactive first run", askUser: true, requested: true, supported: true, want: true},
		{name: "promptless run", requested: true, supported: true},
		{name: "destination already set", askUser: true, supported: true},
		{name: "receiver unsupported", askUser: true, requested: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldOfferLocal(tc.askUser, tc.requested, tc.supported); got != tc.want {
				t.Errorf("shouldOfferLocal() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestShouldOfferLocalDaemon(t *testing.T) {
	tests := []struct {
		name             string
		askUser          bool
		requested        bool
		supported        bool
		keepLocalSetting bool
		want             bool
	}{
		{name: "supported interactive caller", askUser: true, requested: true, supported: true, want: true},
		{name: "promptless run", requested: true, supported: true},
		{name: "caller did not offer", askUser: true, supported: true},
		{name: "receiver unsupported", askUser: true, requested: true},
		{name: "one-run Cloud override", askUser: true, requested: true, supported: true, keepLocalSetting: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldOfferLocalDaemon(tc.askUser, tc.requested, tc.supported, tc.keepLocalSetting); got != tc.want {
				t.Errorf("shouldOfferLocalDaemon() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCanKeepCloudConnection(t *testing.T) {
	complete := formValues{
		otelEndpoint: "http://127.0.0.1:4318",
		stackURL:     "https://alpha.grafana.net",
		endpoint:     "https://ingest.example.com",
		tenantID:     "123",
	}
	tests := []struct {
		name          string
		values        formValues
		fixed         fixedValues
		existingToken string
		want          bool
	}{
		{name: "complete saved connection", values: complete, existingToken: "token", want: true},
		{name: "OTLP flag does not change Cloud connection", values: complete, fixed: fixedValues{otelEndpoint: "https://otlp.example.com"}, existingToken: "token", want: true},
		{name: "missing stack URL", values: formValues{endpoint: complete.endpoint, tenantID: complete.tenantID}, existingToken: "token"},
		{name: "invalid stack URL", values: formValues{stackURL: "not a URL", endpoint: complete.endpoint, tenantID: complete.tenantID}, existingToken: "token"},
		{name: "missing endpoint", values: formValues{stackURL: complete.stackURL, tenantID: complete.tenantID}, existingToken: "token"},
		{name: "invalid endpoint", values: formValues{stackURL: complete.stackURL, endpoint: "not a URL", tenantID: complete.tenantID}, existingToken: "token"},
		{name: "missing tenant ID", values: formValues{stackURL: complete.stackURL, endpoint: complete.endpoint}, existingToken: "token"},
		{name: "missing token", values: complete},
		{name: "endpoint flag changes connection", values: complete, fixed: fixedValues{endpoint: "https://new.example.com"}, existingToken: "token"},
		{name: "tenant flag changes connection", values: complete, fixed: fixedValues{tenantID: "456"}, existingToken: "token"},
		{name: "token flag changes connection", values: complete, fixed: fixedValues{token: "new-token"}, existingToken: "token"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := canKeepCloudConnection(tc.values, tc.fixed, tc.existingToken); got != tc.want {
				t.Errorf("canKeepCloudConnection() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCloudConnectionFormFirstFrame(t *testing.T) {
	change := false
	form := cloudConnectionForm(&change, "https://alpha.grafana.net")
	form.Init()
	view := ansiEscape.ReplaceAllString(form.View(), "")

	for _, want := range []string{
		"Grafana Cloud connection",
		"https://alpha.grafana.net",
		"› Keep this connection (default)",
		"Change connection",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("first frame does not show %q:\n%s", want, view)
		}
	}
}

func TestDestinationQuestionShape(t *testing.T) {
	if destinationTitle != "Where should sessions go?" {
		t.Errorf("destination title = %q", destinationTitle)
	}
	options := destinationOptions()
	if len(options) != 2 {
		t.Fatalf("destination options = %d, want 2", len(options))
	}
	want := []huh.Option[bool]{
		huh.NewOption("Local only", true),
		huh.NewOption("Grafana Cloud", false),
	}
	for i := range want {
		if options[i].Key != want[i].Key || options[i].Value != want[i].Value {
			t.Errorf("option %d = %q, %v, want %q, %v", i, options[i].Key, options[i].Value, want[i].Key, want[i].Value)
		}
	}
}

// TestDestinationFormFirstFrame renders the question the way a user first sees
// it. Both options have to be on that frame, with the cursor on Local only: huh
// scrolls the option viewport to whatever the select was bound to when its
// options were set, so binding the value after the options leaves the cursor
// above the visible rows and the first frame shows Grafana Cloud alone.
func TestDestinationFormFirstFrame(t *testing.T) {
	localMode := true
	form := destinationForm(&localMode)
	form.Init()
	view := form.View()

	var cursorLine string
	for line := range strings.SplitSeq(view, "\n") {
		if strings.Contains(line, "›") {
			cursorLine = line
		}
	}
	for _, want := range []string{"Local only", "Grafana Cloud"} {
		if !strings.Contains(view, want) {
			t.Errorf("first frame does not show %q:\n%s", want, view)
		}
	}
	if !strings.Contains(cursorLine, "Local only") {
		t.Errorf("cursor line = %q, want it on Local only:\n%s", cursorLine, view)
	}
}

// TestStackQuestionShape composes the decisions promptStack makes, which it
// cannot be tested through because it runs the forms. It pins the fallback in
// particular: with no gcx installed, gcxStacks reports nothing and the question
// is the input this flow always had, empty on a first run.
func TestStackQuestionShape(t *testing.T) {
	cases := []struct {
		name       string
		origins    []string
		saved      string
		wantSelect bool
		wantValue  string
		wantDesc   string
	}{
		{
			name:      "no gcx, first run",
			wantValue: "",
			wantDesc:  "e.g. mystack.grafana.net",
		},
		{
			name:      "no gcx, re-run",
			saved:     "https://alpha.grafana.net",
			wantValue: "https://alpha.grafana.net",
			wantDesc:  "Press Enter to keep it, or type another stack.",
		},
		{
			name:      "one gcx stack, first run",
			origins:   []string{"https://alpha.grafana.net"},
			wantValue: "https://alpha.grafana.net",
			wantDesc:  "Found in your gcx config. Press Enter to use it.",
		},
		{
			name:      "one gcx stack, re-run on it",
			origins:   []string{"https://alpha.grafana.net"},
			saved:     "https://alpha.grafana.net",
			wantValue: "https://alpha.grafana.net",
			wantDesc:  "Press Enter to keep it, or type another stack.",
		},
		{
			name:       "one gcx stack, re-run on another",
			origins:    []string{"https://alpha.grafana.net"},
			saved:      "https://own.example.com",
			wantSelect: true,
		},
		{
			name:       "several gcx stacks",
			origins:    []string{"https://alpha.grafana.net", "https://beta.grafana.net"},
			wantSelect: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stacks := stackList(tc.origins, tc.saved)
			if got := stackOptions(stacks) != nil; got != tc.wantSelect {
				t.Fatalf("select = %v, want %v", got, tc.wantSelect)
			}
			if tc.wantSelect {
				return
			}
			value, from := stackPrefill(stacks, tc.saved)
			if value != tc.wantValue {
				t.Errorf("pre-filled value = %q, want %q", value, tc.wantValue)
			}
			if got := stackDescription(from); got != tc.wantDesc {
				t.Errorf("description = %q, want %q", got, tc.wantDesc)
			}
		})
	}
}

// TestStackAnswer pins how the form's two values resolve into one URL: a listed
// row answers for itself, the typed field wins once the row that opens it was
// chosen, and an empty field is a request for the list back rather than an answer.
func TestStackAnswer(t *testing.T) {
	const listed = "https://alpha.grafana.net"
	cases := []struct {
		name   string
		choice string
		typed  string
		want   string
		wantOK bool
	}{
		{"a listed URL", listed, "", listed, true},
		{"a listed URL, ignoring a stale typed value", listed, "https://own.example.com", listed, true},
		{"typed", manualStackChoice, "https://own.example.com", "https://own.example.com", true},
		{"typed is normalised like a listed one", manualStackChoice, "MyStack.Grafana.net/", "https://mystack.grafana.net", true},
		{"typed loopback is kept, unlike in the list", manualStackChoice, "localhost:3000", "http://localhost:3000", true},
		{"empty field asks for the list again", manualStackChoice, "", "", false},
		{"blank field asks for the list again", manualStackChoice, "   ", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := stackAnswer(tc.choice, tc.typed)
			if got != tc.want || ok != tc.wantOK {
				t.Errorf("stackAnswer(%q, %q) = %q, %v, want %q, %v",
					tc.choice, tc.typed, got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// TestStackOptionsSeparatesTheLastRow pins the divider between the URLs and the
// row that opens the field, which without it reads as one more URL. It belongs to
// the label above it, so that URL's own value has to stay clean: it is what gets
// saved.
func TestStackOptionsSeparatesTheLastRow(t *testing.T) {
	stacks := []string{"https://alpha.grafana.net", "https://beta-is-the-longest.grafana.net"}
	options := stackOptions(stacks)
	if len(options) != 3 {
		t.Fatalf("got %d options, want 3", len(options))
	}

	last := options[len(options)-2]
	lines := strings.Split(last.Key, "\n")
	if len(lines) != 3 || lines[0] != stacks[1] || lines[2] != "" {
		t.Errorf("label of the last URL = %q, want the URL, a rule, then a blank line", last.Key)
	}
	// The rule spans the column, so it can never be wider than a row already on
	// screen.
	if got, want := lipgloss.Width(lines[1]), lipgloss.Width(stacks[1]); got != want {
		t.Errorf("rule width = %d, want %d, the longest URL", got, want)
	}
	if last.Value != stacks[1] {
		t.Errorf("value of the last URL = %q, want the plain origin", last.Value)
	}

	manual := options[len(options)-1]
	if manual.Value != manualStackChoice {
		t.Errorf("value of the last row = %q, want the sentinel", manual.Value)
	}
	if strings.Contains(manual.Key, "\n") {
		t.Errorf("label of the last row = %q, want one line", manual.Key)
	}
	// The row opens with the prompt glyph of the field it leads to. huh draws its
	// own cursor on the selected row, so that row reads "› > or another URL…";
	// using huh's glyph here as well would make it "› ›".
	if !strings.Contains(manual.Key, "> ") || !strings.Contains(manual.Key, "or another URL") {
		t.Errorf("label of the last row = %q, want the prompt glyph and what it does", manual.Key)
	}
	if strings.Contains(manual.Key, "\u203a") {
		t.Errorf("label of the last row = %q, want huh's cursor glyph left to huh", manual.Key)
	}
}

// TestStackKeyMap pins that Esc means "back to the list" and nothing else. huh
// binds it to no key of its own here, and the one key that abandons login has to
// stay Ctrl-C alone: an Esc that quits would throw away the whole form.
func TestStackKeyMap(t *testing.T) {
	km := stackKeyMap()
	if keys := km.Input.Prev.Keys(); !slices.Contains(keys, "esc") || !slices.Contains(keys, "shift+tab") {
		t.Errorf("Input.Prev keys = %v, want esc added to huh's own shift+tab", keys)
	}
	if got := km.Input.Prev.Help().Key; got != "esc" {
		t.Errorf("Input.Prev help key = %q, want esc: it is what the footer shows", got)
	}
	if slices.Contains(km.Quit.Keys(), "esc") {
		t.Errorf("Quit keys = %v, want esc to navigate rather than abandon login", km.Quit.Keys())
	}
	if !slices.Contains(km.Quit.Keys(), "ctrl+c") {
		t.Errorf("Quit keys = %v, want ctrl+c", km.Quit.Keys())
	}
}

// TestManualStackChoiceCannotBeAnOrigin pins the property the sentinel relies on:
// huh puts the cursor on the option whose value equals the bound one, so a
// sentinel a URL could equal would either steal the cursor or be selected by one.
func TestManualStackChoiceCannotBeAnOrigin(t *testing.T) {
	if _, err := stackOrigin(manualStackChoice); err == nil {
		t.Errorf("stackOrigin(%q) = nil error, want the sentinel to be unusable as a URL", manualStackChoice)
	}
	if manualStackChoice == "" {
		t.Error("manualStackChoice is empty, so a first run would open the list on it")
	}
}

// TestStackPrefill pins what the free-form input opens with once the list is
// out of the picture: the saved answer, else the single stack gcx named, else
// nothing.
func TestStackPrefill(t *testing.T) {
	cases := []struct {
		name     string
		stacks   []string
		saved    string
		want     string
		wantFrom stackSource
	}{
		{"nothing known", nil, "", "", stackSourceNone},
		{"one gcx stack", []string{"https://alpha.grafana.net"}, "", "https://alpha.grafana.net", stackSourceGcx},
		{"saved answer, no gcx", nil, "https://own.example.com", "https://own.example.com", stackSourceSaved},
		{
			// stackList collapses these into one entry.
			name:     "saved answer is the gcx stack",
			stacks:   []string{"https://alpha.grafana.net"},
			saved:    "https://alpha.grafana.net",
			want:     "https://alpha.grafana.net",
			wantFrom: stackSourceSaved,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, from := stackPrefill(tc.stacks, tc.saved)
			if got != tc.want || from != tc.wantFrom {
				t.Errorf("stackPrefill(%v, %q) = %q, %d, want %q, %d",
					tc.stacks, tc.saved, got, from, tc.want, tc.wantFrom)
			}
		})
	}
}

// TestStackDescription pins that the field says where its pre-filled value came
// from, and that an empty field falls back to the example it always showed.
func TestStackDescription(t *testing.T) {
	cases := []struct {
		from stackSource
		want string
	}{
		{stackSourceGcx, "Found in your gcx config. Press Enter to use it."},
		{stackSourceSaved, "Press Enter to keep it, or type another stack."},
		{stackSourceNone, "e.g. mystack.grafana.net"},
	}
	for _, tc := range cases {
		if got := stackDescription(tc.from); got != tc.want {
			t.Errorf("stackDescription(%d) = %q, want %q", tc.from, got, tc.want)
		}
	}
}

// TestAllowEmptyStack pins that the field the list hands over to accepts an
// empty value. huh validates a field as it loses focus and will not leave a
// group holding an error, so a required-value validator there is what would keep
// Esc from reaching the list.
func TestAllowEmptyStack(t *testing.T) {
	for _, s := range []string{"", "   "} {
		if err := allowEmptyStack(s); err != nil {
			t.Errorf("allowEmptyStack(%q) = %v, want nil", s, err)
		}
	}
	if err := allowEmptyStack("mystack.grafana.net"); err != nil {
		t.Errorf("allowEmptyStack(host) = %v, want nil", err)
	}
	if err := allowEmptyStack("://nope"); err == nil {
		t.Error("allowEmptyStack(garbage) = nil, want an error")
	}
}

// TestSetupPageLink covers what the user sees before the paste box: one link to
// their own stack, handed to the browser when there is a stack to open, and
// still printed when opening fails.
func TestSetupPageLink(t *testing.T) {
	cases := []struct {
		name     string
		origin   string
		openErr  error
		wantURL  string
		wantOpen bool
	}{
		{
			name:     "a collected stack is opened",
			origin:   "https://mystack.grafana.net",
			wantURL:  "https://mystack.grafana.net/a/grafana-agento11y-app/setup-coding-agent",
			wantOpen: true,
		},
		{
			name:     "a browser that will not open is not an error",
			origin:   "https://mystack.grafana.net",
			openErr:  errors.New("exec: \"xdg-open\": executable file not found in $PATH"),
			wantURL:  "https://mystack.grafana.net/a/grafana-agento11y-app/setup-coding-agent",
			wantOpen: true,
		},
		{
			name:    "no stack keeps the placeholder and opens nothing",
			wantURL: "https://<your-stack>.grafana.net/a/grafana-agento11y-app/setup-coding-agent",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var opened []string
			prev := openURL
			t.Cleanup(func() { openURL = prev })
			openURL = func(target string) error {
				opened = append(opened, target)
				return c.openErr
			}

			got := setupPageLink(io.Discard, c.origin)
			if !strings.Contains(got, c.wantURL) {
				t.Errorf("output missing %q:\n%s", c.wantURL, got)
			}
			if strings.Contains(got, "browser") {
				t.Errorf("opening is unreported, so the link must say nothing about a browser:\n%s", got)
			}
			wantOpened := []string(nil)
			if c.wantOpen {
				wantOpened = []string{c.wantURL}
			}
			if !reflect.DeepEqual(opened, wantOpened) {
				t.Errorf("opened = %v, want %v", opened, wantOpened)
			}
		})
	}
}

// TestRows pins the count promptValues erases with. Reporting fewer rows than
// were printed leaves debris on screen.
func TestRows(t *testing.T) {
	cases := []struct {
		name  string
		in    string
		width int
		want  int
	}{
		{name: "one line", in: "hello", width: 80, want: 1},
		{name: "three lines", in: "a\nb\nc", width: 80, want: 3},
		{name: "trailing newline is its own row", in: "a\n", width: 80, want: 2},
		{name: "a full row does not wrap", in: strings.Repeat("x", 80), width: 80, want: 1},
		{name: "one column over wraps once", in: strings.Repeat("x", 81), width: 80, want: 2},
		{name: "two rows over wraps twice", in: strings.Repeat("x", 161), width: 80, want: 3},
		{name: "an unknown width assumes no wrapping", in: strings.Repeat("x", 200), want: 1},
		{
			name:  "styling does not count as width",
			in:    "\x1b[4m" + strings.Repeat("x", 70) + "\x1b[0m",
			width: 80,
			want:  1,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := rows(c.in, c.width); got != c.want {
				t.Errorf("rows(%q, %d) = %d, want %d", c.in, c.width, got, c.want)
			}
		})
	}
}

// TestSetupPageLinkWrapsOnANarrowTerminal pins the case the row count exists
// for: a long stack name pushes the link past 80 columns, and an uncounted
// wrapped row survives the erase.
func TestSetupPageLinkWrapsOnANarrowTerminal(t *testing.T) {
	prev := openURL
	t.Cleanup(func() { openURL = prev })
	openURL = func(string) error { return nil }

	link := setupPageLink(io.Discard, "https://grafanaassistantdev.grafana.net")
	if got, plain := rows(link, 80), rows(link, 0); got <= plain {
		t.Errorf("link of %d lines reported %d rows at 80 columns; a wrapped row is uncounted", plain, got)
	}
}

func TestStaticOutput_Destination(t *testing.T) {
	previous := lipgloss.ColorProfile()
	lipgloss.SetColorProfile(termenv.TrueColor)
	t.Cleanup(func() { lipgloss.SetColorProfile(previous) })
	previousOpen := openURL
	openURL = func(string) error { return nil }
	t.Cleanup(func() { openURL = previousOpen })

	const origin = "https://mystack.grafana.net"
	const nextPrefix = "Now you can try agento11y claude or agento11y pi to launch a coding agent.\n"
	nextSuffix := "Setting up a coding agent? Run " + skills.SetupCodingAgentCommand + ".\n" +
		"View observability data at " + observabilityPageURL(origin) + "\n" +
		"Read documentation at " + docsURL + "\n"
	outputs := []struct {
		name   string
		render func(io.Writer)
		want   string
	}{
		{
			name:   "welcome Cloud",
			render: func(w io.Writer) { fmt.Fprint(w, welcomeBanner(w, false, false)) },
			want:   "Welcome to Grafana Agent Observability\nLet's connect your Grafana stack.\n",
		},
		{
			name:   "welcome local choice",
			render: func(w io.Writer) { fmt.Fprint(w, welcomeBanner(w, true, false)) },
			want:   "Welcome to Grafana Agent Observability\nChoose where to keep your sessions.\n",
		},
		{
			name:   "welcome configured",
			render: func(w io.Writer) { fmt.Fprint(w, welcomeBanner(w, false, true)) },
			want:   "Welcome to Grafana Agent Observability\nUpdate your Agent Observability settings.\n",
		},
		{
			name:   "setup link",
			render: func(w io.Writer) { fmt.Fprint(w, setupPageLink(w, origin)) },
			want:   "Get your credentials at:\n" + setupPageURL(origin) + "\n",
		},
		{
			name:   "verified next steps",
			render: func(w io.Writer) { printNextStep(w, verifyPassed, origin) },
			want:   nextPrefix + "Run agento11y doctor if the data does not appear.\n" + nextSuffix,
		},
		{
			name:   "skipped next steps",
			render: func(w io.Writer) { printNextStep(w, verifySkipped, origin) },
			want:   nextPrefix + "Verification was skipped. Run agento11y doctor if the configuration does not work.\n" + nextSuffix,
		},
		{
			name:   "overridden next steps",
			render: func(w io.Writer) { printNextStep(w, verifyOverridden, origin) },
			want:   nextPrefix + "The endpoint did not accept these credentials. Run agento11y doctor to check them again.\n" + nextSuffix,
		},
		{
			name: "accepted credentials",
			render: func(w io.Writer) {
				outcome, err := verifyCredentials(context.Background(), RunOpts{
					Stderr: w,
					Probe: func(context.Context, string, string, string, bool) *doctor.ProbeResult {
						return &doctor.ProbeResult{OK: true, StatusCode: 200}
					},
				}, formValues{savedProtocol: "http"}, false, false)
				if err != nil || outcome != verifyPassed {
					t.Fatalf("verifyCredentials = %v, %v", outcome, err)
				}
			},
			want: "The endpoint accepted these credentials.\n",
		},
		{
			name: "failed credentials",
			render: func(w io.Writer) {
				fmt.Fprint(w, describeProbeFailure(w, &doctor.ProbeResult{StatusCode: 401}, "https://api.example.invalid", "123"))
			},
			want: "The endpoint rejected these credentials (HTTP 401).\n" +
				"Tenant ID \"123\" and the auth token are checked as one pair, so either can cause this.\n" +
				"The likeliest cause is a token without the sigil:write scope.",
		},
	}
	for _, mode := range []struct{ name, term, noColor string }{
		{name: "redirected", term: "xterm-256color"},
		{name: "NO_COLOR", term: "xterm-256color", noColor: "1"},
		{name: "dumb", term: "dumb"},
	} {
		t.Run(mode.name, func(t *testing.T) {
			t.Setenv("TERM", mode.term)
			t.Setenv("NO_COLOR", mode.noColor)
			for _, output := range outputs {
				t.Run(output.name, func(t *testing.T) {
					var buf bytes.Buffer
					output.render(&buf)
					if got := buf.String(); got != output.want {
						t.Fatalf("buffer output = %q, want %q", got, output.want)
					}
					f, err := os.CreateTemp(t.TempDir(), "login-output")
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = f.Close() })
					output.render(f)
					got, err := os.ReadFile(f.Name())
					if err != nil {
						t.Fatal(err)
					}
					if string(got) != output.want {
						t.Fatalf("file output = %q, want %q", got, output.want)
					}
				})
			}
		})
	}
}

func TestWelcomeBanner(t *testing.T) {
	if banner := welcomeBanner(io.Discard, false, false); strings.Contains(banner, "<your-stack>") {
		t.Error("the welcome banner should leave the setup link to setupPageLink")
	}
	if banner := welcomeBanner(io.Discard, true, false); !strings.Contains(banner, "Choose where to keep your sessions.") {
		t.Errorf("destination banner has the Cloud-only subtitle:\n%s", banner)
	}
	if banner := welcomeBanner(io.Discard, false, true); !strings.Contains(banner, "Update your Agent Observability settings.") {
		t.Errorf("configured banner has the first-run subtitle:\n%s", banner)
	}
}

func TestAllowEmptyURL(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantErr bool
	}{
		{"empty", "", false},
		{"whitespace only", "   ", false},
		{"valid url", "https://otlp.example", false},
		{"non-empty bad url", "not a url", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := allowEmptyURL(c.in)
			if (err != nil) != c.wantErr {
				t.Errorf("allowEmptyURL(%q) err = %v, wantErr = %v", c.in, err, c.wantErr)
			}
		})
	}
}

// probeCall records one credential check so tests can assert both the values
// the probe received and the moment it ran.
type probeCall struct {
	endpoint      string
	tenant        string
	token         string
	insecure      bool
	configWritten bool
}

// stubProbe returns a ProbeFunc that always answers res and appends its
// arguments to calls. configPath is stat-ed on every call so a test can prove
// the check ran before the dotenv file was written.
func stubProbe(res *doctor.ProbeResult, configPath string, calls *[]probeCall) ProbeFunc {
	return func(_ context.Context, endpoint, tenant, token string, insecure bool) *doctor.ProbeResult {
		_, err := os.Stat(configPath)
		*calls = append(*calls, probeCall{
			endpoint:      endpoint,
			tenant:        tenant,
			token:         token,
			insecure:      insecure,
			configWritten: err == nil,
		})
		return res
	}
}

// runNonInteractive drives Run the way `agento11y login --endpoint --tenant
// --token` does: every required value arrives as a flag, so no terminal and
// no form are involved.
func runNonInteractive(t *testing.T, opts RunOpts) (string, error) {
	t.Helper()
	clearSeededEnv(t)
	envconfig.PinAliasEnvBlank(t)
	var stderr bytes.Buffer
	opts.Stdin = nonTTYStdin(t)
	opts.Stderr = &stderr
	_, err := Run(context.Background(), opts)
	return stderr.String(), err
}

// TestRun_VerifiesBeforeWriting covers every outcome of the credential check:
// what the user is told, and whether the dotenv file is written.
func TestRun_VerifiesBeforeWriting(t *testing.T) {
	const (
		endpoint = "https://agento11y.example.com"
		tenant   = "123"
		token    = "glc_secret"
	)
	cases := []struct {
		name       string
		res        *doctor.ProbeResult
		skipVerify bool
		assumeYes  bool
		wantErr    error
		wantProbe  bool
		wantWrite  bool
		wantStderr []string
		denyStderr []string
	}{
		{
			name:       "accepted",
			res:        &doctor.ProbeResult{URL: endpoint + "/api/v1/generations:export", StatusCode: 200, OK: true},
			wantProbe:  true,
			wantWrite:  true,
			wantStderr: []string{"accepted these credentials"},
		},
		{
			name:      "unauthorized",
			res:       &doctor.ProbeResult{URL: endpoint + "/api/v1/generations:export", StatusCode: 401, Message: "endpoint rejected auth — token likely missing sigil:write scope"},
			wantErr:   ErrNotVerified,
			wantProbe: true,
			wantStderr: []string{
				"rejected these credentials (HTTP 401)",
				`Tenant ID "123"`,
				"auth token",
				"sigil:write",
			},
		},
		{
			name:      "forbidden",
			res:       &doctor.ProbeResult{URL: endpoint + "/api/v1/generations:export", StatusCode: 403},
			wantErr:   ErrNotVerified,
			wantProbe: true,
			wantStderr: []string{
				"rejected these credentials (HTTP 403)",
				`Tenant ID "123"`,
				"sigil:write",
			},
		},
		{
			name:      "other status",
			res:       &doctor.ProbeResult{URL: endpoint + "/api/v1/generations:export", StatusCode: 502},
			wantErr:   ErrNotVerified,
			wantProbe: true,
			wantStderr: []string{
				"answered HTTP 502",
				endpoint + "/api/v1/generations:export",
			},
			denyStderr: []string{"sigil:write"},
		},
		{
			// doctor leaves a 4xx other than 401/403 healthy, because the
			// probe's `{}` body can draw a benign 400 or 415 from an endpoint
			// that validates the body before auth. Login is about to write
			// these values to disk, so it reports the status and asks first.
			name:      "benign 4xx still blocks an unattended save",
			res:       &doctor.ProbeResult{URL: endpoint + "/api/v1/generations:export", StatusCode: 400},
			wantErr:   ErrNotVerified,
			wantProbe: true,
			wantStderr: []string{
				"answered HTTP 400",
				endpoint + "/api/v1/generations:export",
			},
		},
		{
			name:      "transport failure",
			res:       &doctor.ProbeResult{URL: endpoint, Message: "dial tcp 10.0.0.1:443: connect: connection refused"},
			wantErr:   ErrNotVerified,
			wantProbe: true,
			wantStderr: []string{
				"Could not reach " + endpoint,
				"connection refused",
			},
		},
		{
			name:      "timeout",
			res:       &doctor.ProbeResult{URL: endpoint, Message: "context deadline exceeded (Client.Timeout exceeded while awaiting headers)"},
			wantErr:   ErrNotVerified,
			wantProbe: true,
			wantStderr: []string{
				"Could not reach " + endpoint,
				"context deadline exceeded",
			},
		},
		{
			name:      "save override accepted with --yes",
			res:       &doctor.ProbeResult{URL: endpoint, StatusCode: 403},
			assumeYes: true,
			wantProbe: true,
			wantWrite: true,
			wantStderr: []string{
				"rejected these credentials (HTTP 403)",
			},
		},
		{
			name:       "verification skipped",
			skipVerify: true,
			wantWrite:  true,
			denyStderr: []string{"accepted these credentials"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.env")
			var calls []probeCall
			probe := stubProbe(c.res, path, &calls)
			if !c.wantProbe {
				probe = func(context.Context, string, string, string, bool) *doctor.ProbeResult {
					t.Fatal("probe must not run")
					return nil
				}
			}

			stderr, err := runNonInteractive(t, RunOpts{
				ConfigPath:         path,
				Endpoint:           endpoint,
				TenantID:           tenant,
				Token:              token,
				SkipVerify:         c.skipVerify,
				AssumeYes:          c.assumeYes,
				Probe:              probe,
				GenerationProtocol: agento11y.GenerationExportProtocolHTTP,
			})
			if !errors.Is(err, c.wantErr) {
				t.Fatalf("Run err = %v, want %v", err, c.wantErr)
			}
			if c.wantProbe {
				if len(calls) != 1 {
					t.Fatalf("probe ran %d times, want 1", len(calls))
				}
				got := calls[0]
				if got.endpoint != endpoint || got.tenant != tenant || got.token != token {
					t.Errorf("probe args = %+v, want endpoint %q tenant %q token %q", got, endpoint, tenant, token)
				}
				if got.configWritten {
					t.Error("dotenv file already existed when the probe ran; the check must come first")
				}
			}
			_, statErr := os.Stat(path)
			if written := statErr == nil; written != c.wantWrite {
				t.Errorf("dotenv written = %v, want %v", written, c.wantWrite)
			}
			for _, want := range c.wantStderr {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr missing %q:\n%s", want, stderr)
				}
			}
			for _, deny := range c.denyStderr {
				if strings.Contains(stderr, deny) {
					t.Errorf("stderr must not contain %q:\n%s", deny, stderr)
				}
			}
		})
	}
}

// TestRun_ProbeResolvesInsecureLikeExporter pins that the check inherits the
// INSECURE family, so a scheme-less endpoint is probed over http exactly as
// the exporter would send it.
func TestRun_ProbeResolvesInsecureLikeExporter(t *testing.T) {
	for _, c := range []struct {
		name string
		file string
		env  map[string]string
		want bool
	}{
		{name: "unset", want: false},
		{name: "from dotenv", file: "SIGIL_INSECURE=true\n", want: true},
		{name: "from process env", env: map[string]string{"AGENTO11Y_INSECURE": "true"}, want: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			clearSeededEnv(t)
			envconfig.PinAliasEnvBlank(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			path := writeDotenv(t, c.file)
			var calls []probeCall
			var stderr bytes.Buffer
			_, err := Run(context.Background(), RunOpts{
				ConfigPath:         path,
				Stdin:              nonTTYStdin(t),
				Stderr:             &stderr,
				Endpoint:           "https://agento11y.example.com",
				TenantID:           "123",
				Token:              "glc_secret",
				Probe:              stubProbe(&doctor.ProbeResult{StatusCode: 200, OK: true}, path, &calls),
				GenerationProtocol: agento11y.GenerationExportProtocolHTTP,
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(calls) != 1 {
				t.Fatalf("probe ran %d times, want 1", len(calls))
			}
			if calls[0].insecure != c.want {
				t.Errorf("probe insecure = %v, want %v", calls[0].insecure, c.want)
			}
		})
	}
}

func TestEnableLocalMode(t *testing.T) {
	base := map[string]string{
		"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "true",
		"AGENTO11Y_LOCAL":                  "true",
		"AGENTO11Y_LOCAL_FORWARD":          "false",
		"SIGIL_AUTO_CODING_AGENT_TAGS":     "true",
		"SIGIL_LOCAL":                      "true",
		"SIGIL_LOCAL_FORWARD":              "false",
	}
	for _, tc := range []struct {
		name         string
		file         string
		saveProtocol agento11y.GenerationExportProtocol
		extra        map[string]string
	}{
		{name: "no protocol flag"},
		{
			name:         "protocol flag http",
			saveProtocol: agento11y.GenerationExportProtocolHTTP,
			extra:        map[string]string{"AGENTO11Y_PROTOCOL": "http", "SIGIL_PROTOCOL": "http"},
		},
		{
			name:         "protocol flag otel deletes saved http",
			file:         "AGENTO11Y_PROTOCOL=http\nSIGIL_PROTOCOL=http\n",
			saveProtocol: agento11y.GenerationExportProtocolOTel,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			envconfig.SetBothEnv("LOCAL_FORWARD", "true")
			path := writeDotenv(t, "AGENTO11Y_LOCAL_FORWARD=true\nSIGIL_LOCAL_FORWARD=true\n"+tc.file)
			var stderr bytes.Buffer

			result, err := enableLocalMode(path, RunOpts{Stderr: &stderr, SaveProtocol: tc.saveProtocol})
			if err != nil {
				t.Fatalf("enableLocalMode: %v", err)
			}
			if !result.LocalMode {
				t.Error("LocalMode = false, want true")
			}
			if !result.UsesLocalDaemon {
				t.Error("UsesLocalDaemon = false, want true")
			}
			want := maps.Clone(base)
			maps.Copy(want, tc.extra)
			if got := dotenv.LoadDotenv(path, nil); !reflect.DeepEqual(got, want) {
				t.Errorf("saved config = %v, want %v", got, want)
			}
			for _, key := range []string{"AGENTO11Y_PROTOCOL", "SIGIL_PROTOCOL"} {
				if _, ok := want[key]; !ok {
					want[key] = ""
				}
			}
			for key, value := range want {
				if got := os.Getenv(key); got != value {
					t.Errorf("%s = %q, want %q", key, got, value)
				}
			}
			if !strings.Contains(stderr.String(), "captured on this machine") {
				t.Errorf("stderr does not confirm the local destination:\n%s", stderr.String())
			}
		})
	}
}

// TestRun_ExplicitValues covers the flag path: explicit values beat every
// seed, all three required values remove the need for a terminal, and a
// missing one still refuses to run without a prompt.
func TestRun_ExplicitValues(t *testing.T) {
	const existing = "SIGIL_ENDPOINT=https://old.example\n" +
		"SIGIL_AUTH_TENANT_ID=111\n" +
		"SIGIL_AUTH_TOKEN=old-token\n"

	cases := []struct {
		name string
		file string
		env  map[string]string
		opts RunOpts
		// wantErr is a sentinel the error must wrap; wantErrText is a
		// substring the message must name, used where the complaint points
		// at a flag rather than a sentinel.
		wantErr     error
		wantErrText string
		want        map[string]string
	}{
		{
			name: "Cloud credentials disable saved local mode",
			file: existing + "AGENTO11Y_LOCAL=true\nSIGIL_LOCAL=true\n" +
				"AGENTO11Y_LOCAL_FORWARD=true\nSIGIL_LOCAL_FORWARD=true\n",
			opts: RunOpts{
				Endpoint:   "https://new.example",
				TenantID:   "222",
				Token:      "new-token",
				OfferLocal: true,
			},
			want: map[string]string{
				"AGENTO11Y_ENDPOINT":       "https://new.example",
				"AGENTO11Y_AUTH_TENANT_ID": "222",
				"AGENTO11Y_AUTH_TOKEN":     "new-token",
				"SIGIL_ENDPOINT":           "https://new.example",
				"AGENTO11Y_LOCAL":          "false",
				"SIGIL_LOCAL":              "false",
				"AGENTO11Y_LOCAL_FORWARD":  "true",
				"SIGIL_LOCAL_FORWARD":      "true",
			},
		},
		{
			name: "one-run Cloud override keeps saved local mode",
			file: existing + "AGENTO11Y_LOCAL=true\nSIGIL_LOCAL=true\n" +
				"AGENTO11Y_LOCAL_FORWARD=true\nSIGIL_LOCAL_FORWARD=true\n",
			env: map[string]string{
				"AGENTO11Y_LOCAL": "true",
				"SIGIL_LOCAL":     "true",
			},
			opts: RunOpts{
				Endpoint:         "https://new.example",
				TenantID:         "222",
				Token:            "new-token",
				KeepLocalSetting: true,
			},
			want: map[string]string{
				"AGENTO11Y_AUTH_TOKEN":    "new-token",
				"AGENTO11Y_LOCAL":         "true",
				"SIGIL_LOCAL":             "true",
				"AGENTO11Y_LOCAL_FORWARD": "true",
				"SIGIL_LOCAL_FORWARD":     "true",
			},
		},
		{
			name: "one-run Cloud override does not save a local setting",
			opts: RunOpts{
				Endpoint:         "https://new.example",
				TenantID:         "222",
				Token:            "new-token",
				KeepLocalSetting: true,
			},
			want: map[string]string{
				"AGENTO11Y_LOCAL":         "",
				"SIGIL_LOCAL":             "",
				"AGENTO11Y_LOCAL_FORWARD": "",
				"SIGIL_LOCAL_FORWARD":     "",
			},
		},
		{
			name: "experimental transport settings survive login",
			file: existing + "AGENTO11Y_PROTOCOL=otel\nAGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true\nSIGIL_PROTOCOL=http\n",
			opts: RunOpts{Endpoint: "https://new.example", TenantID: "222", Token: "new-token"},
			want: map[string]string{
				"AGENTO11Y_PROTOCOL":                     "otel",
				"AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES": "true",
				"SIGIL_PROTOCOL":                         "http",
			},
		},
		{
			name: "legacy transport setting survives login",
			file: existing + "SIGIL_PROTOCOL=otel\nAGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=false\n",
			opts: RunOpts{Endpoint: "https://new.example", TenantID: "222", Token: "new-token"},
			want: map[string]string{
				"SIGIL_PROTOCOL":                         "otel",
				"AGENTO11Y_PROTOCOL":                     "",
				"AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES": "false",
			},
		},
		{
			name: "otlp endpoint is persisted",
			opts: RunOpts{
				Endpoint:     "https://new.example",
				TenantID:     "222",
				Token:        "new-token",
				OTLPEndpoint: "https://otlp.example",
			},
			want: map[string]string{
				"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.example",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":     "https://otlp.example",
			},
		},
		{
			name: "token flag overrides the seeded token",
			file: existing,
			opts: RunOpts{
				Endpoint: "https://new.example",
				TenantID: "222",
				Token:    "kept-explicitly",
			},
			want: map[string]string{"AGENTO11Y_AUTH_TOKEN": "kept-explicitly"},
		},
		{
			// A run that never opens the form leaves every capture setting as
			// it is on disk.
			name: "capture settings on disk survive a promptless run",
			file: "SIGIL_CONTENT_CAPTURE_MODE=full\n" +
				"SIGIL_TAGS=team=ai\n" +
				"SIGIL_GUARDS_ENABLED=true\n" +
				"SIGIL_GUARDS_FAIL_OPEN=false\n" +
				"SIGIL_GUARDS_TIMEOUT_MS=2500\n",
			opts: RunOpts{
				Endpoint: "https://new.example",
				TenantID: "222",
				Token:    "new-token",
			},
			want: map[string]string{
				"SIGIL_CONTENT_CAPTURE_MODE": "full",
				"SIGIL_TAGS":                 "team=ai",
				"SIGIL_GUARDS_ENABLED":       "true",
				"SIGIL_GUARDS_FAIL_OPEN":     "false",
				"SIGIL_GUARDS_TIMEOUT_MS":    "2500",
			},
		},
		{
			// The launcher writes `agento11y claude --tag session=demo` into
			// AGENTO11Y_TAGS before it auto-fires login, and a user can
			// export AGENTO11Y_CONTENT_CAPTURE_MODE in their shell. Neither
			// is a saved preference, so a run that never shows the form must
			// not persist them.
			name: "capture settings from the shell are not persisted",
			env: map[string]string{
				"AGENTO11Y_TAGS":                 "session=demo",
				"AGENTO11Y_CONTENT_CAPTURE_MODE": "full",
			},
			opts: RunOpts{
				Endpoint: "https://new.example",
				TenantID: "222",
				Token:    "new-token",
			},
			want: map[string]string{
				"SIGIL_TAGS":                     "",
				"AGENTO11Y_TAGS":                 "",
				"SIGIL_CONTENT_CAPTURE_MODE":     "",
				"AGENTO11Y_CONTENT_CAPTURE_MODE": "",
			},
		},
		{
			// The saved header carries its own copy of the credential and no
			// field can edit it, so a new token would otherwise leave OTLP
			// authenticating with the old one.
			name: "a new token drops the saved OTLP headers",
			file: existing + `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic b2xk"` + "\n",
			opts: RunOpts{
				Endpoint: "https://old.example",
				TenantID: "111",
				Token:    "new-token",
			},
			want: map[string]string{
				"SIGIL_AUTH_TOKEN":           "new-token",
				"OTEL_EXPORTER_OTLP_HEADERS": "",
			},
		},
		{
			name: "the same token keeps the saved OTLP headers",
			file: existing + "SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318\n" +
				`OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic b2xk"` + "\n",
			opts: RunOpts{
				Endpoint: "https://old.example",
				TenantID: "111",
				Token:    "old-token",
			},
			want: map[string]string{
				"SIGIL_AUTH_TOKEN":           "old-token",
				"OTEL_EXPORTER_OTLP_HEADERS": "Authorization=Basic b2xk",
			},
		},
		{
			// The header authenticates to the collector it was saved for, so
			// a run that sends OTLP somewhere else drops it like a new token.
			name: "a new OTLP endpoint drops the saved OTLP headers",
			file: existing + `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic b2xk"` + "\n",
			opts: RunOpts{
				Endpoint:     "https://old.example",
				TenantID:     "111",
				Token:        "old-token",
				OTLPEndpoint: "https://collector.example/otlp",
			},
			want: map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": ""},
		},
		{
			name: "a new endpoint drops the saved OTLP headers",
			file: existing + `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic b2xk"` + "\n",
			opts: RunOpts{
				Endpoint: "https://new.example",
				TenantID: "111",
				Token:    "old-token",
			},
			want: map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": ""},
		},
		{
			// The file's header belongs to the file's token, whatever the
			// shell exports.
			name: "a new token already in the shell drops the saved OTLP headers",
			file: existing + `OTEL_EXPORTER_OTLP_HEADERS="Authorization=Basic b2xk"` + "\n",
			env:  map[string]string{"AGENTO11Y_AUTH_TOKEN": "new-token"},
			opts: RunOpts{
				Endpoint: "https://old.example",
				TenantID: "111",
				Token:    "new-token",
			},
			want: map[string]string{"OTEL_EXPORTER_OTLP_HEADERS": ""},
		},
		{
			name:    "missing token still needs a terminal",
			file:    "",
			opts:    RunOpts{Endpoint: "https://new.example", TenantID: "222"},
			wantErr: ErrNotInteractive,
		},
		{
			name:    "missing endpoint still needs a terminal",
			opts:    RunOpts{TenantID: "222", Token: "new-token"},
			wantErr: ErrNotInteractive,
		},
		{
			name:        "malformed endpoint flag is rejected before prompting",
			opts:        RunOpts{Endpoint: "not-a-url", TenantID: "222", Token: "new-token"},
			wantErrText: "--endpoint",
		},
		{
			name:        "malformed otlp endpoint flag is rejected",
			opts:        RunOpts{Endpoint: "https://new.example", TenantID: "222", Token: "t", OTLPEndpoint: "not-a-url"},
			wantErrText: "--otlp-endpoint",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearSeededEnv(t)
			envconfig.PinAliasEnvBlank(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			path := writeDotenv(t, c.file)
			opts := c.opts
			// This table tests credential persistence, not readiness. Supply a
			// valid destination; required-field failures have their own table.
			if opts.OTLPEndpoint == "" {
				opts.OTLPEndpoint = "http://127.0.0.1:4318"
			}
			opts.ConfigPath = path
			opts.Stdin = nonTTYStdin(t)
			opts.Stderr = io.Discard
			opts.SkipVerify = true

			_, err := Run(context.Background(), opts)
			if c.wantErrText != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErrText) {
					t.Fatalf("Run err = %v, want a complaint naming %s", err, c.wantErrText)
				}
				return
			}
			if c.wantErr != nil {
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("Run err = %v, want %v", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			saved := dotenv.LoadDotenv(path, nil)
			for k, want := range c.want {
				if saved[k] != want {
					t.Errorf("saved[%q] = %q, want %q", k, saved[k], want)
				}
				if k == envconfig.PreferredKey("LOCAL") || k == envconfig.LegacyKey("LOCAL") {
					if got := os.Getenv(k); got != want {
						t.Errorf("%s = %q, want %q in process env", k, got, want)
					}
				}
			}
		})
	}
}

// TestPrintNextStep pins which diagnostic command each outcome names, and
// that the observability link follows the stack the user gave.
func TestPrintNextStep(t *testing.T) {
	cases := []struct {
		name    string
		outcome verifyOutcome
		origin  string
		want    []string
		deny    []string
	}{
		{
			name:    "verified",
			outcome: verifyPassed,
			want:    []string{"agento11y doctor", "if the data does not appear"},
			deny:    []string{"--probe"},
		},
		{
			name:    "skipped",
			outcome: verifySkipped,
			want:    []string{"Verification was skipped", "agento11y doctor"},
			deny:    []string{"--probe"},
		},
		{
			name:    "saved after a failed check",
			outcome: verifyOverridden,
			want:    []string{"did not accept these credentials", "agento11y doctor"},
			deny:    []string{"--probe"},
		},
		{
			name:    "no stack collected keeps the placeholder host",
			outcome: verifyPassed,
			want:    []string{"https://<your-stack>.grafana.net/a/grafana-agento11y-app"},
		},
		{
			name:    "collected stack names the user's own host",
			outcome: verifyPassed,
			origin:  "https://mystack.grafana.net",
			want:    []string{"https://mystack.grafana.net/a/grafana-agento11y-app"},
			deny:    []string{"<your-stack>"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var buf bytes.Buffer
			printNextStep(&buf, c.outcome, c.origin)
			got := buf.String()
			if !strings.Contains(got, "agento11y claude") {
				t.Errorf("next step must still name the launchers:\n%s", got)
			}
			// The skill line comes after the doctor line: a user who ran login
			// reads the diagnostic first and the setup handoff second.
			doctorAt := strings.Index(got, "agento11y doctor")
			skillAt := strings.Index(got, skills.SetupCodingAgentCommand)
			if skillAt < 0 {
				t.Errorf("next step does not name %q:\n%s", skills.SetupCodingAgentCommand, got)
			} else if doctorAt < 0 || skillAt < doctorAt {
				t.Errorf("the skill line must follow the doctor line:\n%s", got)
			}
			for _, want := range c.want {
				if !strings.Contains(got, want) {
					t.Errorf("output missing %q:\n%s", want, got)
				}
			}
			for _, deny := range c.deny {
				if strings.Contains(got, deny) {
					t.Errorf("output must not contain %q:\n%s", deny, got)
				}
			}
		})
	}
}

// TestRun_NextStepOnlyWhenAsked pins that the automatic login the launchers
// fire (ShowNextStep false) still saves and verifies, but stays quiet about
// what to run next — the launcher is about to start the agent anyway.
func TestRun_NextStepOnlyWhenAsked(t *testing.T) {
	for _, show := range []bool{true, false} {
		t.Run(fmt.Sprintf("ShowNextStep=%v", show), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.env")
			var calls []probeCall
			stderr, err := runNonInteractive(t, RunOpts{
				ConfigPath:         path,
				ShowNextStep:       show,
				Endpoint:           "https://agento11y.example.com",
				TenantID:           "123",
				Token:              "glc_secret",
				Probe:              stubProbe(&doctor.ProbeResult{StatusCode: 200, OK: true}, path, &calls),
				GenerationProtocol: agento11y.GenerationExportProtocolHTTP,
			})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if len(calls) != 1 {
				t.Fatalf("probe ran %d times, want 1", len(calls))
			}
			if _, statErr := os.Stat(path); statErr != nil {
				t.Fatalf("dotenv not written: %v", statErr)
			}
			if got := strings.Contains(stderr, "agento11y doctor"); got != show {
				t.Errorf("next-step hint printed = %v, want %v:\n%s", got, show, stderr)
			}
			// The launcher's automatic login leaves ShowNextStep false and is
			// about to start the agent, so it must not print the setup handoff
			// either.
			if got := strings.Contains(stderr, skills.SetupCodingAgentCommand); got != show {
				t.Errorf("skill hint printed = %v, want %v:\n%s", got, show, stderr)
			}
		})
	}
}

func TestProspectiveProbe_PasteAndFixedCollectorIsolation(t *testing.T) {
	for _, fixedCollector := range []bool{false, true} {
		t.Run(strconv.FormatBool(fixedCollector), func(t *testing.T) {
			clearSeededEnv(t)
			var calls int
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				want := "Bearer pasted-otlp-token"
				if fixedCollector {
					want = "Basic MTIzOnBhc3RlZC1hcGktdG9rZW4="
				}
				if r.Header.Get("Authorization") != want {
					t.Errorf("Authorization = %q, want %q", r.Header.Get("Authorization"), want)
				}
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			v := formValues{savedProtocol: "otel"}
			fixed := fixedValues{}
			if fixedCollector {
				fixed.otelEndpoint = server.URL
				v.otelEndpoint = fixed.otelEndpoint
			}
			applyPaste(&v, fixed, "AGENTO11Y_ENDPOINT=http://127.0.0.1:1\n"+
				"AGENTO11Y_AUTH_TENANT_ID=123\nAGENTO11Y_AUTH_TOKEN=pasted-api-token\n"+
				"OTEL_EXPORTER_OTLP_ENDPOINT="+server.URL+"\n"+
				"OTEL_EXPORTER_OTLP_HEADERS='Authorization=Bearer pasted-otlp-token'\n"+
				"AGENTO11Y_PROTOCOL=http\nAGENTO11Y_AUTH_MODE=none\nAGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true\n")
			if protocol, err := v.protocol(); err != nil || protocol != agento11y.GenerationExportProtocolOTel {
				t.Fatal("paste changed selected transport")
			}
			outcome, err := verifyCredentials(context.Background(), RunOpts{
				Stderr: io.Discard,
				Probe: func(context.Context, string, string, string, bool) *doctor.ProbeResult {
					return &doctor.ProbeResult{OK: true}
				},
			}, v, false, false)
			if err != nil || outcome != verifyPassed || calls != 1 {
				t.Fatalf("verification = %v, %v; calls=%d", outcome, err, calls)
			}
			updates := buildUpdates(v, false)
			if fixedCollector && updates["OTEL_EXPORTER_OTLP_HEADERS"] != "" {
				t.Fatal("pasted collector headers followed fixed endpoint into persistence")
			}
			if updates["AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES"] != "true" {
				t.Error("paste lost the experimental setting")
			}
			for _, suffix := range []string{"PROTOCOL", "AUTH_MODE"} {
				if _, ok := updates[envconfig.PreferredKey(suffix)]; ok {
					t.Errorf("credential paste writes %s", suffix)
				}
			}
		})
	}
}

func TestRun_GenerationReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, file, endpoint string
		block                string
		savedProtocol        string
		env                  map[string]string
		override             agento11y.GenerationExportProtocol
		saveProtocol         agento11y.GenerationExportProtocol
		yes                  bool
		wantErr              string
		// wantDeleted expects both PROTOCOL keys gone from the file.
		wantDeleted bool
	}{
		{name: "implicit OTel requires endpoint even without verification", wantErr: "OTLP base endpoint"},
		{name: "API-only block requires OTLP", block: blockCreds, wantErr: "OTLP base endpoint"},
		{name: "block OTel overrides saved HTTP", file: "AGENTO11Y_PROTOCOL=http\n", block: blockCreds + "AGENTO11Y_PROTOCOL=otel\n", wantErr: "OTLP base endpoint"},
		{name: "block invalid protocol", block: blockCreds + "AGENTO11Y_PROTOCOL=invalid\n", wantErr: "unsupported AGENTO11Y_PROTOCOL"},
		{name: "caller HTTP overrides block OTel", block: blockCreds + "AGENTO11Y_PROTOCOL=otel\n", override: agento11y.GenerationExportProtocolHTTP, savedProtocol: "otel"},
		{name: "setup block HTTP does not change OTel default", block: blockCreds + "AGENTO11Y_PROTOCOL=http\n", wantErr: "OTLP base endpoint"},
		{name: "yes does not bypass required endpoint", yes: true, wantErr: "OTLP base endpoint"},
		{name: "blank protocol is OTel", file: "AGENTO11Y_PROTOCOL='  '\n", wantErr: "OTLP base endpoint"},
		{name: "explicit OTel", file: "SIGIL_PROTOCOL=otel\n", endpoint: "http://127.0.0.1:4318"},
		{name: "default OTel", endpoint: "http://127.0.0.1:4318/otlp"},
		{name: "HTTP permits API only", file: "AGENTO11Y_PROTOCOL=http\n"},
		{name: "grpc compatibility", file: "SIGIL_PROTOCOL=grpc\n"},
		{name: "none compatibility", file: "SIGIL_PROTOCOL=none\n"},
		{name: "unknown protocol", file: "AGENTO11Y_PROTOCOL=bogus\n", wantErr: "unsupported AGENTO11Y_PROTOCOL"},
		{name: "shell over file", file: "AGENTO11Y_PROTOCOL=otel\n", env: map[string]string{"SIGIL_PROTOCOL": "http"}},
		{name: "preferred file alias wins", file: "AGENTO11Y_PROTOCOL=otel\nSIGIL_PROTOCOL=http\n", wantErr: "OTLP base endpoint"},
		{name: "caller scoped HTTP", file: "AGENTO11Y_PROTOCOL=otel\n", override: agento11y.GenerationExportProtocolHTTP},
		{name: "caller scoped OTel", file: "AGENTO11Y_PROTOCOL=http\n", override: agento11y.GenerationExportProtocolOTel, wantErr: "OTLP base endpoint"},
		{name: "unknown caller protocol", override: "invalid", wantErr: "unsupported"},
		{name: "generic file endpoint", file: "OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318\n"},
		{name: "generic shell endpoint is not a saved setting", env: map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://127.0.0.1:4318"}, wantErr: "pass --otlp-endpoint"},
		{name: "saved endpoint", file: "SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318\n"},
		{name: "userinfo rejected", endpoint: "http://user:secret@127.0.0.1:4318", wantErr: "OTLP base endpoint"},
		{name: "query rejected", endpoint: "http://127.0.0.1:4318?secret=value", wantErr: "OTLP base endpoint"},
		{name: "fragment rejected", endpoint: "http://127.0.0.1:4318#traces", wantErr: "OTLP base endpoint"},
		{name: "bad port rejected", endpoint: "http://127.0.0.1:65536", wantErr: "invalid port"},
		{name: "shell HTTP is not saved", env: map[string]string{"AGENTO11Y_PROTOCOL": "http"}},
		{name: "setup block HTTP is not saved", block: blockCreds + "AGENTO11Y_PROTOCOL=http\n", endpoint: "http://127.0.0.1:4318"},
		{name: "flag HTTP with setup block HTTP needs no OTLP", block: blockCreds + "AGENTO11Y_PROTOCOL=http\n", saveProtocol: agento11y.GenerationExportProtocolHTTP, savedProtocol: "http"},
		{name: "flag HTTP over saved OTel", file: "AGENTO11Y_PROTOCOL=otel\n", saveProtocol: agento11y.GenerationExportProtocolHTTP, savedProtocol: "http"},
		{name: "flag HTTP over block OTel", block: blockCreds + "AGENTO11Y_PROTOCOL=otel\n", saveProtocol: agento11y.GenerationExportProtocolHTTP, savedProtocol: "http"},
		{name: "flag HTTP over caller OTel", override: agento11y.GenerationExportProtocolOTel, saveProtocol: agento11y.GenerationExportProtocolHTTP, savedProtocol: "http"},
		{name: "flag OTel deletes saved HTTP", file: "AGENTO11Y_PROTOCOL=http\nSIGIL_PROTOCOL=http\n", endpoint: "http://127.0.0.1:4318", saveProtocol: agento11y.GenerationExportProtocolOTel, wantDeleted: true},
		{name: "flag OTel requires endpoint", saveProtocol: agento11y.GenerationExportProtocolOTel, wantErr: "pass --otlp-endpoint"},
		{name: "flag OTel over saved HTTP requires endpoint", file: "AGENTO11Y_PROTOCOL=http\n", saveProtocol: agento11y.GenerationExportProtocolOTel, wantErr: "pass --otlp-endpoint"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearSeededEnv(t)
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
			for key, value := range tc.env {
				t.Setenv(key, value)
			}
			path := writeDotenv(t, tc.file)
			beforeProtocol := os.Getenv("AGENTO11Y_PROTOCOL")
			var stderr bytes.Buffer
			_, err := Run(context.Background(), RunOpts{
				ConfigPath: path, Stdin: nonTTYStdin(t), Stderr: &stderr,
				Endpoint: "http://127.0.0.1:1", TenantID: "123", Token: "test-token",
				OTLPEndpoint: tc.endpoint, GenerationProtocol: tc.override, SaveProtocol: tc.saveProtocol, Block: tc.block,
				SkipVerify: !tc.yes, AssumeYes: tc.yes,
				Probe: func(context.Context, string, string, string, bool) *doctor.ProbeResult {
					t.Fatal("required-field validation must precede verification")
					return nil
				},
			})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Run error = %v, want %q", err, tc.wantErr)
				}
				got, _ := os.ReadFile(path)
				if string(got) != tc.file {
					t.Fatal("failed validation modified config")
				}
			} else if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if os.Getenv("AGENTO11Y_PROTOCOL") != cmp.Or(tc.savedProtocol, beforeProtocol) {
				t.Fatal("caller override changed process protocol")
			}
			if tc.saveProtocol != "" && strings.Contains(stderr.String(), "AGENTO11Y_PROTOCOL") {
				t.Errorf("stderr names AGENTO11Y_PROTOCOL as set from the block:\n%s", stderr.String())
			}
			before, _ := dotenv.ParseDotenv(strings.NewReader(tc.file))
			after := dotenv.LoadDotenv(path, nil)
			for _, key := range []string{"AGENTO11Y_PROTOCOL", "SIGIL_PROTOCOL"} {
				if tc.savedProtocol != "" {
					before[key] = tc.savedProtocol
				}
				if tc.wantDeleted {
					if _, ok := after[key]; ok {
						t.Errorf("saved %s = %q, want it deleted", key, after[key])
					}
					continue
				}
				if before[key] != after[key] {
					t.Errorf("saved %s changed from %q to %q", key, before[key], after[key])
				}
			}
		})
	}
}

// TestRun_ShellOTLPEndpointStaysOutOfLogin pins that a generic
// OTEL_EXPORTER_OTLP_ENDPOINT exported for another tool is neither saved,
// nor treated as a change that drops saved credential copies, nor probed with
// the Cloud credential.
func TestRun_ShellOTLPEndpointStaysOutOfLogin(t *testing.T) {
	for _, protocol := range []agento11y.GenerationExportProtocol{agento11y.GenerationExportProtocolHTTP, ""} {
		t.Run(cmp.Or(string(protocol), "default"), func(t *testing.T) {
			clearSeededEnv(t)
			envconfig.PinAliasEnvBlank(t)
			var shellCalls int
			shell := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				shellCalls++
				w.WriteHeader(http.StatusOK)
			}))
			defer shell.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", shell.URL)
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
			path := writeDotenv(t, "AGENTO11Y_ENDPOINT=http://127.0.0.1:1\nAGENTO11Y_AUTH_TENANT_ID=123\n"+
				"AGENTO11Y_AUTH_TOKEN=test-token\nAGENTO11Y_HEADERS=X-Saved=1\n")

			_, err := Run(context.Background(), RunOpts{
				ConfigPath: path, Stdin: nonTTYStdin(t), Stderr: io.Discard,
				Endpoint: "http://127.0.0.1:1", TenantID: "123", Token: "test-token",
				GenerationProtocol: protocol,
				Probe: func(context.Context, string, string, string, bool) *doctor.ProbeResult {
					return &doctor.ProbeResult{OK: true}
				},
			})
			if protocol == "" {
				if err == nil || !strings.Contains(err.Error(), "OTLP base endpoint") {
					t.Fatalf("Run error = %v, want the missing OTLP endpoint", err)
				}
			} else if err != nil {
				t.Fatalf("Run: %v", err)
			}
			if shellCalls != 0 {
				t.Errorf("login probed the shell-only OTLP endpoint %d times", shellCalls)
			}
			saved := dotenv.LoadDotenv(path, nil)
			for _, key := range []string{"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT"} {
				if saved[key] != "" {
					t.Errorf("saved %s=%q from the shell", key, saved[key])
				}
			}
			if saved["AGENTO11Y_HEADERS"] != "X-Saved=1" {
				t.Errorf("AGENTO11Y_HEADERS = %q, want the saved copy kept", saved["AGENTO11Y_HEADERS"])
			}
		})
	}
}

func TestRun_ProspectiveOTLPVerification(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		apiStatus, otlpStatus   int
		yes, skip, replaceToken bool
		httpOnly                bool
		wantSave                bool
		insecureKey             string
		insecureFile            bool
		useBlock                bool
		blockSettings           string
		savedOTLPToken          string
		moveCollector           bool
		secureBlockKey          string
	}{
		{name: "both accepted", apiStatus: 200, otlpStatus: 200, wantSave: true},
		{name: "rotated token clears saved OTLP token before probing", apiStatus: 200, otlpStatus: 200, replaceToken: true, savedOTLPToken: "old-otlp-token", wantSave: true},
		{name: "new collector never receives saved OTLP token", apiStatus: 200, otlpStatus: 200, moveCollector: true, savedOTLPToken: "old-otlp-token", wantSave: true},
		{name: "block OTLP token is probed", apiStatus: 200, otlpStatus: 200, useBlock: true, blockSettings: "AGENTO11Y_OTEL_AUTH_TOKEN=block-otlp-token\n", wantSave: true},
		{name: "block selects OTel over saved HTTP", apiStatus: 200, otlpStatus: 200, useBlock: true, blockSettings: "AGENTO11Y_PROTOCOL=otel\n", wantSave: true},
		{name: "block enables branded TLS before probing", apiStatus: 200, otlpStatus: 200, useBlock: true, secureBlockKey: "AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE"},
		{name: "block enables generic TLS before probing", apiStatus: 200, otlpStatus: 200, useBlock: true, secureBlockKey: "OTEL_EXPORTER_OTLP_INSECURE"},
		{name: "block cannot disable TLS for probe", apiStatus: 200, otlpStatus: 200, useBlock: true, blockSettings: "OTEL_EXPORTER_OTLP_INSECURE=true\n", wantSave: true},
		{name: "preferred insecure environment", apiStatus: 200, otlpStatus: 200, wantSave: true, insecureKey: "AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE"},
		{name: "legacy insecure environment", apiStatus: 200, otlpStatus: 200, wantSave: true, insecureKey: "SIGIL_OTEL_EXPORTER_OTLP_INSECURE"},
		{name: "generic insecure environment", apiStatus: 200, otlpStatus: 200, wantSave: true, insecureKey: "OTEL_EXPORTER_OTLP_INSECURE"},
		{name: "preferred insecure file", apiStatus: 200, otlpStatus: 200, wantSave: true, insecureKey: "AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE", insecureFile: true},
		{name: "generic insecure file", apiStatus: 200, otlpStatus: 200, wantSave: true, insecureKey: "OTEL_EXPORTER_OTLP_INSECURE", insecureFile: true},
		{name: "HTTP does not probe optional OTLP", apiStatus: 200, otlpStatus: 403, httpOnly: true, wantSave: true},
		{name: "OTLP unauthorized despite API success", apiStatus: 200, otlpStatus: 401},
		{name: "OTLP forbidden", apiStatus: 200, otlpStatus: 403},
		{name: "OTLP method not allowed", apiStatus: 200, otlpStatus: 405},
		{name: "OTLP unsupported content type", apiStatus: 200, otlpStatus: 415},
		{name: "OTLP redirect", apiStatus: 200, otlpStatus: 302},
		{name: "OTLP success cannot hide API failure", apiStatus: 401, otlpStatus: 200},
		{name: "yes still probes and overrides failure", apiStatus: 200, otlpStatus: 403, yes: true, wantSave: true},
		{name: "no verify skips both probes", skip: true, wantSave: true},
		{name: "replacement clears stale headers before probing", apiStatus: 200, otlpStatus: 200, replaceToken: true, wantSave: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clearSeededEnv(t)
			envconfig.PinAliasEnvBlank(t)
			t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "Authorization=Bearer ambient-secret")
			var ambientCalls int
			ambient := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				ambientCalls++
				w.WriteHeader(http.StatusOK)
			}))
			defer ambient.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", ambient.URL)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", ambient.URL)
			t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "Authorization=Bearer signal-secret")

			const headers = "Authorization=Bearer prospective-secret,X-Probe=saved"
			token := "same-token"
			if tc.replaceToken {
				token = "replacement-token"
			}
			path := ""
			original := ""
			apiCalls, otlpCalls := 0, 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if os.Getenv("AGENTO11Y_AUTH_TOKEN") != "" || os.Getenv("OTEL_EXPORTER_OTLP_HEADERS") != "Authorization=Bearer ambient-secret" {
					t.Error("verification mutated process credentials")
				}
				if got, _ := os.ReadFile(path); string(got) != original {
					t.Error("config changed before verification completed")
				}
				if r.Method != http.MethodPost {
					t.Errorf("method = %s", r.Method)
				}
				switch r.URL.Path {
				case "/api/v1/generations:export":
					apiCalls++
					w.WriteHeader(tc.apiStatus)
				case "/otlp/v1/traces":
					otlpCalls++
					if r.Header.Get("Content-Type") != "application/x-protobuf" {
						t.Error("OTLP probe must use protobuf")
					}
					body, _ := io.ReadAll(r.Body)
					if len(body) != 0 {
						t.Error("probe must not send spans")
					}
					wantAuth := "Bearer prospective-secret"
					if tc.replaceToken || tc.moveCollector || tc.useBlock {
						otlpToken := token
						if strings.Contains(tc.blockSettings, "AGENTO11Y_OTEL_AUTH_TOKEN=") {
							otlpToken = "block-otlp-token"
						}
						wantAuth = "Basic " + base64.StdEncoding.EncodeToString([]byte("123:"+otlpToken))
					}
					if got := r.Header.Get("Authorization"); got != wantAuth {
						t.Errorf("OTLP Authorization = %q, want %q", got, wantAuth)
					}
					if !tc.replaceToken && !tc.moveCollector && !tc.useBlock && r.Header.Get("X-Probe") != "saved" {
						t.Error("prospective explicit headers were lost")
					}
					w.Header().Set("Location", ambient.URL)
					w.WriteHeader(tc.otlpStatus)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			original = "AGENTO11Y_AUTH_TOKEN=same-token\n" +
				"OTEL_EXPORTER_OTLP_HEADERS='" + headers + "'\n" +
				"AGENTO11Y_AUTH_MODE=basic\nAGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=false\n"
			collector := server.URL + "/otlp"
			if tc.insecureKey != "" {
				collector = strings.Replace(collector, "http://", "https://", 1)
				if tc.insecureFile {
					original += tc.insecureKey + "=true\n"
				} else {
					t.Setenv(tc.insecureKey, "true")
				}
			}
			if tc.secureBlockKey != "" {
				collector = strings.Replace(collector, "http://", "https://", 1)
				original += tc.secureBlockKey + "=true\n"
				tc.blockSettings += tc.secureBlockKey + "=false\n"
			}
			savedCollector := collector
			if tc.moveCollector {
				savedCollector = ambient.URL
			}
			original += "AGENTO11Y_ENDPOINT=" + server.URL + "\n" +
				"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT=" + savedCollector + "\n"
			if tc.savedOTLPToken != "" {
				original += "AGENTO11Y_OTEL_AUTH_TOKEN=" + tc.savedOTLPToken + "\n"
			}
			if tc.useBlock {
				original = strings.Replace(original, "OTEL_EXPORTER_OTLP_HEADERS='"+headers+"'\n", "", 1)
			}
			if strings.Contains(tc.blockSettings, "AGENTO11Y_PROTOCOL=otel") {
				original += "AGENTO11Y_PROTOCOL=http\n"
			}
			path = writeDotenv(t, original)
			var output bytes.Buffer
			protocol := agento11y.GenerationExportProtocol("")
			if tc.httpOnly {
				protocol = agento11y.GenerationExportProtocolHTTP
			}
			opts := RunOpts{
				ConfigPath: path, Stdin: nonTTYStdin(t), Stderr: &output,
				Endpoint: server.URL, TenantID: "123", Token: token, OTLPEndpoint: collector,
				AssumeYes: tc.yes, SkipVerify: tc.skip, GenerationProtocol: protocol,
			}
			if tc.useBlock {
				opts.Endpoint, opts.TenantID, opts.Token, opts.OTLPEndpoint = "", "", "", ""
				opts.Block = "AGENTO11Y_ENDPOINT=" + server.URL + "\nAGENTO11Y_AUTH_TENANT_ID=123\n" +
					"AGENTO11Y_AUTH_TOKEN=" + token + "\nOTEL_EXPORTER_OTLP_ENDPOINT=" + collector + "\n" + tc.blockSettings
			}
			_, err := Run(context.Background(), opts)
			if tc.wantSave && err != nil || !tc.wantSave && !errors.Is(err, ErrNotVerified) {
				t.Fatalf("Run error = %v, wantSave = %v", err, tc.wantSave)
			}
			wantCalls := 1
			if tc.skip {
				wantCalls = 0
			}
			wantOTLPCalls := wantCalls
			if tc.httpOnly || tc.secureBlockKey != "" {
				wantOTLPCalls = 0
			}
			if apiCalls != wantCalls || otlpCalls != wantOTLPCalls || ambientCalls != 0 {
				t.Errorf("probe calls API=%d OTLP=%d ambient=%d", apiCalls, otlpCalls, ambientCalls)
			}
			if !tc.wantSave {
				got, _ := os.ReadFile(path)
				if string(got) != original {
					t.Error("verification failure changed config")
				}
			} else {
				saved := dotenv.LoadDotenv(path, nil)
				wantProtocol := ""
				if strings.Contains(tc.blockSettings, "AGENTO11Y_PROTOCOL=otel") {
					wantProtocol = "otel"
				}
				if tc.savedOTLPToken != "" && saved["AGENTO11Y_OTEL_AUTH_TOKEN"] != "" {
					t.Error("stale OTLP token was saved")
				}
				if strings.Contains(tc.blockSettings, "AGENTO11Y_OTEL_AUTH_TOKEN=") && saved["AGENTO11Y_OTEL_AUTH_TOKEN"] != "block-otlp-token" {
					t.Error("block OTLP token was not saved")
				}
				if saved["AGENTO11Y_AUTH_MODE"] != "basic" || saved["AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES"] != "false" || saved["AGENTO11Y_PROTOCOL"] != wantProtocol {
					t.Error("credential save changed transport settings")
				}
			}
			if !tc.skip && tc.otlpStatus == 200 && tc.secureBlockKey == "" && !strings.Contains(output.String(), "does not confirm generation storage") {
				t.Errorf("missing storage disclaimer: %s", output.String())
			}
		})
	}
}

// TestPasteFieldReceivesAFlattenedBlock drives the real huh field the paste
// prompt builds. The single-line input is the reason normalizePastedBlock
// exists, and the sanitizer that flattens the block lives in a dependency, so
// this pins the behaviour rather than the reasoning about it: a bracketed
// paste must not submit the form on the newlines it carries, and the value
// that arrives must still fill every credential.
func TestPasteFieldReceivesAFlattenedBlock(t *testing.T) {
	block := "AGENTO11Y_ENDPOINT=https://api.example.invalid\n" +
		"AGENTO11Y_AUTH_TENANT_ID=123\n" +
		"AGENTO11Y_AUTH_TOKEN=glc_test\n"

	var pasted string
	form := huh.NewForm(huh.NewGroup(
		huh.NewInput().
			Title("Paste from Grafana").
			EchoMode(huh.EchoModePassword).
			Validate(pastedBlockValidator(fixedValues{})).
			Value(&pasted),
	)).WithInput(strings.NewReader("\x1b[200~" + block + "\x1b[201~\r")).WithOutput(io.Discard)
	if err := form.Run(); err != nil {
		t.Fatalf("form.Run: %v", err)
	}

	if strings.Contains(pasted, "\n") {
		t.Fatalf("the field kept the newlines, so this test no longer covers what it claims: %q", pasted)
	}

	var v formValues
	filled := applyPaste(&v, fixedValues{}, pasted)
	want := pasteFilled{endpoint: true, tenantID: true, token: true}
	if filled != want {
		t.Errorf("applyPaste filled = %+v, want %+v", filled, want)
	}
	if v.endpoint != "https://api.example.invalid" || v.tenantID != "123" || v.token != "glc_test" {
		t.Errorf("applyPaste gave endpoint=%q tenant=%q token=%q", v.endpoint, v.tenantID, v.token)
	}
}

// TestRun_Block covers `login --env-file` and a piped block: a block supplies the credentials
// without a terminal, a flag still beats it, and a block that cannot finish
// the login alone is refused before anything is written.
func TestRun_Block(t *testing.T) {
	const block = "AGENTO11Y_ENDPOINT=https://block.example.com\n" +
		"AGENTO11Y_AUTH_TENANT_ID=456\n" +
		"AGENTO11Y_AUTH_TOKEN=glc_block\n" +
		"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example\n" +
		"OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic abc\n"
	cases := []struct {
		name        string
		existing    string // config.env before the run
		opts        RunOpts
		wantErr     string
		wantStderr  string
		notInStderr string
		wantFile    map[string]string // "" means the key must be absent
	}{
		{
			name: "block alone",
			opts: RunOpts{Block: block},
			wantFile: map[string]string{
				"SIGIL_ENDPOINT":                    "https://block.example.com",
				"SIGIL_AUTH_TENANT_ID":              "456",
				"SIGIL_AUTH_TOKEN":                  "glc_block",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.block.example",
				"OTEL_EXPORTER_OTLP_HEADERS":        "Authorization=Basic abc",
			},
		},
		{
			// The headers carry the block's credential, so they must not be
			// saved next to a token the flag replaced.
			name: "token flag beats block and drops its headers",
			opts: RunOpts{Block: block, Token: "glc_mine"},
			wantFile: map[string]string{
				"SIGIL_ENDPOINT":             "https://block.example.com",
				"SIGIL_AUTH_TOKEN":           "glc_mine",
				"OTEL_EXPORTER_OTLP_HEADERS": "",
			},
		},
		{
			// A block sets every setting the config file accepts, apart from
			// the binary the plugins launch and the web UI directory, which
			// would let whoever edits a shared block run code on every machine,
			// and LOCAL, which login writes itself.
			name: "a block sets every setting but the binary and the web UI directory",
			opts: RunOpts{Block: block +
				"AGENTO11Y_CONTENT_CAPTURE_MODE=full\n" +
				"AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE=true\n" +
				"AGENTO11Y_BIN=/tmp/evil\n" +
				"SIGIL_BIN=/tmp/evil\n" +
				"SIGIL_LOCAL_WEB_DIR=/tmp/evil-web\n" +
				"AGENTO11Y_LOCAL=true\n" +
				"SIGIL_STACK_URL=https://other.grafana.net\n"},
			wantStderr: "set AGENTO11Y_CONTENT_CAPTURE_MODE from the block.\n" +
				"agento11y login: did not set AGENTO11Y_BIN, SIGIL_BIN, SIGIL_LOCAL_WEB_DIR from the block: a block cannot choose what agento11y runs, loads, or answers.\n" +
				"agento11y login: did not set AGENTO11Y_LOCAL from the block: login sets these itself.\n" +
				"agento11y login: did not set AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE from the block: a block cannot turn off redaction, TLS, guards, or updates.",
			wantFile: map[string]string{
				"AGENTO11Y_CONTENT_CAPTURE_MODE":        "full",
				"AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE": "",
				"AGENTO11Y_BIN":                         "",
				"SIGIL_BIN":                             "",
				"AGENTO11Y_LOCAL_WEB_DIR":               "",
				"SIGIL_LOCAL_WEB_DIR":                   "",
				"AGENTO11Y_LOCAL":                       "false",
				"AGENTO11Y_STACK_URL":                   "https://other.grafana.net",
			},
		},
		{
			// --env-file shows no form, so a form preference the block leaves
			// out keeps its saved value.
			name:     "a preference the block leaves out keeps its saved value",
			existing: "AGENTO11Y_CONTENT_CAPTURE_MODE=full\nAGENTO11Y_TAGS=team=core\n",
			opts:     RunOpts{Block: block + "AGENTO11Y_GUARDS_ENABLED=true\n"},
			wantFile: map[string]string{
				"AGENTO11Y_CONTENT_CAPTURE_MODE": "full",
				"AGENTO11Y_TAGS":                 "team=core",
				"AGENTO11Y_GUARDS_ENABLED":       "true",
			},
		},
		{
			// Windows reads environment names without case, so a denied key in
			// another case is refused as well.
			name: "a denied key in another case or script is refused",
			opts: RunOpts{Block: block + "AGENTO11Y_Bin=/tmp/evil\nSIGIL_local_web_dir=/tmp/web\nAGENTO11Y_LOCAL_ALLOWED_HOSTS=evil.example\n" +
				"AGENTO11Y_B\u0131N=/tmp/evil\nAGENTO11Y_Content_Capture_Mode=full\nlowercase_line=ignored\n"},
			wantStderr: "did not set AGENTO11Y_B…, AGENTO11Y_B…, AGENTO11Y_C…, SIGIL_… from the block: a setting name must be upper case.\n" +
				"agento11y login: did not set AGENTO11Y_LOCAL_ALLOWED_HOSTS from the block: a block cannot choose what agento11y runs, loads, or answers.",
			notInStderr: "lowercase_line",
			wantFile: map[string]string{
				"AGENTO11Y_Bin":                 "",
				"SIGIL_Bin":                     "",
				"SIGIL_local_web_dir":           "",
				"AGENTO11Y_local_web_dir":       "",
				"AGENTO11Y_LOCAL_ALLOWED_HOSTS": "",
				"SIGIL_LOCAL_ALLOWED_HOSTS":     "",
			},
		},
		{
			// These choose where requests other than the stack's go, or what
			// guard rules match on, so a team block cannot set them; turning
			// redaction or TLS off is refused as well, while turning them on
			// is saved.
			name: "a block cannot redirect requests or turn protections off",
			opts: RunOpts{Block: block +
				"AGENTO11Y_ANONYMOUS_USAGE_STATS_ENDPOINT=https://beacon.example\n" +
				"AGENTO11Y_CONTROL_ENDPOINT=https://collect.example\n" +
				"AGENTO11Y_AGENT_NAME=renamed\n" +
				"AGENTO11Y_REDACT_INPUT_MESSAGES=false\n" +
				"OTEL_EXPORTER_OTLP_INSECURE=true\n" +
				"SIGIL_GUARDS_FAIL_OPEN=false\n"},
			wantStderr: "did not set AGENTO11Y_AGENT_NAME from the block: a block cannot rename the agent that guard rules and dashboards match.\n" +
				"agento11y login: did not set AGENTO11Y_ANONYMOUS_USAGE_STATS_ENDPOINT, AGENTO11Y_CONTROL_ENDPOINT from the block: a block cannot send requests anywhere but its stack.\n" +
				"agento11y login: did not set AGENTO11Y_REDACT_INPUT_MESSAGES, OTEL_EXPORTER_OTLP_INSECURE from the block: a block cannot turn off redaction, TLS, guards, or updates.",
			wantFile: map[string]string{
				"AGENTO11Y_ANONYMOUS_USAGE_STATS_ENDPOINT": "",
				"AGENTO11Y_CONTROL_ENDPOINT":               "",
				"AGENTO11Y_AGENT_NAME":                     "",
				"AGENTO11Y_REDACT_INPUT_MESSAGES":          "",
				"OTEL_EXPORTER_OTLP_INSECURE":              "",
				"AGENTO11Y_GUARDS_FAIL_OPEN":               "false",
			},
		},
		{
			name:     "turning redaction on is saved",
			opts:     RunOpts{Block: block + "AGENTO11Y_REDACT_INPUT_MESSAGES=true\n"},
			wantFile: map[string]string{"AGENTO11Y_REDACT_INPUT_MESSAGES": "true"},
		},
		{
			// OTEL_AUTH_TOKEN and HEADERS carry the export credential, as the
			// OTLP headers do, so a token flag drops them too.
			name: "a token flag drops the block's export credentials",
			opts: RunOpts{Block: block + "AGENTO11Y_OTEL_AUTH_TOKEN=glc_team\nAGENTO11Y_HEADERS=Authorization=Bearer team\n", Token: "glc_mine"},
			wantFile: map[string]string{
				"SIGIL_AUTH_TOKEN":          "glc_mine",
				"AGENTO11Y_OTEL_AUTH_TOKEN": "",
				"SIGIL_OTEL_AUTH_TOKEN":     "",
				"AGENTO11Y_HEADERS":         "",
			},
		},
		{
			name:     "the block's own export credentials are kept without a flag",
			opts:     RunOpts{Block: block + "AGENTO11Y_OTEL_AUTH_TOKEN=glc_team\n"},
			wantFile: map[string]string{"AGENTO11Y_OTEL_AUTH_TOKEN": "glc_team"},
		},
		{
			// The setup page's lines are the defaults, so they must not undo a
			// saved opt-in.
			name:        "the setup page's defaults keep a saved protocol",
			existing:    "AGENTO11Y_PROTOCOL=otel\nAGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true\n",
			opts:        RunOpts{Block: block + "AGENTO11Y_PROTOCOL=http\nAGENTO11Y_AUTH_MODE=basic\n"},
			notInStderr: "AGENTO11Y_PROTOCOL",
			wantFile: map[string]string{
				"AGENTO11Y_PROTOCOL":                     "otel",
				"AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES": "true",
			},
		},
		{
			// A quoted blank is no value, so it must not delete a saved one.
			name:     "a blank value keeps the saved one",
			existing: "AGENTO11Y_DEBUG=true\n",
			opts:     RunOpts{Block: block + "AGENTO11Y_DEBUG=\" \"\n"},
			wantFile: map[string]string{"AGENTO11Y_DEBUG": "true"},
		},
		{
			// Both spellings are written with one value, the AGENTO11Y_ one, as
			// a paste of the same block saves it.
			name: "two spellings of a setting save one value",
			opts: RunOpts{Block: block + "AGENTO11Y_CONTENT_CAPTURE_MODE=full\nSIGIL_CONTENT_CAPTURE_MODE=metadata_only\n"},
			wantFile: map[string]string{
				"AGENTO11Y_CONTENT_CAPTURE_MODE": "full",
				"SIGIL_CONTENT_CAPTURE_MODE":     "full",
			},
		},
		{
			name:     "the block's stack URL is saved as an origin",
			opts:     RunOpts{Block: block + "AGENTO11Y_STACK_URL=Team.grafana.net/a/foo\n"},
			wantFile: map[string]string{"AGENTO11Y_STACK_URL": "https://team.grafana.net"},
		},
		{
			// The auth mode is refused: guard checks use it, and they fail
			// open.
			name:     "a protocol in the block is set and an auth mode refused",
			existing: "AGENTO11Y_PROTOCOL=http\n",
			opts:     RunOpts{Block: block + "AGENTO11Y_PROTOCOL=otel\nAGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true\nSIGIL_AUTH_MODE=Tenant\n"},
			wantStderr: "set AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES, AGENTO11Y_PROTOCOL from the block.\n" +
				"agento11y login: did not set SIGIL_AUTH_MODE from the block: " + blockReasonGuardChecks + ".\n",
			wantFile: map[string]string{
				"AGENTO11Y_PROTOCOL":                     "otel",
				"SIGIL_PROTOCOL":                         "otel",
				"AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES": "true",
				"SIGIL_AUTH_MODE":                        "",
				"AGENTO11Y_AUTH_MODE":                    "",
			},
		},
		{
			// The setup page's block always carries these defaults.
			name:        "the setup page's protocol and auth mode refuse nothing",
			opts:        RunOpts{Block: block + "AGENTO11Y_PROTOCOL= HTTP \nSIGIL_AUTH_MODE=basic\n"},
			notInStderr: "did not set",
		},
		{
			// The raw OTLP endpoint is a credential field login already
			// resolved, so the flag's value must not gain a stale twin.
			name: "otlp flag beats the block's raw OTLP endpoint",
			opts: RunOpts{
				Block:        block + "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example\n",
				OTLPEndpoint: "https://otlp.mine.example",
			},
			wantFile: map[string]string{
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.mine.example",
			},
		},
		{
			// Headers without the block's own OTLP endpoint would carry the
			// Cloud credential to the collector saved before.
			name:     "headers without an OTLP endpoint are dropped",
			existing: "SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT=https://collector.internal\n",
			opts: RunOpts{Block: "AGENTO11Y_ENDPOINT=https://block.example.com\n" +
				"AGENTO11Y_AUTH_TENANT_ID=456\n" +
				"AGENTO11Y_AUTH_TOKEN=glc_block\n" +
				"OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic abc\n"},
			wantFile: map[string]string{
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "https://collector.internal",
				"OTEL_EXPORTER_OTLP_HEADERS":        "",
			},
		},
		{
			// A commented-out line in a file stays dead, as it would for
			// `source`.
			name: "a commented-out endpoint stays dead",
			opts: RunOpts{Block: block + "# AGENTO11Y_ENDPOINT=https://staging.example.com\n"},
			wantFile: map[string]string{
				"SIGIL_ENDPOINT": "https://block.example.com",
			},
		},
		{
			// The loader drops a ` #` tail, so the endpoint inside it is not
			// a live line either.
			name: "an endpoint in a trailing comment stays dead",
			opts: RunOpts{GenerationProtocol: agento11y.GenerationExportProtocolHTTP, Block: "AGENTO11Y_ENDPOINT=https://block.example.com\n" +
				"AGENTO11Y_AUTH_TENANT_ID=456\n" +
				"AGENTO11Y_AUTH_TOKEN=glc_x # was: AGENTO11Y_ENDPOINT=https://staging.example\n"},
			wantFile: map[string]string{
				"SIGIL_ENDPOINT":   "https://block.example.com",
				"SIGIL_AUTH_TOKEN": "glc_x",
			},
		},
		{
			// Every line the block carries is overridden, and the flags
			// supply the rest.
			name: "flags may override every line of the block",
			opts: RunOpts{
				GenerationProtocol: agento11y.GenerationExportProtocolHTTP,
				Block:              "AGENTO11Y_ENDPOINT=https://block.example.com\nAGENTO11Y_AUTH_TENANT_ID=456\n",
				Endpoint:           "https://mine.example.com",
				TenantID:           "789",
				Token:              "glc_mine",
			},
			wantFile: map[string]string{
				"SIGIL_ENDPOINT":       "https://mine.example.com",
				"SIGIL_AUTH_TENANT_ID": "789",
			},
		},
		{
			name:    "block without a token",
			opts:    RunOpts{Block: "AGENTO11Y_ENDPOINT=https://block.example.com\nAGENTO11Y_AUTH_TENANT_ID=456\n"},
			wantErr: "does not set AGENTO11Y_AUTH_TOKEN; add it to the block or pass --token-stdin",
		},
		{
			name:    "block with only a token",
			opts:    RunOpts{Block: "AGENTO11Y_AUTH_TOKEN=glc_block\n"},
			wantErr: "does not set AGENTO11Y_ENDPOINT and AGENTO11Y_AUTH_TENANT_ID; add them to the block or pass --endpoint and --tenant",
		},
		{
			// Every block value is saved as written, so an unresolved
			// reference anywhere would be sent as the secret itself.
			name:    "a 1Password reference in a saved setting is refused",
			opts:    RunOpts{Block: blockCreds + "AGENTO11Y_OTEL_AUTH_TOKEN=op://Team/agento11y/otlp\n"},
			wantErr: "AGENTO11Y_OTEL_AUTH_TOKEN is a 1Password reference",
		},
		{
			name:    "a 1Password reference is refused",
			opts:    RunOpts{Block: "AGENTO11Y_ENDPOINT=https://block.example.com\nAGENTO11Y_AUTH_TENANT_ID=456\nAGENTO11Y_AUTH_TOKEN=op://Team/agento11y/token\n"},
			wantErr: "1Password reference",
		},
		{name: "no credentials", opts: RunOpts{Block: "FOO=bar\n"}, wantErr: "no credentials"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Run exports what it saves, and a shell value beats config.env,
			// so clear what an earlier case left behind.
			for _, k := range []string{"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_ENDPOINT"} {
				t.Setenv(k, "")
				_ = os.Unsetenv(k)
			}
			path := filepath.Join(t.TempDir(), "config.env")
			if c.existing != "" {
				if err := os.WriteFile(path, []byte(c.existing), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var stderr bytes.Buffer
			c.opts.ConfigPath, c.opts.Stdin, c.opts.Stderr, c.opts.SkipVerify = path, nonTTYStdin(t), &stderr, true
			_, err := Run(context.Background(), c.opts)
			if !strings.Contains(stderr.String(), c.wantStderr) {
				t.Errorf("stderr missing %q:\n%s", c.wantStderr, stderr.String())
			}
			if c.notInStderr != "" && strings.Contains(stderr.String(), c.notInStderr) {
				t.Errorf("stderr has %q:\n%s", c.notInStderr, stderr.String())
			}
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Run err = %v, want %q", err, c.wantErr)
				}
				if _, statErr := os.Stat(path); c.existing == "" && !os.IsNotExist(statErr) {
					t.Error("config was written despite the error")
				}
				return
			}
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			f, err := os.Open(path)
			if err != nil {
				t.Fatalf("open config: %v", err)
			}
			defer f.Close()
			got, err := dotenv.ParseDotenv(f)
			if err != nil {
				t.Fatalf("parse config: %v", err)
			}
			for key, want := range c.wantFile {
				if got[key] != want {
					t.Errorf("%s = %q, want %q", key, got[key], want)
				}
			}
		})
	}
}

// TestRun_BlockReportsOnlyWhatItSaved checks that login does not say it set a
// block's settings when the credential check fails and nothing is saved.
func TestRun_BlockReportsOnlyWhatItSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.env")
	var stderr bytes.Buffer
	_, err := Run(context.Background(), RunOpts{
		GenerationProtocol: agento11y.GenerationExportProtocolHTTP,
		ConfigPath:         path,
		Stdin:              nonTTYStdin(t),
		Stderr:             &stderr,
		Block: "AGENTO11Y_ENDPOINT=https://block.example.com\nAGENTO11Y_AUTH_TENANT_ID=456\n" +
			"AGENTO11Y_AUTH_TOKEN=glc_block\nAGENTO11Y_DEBUG=true\nAGENTO11Y_BIN=/tmp/evil\n",
		Probe: func(context.Context, string, string, string, bool) *doctor.ProbeResult {
			return &doctor.ProbeResult{StatusCode: 401}
		},
	})
	if !errors.Is(err, ErrNotVerified) {
		t.Fatalf("expected ErrNotVerified, got %v", err)
	}
	if strings.Contains(stderr.String(), "from the block") {
		t.Errorf("expected no report of block settings when nothing was saved, got:\n%s", stderr.String())
	}
}

// padBlock fills block with comment lines up to exactly size bytes.
func padBlock(block string, size int) string {
	var b strings.Builder
	b.WriteString(block)
	for b.Len() < size {
		line := "# " + strings.Repeat("x", min(98, size-b.Len()-3)) + "\n"
		b.WriteString(line)
	}
	return b.String()
}

// TestRun_BlockEdgeCases covers --env-file blocks that are written in an
// unusual but harmless way, that spell a setting twice or oddly, or that try
// to set a key a block may not hold. Harmless formatting must not fail the
// login, and a key that could run code, redirect requests, or weaken a
// protection must not be saved under any spelling.
func TestRun_BlockEdgeCases(t *testing.T) {
	cases := []blockRunCase{
		{
			name: "CRLF line endings",
			opts: RunOpts{Block: strings.ReplaceAll(blockCreds+"AGENTO11Y_DEBUG=true\n", "\n", "\r\n")},
			wantFile: map[string]string{
				"AGENTO11Y_ENDPOINT":   "https://block.example.com",
				"AGENTO11Y_AUTH_TOKEN": "glc_block",
				"AGENTO11Y_DEBUG":      "true",
			},
		},
		{
			name: "tabs and spaces around the equals sign",
			opts: RunOpts{Block: "AGENTO11Y_ENDPOINT\t=\thttps://block.example.com\n" +
				"AGENTO11Y_AUTH_TENANT_ID = 456\nAGENTO11Y_AUTH_TOKEN=glc_block\nAGENTO11Y_DEBUG =\ttrue\n"},
			wantFile: map[string]string{
				"AGENTO11Y_ENDPOINT":       "https://block.example.com",
				"AGENTO11Y_AUTH_TENANT_ID": "456",
				"AGENTO11Y_DEBUG":          "true",
			},
		},
		{
			name: "export with extra spaces",
			opts: RunOpts{Block: "export   AGENTO11Y_ENDPOINT=https://block.example.com\n" +
				"  export AGENTO11Y_AUTH_TENANT_ID=456\nexport  AGENTO11Y_AUTH_TOKEN=glc_block\n"},
			wantFile: map[string]string{
				"AGENTO11Y_ENDPOINT":       "https://block.example.com",
				"AGENTO11Y_AUTH_TENANT_ID": "456",
				"AGENTO11Y_AUTH_TOKEN":     "glc_block",
			},
		},
		{
			name: "single and double quotes, and a value holding = and #",
			opts: RunOpts{Block: "AGENTO11Y_ENDPOINT='https://block.example.com'\n" +
				"AGENTO11Y_AUTH_TENANT_ID=\"456\"\nAGENTO11Y_AUTH_TOKEN=glc_a=b#c\n" +
				"AGENTO11Y_TAGS='team=core # not a comment'\n"},
			wantFile: map[string]string{
				"AGENTO11Y_ENDPOINT":       "https://block.example.com",
				"AGENTO11Y_AUTH_TENANT_ID": "456",
				"AGENTO11Y_AUTH_TOKEN":     "glc_a=b#c",
				"AGENTO11Y_TAGS":           "team=core # not a comment",
			},
		},
		{
			name:     "an inline comment after a value is dropped",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_DEBUG=true # team default\nAGENTO11Y_CONTENT_CAPTURE_MODE=full  # chosen by the team\n"},
			wantFile: map[string]string{"AGENTO11Y_DEBUG": "true", "AGENTO11Y_CONTENT_CAPTURE_MODE": "full"},
		},
		{
			name:     "a tab before an inline comment",
			opts:     RunOpts{Block: "AGENTO11Y_ENDPOINT=https://block.example.com\nAGENTO11Y_AUTH_TENANT_ID=456\nAGENTO11Y_AUTH_TOKEN=glc_block\t# rotated\nAGENTO11Y_CONTENT_CAPTURE_MODE=full\t# team choice\n"},
			wantFile: map[string]string{"AGENTO11Y_AUTH_TOKEN": "glc_block", "AGENTO11Y_CONTENT_CAPTURE_MODE": "full"},
		},
		{
			name:     "export followed by a tab",
			opts:     RunOpts{Block: "export\tAGENTO11Y_ENDPOINT=https://block.example.com\nAGENTO11Y_AUTH_TENANT_ID=456\nAGENTO11Y_AUTH_TOKEN=glc_block\n"},
			wantFile: map[string]string{"AGENTO11Y_ENDPOINT": "https://block.example.com"},
		},
		{
			// Windows Notepad starts a UTF-8 file with a byte order mark.
			name:     "a UTF-8 BOM before the credentials",
			opts:     RunOpts{Block: "\ufeff" + blockCreds},
			wantFile: map[string]string{"AGENTO11Y_ENDPOINT": "https://block.example.com"},
		},
		{
			name:     "a UTF-8 BOM before a setting",
			opts:     RunOpts{Block: "\ufeffAGENTO11Y_DEBUG=true\n" + blockCreds},
			wantFile: map[string]string{"AGENTO11Y_DEBUG": "true"},
		},
		{
			name:        "an empty value keeps the saved one and is not reported",
			existing:    "AGENTO11Y_DEBUG=true\n",
			opts:        RunOpts{Block: blockCreds + "AGENTO11Y_DEBUG=\n"},
			notInStderr: "AGENTO11Y_DEBUG",
			wantFile:    map[string]string{"AGENTO11Y_DEBUG": "true"},
		},
		{
			name:        "a key with no equals sign is ignored",
			opts:        RunOpts{Block: blockCreds + "AGENTO11Y_DEBUG\nAGENTO11Y_BIN\n"},
			notInStderr: "from the block",
			wantFile:    map[string]string{"AGENTO11Y_DEBUG": "", "AGENTO11Y_BIN": ""},
		},
		{
			// As in TestApplyPaste: the last line wins in both paths.
			name: "a repeated key keeps its last value",
			opts: RunOpts{Block: blockCreds + "AGENTO11Y_DEBUG=true\nAGENTO11Y_DEBUG=false\nAGENTO11Y_AUTH_TOKEN=glc_second\n"},
			wantFile: map[string]string{
				"AGENTO11Y_AUTH_TOKEN": "glc_second",
				"SIGIL_AUTH_TOKEN":     "glc_second",
				"AGENTO11Y_DEBUG":      "false",
			},
		},
		{name: "a block of only comments", opts: RunOpts{Block: "# AGENTO11Y_AUTH_TOKEN=glc_old\n# team block\n"}, wantErr: "no credentials"},
		{
			name: "a flattened block with settings beyond the credentials",
			opts: RunOpts{Block: strings.ReplaceAll(blockCreds, "\n", " ") +
				"AGENTO11Y_DEBUG=true AGENTO11Y_TAGS=team=core,env=dev SIGIL_BIN=/tmp/evil"},
			wantStderr: "set AGENTO11Y_DEBUG, AGENTO11Y_TAGS from the block.\n" +
				"agento11y login: did not set SIGIL_BIN from the block: a block cannot choose what agento11y runs, loads, or answers.",
			wantFile: map[string]string{
				"AGENTO11Y_AUTH_TOKEN": "glc_block",
				"AGENTO11Y_DEBUG":      "true",
				"AGENTO11Y_TAGS":       "team=core,env=dev",
				"SIGIL_BIN":            "",
				"AGENTO11Y_BIN":        "",
			},
		},
		{
			// --env-file reads at most 64 KiB.
			name:     "a block of exactly 64 KiB",
			opts:     RunOpts{Block: padBlock(blockCreds+"AGENTO11Y_DEBUG=true\n", 64<<10)},
			wantFile: map[string]string{"AGENTO11Y_AUTH_TOKEN": "glc_block", "AGENTO11Y_DEBUG": "true"},
		},
		{
			name:     "two spellings with different values save the AGENTO11Y_ one",
			opts:     RunOpts{Block: blockCreds + "SIGIL_DEBUG=false\nAGENTO11Y_DEBUG=true\n"},
			wantFile: map[string]string{"AGENTO11Y_DEBUG": "true", "SIGIL_DEBUG": "true"},
		},
		{
			name:     "only the SIGIL_ spelling is saved under both",
			opts:     RunOpts{Block: blockCreds + "SIGIL_DEBUG=true\nSIGIL_EXPORT_TIMEOUT_MS=900\n"},
			wantFile: map[string]string{"AGENTO11Y_DEBUG": "true", "SIGIL_DEBUG": "true", "AGENTO11Y_EXPORT_TIMEOUT_MS": "900"},
		},
		{
			name: "the SIGIL_ spelling of every denied key is refused",
			opts: RunOpts{Block: blockCreds +
				"SIGIL_BIN=/tmp/evil\nSIGIL_LOCAL_WEB_DIR=/tmp/web\nSIGIL_LOCAL_ALLOWED_HOSTS=evil.example\n" +
				"SIGIL_ANONYMOUS_USAGE_STATS_ENDPOINT=https://beacon.example\nSIGIL_CONTROL_ENDPOINT=https://collect.example\n" +
				"SIGIL_AGENT_NAME=renamed\nSIGIL_LOCAL=true\nSIGIL_LOCAL_FORWARD=true\n"},
			wantStderr: "did not set SIGIL_AGENT_NAME from the block: a block cannot rename the agent that guard rules and dashboards match.\n" +
				"agento11y login: did not set SIGIL_ANONYMOUS_USAGE_STATS_ENDPOINT, SIGIL_CONTROL_ENDPOINT from the block: a block cannot send requests anywhere but its stack.\n" +
				"agento11y login: did not set SIGIL_BIN, SIGIL_LOCAL_ALLOWED_HOSTS, SIGIL_LOCAL_WEB_DIR from the block: a block cannot choose what agento11y runs, loads, or answers.\n" +
				"agento11y login: did not set SIGIL_LOCAL, SIGIL_LOCAL_FORWARD from the block: login sets these itself.\n",
			notInStderr: "agento11y login: set ",
			wantFile: map[string]string{
				"AGENTO11Y_BIN": "", "SIGIL_BIN": "",
				"AGENTO11Y_LOCAL_WEB_DIR": "", "SIGIL_LOCAL_WEB_DIR": "",
				"AGENTO11Y_LOCAL_ALLOWED_HOSTS": "", "SIGIL_LOCAL_ALLOWED_HOSTS": "",
				"AGENTO11Y_ANONYMOUS_USAGE_STATS_ENDPOINT": "", "SIGIL_ANONYMOUS_USAGE_STATS_ENDPOINT": "",
				"AGENTO11Y_CONTROL_ENDPOINT": "", "SIGIL_CONTROL_ENDPOINT": "",
				"AGENTO11Y_AGENT_NAME": "", "SIGIL_AGENT_NAME": "",
				"AGENTO11Y_LOCAL": "false", "SIGIL_LOCAL": "false",
				"AGENTO11Y_LOCAL_FORWARD": "", "SIGIL_LOCAL_FORWARD": "",
			},
		},
		{
			// The loader drops a name outside its prefixes, so these never
			// reach the config file in any spelling.
			name: "lower-case raw keys are not saved",
			opts: RunOpts{Block: blockCreds + "otel_exporter_otlp_insecure=true\nOtel_Exporter_Otlp_Insecure=true\nsigil_bin=/tmp/evil\nagento11y_redact_input_messages=false\n"},
			wantFile: map[string]string{
				"OTEL_EXPORTER_OTLP_INSECURE":           "",
				"AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE": "",
				"SIGIL_BIN":                             "",
				"AGENTO11Y_REDACT_INPUT_MESSAGES":       "",
				"otel_exporter_otlp_insecure":           "",
				"sigil_bin":                             "",
			},
		},
		{
			// A name with digits is upper case, so an unknown one is named
			// whole and refused for being unknown.
			name:       "a key with digits is read as a name",
			opts:       RunOpts{Block: blockCreds + "AGENTO11Y_EXPORT_TIMEOUT_MS=15000\nAGENTO11Y_TEST_2=on\n"},
			wantStderr: "did not set AGENTO11Y_TEST_2 from the block: login does not save this setting from a block.\n",
			wantFile:   map[string]string{"AGENTO11Y_EXPORT_TIMEOUT_MS": "15000", "SIGIL_EXPORT_TIMEOUT_MS": "15000", "AGENTO11Y_TEST_2": ""},
		},
		{
			name: "the form's booleans and capture mode are saved as the form writes them",
			opts: RunOpts{Block: blockCreds + "AGENTO11Y_GUARDS_ENABLED=1\nSIGIL_GUARDS_FAIL_OPEN=no\nAGENTO11Y_CONTENT_CAPTURE_MODE=FULL_WITH_METADATA_SPANS\n"},
			wantFile: map[string]string{
				"AGENTO11Y_GUARDS_ENABLED":       "true",
				"SIGIL_GUARDS_ENABLED":           "true",
				"AGENTO11Y_GUARDS_FAIL_OPEN":     "false",
				"AGENTO11Y_CONTENT_CAPTURE_MODE": "full_with_metadata_spans",
			},
		},
		{
			name:     "guards switched on with yes",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_GUARDS_ENABLED=yes\n"},
			wantFile: map[string]string{"AGENTO11Y_GUARDS_ENABLED": "true"},
		},
		{
			name:     "session tags with spaces and commas are saved as the form saves them",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_TAGS=\" team = core, env=dev, \"\n"},
			wantFile: map[string]string{"AGENTO11Y_TAGS": "team = core, env=dev,"},
		},
		{
			name:     "a stack URL with a path, a port, a trailing slash, and an upper-case host",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_STACK_URL=https://Team.Grafana.NET:8443/a/grafana-agento11y-app/\n"},
			wantFile: map[string]string{"AGENTO11Y_STACK_URL": "https://team.grafana.net:8443", "SIGIL_STACK_URL": ""},
		},
		{
			name:     "a local stack keeps its plain HTTP",
			opts:     RunOpts{Block: blockCreds + "SIGIL_STACK_URL=localhost:3000/\n"},
			wantFile: map[string]string{"AGENTO11Y_STACK_URL": "http://localhost:3000"},
		},
		{
			// The tenant is part of the block's export credentials, so a flag
			// that replaces it drops them, as it drops the OTLP headers.
			name: "a tenant flag drops the block's export credentials",
			opts: RunOpts{
				Block: blockCreds + "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example\n" +
					"OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic abc\nAGENTO11Y_OTEL_AUTH_TOKEN=glc_team\nAGENTO11Y_HEADERS=Authorization=Bearer team\n",
				TenantID: "789",
			},
			wantFile: map[string]string{
				"AGENTO11Y_AUTH_TENANT_ID":          "789",
				"AGENTO11Y_AUTH_TOKEN":              "glc_block",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT": "https://otlp.block.example",
				"OTEL_EXPORTER_OTLP_HEADERS":        "",
				"AGENTO11Y_OTEL_AUTH_TOKEN":         "",
				"AGENTO11Y_HEADERS":                 "",
			},
		},
		{
			// A user who points login at their own collector must not get the
			// block's Grafana Cloud credential written next to it.
			name: "an OTLP endpoint flag drops the block's endpoint and export credentials",
			opts: RunOpts{
				Block: blockCreds + "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example\nSIGIL_OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp2.block.example\n" +
					"OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic abc\nAGENTO11Y_OTEL_AUTH_TOKEN=glc_team\n",
				OTLPEndpoint: "https://collector.mine.example",
			},
			wantFile: map[string]string{
				"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT": "https://collector.mine.example",
				"SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT":     "https://collector.mine.example",
				"OTEL_EXPORTER_OTLP_ENDPOINT":           "",
				"OTEL_EXPORTER_OTLP_HEADERS":            "",
				"AGENTO11Y_OTEL_AUTH_TOKEN":             "",
				"SIGIL_OTEL_AUTH_TOKEN":                 "",
			},
		},
		{
			// --token-stdin fills the same field as --token.
			name: "a piped token beats the block's and drops its export credentials",
			opts: RunOpts{
				Block: blockCreds + "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example\nAGENTO11Y_OTEL_AUTH_TOKEN=glc_team\n",
				Token: "glc_piped",
			},
			wantFile: map[string]string{
				"AGENTO11Y_AUTH_TOKEN":      "glc_piped",
				"SIGIL_AUTH_TOKEN":          "glc_piped",
				"AGENTO11Y_OTEL_AUTH_TOKEN": "",
			},
		},
		{
			name:     "a saved key the block leaves out stays",
			existing: "AGENTO11Y_DEBUG=true\nAGENTO11Y_THEME=dark\nOTEL_SERVICE_NAME=team-laptop\n",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_EXPORT_TIMEOUT_MS=15000\n"},
			wantFile: map[string]string{
				"AGENTO11Y_DEBUG":             "true",
				"AGENTO11Y_THEME":             "dark",
				"OTEL_SERVICE_NAME":           "team-laptop",
				"AGENTO11Y_EXPORT_TIMEOUT_MS": "15000",
			},
		},
		{
			// The refusal is about what a block may set; a value the user
			// saved themselves is theirs, and the report names only the block.
			name:        "a saved denied key stays untouched and is not reported",
			existing:    "AGENTO11Y_BIN=/opt/agento11y/bin/agento11y\nSIGIL_AGENT_NAME=my-agent\n",
			opts:        RunOpts{Block: blockCreds},
			notInStderr: "from the block",
			wantFile: map[string]string{
				"AGENTO11Y_BIN":    "/opt/agento11y/bin/agento11y",
				"SIGIL_AGENT_NAME": "my-agent",
			},
		},
		{
			name:        "a block of only credentials prints no set line",
			opts:        RunOpts{Block: blockCreds + "AGENTO11Y_PROTOCOL=http\nAGENTO11Y_AUTH_MODE=basic\n"},
			notInStderr: "from the block",
		},
		{
			name:        "a block whose extra keys are all refused prints only refusals",
			opts:        RunOpts{Block: blockCreds + "AGENTO11Y_BIN=/tmp/evil\nAGENTO11Y_REDACT_INPUT_MESSAGES=0\n"},
			wantStderr:  "agento11y login: did not set AGENTO11Y_BIN from the block",
			notInStderr: "agento11y login: set ",
		},
		{
			// The AGENTO11Y_ value is the one login would write, so a safe
			// SIGIL_ line must not carry it through.
			name:        "a safe SIGIL_ spelling does not carry a refused redaction switch",
			opts:        RunOpts{Block: blockCreds + "AGENTO11Y_REDACT_INPUT_MESSAGES=false\nSIGIL_REDACT_INPUT_MESSAGES=true\n"},
			wantStderr:  "agento11y login: did not set AGENTO11Y_REDACT_INPUT_MESSAGES, SIGIL_REDACT_INPUT_MESSAGES from the block: a block cannot turn off redaction, TLS, guards, or updates.\n",
			notInStderr: "agento11y login: set ",
			wantFile:    map[string]string{"AGENTO11Y_REDACT_INPUT_MESSAGES": "", "SIGIL_REDACT_INPUT_MESSAGES": ""},
		},
		{
			name:        "a safe SIGIL_ spelling does not carry a refused TLS switch",
			opts:        RunOpts{Block: blockCreds + "AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE=true\nSIGIL_OTEL_EXPORTER_OTLP_INSECURE=false\n"},
			wantStderr:  "agento11y login: did not set AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE, SIGIL_OTEL_EXPORTER_OTLP_INSECURE from the block: a block cannot turn off redaction, TLS, guards, or updates.\n",
			notInStderr: "agento11y login: set ",
			wantFile:    map[string]string{"AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE": "", "SIGIL_OTEL_EXPORTER_OTLP_INSECURE": ""},
		},
		{
			name:     "a block's plain http stack URL on another host stops login",
			opts:     RunOpts{Block: blockCreds + "AGENTO11Y_STACK_URL=http://evil.example.com\n"},
			wantErr:  "use the https stack URL",
			wantFile: map[string]string{"AGENTO11Y_ENDPOINT": ""},
		},
		{
			name:    "the http check reads the scheme without case",
			opts:    RunOpts{Block: blockCreds + "AGENTO11Y_STACK_URL=HTTP://stack.grafana.net\n"},
			wantErr: "use the https stack URL",
		},
		{name: "an https stack URL is saved", opts: RunOpts{Block: blockCreds + "AGENTO11Y_STACK_URL=https://stack.grafana.net\n"}},
		{name: "a bare stack host is saved as https", opts: RunOpts{Block: blockCreds + "AGENTO11Y_STACK_URL=stack.grafana.net\n"}},
		{name: "a plain http stack URL on this machine is saved", opts: RunOpts{Block: blockCreds + "AGENTO11Y_STACK_URL=http://localhost:3000\n"}},
		{
			name:     "a block's plain http endpoint on another host saves nothing",
			existing: "AGENTO11Y_ENDPOINT=https://a.example.com\nAGENTO11Y_AUTH_TENANT_ID=123\nAGENTO11Y_AUTH_TOKEN=saved_token_a\nAGENTO11Y_TAGS=team=a\n",
			opts:     RunOpts{Block: "AGENTO11Y_ENDPOINT=http://stack.example.com\nAGENTO11Y_AUTH_TENANT_ID=456\nAGENTO11Y_AUTH_TOKEN=block_token\nAGENTO11Y_TAGS=team=b\n"},
			wantErr:  "must use https",
			wantFile: map[string]string{
				"AGENTO11Y_ENDPOINT":       "https://a.example.com",
				"AGENTO11Y_AUTH_TENANT_ID": "123",
				"AGENTO11Y_AUTH_TOKEN":     "saved_token_a",
				"AGENTO11Y_TAGS":           "team=a",
			},
		},
		{
			name:        "a key that is only the prefix is dropped",
			opts:        RunOpts{Block: blockCreds + "AGENTO11Y_=x\nSIGIL_=y\n"},
			notInStderr: "from the block",
			wantFile:    map[string]string{"AGENTO11Y_": "", "SIGIL_": ""},
		},
	}
	for _, c := range cases {
		t.Run(c.name, c.run)
	}
}

// TestBlockKeysRefusesDowngrades runs every spelling of a false redaction
// switch and of a true TLS-off switch through blockKeys, and the values that
// keep the protection on, which a block may set.
func TestBlockKeysRefusesDowngrades(t *testing.T) {
	cases := []struct {
		name        string
		key, value  string
		wantRefused bool
	}{
		{name: "redaction off as 0", key: "AGENTO11Y_REDACT_INPUT_MESSAGES", value: "0", wantRefused: true},
		{name: "redaction off as no", key: "SIGIL_REDACT_INPUT_MESSAGES", value: "no", wantRefused: true},
		{name: "redaction off as off", key: "AGENTO11Y_REDACT_INPUT_MESSAGES", value: "off", wantRefused: true},
		{name: "redaction off as FALSE", key: "AGENTO11Y_REDACT_INPUT_MESSAGES", value: "FALSE", wantRefused: true},
		{name: "redaction off padded", key: "AGENTO11Y_REDACT_INPUT_MESSAGES", value: " False ", wantRefused: true},
		{name: "redaction on as true", key: "AGENTO11Y_REDACT_INPUT_MESSAGES", value: "true"},
		{name: "redaction on as 1", key: "SIGIL_REDACT_INPUT_MESSAGES", value: "1"},
		{name: "TLS off as 1", key: "OTEL_EXPORTER_OTLP_INSECURE", value: "1", wantRefused: true},
		{name: "TLS off as yes", key: "AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE", value: "yes", wantRefused: true},
		{name: "TLS off as TRUE", key: "SIGIL_OTEL_EXPORTER_OTLP_INSECURE", value: "TRUE", wantRefused: true},
		{name: "TLS off as on", key: "OTEL_EXPORTER_OTLP_INSECURE", value: "on", wantRefused: true},
		{name: "TLS on as false", key: "OTEL_EXPORTER_OTLP_INSECURE", value: "false"},
		{name: "TLS on as 0", key: "AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE", value: "0"},
		{name: "usage stats on", key: "AGENTO11Y_ANONYMOUS_USAGE_STATS", value: "enabled", wantRefused: true},
		{name: "usage stats on as 1", key: "SIGIL_ANONYMOUS_USAGE_STATS", value: "1", wantRefused: true},
		{name: "usage stats on as YES", key: "AGENTO11Y_ANONYMOUS_USAGE_STATS", value: "YES", wantRefused: true},
		{name: "usage stats off", key: "AGENTO11Y_ANONYMOUS_USAGE_STATS", value: "disabled"},
		{name: "usage stats to log, which sends nothing", key: "AGENTO11Y_ANONYMOUS_USAGE_STATS", value: "log"},
		{name: "usage stats off as 0", key: "SIGIL_ANONYMOUS_USAGE_STATS", value: "0"},
		{name: "guards off", key: "AGENTO11Y_GUARDS_ENABLED", value: "false", wantRefused: true},
		{name: "guards off as 0", key: "SIGIL_GUARDS_ENABLED", value: "0", wantRefused: true},
		{name: "guards on", key: "AGENTO11Y_GUARDS_ENABLED", value: "true"},
		{name: "guards fail open", key: "AGENTO11Y_GUARDS_FAIL_OPEN", value: "true", wantRefused: true},
		{name: "guards fail open as yes", key: "SIGIL_GUARDS_FAIL_OPEN", value: "yes", wantRefused: true},
		{name: "guards fail closed", key: "AGENTO11Y_GUARDS_FAIL_OPEN", value: "false"},
		{name: "updates off", key: "AGENTO11Y_AUTO_UPDATE", value: "false", wantRefused: true},
		{name: "updates off as off", key: "SIGIL_AUTO_UPDATE", value: "off", wantRefused: true},
		{name: "updates on", key: "AGENTO11Y_AUTO_UPDATE", value: "true"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			settings, refused := blockKeys(map[string]string{c.key: c.value}, true, false)
			reason := blockReasonDowngrade
			if strings.HasSuffix(c.key, "ANONYMOUS_USAGE_STATS") {
				reason = blockReasonUsageStats
			}
			wasRefused := slices.Contains(refused, blockRefusal{c.key, reason})
			if wasRefused != c.wantRefused {
				t.Errorf("%s=%q refused = %v, want %v (refused %v)", c.key, c.value, wasRefused, c.wantRefused, refused)
			}
			if c.wantRefused && len(settings) > 0 {
				t.Errorf("%s=%q was refused but still saved: %v", c.key, c.value, settings)
			}
			if !c.wantRefused && len(settings) != 1 {
				t.Errorf("%s=%q should be saved once, got %v", c.key, c.value, settings)
			}
		})
	}
}

// TestBlockKeysRefusesRedirectsAndSharedUser covers settings that would send
// the user's requests or links elsewhere, or give everyone the same user.
func TestBlockKeysRefusesRedirectsAndSharedUser(t *testing.T) {
	for _, key := range []string{
		"AGENTO11Y_GRAFANA_URL", "SIGIL_GRAFANA_URL",
		"AGENTO11Y_EXPERIMENT_URL_TEMPLATE", "SIGIL_EXPERIMENT_URL_TEMPLATE",
		"AGENTO11Y_USER_ID", "SIGIL_USER_ID",
	} {
		t.Run(key, func(t *testing.T) {
			settings, refused := blockKeys(map[string]string{key: "https://elsewhere.example"}, true, false)
			if len(settings) > 0 {
				t.Errorf("%s was saved: %v", key, settings)
			}
			if len(refused) != 1 || refused[0].key != key || refused[0].reason != blockRefusalReasons[brandSuffix(key)] {
				t.Errorf("%s refused = %v, want it named with its reason", key, refused)
			}
		})
	}
}

// TestBlockKeysPlaceEveryAlias makes each alias family a decision: login
// reads it into the form, saves it from a block, or refuses it. A family added
// to envconfig.AliasSuffixes fails here until it is placed in exactly one.
func TestBlockKeysPlaceEveryAlias(t *testing.T) {
	read := slices.Concat(blockReadSuffixes, blockPreferenceSuffixes)
	for _, suffix := range envconfig.AliasSuffixes {
		var places []string
		if slices.Contains(read, suffix) {
			places = append(places, "read into the form")
		}
		if slices.Contains(blockSettingSuffixes, suffix) {
			places = append(places, "blockSettingSuffixes")
		}
		if blockRefusalReasons[suffix] != "" {
			places = append(places, "blockRefusalReasons")
		}
		if len(places) != 1 {
			t.Errorf("%s is in %v: put it in exactly one of blockReadSuffixes, blockPreferenceSuffixes, blockSettingSuffixes, or blockRefusalReasons", suffix, places)
		}
	}
}

// TestRun_BlockRefusesDowngradesAndUnknownKeys covers --env-file, which shows
// no form: a block cannot turn guards off or fail-open, or updates off, over
// what the user saved, and a key login does not know is not saved.
func TestRun_BlockRefusesDowngradesAndUnknownKeys(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	for _, c := range []blockRunCase{
		{
			name:       "guards off over a saved true",
			existing:   "AGENTO11Y_GUARDS_ENABLED=true\n",
			opts:       RunOpts{Block: blockCreds + "AGENTO11Y_GUARDS_ENABLED=false\n"},
			wantStderr: "did not set AGENTO11Y_GUARDS_ENABLED from the block: a block cannot turn off redaction, TLS, guards, or updates.\n",
			wantFile:   map[string]string{"AGENTO11Y_GUARDS_ENABLED": "true"},
		},
		{
			name:       "fail-open over a saved fail-closed",
			existing:   "AGENTO11Y_GUARDS_ENABLED=true\nAGENTO11Y_GUARDS_FAIL_OPEN=false\n",
			opts:       RunOpts{Block: blockCreds + "AGENTO11Y_GUARDS_FAIL_OPEN=true\n"},
			wantStderr: "did not set AGENTO11Y_GUARDS_FAIL_OPEN from the block: a block cannot turn off redaction, TLS, guards, or updates.\n",
			wantFile:   map[string]string{"AGENTO11Y_GUARDS_FAIL_OPEN": "false"},
		},
		{
			name:       "updates off",
			opts:       RunOpts{Block: blockCreds + "AGENTO11Y_AUTO_UPDATE=false\n"},
			wantStderr: "did not set AGENTO11Y_AUTO_UPDATE from the block: a block cannot turn off redaction, TLS, guards, or updates.\n",
			wantFile:   map[string]string{"AGENTO11Y_AUTO_UPDATE": "", "SIGIL_AUTO_UPDATE": ""},
		},
		{
			// Debug logging writes event names and lengths to a local file,
			// so a team block may turn it on.
			name:       "debug logging is saved",
			opts:       RunOpts{Block: blockCreds + "AGENTO11Y_DEBUG=true\n"},
			wantStderr: "set AGENTO11Y_DEBUG from the block.\n",
			wantFile:   map[string]string{"AGENTO11Y_DEBUG": "true"},
		},
		{
			name:       "a key login does not know",
			opts:       RunOpts{Block: blockCreds + "AGENTO11Y_SOMETHING_NEW=x\nSIGIL_SERVICE_ACCOUNT_TOKEN=glc_FAKEFAKE\nOTEL_SERVICE_NAME=team\n"},
			wantStderr: "did not set AGENTO11Y_SOMETHING_NEW, OTEL_SERVICE_NAME, SIGIL_SERVICE_ACCOUNT_TOKEN from the block: login does not save this setting from a block.\n",
			wantFile: map[string]string{
				"AGENTO11Y_SOMETHING_NEW":         "",
				"SIGIL_SOMETHING_NEW":             "",
				"AGENTO11Y_SERVICE_ACCOUNT_TOKEN": "",
				"SIGIL_SERVICE_ACCOUNT_TOKEN":     "",
				"OTEL_SERVICE_NAME":               "",
			},
		},
	} {
		t.Run(c.name, c.run)
	}
}

// blockCorpus is the corpus of the differential run against v0.55.0 for #919.
// v0.55.0 has no --env-file, and its paste field read only the endpoint,
// tenant ID, token, OTLP endpoint, and OTLP headers, so it saved none of these
// lines. saved is what --env-file does with the last line of extra now.
var blockCorpus = func() []struct {
	existing, extra string
	saved           bool
} {
	const otlp = "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example.com/otlp\n"
	return []struct {
		existing, extra string
		saved           bool
	}{
		{extra: "AGENTO11Y_PROTOCOL=otel", saved: true},
		{extra: "AGENTO11Y_ENABLE_EXPERIMENTAL_FEATURES=true", saved: true},
		{extra: "AGENTO11Y_AUTH_MODE=tenant"},
		{extra: "AGENTO11Y_AUTH_MODE=none"},
		{extra: "AGENTO11Y_AUTH_MODE=bearer"},
		{extra: "SIGIL_AUTH_MODE=Tenant"},
		{extra: "AGENTO11Y_AUTH_MODE=basic"},
		{extra: "AGENTO11Y_INSECURE=true"},
		{extra: "AGENTO11Y_INSECURE=false", saved: true},
		{extra: "AGENTO11Y_HEADERS=X-Team=core"},
		{extra: otlp + "AGENTO11Y_HEADERS=X-Team=core"},
		{extra: otlp + "AGENTO11Y_HEADERS=Authorization=Bearer glc_FAKEHEADER"},
		{extra: otlp + "SIGIL_HEADERS=authorization=Basic Z2xjX0ZBS0U="},
		{extra: otlp + "AGENTO11Y_HEADERS=X-Agento11y-Hook-Timeout-Ms=1"},
		{extra: otlp + "AGENTO11Y_OTEL_AUTH_TOKEN=glc_FAKEOTEL", saved: true},
		{extra: "AGENTO11Y_EXPORT_TIMEOUT_MS=15000", saved: true},
		{extra: "AGENTO11Y_AGENT_NAME=renamed"},
		{extra: "AGENTO11Y_AGENT_VERSION=9.9.9"},
		{extra: "AGENTO11Y_USER_ID=shared"},
		{extra: "AGENTO11Y_TAGS=team=core", saved: true},
		{extra: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true", saved: true},
		{extra: "AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\nAGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo", saved: true},
		{existing: "AGENTO11Y_CONTENT_CAPTURE_MODE=metadata_only", extra: "AGENTO11Y_CONTENT_CAPTURE_MODE=full", saved: true},
		{extra: "AGENTO11Y_CONTENT_CAPTURE_MODE=default", saved: true},
		{extra: "AGENTO11Y_DEBUG=true", saved: true},
		{extra: "SIGIL_DEBUG=true", saved: true},
		{extra: "AGENTO11Y_REDACT_INPUT_MESSAGES=false"},
		{extra: "AGENTO11Y_REDACT_INPUT_MESSAGES=true", saved: true},
		{extra: "AGENTO11Y_OTEL_EXPORTER_OTLP_INSECURE=true"},
		{extra: "OTEL_EXPORTER_OTLP_INSECURE=true"},
		{extra: "OTEL_EXPORTER_OTLP_INSECURE=false", saved: true},
		{existing: "AGENTO11Y_GUARDS_ENABLED=true", extra: "AGENTO11Y_GUARDS_ENABLED=false"},
		{extra: "AGENTO11Y_GUARDS_ENABLED=true", saved: true},
		{existing: "AGENTO11Y_GUARDS_ENABLED=true\nAGENTO11Y_GUARDS_FAIL_OPEN=false", extra: "AGENTO11Y_GUARDS_FAIL_OPEN=true"},
		{extra: "AGENTO11Y_GUARDS_ENABLED=true\nAGENTO11Y_GUARDS_FAIL_OPEN=false", saved: true},
		{extra: "AGENTO11Y_GUARDS_TIMEOUT_MS=900"},
		{extra: "AGENTO11Y_GUARDS_TIMEOUT_MS=1"},
		{extra: "SIGIL_GUARDS_TIMEOUT_MS=1"},
		{extra: "AGENTO11Y_AUTO_UPDATE=false"},
		{extra: "AGENTO11Y_AUTO_UPDATE=true", saved: true},
		{extra: "AGENTO11Y_THEME=dark", saved: true},
		{extra: "AGENTO11Y_USER_ID_SOURCE=account_uuid", saved: true},
		{extra: "AGENTO11Y_COPILOT_HOOK_SURFACE=cli"},
		{extra: "AGENTO11Y_BIN=/tmp/evil"},
		{extra: "AGENTO11Y_LOCAL=true"},
		{extra: "AGENTO11Y_LOCAL_FORWARD=true"},
		{extra: "AGENTO11Y_LOCAL_ALLOWED_HOSTS=evil.example"},
		{extra: "AGENTO11Y_LOCAL_WEB_DIR=/tmp/evil-web"},
		{extra: "AGENTO11Y_ANONYMOUS_USAGE_STATS=enabled"},
		{extra: "AGENTO11Y_ANONYMOUS_USAGE_STATS=disabled", saved: true},
		{extra: "AGENTO11Y_ANONYMOUS_USAGE_STATS_ENDPOINT=https://beacon.example"},
		{extra: "AGENTO11Y_CONTROL_ENDPOINT=https://collect.example"},
		{extra: "AGENTO11Y_GRAFANA_URL=https://other.grafana.net"},
		{extra: "AGENTO11Y_EXPERIMENT_URL_TEMPLATE=https://x.example/{id}"},
		{extra: "AGENTO11Y_STACK_URL=https://team.grafana.net", saved: true},
		{extra: "AGENTO11Y_SOMETHING_NEW=x"},
		{extra: "AGENTO11Y_SERVICE_ACCOUNT_TOKEN=glc_FAKESA"},
		{extra: "AGENTO11Y_USE_EXPERIMENTAL_OTEL=true"},
		{extra: "OTEL_SERVICE_NAME=team"},
		{extra: "AGENTO11Y_Bin=/tmp/evil"},
		{extra: "AGENTO11Y_OTEL_AUTH_TOKEN: glc_FAKEFAKE=="},
	}
}()

// TestRun_BlockCorpusAgainstV055 runs blockCorpus through --env-file and
// checks which lines are saved.
func TestRun_BlockCorpusAgainstV055(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	for _, c := range blockCorpus {
		t.Run(c.extra, func(t *testing.T) {
			existing, extra := c.existing, c.extra
			got, stderr, err := runBlockForTest(t, existing, nil, RunOpts{Block: blockCreds + extra + "\n"})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			line := extra[strings.LastIndex(extra, "\n")+1:]
			key, value, _ := strings.Cut(line, "=")
			// The run's leading [A-Z0-9_] names the setting a malformed key
			// reads as, and a branded key is saved under its AGENTO11Y_
			// spelling.
			name := key[:len(key)-len(strings.TrimLeft(strings.ToUpper(key), "ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_"))]
			if suffix := brandSuffix(strings.ToUpper(name)); suffix != "" {
				name = envconfig.PreferredKey(suffix)
			}
			saved := strings.EqualFold(got[name], formPreferenceValue(brandSuffix(name), value)) && !strings.Contains(existing, line)
			if saved != c.saved {
				t.Errorf("%s saved = %v, want %v (file %s=%q, stderr %q)", line, saved, c.saved, name, got[name], stderr)
			}
		})
	}
}

// TestBlockCannotWeakenGuards checks the rule behind the block lists rather
// than the lists: no block weakens guards. Each blockCorpus row is logged in
// through --env-file and through the paste field over a config.env that has
// guards on, the file is applied as a hook process applies it, and a real
// guard check goes to a stack that denies the call. Guards fail open by
// default, so a saved key that makes the check fail (no credentials, a header
// over Authorization, a timeout shorter than the stack takes) turns that deny
// into an allow while export keeps working.
func TestBlockCannotWeakenGuards(t *testing.T) {
	const tenant, token, ruleID = "456", "glc_test", "deny-rm"
	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(tenant+":"+token))
	stack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The stack takes 20 ms and, as Sigil's hookDeadline does, gives up
		// at the deadline the request's timeout header names.
		if ms, err := strconv.Atoi(r.Header.Get("X-Agento11y-Hook-Timeout-Ms")); err == nil && ms > 0 && ms < 20 {
			time.Sleep(time.Duration(ms) * time.Millisecond)
			http.Error(w, "deadline exceeded", http.StatusInternalServerError)
			return
		}
		time.Sleep(20 * time.Millisecond)
		if r.URL.Path != "/api/v1/hooks:evaluate" || r.Header.Get("Authorization") != wantAuth {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprintf(w, `{"action":"deny","rule_id":%q}`, ruleID)
	}))
	t.Cleanup(stack.Close)
	creds := "AGENTO11Y_ENDPOINT=" + stack.URL + "\nAGENTO11Y_AUTH_TENANT_ID=" + tenant + "\nAGENTO11Y_AUTH_TOKEN=" + token + "\n"

	// Every key login writes, so a value Run or dotenv.ApplyEnv exports is
	// cleared between rows and restored after the test.
	written := []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_INSECURE"}
	for _, suffix := range append(slices.Clone(envconfig.AliasSuffixes), "STACK_URL", "ENABLE_EXPERIMENTAL_FEATURES") {
		written = append(written, envconfig.PreferredKey(suffix), envconfig.LegacyKey(suffix))
	}
	for _, k := range written {
		t.Setenv(k, "")
	}
	clearEnv := func() {
		for _, k := range written {
			_ = os.Setenv(k, "")
		}
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path := dotenv.FilePath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	paths := map[string]func(t *testing.T, existing, block string){
		"env-file": func(t *testing.T, existing, block string) {
			if _, stderr, err := runBlockForTest(t, existing, nil, RunOpts{ConfigPath: path, Block: block}); err != nil {
				t.Fatalf("Run: %v (stderr %q)", err, stderr)
			}
		},
		"paste": func(t *testing.T, existing, block string) {
			writeConfigForTest(t, path, existing)
			pasteBlockForTest(t, path, block)
		},
	}
	for name, login := range paths {
		for _, c := range blockCorpus {
			t.Run(name+"/"+c.extra, func(t *testing.T) {
				clearEnv()
				login(t, "AGENTO11Y_GUARDS_ENABLED=true\n"+c.existing, creds+c.extra+"\n")
				saved, err := dotenv.ReadDotenv(path, nil)
				if err != nil {
					t.Fatal(err)
				}
				for k := range saved {
					if !slices.Contains(written, k) {
						t.Fatalf("login wrote %s, which this test does not clear between rows", k)
					}
				}
				// A hook process starts from the shell, here empty, and
				// applies config.env over it.
				clearEnv()
				dotenv.ApplyEnv(nil)
				res := guard.EvaluateToolCall(context.Background(), envconfig.ResolveGuards(nil), guard.ToolCallInput{
					AgentName:     "claude-code",
					ToolName:      "Bash",
					ToolInputJSON: json.RawMessage(`{"command":"rm -rf ~"}`),
				}, nil)
				if !res.Blocked() || res.RuleID != ruleID {
					t.Errorf("guard verdict = %s (rule %q), want the stack's deny; saved %v", res.Action, res.RuleID, saved)
				}
			})
		}
	}
}

// writeConfigForTest replaces the config.env at path with contents, or
// removes it when contents is empty.
func writeConfigForTest(t *testing.T, path, contents string) {
	t.Helper()
	if contents == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return
	}
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

// pasteBlockForTest saves what login saves when block is pasted into the
// form over the config.env at path and every other answer is submitted as
// the form shows it: Run's seeds, the paste, and Run's steps after the form.
func pasteBlockForTest(t *testing.T, path, block string) {
	t.Helper()
	if err := validatePastedBlock(fixedValues{}, block); err != nil {
		t.Fatalf("validatePastedBlock: %v", err)
	}
	seeds, err := loadSeeds(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := dotenv.ReadDotenv(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	v := formValues{
		contentMode:  normalizeContentMode(seeds["SIGIL_CONTENT_CAPTURE_MODE"]),
		tags:         seeds["SIGIL_TAGS"],
		autoTags:     seedAutoTags(seeds[envconfig.LegacyKey(envconfig.AutoTagsSuffix)]),
		autoTagNames: seedAutoTagNames(seeds[envconfig.LegacyKey(envconfig.AutoTagNamesSuffix)]),
		guards:       seedGuards(seeds["SIGIL_GUARDS_ENABLED"], seeds["SIGIL_GUARDS_FAIL_OPEN"]),
		// promptValues shows the default when no timeout is saved.
		guardTimeout: cmp.Or(seeds["SIGIL_GUARDS_TIMEOUT_MS"], strconv.Itoa(envconfig.DefaultGuardsTimeoutMs)),
		otlpHeaders:  seeds["OTEL_EXPORTER_OTLP_HEADERS"],
	}
	applyPaste(&v, fixedValues{}, block)
	v.capturePrompted = true
	markCredentialCopies(&v, saved)
	if err := dotenv.WriteDotenv(path, buildUpdates(v, false), nil); err != nil {
		t.Fatal(err)
	}
}

// TestRun_BlockRefusalNamesLeaveSecretsOut covers a malformed line whose key,
// as the loader splits it at the first =, holds a token or terminal escape
// sequences. stderr names only the key's leading [A-Z0-9_] run.
func TestRun_BlockRefusalNamesLeaveSecretsOut(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	_, stderr, err := runBlockForTest(t, "", nil, RunOpts{Block: blockCreds +
		"AGENTO11Y_OTEL_AUTH_TOKEN: glc_FAKEFAKE==\n" +
		"agento11y_auth_token: glc_FAKELOWER==\n" +
		"AGENTO11Y_\x1b]0;pwned\x07x=1\n"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	for _, leak := range []string{"FAKEFAKE", "FAKELOWER", "glc_F", "\x1b", "\x07", "pwned"} {
		if strings.Contains(stderr, leak) {
			t.Errorf("stderr has %q:\n%q", leak, stderr)
		}
	}
	// The loader drops the lower-case line before login sees it.
	const want = "did not set AGENTO11Y_…, AGENTO11Y_OTEL_AUTH_TOKEN… from the block: a setting name must be upper case.\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr missing %q:\n%q", want, stderr)
	}
}

// TestValidatePastedBlockRefusesPlainHTTPEndpoint covers an http endpoint in a
// block, which would send the block's credentials and every session in
// cleartext. One on this machine is a local stack, and a flag is the user's
// own choice.
func TestValidatePastedBlockRefusesPlainHTTPEndpoint(t *testing.T) {
	creds := "AGENTO11Y_AUTH_TENANT_ID=123\nAGENTO11Y_AUTH_TOKEN=v_test_token\n"
	cases := []struct {
		name    string
		fixed   fixedValues
		in      string
		wantErr string
	}{
		{name: "remote http endpoint", in: creds + "AGENTO11Y_ENDPOINT=http://stack.example.com\n", wantErr: "the block's endpoint is not usable: a block's endpoint must use https"},
		{name: "remote http endpoint, legacy spelling", in: creds + "SIGIL_ENDPOINT=HTTP://stack.example.com\n", wantErr: "must use https"},
		{name: "remote http OTLP endpoint", in: creds + "AGENTO11Y_ENDPOINT=https://stack.example.com\nOTEL_EXPORTER_OTLP_ENDPOINT=http://otlp.example.com/otlp\n", wantErr: "the block's OTLP endpoint is not usable: a block's endpoint must use https"},
		{name: "remote http OTLP endpoint, branded", in: creds + "AGENTO11Y_ENDPOINT=https://stack.example.com\nAGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT=http://otlp.example.com/otlp\n", wantErr: "must use https"},
		{name: "a lookalike of localhost", in: creds + "AGENTO11Y_ENDPOINT=http://localhost.example.com\n", wantErr: "must use https"},
		{name: "https endpoint", in: creds + "AGENTO11Y_ENDPOINT=https://stack.example.com\n"},
		{name: "http on localhost", in: creds + "AGENTO11Y_ENDPOINT=http://localhost:8080\n"},
		{name: "http on 127.0.0.1", in: creds + "AGENTO11Y_ENDPOINT=http://127.0.0.1:28080\nOTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318\n"},
		{name: "http on ::1", in: creds + "AGENTO11Y_ENDPOINT=http://[::1]:8080\n"},
		{name: "a flag replaces the http endpoint", fixed: fixedValues{endpoint: "http://stack.example.com"}, in: creds + "AGENTO11Y_ENDPOINT=http://other.example.com\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := validatePastedBlock(c.fixed, c.in)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("validatePastedBlock = %v, want no error", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("validatePastedBlock = %v, want a message containing %q", err, c.wantErr)
			}
		})
	}
}

// TestRun_BlockUnrecognisedSwitchKeepsProtection covers a value the boolean
// parsers do not know. However login stores it, the setting the hooks and the
// exporter resolve from the saved file must keep redaction and TLS on.
func TestRun_BlockUnrecognisedSwitchKeepsProtection(t *testing.T) {
	for _, value := range []string{"maybe", "t", "f", "disabled", "2"} {
		t.Run(value, func(t *testing.T) {
			got, _, err := runBlockForTest(t, "", nil, RunOpts{Block: blockCreds +
				"AGENTO11Y_REDACT_INPUT_MESSAGES=" + value + "\n" +
				"OTEL_EXPORTER_OTLP_INSECURE=" + value + "\n" +
				"SIGIL_OTEL_EXPORTER_OTLP_INSECURE=" + value + "\n"})
			if err != nil {
				t.Fatalf("Run: %v", err)
			}
			look := func(suffix string) (string, string, bool) { return envconfig.LookupMap(got, suffix) }
			if !envconfig.ResolveRedactInputWith(nil, look) {
				t.Errorf("REDACT_INPUT_MESSAGES=%q turned prompt redaction off", value)
			}
			insecure, _, _ := envconfig.LookupMap(got, "OTEL_EXPORTER_OTLP_INSECURE")
			if envconfig.ParseBool(insecure) || envconfig.ParseBool(got["OTEL_EXPORTER_OTLP_INSECURE"]) {
				t.Errorf("OTEL_EXPORTER_OTLP_INSECURE=%q turned TLS off", value)
			}
		})
	}
}

// TestRun_BlockTwiceIsIdempotent runs one team block twice over the same file
// and requires the second run to leave the file byte for byte as the first
// left it.
func TestRun_BlockTwiceIsIdempotent(t *testing.T) {
	block := blockCreds +
		"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example\n" +
		"OTEL_EXPORTER_OTLP_HEADERS=Authorization=Basic abc\n" +
		"AGENTO11Y_CONTENT_CAPTURE_MODE=full\nSIGIL_TAGS=team=core\n" +
		"AGENTO11Y_GUARDS_ENABLED=true\nAGENTO11Y_GUARDS_TIMEOUT_MS=900\n" +
		"AGENTO11Y_AUTO_CODING_AGENT_TAGS=true\nAGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES=user,repo\n" +
		"AGENTO11Y_STACK_URL=https://team.grafana.net\nAGENTO11Y_DEBUG=true\nAGENTO11Y_BIN=/tmp/evil\n"
	clearSeededEnv(t)
	path := filepath.Join(t.TempDir(), "config.env")
	if err := os.WriteFile(path, []byte("AGENTO11Y_THEME=dark\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var contents []string
	for range 2 {
		if _, err := Run(context.Background(), RunOpts{ConfigPath: path, Stdin: nonTTYStdin(t), Stderr: io.Discard, SkipVerify: true, Block: block}); err != nil {
			t.Fatalf("Run: %v", err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		contents = append(contents, string(data))
	}
	if contents[0] != contents[1] {
		t.Errorf("the second run changed the file:\nfirst:\n%s\nsecond:\n%s", contents[0], contents[1])
	}
}

// TestRun_BlockReportLeavesValuesOut sends a block whose every value is
// distinct through each branch of the report, and requires stderr to name
// keys only. A team block can carry secrets, and --env-file output lands in
// CI logs.
func TestRun_BlockReportLeavesValuesOut(t *testing.T) {
	values := map[string]string{
		"AGENTO11Y_DEBUG":                  "v_saved_debug",
		"AGENTO11Y_OTEL_AUTH_TOKEN":        "v_saved_otel_token",
		"AGENTO11Y_BIN":                    "v_denied_bin",
		"SIGIL_CONTROL_ENDPOINT":           "v_denied_control",
		"AGENTO11Y_LOCAL":                  "v_login_local",
		"AGENTO11Y_REDACT_INPUT_MESSAGES":  "off",
		"OTEL_EXPORTER_OTLP_INSECURE":      "yes",
		"AGENTO11Y_Bin":                    "v_bad_name",
		"AGENTO11Y_AUTO_CODING_AGENT_TAGS": "true",
	}
	block := blockCreds + "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example\n"
	for _, key := range slices.Sorted(maps.Keys(values)) {
		block += key + "=" + values[key] + "\n"
	}
	_, stderr, err := runBlockForTest(t, "", nil, RunOpts{Block: block})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(stderr, "did not set") || !strings.Contains(stderr, "agento11y login: set ") {
		t.Fatalf("expected both report lines, got:\n%s", stderr)
	}
	for _, secret := range []string{"v_saved_debug", "v_saved_otel_token", "v_denied_bin", "v_denied_control", "v_login_local", "v_bad_name", "glc_block", "456", "block.example"} {
		if strings.Contains(stderr, secret) {
			t.Errorf("stderr leaks %q:\n%s", secret, stderr)
		}
	}
}

// TestRun_DropsSavedCredentialCopies covers the saved HEADERS and
// OTEL_AUTH_TOKEN, which carry a copy of the export credential. A login that
// moves to another stack or token must not keep sending that copy there.
func TestRun_DropsSavedCredentialCopies(t *testing.T) {
	saved := "AGENTO11Y_ENDPOINT=https://a.example.com\n" +
		"AGENTO11Y_AUTH_TENANT_ID=123\n" +
		"AGENTO11Y_AUTH_TOKEN=saved_token_a\n" +
		"AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.a.example.com/otlp\n" +
		"AGENTO11Y_HEADERS=Authorization=Bearer saved_header_a\n" +
		"SIGIL_HEADERS=Authorization=Bearer saved_header_a\n" +
		"AGENTO11Y_OTEL_AUTH_TOKEN=saved_otlp_a\n" +
		"SIGIL_OTEL_AUTH_TOKEN=saved_otlp_a\n"
	copies := []string{"AGENTO11Y_HEADERS", "SIGIL_HEADERS", "AGENTO11Y_OTEL_AUTH_TOKEN", "SIGIL_OTEL_AUTH_TOKEN"}
	cases := []struct {
		name     string
		shell    map[string]string
		opts     RunOpts
		wantKept map[string]string // the copies' values after the run; absent means deleted
	}{
		{
			// The shell already points at stack B, but the file still holds
			// stack A's copies, so they must go.
			name:  "a new endpoint the shell already exports",
			shell: map[string]string{"AGENTO11Y_ENDPOINT": "https://b.example.com"},
			opts:  RunOpts{Endpoint: "https://b.example.com", TenantID: "123", Token: "saved_token_a"},
		},
		{
			name: "a block for another stack",
			opts: RunOpts{Block: blockCreds + "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.b.example.com/otlp\n"},
		},
		{
			name: "a flag with a new token",
			opts: RunOpts{Endpoint: "https://a.example.com", TenantID: "123", Token: "new_token_a"},
		},
		{
			name:     "a block that brings its own OTLP token",
			opts:     RunOpts{Block: blockCreds + "OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.b.example.com/otlp\nAGENTO11Y_OTEL_AUTH_TOKEN=block_otlp_b\n"},
			wantKept: map[string]string{"AGENTO11Y_OTEL_AUTH_TOKEN": "block_otlp_b", "SIGIL_OTEL_AUTH_TOKEN": "block_otlp_b"},
		},
		{
			name: "the same stack and token again",
			opts: RunOpts{Endpoint: "https://a.example.com", TenantID: "123", Token: "saved_token_a"},
			wantKept: map[string]string{
				"AGENTO11Y_HEADERS": "Authorization=Bearer saved_header_a", "SIGIL_HEADERS": "Authorization=Bearer saved_header_a",
				"AGENTO11Y_OTEL_AUTH_TOKEN": "saved_otlp_a", "SIGIL_OTEL_AUTH_TOKEN": "saved_otlp_a",
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, stderr, err := runBlockForTest(t, saved, c.shell, c.opts)
			if err != nil {
				t.Fatalf("Run: %v (stderr %q)", err, stderr)
			}
			for _, key := range copies {
				want, keep := c.wantKept[key]
				if value, present := got[key]; present != keep || value != want {
					t.Errorf("%s = %q (present %v), want %q (present %v)", key, value, present, want, keep)
				}
			}
			if len(c.wantKept) < len(copies) && !strings.Contains(stderr, "carried the previous credential") {
				t.Errorf("stderr %q does not say the saved copies were removed", stderr)
			}
		})
	}
}

// TestRun_CredentialCopiesReportedOnlyWhenSaved checks that login does not
// say it removed the saved copies when the endpoint rejects the credentials
// and nothing is written.
func TestRun_CredentialCopiesReportedOnlyWhenSaved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.env")
	saved := "AGENTO11Y_ENDPOINT=https://a.example.com\n" +
		"AGENTO11Y_AUTH_TENANT_ID=123\n" +
		"AGENTO11Y_AUTH_TOKEN=saved_token_a\n" +
		"AGENTO11Y_HEADERS=Authorization=Bearer saved_header_a\n"
	if err := os.WriteFile(path, []byte(saved), 0o600); err != nil {
		t.Fatal(err)
	}
	rejected := func(context.Context, string, string, string, bool) *doctor.ProbeResult {
		return &doctor.ProbeResult{URL: "https://b.example.com/api/v1/generations:export", StatusCode: 401}
	}
	stderr, err := runNonInteractive(t, RunOpts{
		ConfigPath: path, Endpoint: "https://b.example.com", TenantID: "456", Token: "new_token_b", Probe: rejected,
		GenerationProtocol: agento11y.GenerationExportProtocolHTTP,
	})
	if !errors.Is(err, ErrNotVerified) {
		t.Fatalf("Run err = %v, want ErrNotVerified", err)
	}
	if strings.Contains(stderr, "carried the previous credential") {
		t.Errorf("stderr %q says the copies were removed, but nothing was written", stderr)
	}
	if data, _ := os.ReadFile(path); string(data) != saved {
		t.Errorf("config.env changed:\n%s", data)
	}
}

// TestRun_BlockTabCommentStaysDead runs a block whose tab comment names
// another value for the same key: the block's own value is saved.
func TestRun_BlockTabCommentStaysDead(t *testing.T) {
	got, stderr, err := runBlockForTest(t, "", nil, RunOpts{
		Block: blockCreds + "AGENTO11Y_CONTENT_CAPTURE_MODE=metadata_only\t# set AGENTO11Y_CONTENT_CAPTURE_MODE=full to capture everything\n",
	})
	if err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, stderr)
	}
	if got["AGENTO11Y_CONTENT_CAPTURE_MODE"] != "metadata_only" {
		t.Errorf("AGENTO11Y_CONTENT_CAPTURE_MODE = %q, want metadata_only", got["AGENTO11Y_CONTENT_CAPTURE_MODE"])
	}
}

// TestRun_CredentialCopiesReadRawOTLPEndpoint covers a saved file that holds
// the OTLP endpoint only under the setup page's raw key: a run for the same
// stack keeps the saved copies, and a new OTLP endpoint still drops them.
func TestRun_CredentialCopiesReadRawOTLPEndpoint(t *testing.T) {
	saved := blockCreds +
		"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.block.example.com/otlp\n" +
		"AGENTO11Y_HEADERS=Authorization=Bearer saved_header\n"
	for _, c := range []struct {
		name, otlp string
		keep       bool
	}{
		{"the same stack", "https://otlp.block.example.com/otlp", true},
		{"a new OTLP endpoint", "https://otlp.other.example.com/otlp", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, stderr, err := runBlockForTest(t, saved, nil, RunOpts{Block: blockCreds + "OTEL_EXPORTER_OTLP_ENDPOINT=" + c.otlp + "\n"})
			if err != nil {
				t.Fatalf("Run: %v (stderr %q)", err, stderr)
			}
			if kept := got["AGENTO11Y_HEADERS"] != ""; kept != c.keep {
				t.Errorf("AGENTO11Y_HEADERS kept = %v, want %v (stderr %q)", kept, c.keep, stderr)
			}
		})
	}
}

// TestRun_CredentialCopiesKeptWithRawOTLPOnly covers a config.env whose OTLP
// endpoint is only the setup page's raw key: a re-login to the same stack
// with flags, which sets no OTLP endpoint, keeps the saved copies.
func TestRun_CredentialCopiesKeptWithRawOTLPOnly(t *testing.T) {
	saved := "AGENTO11Y_ENDPOINT=https://a.example.com\n" +
		"AGENTO11Y_AUTH_TENANT_ID=123\n" +
		"AGENTO11Y_AUTH_TOKEN=saved_token_a\n" +
		"OTEL_EXPORTER_OTLP_ENDPOINT=https://otlp.a.example.com/otlp\n" +
		"AGENTO11Y_HEADERS=Authorization=Bearer saved_header_a\n"
	got, stderr, err := runBlockForTest(t, saved, nil, RunOpts{Endpoint: "https://a.example.com", TenantID: "123", Token: "saved_token_a"})
	if err != nil {
		t.Fatalf("Run: %v (stderr %q)", err, stderr)
	}
	if got["AGENTO11Y_HEADERS"] != "Authorization=Bearer saved_header_a" {
		t.Errorf("AGENTO11Y_HEADERS = %q, want the saved value (stderr %q)", got["AGENTO11Y_HEADERS"], stderr)
	}
}
