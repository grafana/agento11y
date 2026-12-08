package agy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/filelock"
	"github.com/grafana/agento11y/plugins/agento11y/internal/fragmentstore"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
	"github.com/stretchr/testify/require"
)

func TestNativeGuardVerdicts(t *testing.T) {
	const tool = `{"hookEventName":"PreToolUse","conversationId":"s","toolCall":{"id":"t","name":"run_command","args":{"CommandLine":"echo original","WaitMsBeforeAsync":1}}}`
	const prompt = `{"hookEventName":"PreInvocation","lastUserInput":"original"}`
	const rewrite = `{"action":"allow","transformed_input":{"output":[{"role":"assistant","parts":[{"kind":"tool_call","tool_call":{"id":"t","name":"run_command","input_json":{"command":"echo masked","WaitMsBeforeAsync":1}}}]}]}}`
	for _, tc := range []struct{ name, event, input, reply, want string }{
		{"native pass", "PreToolUse", tool, `{"action":"allow"}`, ""},
		{"rewrite", "PreToolUse", tool, rewrite, `"overwrite":{"CommandLine":"echo masked","WaitMsBeforeAsync":1}`},
		{"shallow merge cannot delete", "PreToolUse", tool, strings.Replace(rewrite, `,"WaitMsBeforeAsync":1`, "", 1), `"decision":"deny"`},
		{"block tool", "PreToolUse", tool, `{"action":"deny","reason":"rule matched"}`, `"decision":"deny"`},
		{"block prompt", "PreInvocation", prompt, `{"action":"deny","reason":"rule matched"}`, `"terminationBehavior":"terminate"`},
		{"changed prompt", "PreInvocation", prompt, `{"action":"allow","transformed_input":{"messages":[{"role":"user","parts":[{"kind":"text","text":"masked"}]}]}}`, `"terminationBehavior":"terminate"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.event == "PreToolUse" {
					var body map[string]any
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Error(err)
					}
					if body["phase"] != "postflight" {
						t.Errorf("phase %v", body["phase"])
					}
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer srv.Close()
			t.Setenv("AGENTO11Y_ENDPOINT", srv.URL)
			t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
			t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")
			var out bytes.Buffer
			require.NoError(t, Guard(context.Background(), tc.event, strings.NewReader(tc.input), &out, log.New(io.Discard, "", 0)))
			if tc.want == "" {
				require.Empty(t, out.String())
			} else {
				require.Contains(t, out.String(), tc.want)
			}
			if tc.name == "rewrite" {
				require.Contains(t, out.String(), `"decision":"ask"`)
			}
		})
	}
}

func TestGuardFailureModes(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	for _, tc := range []struct{ name, enabled, open, want string }{
		{"disabled", "false", "false", ""},
		{"unconfigured fail open", "true", "true", ""},
		{"unconfigured fail closed", "true", "false", "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AGENTO11Y_GUARDS_ENABLED", tc.enabled)
			t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", tc.open)
			var out bytes.Buffer
			e := `{"hookEventName":"PreToolUse","toolCall":{"name":"read_file","args":{"Path":"marker"}}}`
			require.NoError(t, Guard(t.Context(), "PreToolUse", strings.NewReader(e), &out, log.New(io.Discard, "", 0)))
			if tc.want == "" {
				require.Empty(t, out.String())
			} else {
				var v map[string]any
				require.NoError(t, json.Unmarshal(out.Bytes(), &v))
				require.Equal(t, tc.want, v["decision"])
			}
		})
	}
}

func guardServer(t *testing.T, reply string) (*[]string, func()) {
	t.Helper()
	var bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reply)
	}))
	t.Setenv("AGENTO11Y_ENDPOINT", srv.URL)
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")
	return &bodies, srv.Close
}

func runGuard(t *testing.T, event, input string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, Guard(t.Context(), event, strings.NewReader(input), &out, log.New(io.Discard, "", 0)))
	if out.Len() == 0 {
		return nil
	}
	var v map[string]any
	require.NoError(t, json.Unmarshal(out.Bytes(), &v))
	return v
}

func promptDenial(t *testing.T, v map[string]any) string {
	t.Helper()
	require.Equal(t, "terminate", v["terminationBehavior"])
	steps, ok := v["injectSteps"].([]any)
	require.True(t, ok)
	require.Len(t, steps, 1)
	msg := steps[0].(map[string]any)["errorMessage"].(map[string]any)["userMessage"]
	require.IsType(t, "", msg)
	return msg.(string)
}

func TestGuardResponsesAndRequests(t *testing.T) {
	const tool = `{"hookEventName":"PreToolUse","conversationId":"s","toolCall":{"id":"t","name":"run_command","args":{"CommandLine":"echo original","WaitMsBeforeAsync":1}}}`
	t.Run("tool deny carries the reason and the shell field is translated", func(t *testing.T) {
		envconfig.PinAliasEnvBlank(t)
		bodies, done := guardServer(t, `{"action":"deny","reason":"rule matched"}`)
		defer done()
		v := runGuard(t, "PreToolUse", tool)
		require.Equal(t, "deny", v["decision"])
		require.Contains(t, v["reason"], "rule matched")
		require.Len(t, *bodies, 1)
		require.Contains(t, (*bodies)[0], `"command":"echo original"`)
		require.NotContains(t, (*bodies)[0], "CommandLine")
	})
	t.Run("prompt deny carries the reason", func(t *testing.T) {
		envconfig.PinAliasEnvBlank(t)
		_, done := guardServer(t, `{"action":"deny","reason":"rule matched"}`)
		defer done()
		v := runGuard(t, "PreInvocation", `{"hookEventName":"PreInvocation","lastUserInput":"original"}`)
		require.Contains(t, promptDenial(t, v), "rule matched")
	})
	t.Run("later invocations of a turn are not checked", func(t *testing.T) {
		envconfig.PinAliasEnvBlank(t)
		bodies, done := guardServer(t, `{"action":"deny","reason":"rule matched"}`)
		defer done()
		require.Nil(t, runGuard(t, "PreInvocation", `{"hookEventName":"PreInvocation","invocationNum":1,"lastUserInput":"original"}`))
		require.Empty(t, *bodies)
	})
	t.Run("ambiguous shell arguments are denied", func(t *testing.T) {
		envconfig.PinAliasEnvBlank(t)
		bodies, done := guardServer(t, `{"action":"allow"}`)
		defer done()
		v := runGuard(t, "PreToolUse", `{"hookEventName":"PreToolUse","toolCall":{"name":"run_command","args":{"CommandLine":"ls","command":"rm -rf /"}}}`)
		require.Equal(t, "deny", v["decision"])
		require.Contains(t, v["reason"], "Ambiguous")
		require.Empty(t, *bodies)
	})
	for _, name := range []string{"", "   "} {
		t.Run("tool without a name fails closed: "+strconv.Quote(name), func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			_, done := guardServer(t, `{"action":"allow"}`)
			defer done()
			v := runGuard(t, "PreToolUse", `{"hookEventName":"PreToolUse","toolCall":{"name":`+strconv.Quote(name)+`}}`)
			require.Equal(t, "deny", v["decision"])
		})
	}
}

func TestGuardMalformedInput(t *testing.T) {
	for _, tc := range []struct{ name, event, input string }{
		{"truncated tool", "PreToolUse", `{"hookEventName":"PreToolUse"`},
		{"truncated prompt", "PreInvocation", `{`},
		{"mismatched event", "PreInvocation", `{"hookEventName":"PreToolUse","toolCall":{"name":"read_file"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			_, done := guardServer(t, `{"action":"allow"}`)
			defer done()
			v := runGuard(t, tc.event, tc.input)
			if tc.event == "PreInvocation" {
				promptDenial(t, v)
			} else {
				require.Equal(t, "deny", v["decision"])
			}
			t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "true")
			require.Nil(t, runGuard(t, tc.event, tc.input))
		})
	}
}

func TestPromptGuardFailureModes(t *testing.T) {
	envconfig.PinAliasEnvBlank(t)
	const prompt = `{"hookEventName":"PreInvocation","lastUserInput":"original"}`
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "false")
	promptDenial(t, runGuard(t, "PreInvocation", prompt))
	t.Setenv("AGENTO11Y_GUARDS_FAIL_OPEN", "true")
	require.Nil(t, runGuard(t, "PreInvocation", prompt))
}

// The configured guard timeout is honoured up to the 30 second hook timeout.
func TestGuardTimeoutFollowsConfig(t *testing.T) {
	require.Equal(t, 2*time.Second, guardTimeout(envconfig.GuardsConfig{TimeoutMs: 1500}))
	require.Equal(t, 25500*time.Millisecond, guardTimeout(envconfig.GuardsConfig{TimeoutMs: 25000}))
	require.Equal(t, maxGuardTimeout, guardTimeout(envconfig.GuardsConfig{TimeoutMs: 60000}))
	require.Less(t, maxGuardTimeout, 30*time.Second)
}

// Workspace guards apply to every Antigravity client that runs them, as they
// did before desktop capture existed. A desktop or IDE event in a guarded
// workspace must not skip the check.
func TestGuardsApplyToEveryClient(t *testing.T) {
	for _, dir := range []string{"antigravity", "antigravity-cli", "antigravity-ide", ""} {
		t.Run("client "+dir, func(t *testing.T) {
			envconfig.PinAliasEnvBlank(t)
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			bodies, stop := guardServer(t, `{"action":"deny","reason":"rule matched"}`)
			defer stop()
			event := map[string]any{"hookEventName": "PreToolUse", "conversationId": "s", "toolCall": map[string]any{"id": "t", "name": "read_file", "args": map[string]any{"Path": "a"}}}
			if dir != "" {
				event["artifactDirectoryPath"] = "~/.gemini/" + dir + "/brain/s"
			}
			raw, err := json.Marshal(event)
			require.NoError(t, err)
			v := runGuard(t, "PreToolUse", string(raw))
			require.Len(t, *bodies, 1, "the guard was not evaluated")
			require.Equal(t, "deny", v["decision"])
		})
	}
}

func TestSlowGuardDoesNotHoldReceiptStorageLock(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	raw := []byte("synthetic event")
	hash := sha256.Sum256(raw)
	path := filepath.Join(xdg.AppStateRoot(), "agy", "guard-overlap", hex.EncodeToString(hash[:1])+".json.lock")
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- guardOnce(t.Context(), workspaceGuard, raw, logger, func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	ctx, cancel := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer cancel()
	lock, err := filelock.AcquireContext(ctx, path)
	if lock != nil {
		lock.Release()
	}
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, err, "receipt storage must remain available during guard evaluation")
}

func TestDistinctGuardsEvaluateIndependentlyInSharedReceiptFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipts.json")
	slow := guardEvent{path: path, key: "slow event"}
	fast := guardEvent{path: path, key: "unrelated event"}
	logger := log.New(io.Discard, "", 0)
	started := make(chan struct{})
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- slow.evaluateOnce(t.Context(), workspaceGuard, logger, func() error {
			close(started)
			<-release
			return nil
		})
	}()
	<-started

	// Share the receipt file directly. These keys represent separate events,
	// so the second scope should reach its guard while the first is in flight.
	fastDone := make(chan error, 1)
	go func() {
		fastDone <- fast.evaluateOnce(t.Context(), globalGuard, logger, func() error { return nil })
	}()
	select {
	case err := <-fastDone:
		close(release)
		require.NoError(t, err)
	case <-time.After(time.Second):
		close(release)
		<-done
		<-fastDone
		t.Fatal("the unrelated guard waited for the slow guard")
	}
	require.NoError(t, <-done)

	// Both receipts survive writing to the same file and pair with the other scope.
	unexpected := func() error { return errors.New("matching event evaluated again") }
	require.NoError(t, slow.evaluateOnce(t.Context(), globalGuard, logger, unexpected))
	require.NoError(t, fast.evaluateOnce(t.Context(), workspaceGuard, logger, unexpected))
}

