package agy

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy/transcript"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/stretchr/testify/require"
)

// exportServer accepts generation exports and can reject a generation a set
// number of times, so a test can make one step of a turn fail to flush.
type exportServer struct {
	mu     sync.Mutex
	got    []map[string]any
	reject map[string]int
	// before runs once, ahead of the first response.
	before func()
	once   sync.Once
}

func (s *exportServer) generations() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]map[string]any(nil), s.got...)
}

func captureEnv(t *testing.T, reject map[string]int) *exportServer {
	t.Helper()
	envconfig.PinAliasEnvBlank(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	s := &exportServer{reject: reject}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Generations []map[string]any `json:"generations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		if s.before != nil {
			s.once.Do(s.before)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		var results []map[string]any
		for _, g := range req.Generations {
			id, _ := g["id"].(string)
			if s.reject[id] > 0 {
				s.reject[id]--
				results = append(results, map[string]any{"generation_id": id, "accepted": false, "error": "offline"})
				continue
			}
			s.got = append(s.got, g)
			results = append(results, map[string]any{"generation_id": id, "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("AGENTO11Y_ENDPOINT", srv.URL)
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", "test")
	t.Setenv("AGENTO11Y_AUTH_TOKEN", "test")
	t.Setenv("AGENTO11Y_CONTENT_CAPTURE_MODE", "full")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	return s
}

func fireHook(t *testing.T, event map[string]any) {
	t.Helper()
	fireHookWith(t, Hook, event)
}

func fireHookWith(t *testing.T, hook func(context.Context, io.Reader, io.Writer, *log.Logger) error, event map[string]any) {
	t.Helper()
	raw, err := json.Marshal(event)
	require.NoError(t, err)
	var out bytes.Buffer
	require.NoError(t, hook(context.Background(), bytes.NewReader(raw), &out, log.New(io.Discard, "", 0)))
	require.Equal(t, "{}\n", out.String())
}

func field(g map[string]any, names ...string) any {
	for _, n := range names {
		if v, ok := g[n]; ok {
			return v
		}
	}
	return nil
}

func encoded(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	require.NoError(t, err)
	return string(raw)
}

const twoToolTurn = `{"type":"USER_INPUT","step_index":0,"created_at":"2026-01-01T00:00:00Z"}
{"type":"PLANNER_RESPONSE","step_index":1,"model":"gemini-test","created_at":"2026-01-01T00:00:01Z","input_tokens":1,"output_tokens":1,"tool_calls":[{"name":"read_file","args":{"Path":"a"}}]}
{"type":"GENERIC","step_index":2,"created_at":"2026-01-01T00:00:02Z","content":"contents of a"}
{"type":"PLANNER_RESPONSE","step_index":3,"model":"gemini-test","created_at":"2026-01-01T00:00:03Z","input_tokens":1,"output_tokens":1,"tool_calls":[{"name":"read_file","args":{"Path":"b"}}]}
{"type":"GENERIC","step_index":4,"created_at":"2026-01-01T00:00:04Z","content":"contents of b"}
{"type":"PLANNER_RESPONSE","step_index":5,"model":"gemini-test","created_at":"2026-01-01T00:00:05Z","input_tokens":1,"output_tokens":1,"content":"done"}
`

// A step that fails to flush is exported on the next Stop with the tool
// results of the step before it, and a repeated Stop exports nothing.
func TestHookRetriesAPartialFlushWithToolResults(t *testing.T) {
	const id = "conversation"
	srv := captureEnv(t, map[string]int{transcript.GenerationID(id, 3): 1})
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(twoToolTurn), 0o600))
	fireHook(t, map[string]any{"hookEventName": "PostToolUse", "conversationId": id, "stepIdx": 2, "toolCall": map[string]any{"id": "native-a", "name": "read_file", "args": map[string]any{"Path": "a"}}})
	fireHook(t, map[string]any{"hookEventName": "PostToolUse", "conversationId": id, "stepIdx": 4, "toolCall": map[string]any{"id": "native-b", "name": "read_file", "args": map[string]any{"Path": "b"}}})
	stop := map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path, "terminationReason": "NO_TOOL_CALL", "lastUserInput": "hello"}

	fireHook(t, stop)
	got := srv.generations()
	require.Len(t, got, 1, "the rejected step must not be confirmed")
	require.Equal(t, transcript.GenerationID(id, 1), got[0]["id"])

	fireHook(t, stop)
	got = srv.generations()
	require.Len(t, got, 3)
	retried := got[1]
	require.Equal(t, transcript.GenerationID(id, 3), retried["id"])
	require.Contains(t, encoded(t, retried["input"]), "native-a", "the retried step lost the previous step's tool result")
	require.Contains(t, encoded(t, retried["output"]), "native-b")
	require.Contains(t, encoded(t, got[2]["input"]), "native-b")
	for _, g := range got {
		require.Equal(t, "gemini-test", field(g, "responseModel", "response_model"))
	}

	fireHook(t, stop)
	require.Len(t, srv.generations(), 3, "a repeated Stop exported again")
	state, _, err := fragmentstore.ReadJSON[session](transcript.StatePath(id))
	require.NoError(t, err)
	require.Empty(t, state.Tools, "confirmed tool records were kept")
}

// A corrupt state file must not stop capture for the conversation for good.
func TestHookRecoversFromCorruptState(t *testing.T) {
	const id = "conversation"
	srv := captureEnv(t, nil)
	statePath := transcript.StatePath(id)
	require.NoError(t, os.MkdirAll(filepath.Dir(statePath), 0o700))
	require.NoError(t, os.WriteFile(statePath, []byte("{torn"), 0o600))
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(twoToolTurn), 0o600))
	fireHook(t, map[string]any{"hookEventName": "PostToolUse", "conversationId": id, "stepIdx": 2, "toolCall": map[string]any{"id": "native-a", "name": "read_file", "args": map[string]any{"Path": "a"}}})
	fireHook(t, map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path, "terminationReason": "NO_TOOL_CALL"})
	require.Len(t, srv.generations(), 3)
}

// Blank lines are skipped, and steps or tool calls without a usable name do
// not fail the whole turn.
func TestTranscriptCallsToleratesBlankLinesAndNames(t *testing.T) {
	rows := strings.Join([]string{
		`{"type":"USER_INPUT","step_index":0}`,
		``,
		`{"type":"PLANNER_RESPONSE","step_index":1,"model":"  ","created_at":"2026-01-01T00:00:01Z"}`,
		`{"type":"PLANNER_RESPONSE","step_index":2,"model":"gemini-test","created_at":"2026-01-01T00:00:02Z","tool_calls":[{"name":"  "},{"name":"read_file","args":{"Path":"a"}}]}`,
		`   `,
	}, "\n")
	calls, err := transcriptCalls(strings.NewReader(rows), nil)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	_, gen := mapStep(hookEvent{Conversation: "c"}, calls[0].step, false, calls[0].Created, "", agento11y.ContentCaptureModeFull, false)
	require.Len(t, gen.Output, 1)
	require.Len(t, gen.Output[0].Parts, 1)
	require.Equal(t, "read_file", gen.Output[0].Parts[0].ToolCall.Name)
}

// A clock behind the step's own timestamp must not end a generation before it
// starts, which OTel ingest would drop.
func TestMapStepNeverEndsBeforeStart(t *testing.T) {
	calls, err := transcriptCalls(strings.NewReader(twoToolTurn), nil)
	require.NoError(t, err)
	start, gen := mapStep(hookEvent{Conversation: "c"}, calls[1].step, false, calls[0].Created, "", agento11y.ContentCaptureModeFull, false)
	require.False(t, gen.CompletedAt.Before(start.StartedAt))
	require.Equal(t, "gemini-test", gen.ResponseModel)
}

// A PostToolUse that arrives while Stop is exporting neither waits for the
// export nor loses its record when the export finishes.
func TestPostToolUseIsNotBlockedByAnExport(t *testing.T) {
	const id = "conversation"
	srv := captureEnv(t, nil)
	later := map[string]any{"hookEventName": "PostToolUse", "conversationId": id, "stepIdx": 9, "toolCall": map[string]any{"id": "native-later", "name": "read_file", "args": map[string]any{"Path": "c"}}}
	srv.before = func() {
		done := make(chan struct{})
		go func() { fireHook(t, later); close(done) }()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("PostToolUse waited for the export")
		}
	}
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(twoToolTurn), 0o600))
	fireHook(t, map[string]any{"hookEventName": "PostToolUse", "conversationId": id, "stepIdx": 2, "toolCall": map[string]any{"id": "native-a", "name": "read_file", "args": map[string]any{"Path": "a"}}})
	fireHook(t, map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path, "terminationReason": "NO_TOOL_CALL"})
	require.Len(t, srv.generations(), 3)
	state, _, err := fragmentstore.ReadJSON[session](transcript.StatePath(id))
	require.NoError(t, err)
	require.Contains(t, state.Tools, 9, "the later record was pruned")
	require.NotContains(t, state.Tools, 2)
}

// TestMapStepWorkingDirectoryTagFollowsCaptureMode pins that a metadata_only
// export leaves out the session's working directory, whose absolute path
// usually holds the OS account name.
func TestMapStepWorkingDirectoryTagFollowsCaptureMode(t *testing.T) {
	calls, err := transcriptCalls(strings.NewReader(`{"type":"USER_INPUT","step_index":0}
{"type":"PLANNER_RESPONSE","step_index":1,"model":"gemini-test","created_at":"2026-01-01T00:00:01Z","tool_calls":[{"name":"read_file","args":{"Path":"a"}}]}`), nil)
	require.NoError(t, err)
	require.Len(t, calls, 1)
	for _, tc := range []struct {
		mode agento11y.ContentCaptureMode
		want bool
	}{
		{agento11y.ContentCaptureModeFull, true},
		{agento11y.ContentCaptureModeMetadataOnly, false},
	} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			start, _ := mapStep(hookEvent{Conversation: "c", CWD: "/Users/robin.example/src/nordwind"}, calls[0].step, false, calls[0].Created, "", tc.mode, false)
			_, present := start.Tags["cwd"]
			require.Equal(t, tc.want, present, "cwd tag present")
			require.Equal(t, "agy", start.Tags["entrypoint"])
		})
	}
}

// One hook group serves both clients: the data paths decide which one an
// event belongs to, and each keeps its own checkpoint and generation IDs.
func TestHookRoutesEachClient(t *testing.T) {
	srv := captureEnv(t, nil)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	const id = "d16cb795-4eb3-4801-823c-7e5162637f91"
	const transcriptRows = `{"type":"USER_INPUT","step_index":0,"content":"<USER_REQUEST>\nconversation prompt\n</USER_REQUEST>\n<ADDITIONAL_METADATA>internal details</ADDITIONAL_METADATA>"}
{"type":"PLANNER_RESPONSE","step_index":1,"model":"gemini-test","created_at":"2026-01-01T00:00:01Z","input_tokens":11,"output_tokens":1,"tool_calls":[{"name":"run_command","args":{"CommandLine":"printf sample"}}]}
{"type":"GENERIC","step_index":2,"content":"sample tool output","created_at":"2026-01-01T00:00:02Z"}
{"type":"PLANNER_RESPONSE","step_index":3,"model":"gemini-test","created_at":"2026-01-01T00:00:03Z","content":"conversation reply"}`

	// The IDE runs first: a CLI checkpoint for the same conversation would
	// otherwise hide an IDE export.
	for _, client := range []struct{ dir, want string }{
		{"antigravity-ide", ""},
		{"antigravity", "desktop"},
		{"antigravity-cli", "cli"},
	} {
		t.Run(client.dir, func(t *testing.T) {
			before := len(srv.generations())
			artifacts := filepath.Join(home, ".gemini", client.dir, "brain", id)
			path := filepath.Join(artifacts, ".system_generated", "logs", "transcript_full.jsonl")
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(transcriptRows), 0o600))

			fireHook(t, map[string]any{"hookEventName": "PostToolUse", "conversationId": id,
				"artifactDirectoryPath": artifacts, "stepIdx": 2, "toolCall": map[string]any{"id": "native-id", "name": "run_command", "args": map[string]any{"CommandLine": "printf sample"}}})
			for _, idle := range []bool{false, true, true} {
				fireHook(t, map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path, "fullyIdle": idle})
				if !idle && client.want == "desktop" {
					require.Len(t, srv.generations(), before, "desktop must wait for the idle event")
				}
			}
			got := srv.generations()[before:]
			if client.want == "" {
				require.Empty(t, got, "IDE sessions are not captured")
				return
			}
			require.Len(t, got, 2)
			require.Equal(t, client.want, got[0]["tags"].(map[string]any)["agy.surface"])
			require.Contains(t, encoded(t, got[0]["input"]), "conversation prompt")
			require.NotContains(t, encoded(t, got[0]["input"]), "internal details")
			require.Contains(t, encoded(t, got[0]["output"]), "native-id")
			require.Contains(t, encoded(t, got[1]["input"]), "sample tool output")
			require.Contains(t, encoded(t, got[1]["output"]), "conversation reply")
		})
	}
	got := srv.generations()
	require.NotEqual(t, got[0]["id"], got[2]["id"], "client identities must not collide")
}

func TestWorkspaceHooksKeepCapturingDuringMigration(t *testing.T) {
	srv := captureEnv(t, nil)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o700))
	t.Chdir(t.TempDir())
	useExecutable(t, "/opt/homebrew/bin/agento11y")
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(twoToolTurn), 0o600))
	stop := func(id string) map[string]any {
		return map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path}
	}

	fireHookWith(t, WorkspaceHook, stop("before"))
	require.Len(t, srv.generations(), 3)
	_, err = Install()
	require.NoError(t, err)

	// The old process still calls only the workspace hook after install.
	fireHookWith(t, WorkspaceHook, stop("workspace-first"))
	require.Len(t, srv.generations(), 6)
	fireHook(t, stop("workspace-first"))
	require.Len(t, srv.generations(), 6, "overlapping Stop must reuse the checkpoint")

	fireHook(t, stop("global-first"))
	fireHookWith(t, WorkspaceHook, stop("global-first"))
	require.Len(t, srv.generations(), 9)
}

func TestWorkspaceGuardsKeepEvaluatingDuringMigration(t *testing.T) {
	antigravityHome(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	useExecutable(t, "/opt/homebrew/bin/agento11y")
	_, err := Install()
	require.NoError(t, err)
	envconfig.PinAliasEnvBlank(t)
	bodies, closeGuards := guardServer(t, `{"action":"deny","reason":"rule matched"}`)
	defer closeGuards()
	logger := log.New(io.Discard, "", 0)

	for _, tc := range []struct {
		name, event, payload, blocked string
		first, second                 func(context.Context, string, io.Reader, io.Writer, *log.Logger) error
	}{
		{"workspace tool", "PreToolUse", `{"hookEventName":"PreToolUse","conversationId":"migration","toolCall":{"id":"t","name":"read_file","args":{"Path":"example"}}}`, `"decision":"deny"`, WorkspaceGuard, Guard},
		{"global prompt", "PreInvocation", `{"hookEventName":"PreInvocation","conversationId":"migration","initialNumSteps":6,"lastUserInput":"example"}`, `"terminationBehavior":"terminate"`, Guard, WorkspaceGuard},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(*bodies)
			var verdict, duplicate bytes.Buffer
			require.NoError(t, tc.first(t.Context(), tc.event, strings.NewReader(tc.payload), &verdict, logger))
			require.Contains(t, verdict.String(), tc.blocked)
			require.NoError(t, tc.second(t.Context(), tc.event, strings.NewReader(tc.payload), &duplicate, logger))
			require.Empty(t, duplicate.String(), "the second hook must leave the first verdict in effect")
			require.Len(t, *bodies, before+1)
			// A later delivery to the same scope is evaluated again.
			require.NoError(t, tc.first(t.Context(), tc.event, strings.NewReader(tc.payload), io.Discard, logger))
			require.Len(t, *bodies, before+2)
		})
	}
}

// A Stop that was missed, for example because it gave up waiting for a
// concurrent export, must not lose its turn: the next Stop exports from the
// checkpoint, as the Claude Code hook resends from its saved offset.
func TestStopExportsATurnAMissedStopLeftBehind(t *testing.T) {
	const id = "conversation"
	srv := captureEnv(t, nil)
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	turn1 := `{"type":"USER_INPUT","step_index":0,"content":"<USER_REQUEST>\nfirst\n</USER_REQUEST>"}
{"type":"PLANNER_RESPONSE","step_index":1,"model":"gemini-test","created_at":"2026-01-01T00:00:01Z","content":"one"}
`
	turn2 := `{"type":"USER_INPUT","step_index":2,"content":"<USER_REQUEST>\nsecond\n</USER_REQUEST>"}
{"type":"PLANNER_RESPONSE","step_index":3,"model":"gemini-test","created_at":"2026-01-01T01:00:00Z","tool_calls":[{"name":"read_file","args":{"Path":"a"}}]}
{"type":"GENERIC","step_index":4,"created_at":"2026-01-01T01:00:05Z","content":"contents of a"}
`
	turn3 := `{"type":"USER_INPUT","step_index":5,"content":"<USER_REQUEST>\nthird\n</USER_REQUEST>"}
{"type":"PLANNER_RESPONSE","step_index":6,"model":"gemini-test","created_at":"2026-01-01T02:00:00Z","content":"three"}
`
	stop := map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path}
	require.NoError(t, os.WriteFile(path, []byte(turn1), 0o600))
	fireHook(t, stop)
	require.Len(t, srv.generations(), 1)

	// Turn 2 ends without a Stop reaching capture.
	require.NoError(t, os.WriteFile(path, []byte(turn1+turn2+turn3), 0o600))
	fireHook(t, map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path, "lastUserInput": "third"})
	got := srv.generations()
	require.Len(t, got, 3)
	require.Equal(t, transcript.GenerationID(id, 3), got[1]["id"])
	require.Contains(t, encoded(t, got[1]["input"]), "second", "the missed turn lost its prompt")
	require.NotContains(t, encoded(t, got[1]["input"]), "third")
	completed, err := time.Parse(time.RFC3339Nano, field(got[1], "completedAt", "completed_at").(string))
	require.NoError(t, err)
	require.Equal(t, time.Date(2026, 1, 1, 1, 0, 5, 0, time.UTC), completed.UTC(), "the missed turn must end at its last step, not at the next prompt")
	require.Equal(t, transcript.GenerationID(id, 6), got[2]["id"])
	require.Contains(t, encoded(t, got[2]["input"]), "third")

	fireHook(t, stop)
	require.Len(t, srv.generations(), 3, "a repeated Stop exported again")
}

// The export lock is a kernel lock. A lock file left by a killed hook must
// not block later exports, as a fragmentstore lock file would for 2 minutes.
func TestStopIgnoresALeftoverCaptureLockFile(t *testing.T) {
	const id = "conversation"
	srv := captureEnv(t, nil)
	lock := transcript.StatePath(id) + ".capture.lock"
	require.NoError(t, os.MkdirAll(filepath.Dir(lock), 0o700))
	require.NoError(t, os.WriteFile(lock, []byte("pid=1\n"), 0o600))
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(twoToolTurn), 0o600))
	fireHook(t, map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path})
	require.Len(t, srv.generations(), 3)
}

// A Stop that arrives during a slow export waits for it instead of giving up
// after the 2 second fragmentstore lock timeout.
func TestStopWaitsForAConcurrentExport(t *testing.T) {
	const id = "conversation"
	srv := captureEnv(t, nil)
	lockPath := transcript.StatePath(id) + ".capture.lock"
	require.NoError(t, os.MkdirAll(filepath.Dir(lockPath), 0o700))
	held, err := filelock.Acquire(lockPath, false)
	require.NoError(t, err)
	path := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	require.NoError(t, os.WriteFile(path, []byte(twoToolTurn), 0o600))
	raw, err := json.Marshal(map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": path})
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		done <- Hook(context.Background(), bytes.NewReader(raw), io.Discard, log.New(io.Discard, "", 0))
	}()
	time.Sleep(2500 * time.Millisecond)
	require.Empty(t, srv.generations(), "the Stop exported while another export held the lock")
	held.Release()
	require.NoError(t, <-done)
	require.Len(t, srv.generations(), 3)
}

// Antigravity can report data paths with a leading ~/.
func TestHookExpandsHomeInPaths(t *testing.T) {
	srv := captureEnv(t, nil)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	const id = "tilde-conversation"
	rel := filepath.Join(".gemini", "antigravity", "brain", id, ".system_generated", "logs", "transcript_full.jsonl")
	require.NoError(t, os.MkdirAll(filepath.Dir(filepath.Join(home, rel)), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(home, rel), []byte(twoToolTurn), 0o600))
	fireHook(t, map[string]any{"hookEventName": "Stop", "conversationId": id, "transcriptPath": "~/" + filepath.ToSlash(rel), "fullyIdle": true})
	got := srv.generations()
	require.Len(t, got, 3)
	require.Equal(t, "desktop", got[0]["tags"].(map[string]any)["agy.surface"])
}