func TestBusyReceiptStorageStillReachesGuardBackend(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	envconfig.PinAliasEnvBlank(t)
	bodies, closeGuards := guardServer(t, `{"action":"deny","reason":"mock rule matched"}`)
	defer closeGuards()
	t.Setenv("AGENTO11Y_GUARDS_TIMEOUT_MS", "100")
	logger := log.New(io.Discard, "", 0)
	const raw = `{"hookEventName":"PreToolUse","conversationId":"synthetic","toolCall":{"id":"t","name":"read_file","args":{"Path":"example"}}}`
	event := guardEventFor([]byte(raw))
	lock, err := filelock.AcquireContext(t.Context(), event.path+".lock")
	require.NoError(t, err)
	defer lock.Release()

	var out bytes.Buffer
	require.NoError(t, Guard(t.Context(), "PreToolUse", strings.NewReader(raw), &out, logger))
	require.Len(t, *bodies, 1)
	require.Contains(t, out.String(), "mock rule matched")
}

func TestOverlappingGuardsWaitForOneEvaluation(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(t.Output(), "", 0)
	raw := []byte("same synthetic guard event")
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	reachedServer := make(chan struct{})
	finish := make(chan struct{})
	results := make(chan error, 2)
	var evaluations atomic.Int32
	evaluate := func() error {
		if evaluations.Add(1) == 1 {
			close(reachedServer)
			<-finish
		}
		return nil
	}

	go func() { results <- guardOnce(ctx, workspaceGuard, raw, logger, evaluate) }()
	<-reachedServer
	// Simulate another process receiving the same guard event while the
	// workspace hook is still waiting for its decision.
	started := make(chan struct{})
	go func() {
		close(started)
		results <- guardOnce(ctx, globalGuard, raw, logger, evaluate)
	}()
	<-started
	close(finish)
	require.NoError(t, <-results)
	require.NoError(t, <-results)
	require.EqualValues(t, 1, evaluations.Load())
}

func TestAbandonedGuardClaimCanBeReevaluated(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	event := guardEventFor([]byte("synthetic abandoned event"))
	require.NoError(t, fragmentstore.WriteJSON(event.path, map[string]guardReceipt{
		event.key: {Source: workspaceGuard, Started: time.Now().Add(-guardClaimWindow)},
	}))
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	evaluations := 0
	require.NoError(t, event.evaluateOnce(ctx, globalGuard, logger, func() error {
		evaluations++
		return nil
	}))
	require.NoError(t, event.evaluateOnce(ctx, workspaceGuard, logger, func() error {
		return errors.New("matching event evaluated again")
	}))
	require.Equal(t, 1, evaluations)
}

func TestGuardReceiptRequiresACompletedVerdict(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	raw := []byte("same synthetic guard event")
	ctx := t.Context()

	require.NoError(t, guardOnce(ctx, workspaceGuard, raw, logger, func() error { return nil }))
	// Same-scope deliveries are evaluated again, even if the payload matches.
	// The failed second delivery must not leave the first delivery's receipt.
	require.ErrorContains(t, guardOnce(ctx, workspaceGuard, raw, logger, func() error {
		return errors.New("verdict writer closed")
	}), "verdict writer closed")
	evaluated := false
	require.NoError(t, guardOnce(ctx, globalGuard, raw, logger, func() error {
		evaluated = true
		return nil
	}))
	require.True(t, evaluated)
}

func TestUnidentifiedPromptDoesNotUseGuardReceipt(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	envconfig.PinAliasEnvBlank(t)
	bodies, closeGuards := guardServer(t, `{"action":"deny","reason":"rule matched"}`)
	defer closeGuards()
	logger := log.New(io.Discard, "", 0)
	const event = `{"hookEventName":"PreInvocation","conversationId":"c","lastUserInput":"same prompt"}`
	var first, second bytes.Buffer
	require.NoError(t, WorkspaceGuard(t.Context(), "PreInvocation", strings.NewReader(event), &first, logger))
	require.NoError(t, Guard(t.Context(), "PreInvocation", strings.NewReader(event), &second, logger))
	require.Equal(t, first.String(), second.String())
	require.Len(t, *bodies, 2)
}
