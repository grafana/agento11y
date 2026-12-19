package local

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A file the daemon cannot parse must not be rewritten from an empty ruleset
// when the Local tab toggles a pack. Custom rules live only in that file.
func TestServer_Guards_MalformedFilePutDoesNotRewrite(t *testing.T) {
	original := "[[rules]\nrule_id = "
	s, guardsPath, _ := newGuardsServer(t)
	require.NoError(t, os.WriteFile(guardsPath, []byte(original), 0o600))

	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"destructive":true}}`)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	got, err := os.ReadFile(guardsPath)
	require.NoError(t, err)
	assert.Equal(t, original, string(got))
}

func TestServer_Guards_DisableSucceedsWhenFileMalformed(t *testing.T) {
	original := "[[rules]\nrule_id = "
	s, guardsPath, configPath := newGuardsServer(t)
	require.NoError(t, os.WriteFile(guardsPath, []byte(original), 0o600))
	require.NoError(t, os.WriteFile(configPath, []byte("AGENTO11Y_GUARDS_ENABLED=true\nSIGIL_GUARDS_ENABLED=true\n"), 0o600))

	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"enabled":false}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	var got guardsFileResponse
	decodeJSON(t, resp.Body, &got)
	assert.False(t, got.Enabled)

	env := dotenv.LoadDotenv(configPath, nil)
	assert.Equal(t, "false", env["AGENTO11Y_GUARDS_ENABLED"])
	assert.Equal(t, "false", env["SIGIL_GUARDS_ENABLED"])

	data, err := os.ReadFile(guardsPath)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}

func TestServer_Guards_PackTogglePreservesCustomExtraFields(t *testing.T) {
	original := `
[[rules]]
rule_id = "block.rm"
phase = "postflight"
action_on_fail = "deny"
short_circuit = true
evaluator_ids = ["ev-1"]
tool_filter.blocked_names = ["Bash(*rm -rf*)"]
`
	s, guardsPath, _ := newGuardsServer(t)
	require.NoError(t, os.WriteFile(guardsPath, []byte(original), 0o600))

	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"git":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	got, err := os.ReadFile(guardsPath)
	require.NoError(t, err)
	assert.Contains(t, string(got), "short_circuit = true")
	assert.Contains(t, string(got), `evaluator_ids = ["ev-1"]`)
	assert.Contains(t, string(got), `rule_id = "block.rm"`)
	assert.Contains(t, string(got), `rule_id = "pack.git"`)
}

func TestServer_Guards_MalformedPackPutLeavesEnabledUnchanged(t *testing.T) {
	s, guardsPath, configPath := newGuardsServer(t)
	require.NoError(t, os.WriteFile(guardsPath, []byte("[[rules]\nrule_id = "), 0o600))
	require.NoError(t, os.WriteFile(configPath, []byte("AGENTO11Y_GUARDS_ENABLED=true\nSIGIL_GUARDS_ENABLED=true\n"), 0o600))

	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"git":true}}`)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)

	env := dotenv.LoadDotenv(configPath, nil)
	assert.Equal(t, "true", env["AGENTO11Y_GUARDS_ENABLED"])
}

func TestServer_Guards_ConcurrentUpdates(t *testing.T) {
	for _, tc := range []struct {
		name, first, second         string
		firstEnabled, secondEnabled bool
		firstCount, secondCount     int
	}{
		{"disable_then_enable", `{"enabled":false}`, `{"enabled":true,"packs":{"git":true}}`, false, true, 0, 1},
		{"enable_then_disable", `{"enabled":true,"packs":{"git":true}}`, `{"enabled":false}`, true, false, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := newGuardsServer(t)
			await := func(ch <-chan struct{}) {
				t.Helper()
				select {
				case <-ch:
				case <-time.After(5 * time.Second):
					t.Fatal("guard/config request did not finish")
				}
			}
			first := &pausedGuardsResponse{ResponseRecorder: httptest.NewRecorder(), reached: make(chan struct{}), release: make(chan struct{})}
			var release sync.Once
			defer release.Do(func() { close(first.release) })
			firstDone := make(chan struct{})
			firstReq := newLocalRequest(http.MethodPut, "/api/v1/guards", strings.NewReader(tc.first))
			firstReq.Header.Set("Content-Type", "application/json")
			go func() { s.ServeHTTP(first, firstReq); close(firstDone) }()
			await(first.reached)
			if s.configMu.TryLock() {
				s.configMu.Unlock()
				t.Error("guard PUT released configMu before its response")
			}
			if s.guardsMu.TryLock() {
				s.guardsMu.Unlock()
				t.Error("guard PUT released guardsMu before its response")
			}

			second := httptest.NewRecorder()
			secondRead := make(chan struct{})
			secondDone := make(chan struct{})
			secondReq := newLocalRequest(http.MethodPut, "/api/v1/guards", &guardsBodyReadSignal{Reader: strings.NewReader(tc.second), done: secondRead})
			secondReq.Header.Set("Content-Type", "application/json")
			go func() { s.ServeHTTP(second, secondReq); close(secondDone) }()
			patch := httptest.NewRecorder()
			patchRead := make(chan struct{})
			patchDone := make(chan struct{})
			patchReq := newLocalRequest(http.MethodPatch, "/api/v1/config", &guardsBodyReadSignal{Reader: strings.NewReader(`{"theme":"dark"}`), done: patchRead})
			patchReq.Header.Set("Content-Type", "application/json")
			go func() { s.ServeHTTP(patch, patchReq); close(patchDone) }()
			await(secondRead)
			await(patchRead)
			release.Do(func() { close(first.release) })
			await(firstDone)
			await(secondDone)
			await(patchDone)

			for _, result := range []struct {
				rr      *httptest.ResponseRecorder
				enabled bool
				count   int
			}{{first.ResponseRecorder, tc.firstEnabled, tc.firstCount}, {second, tc.secondEnabled, tc.secondCount}} {
				require.Equal(t, http.StatusOK, result.rr.Code, result.rr.Body.String())
				var got guardsFileResponse
				require.NoError(t, json.Unmarshal(result.rr.Body.Bytes(), &got))
				assert.Equal(t, result.enabled, got.Enabled)
				assert.Equal(t, result.count, got.Enforcing)
				assert.Len(t, got.Rules, result.count)
			}
			require.Equal(t, http.StatusOK, patch.Code, patch.Body.String())
			var cfg configResponse
			require.NoError(t, json.Unmarshal(patch.Body.Bytes(), &cfg))
			if cfg.LocalGuards.Enabled {
				assert.Equal(t, 1, cfg.LocalGuards.Rules)
			} else {
				assert.Zero(t, cfg.LocalGuards.Rules)
			}
			final := doReq(t, s, http.MethodGet, "/api/v1/guards", "")
			defer final.Body.Close()
			var got guardsFileResponse
			decodeJSON(t, final.Body, &got)
			assert.Equal(t, tc.secondEnabled, got.Enabled)
			assert.Equal(t, tc.secondCount, got.Enforcing)
			assert.Len(t, got.Rules, tc.secondCount)
		})
	}
}

func reviewedReplay(t *testing.T, s *Server, draft guardDraft) replayApply {
	t.Helper()
	var scope replayScopeResponse
	replayPost(t, s, `{"op":"scope"}`, 200, &scope)
	run := replayRunResponse{replayRun: &replayRun{replayComparison: &replayComparison{}}}
	replayPost(t, s, map[string]any{"op": "run", "scope": scope.Scope, "revision": scope.Revision, "draft": draft}, 200, &run)
	return replayApply{RunID: run.RunID, Revision: scope.Revision, Fingerprint: run.Review.Fingerprint, Enforce: true, Confirmations: replayConfirmations{EnableMaster: run.Review.EnableMaster}}
}

func replayPut(t *testing.T, s *Server, apply replayApply, status int) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"replay": apply})
	require.NoError(t, err)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", string(data))
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, status, resp.StatusCode, string(body))
	require.NotContains(t, string(body), replayTestSecret)
	return string(body)
}

func TestReplayApplyConfirmations(t *testing.T) {
	s, path, env := newGuardsServer(t)
	t.Cleanup(s.Close)
	writeGuardsFileFor(t, s, blockRmRules)
	require.NoError(t, os.WriteFile(env, []byte(replayForwardConfig), 0600))
	live := s.localEngine()
	replayFixture(t, s, time.Now().Add(-time.Hour), "s", "g", "git push --force origin topic")
	apply := reviewedReplay(t, s, guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true, Excluded: []string{"force-push"}}, packHighRiskPromptTriage: {Enabled: true}}})
	apply.Confirmations = replayConfirmations{true, true, true, true}
	for _, missing := range []func(*replayApply){
		func(a *replayApply) { a.Enforce = false },
		func(a *replayApply) { a.Confirmations.EnableMaster = false },
		func(a *replayApply) { a.Confirmations.ExistingRules = false },
		func(a *replayApply) { a.Confirmations.NewForwarding = false },
		func(a *replayApply) { a.Confirmations.PromptChange = false },
	} {
		bad := apply
		missing(&bad)
		replayPut(t, s, bad, 400)
	}
	data, err := json.Marshal(apply)
	require.NoError(t, err)
	for _, extra := range []string{`"enabled":false`, `"packs":null`, `"packs":{"git":true}`, `"replay":null`, `"other":{}`} {
		resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"replay":`+string(data)+`,`+extra+`}`)
		resp.Body.Close()
		require.Equal(t, 400, resp.StatusCode)
	}
	bad := apply
	bad.Fingerprint = "wrong"
	replayPut(t, s, bad, 409)
	bad = apply
	bad.Revision = "wrong"
	replayPut(t, s, bad, 409)
	require.Same(t, live, s.localEngine())
	require.False(t, guardsEnvEnabled(env, nil))
	require.Zero(t, s.replays.get(apply.RunID, s.now()).Stats.Changed.Calls)
	replayPut(t, s, apply, 204)
	require.Nil(t, s.guardsEngine)
	require.True(t, guardsEnvEnabled(env, nil))
	replayPut(t, s, apply, 410)
	restarted := newServer(s.storage, nil, env, path)
	t.Cleanup(restarted.Close)
	for _, server := range []*Server{s, restarted} {
		for input, want := range map[string]string{`{"command":"git push -f"}`: "allow", `{"command":"git reset --hard"}`: "deny", `{"command":"rm -rf tmp"}`: "deny"} {
			resp, _, err := server.localEngine().EvaluateWithTransform(t.Context(), packRequest("Bash", input))
			require.NoError(t, err)
			require.Equal(t, want, string(resp.Action), input)
		}
	}
}

func TestReplayApplyInheritedGuardEnablement(t *testing.T) {
	s, _, env := newGuardsServer(t)
	t.Cleanup(s.Close)
	t.Setenv("AGENTO11Y_GUARDS_ENABLED", "true")
	require.NoError(t, os.WriteFile(env, []byte(replayForwardConfig), 0600))
	replayFixture(t, s, time.Now().Add(-time.Hour), "s", "g", "git status")
	apply := reviewedReplay(t, s, guardDraft{Enabled: true})
	replayPut(t, s, apply, http.StatusBadRequest)
	require.False(t, guardsEnvEnabled(env, nil))
	apply.Confirmations.NewForwarding = true
	replayPut(t, s, apply, http.StatusNoContent)
	require.True(t, guardsEnvEnabled(env, nil))
}

func TestReplayApplyExistingPreflightRule(t *testing.T) {
	s, _, env := newGuardsServer(t)
	t.Cleanup(s.Close)
	writeGuardsFileFor(t, s, `[[rules]]
rule_id = "custom.prompt"
phase = " PreFlight "
[[rules.evaluators]]
kind = "regex"
config.patterns = ["private"]
`)
	replayFixture(t, s, time.Now().Add(-time.Hour), "s", "g", "git status")
	apply := reviewedReplay(t, s, guardDraft{Enabled: true})
	apply.Confirmations.ExistingRules = true
	replayPut(t, s, apply, http.StatusBadRequest)
	require.False(t, guardsEnvEnabled(env, nil))
	apply.Confirmations.PromptChange = true
	replayPut(t, s, apply, http.StatusNoContent)
	require.True(t, guardsEnvEnabled(env, nil))
}

func TestReplayApplyRefusesStaleOrIncomplete(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{{"empty", 400}, {"masked", 400}, {"expired", 410}, {"backfill", 409}, {"SQLite backfill", 409}, {"forwarding", 409}, {"malformed", 409}, {"settings", 409}} {
		t.Run(tc.name, func(t *testing.T) {
			s, path, env := newGuardsServer(t)
			t.Cleanup(s.Close)
			now := time.Now().UTC()
			s.now = func() time.Time { return now }
			if tc.name != "empty" {
				cmd := "git reset --hard"
				if tc.name == "masked" {
					cmd = "echo [REDACTED:github-token]"
				}
				replayFixture(t, s, now.Add(-time.Hour), "s", "g", cmd)
			}
			if tc.name == "SQLite backfill" {
				migrateReplayStorage(t, s.storage)
			}
			apply := reviewedReplay(t, s, guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true}}})
			switch tc.name {
			case "expired":
				now = now.Add(replayIdle)
			case "backfill", "SQLite backfill":
				original := s.replays.get(apply.RunID, now).rows[0].RecordVersion
				replayFixture(t, s, now.Add(-time.Hour), "s", "g", "echo changed")
				detail, err := s.storage.ConversationDetail("s")
				require.NoError(t, err)
				require.NotEqual(t, original, detail.Generations[0].RecordVersion)
			case "forwarding":
				require.NoError(t, os.WriteFile(env, []byte("AGENTO11Y_LOCAL_FORWARD=true\n"), 0600))
			case "malformed":
				require.NoError(t, os.WriteFile(path, []byte("["+replayTestSecret), 0600))
			case "settings":
				resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"destructive":true}}`)
				resp.Body.Close()
				require.Equal(t, 200, resp.StatusCode)
			}
			before, _ := os.ReadFile(path)
			replayPut(t, s, apply, tc.status)
			after, _ := os.ReadFile(path)
			require.Equal(t, before, after)
			require.False(t, guardsEnvEnabled(env, nil))
		})
	}
}

func TestReplayApplyWritesOnlyReviewedFiles(t *testing.T) {
	s, path, env := newGuardsServer(t)
	t.Cleanup(s.Close)
	rules := "# Keep this comment\n" + blockRmRules
	writeGuardsFileFor(t, s, rules)
	replayFixture(t, s, time.Now().Add(-time.Hour), "s", "g", "git reset --hard")
	apply := reviewedReplay(t, s, guardDraft{Enabled: true})
	apply.Confirmations.ExistingRules = true
	data, err := json.Marshal(map[string]any{"replay": apply})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := newLocalRequest(http.MethodPut, "/api/v1/guards", strings.NewReader(string(data))).WithContext(ctx)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	require.Equal(t, http.StatusRequestTimeout, w.Code)
	require.NoFileExists(t, env)
	replayPut(t, s, apply, 204)
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, rules, string(got))

	config := "# Keep this comment\nAGENTO11Y_GUARDS_ENABLED=true\n"
	require.NoError(t, os.WriteFile(env, []byte(config), 0600))
	apply = reviewedReplay(t, s, guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true}}})
	replayPut(t, s, apply, 204)
	got, err = os.ReadFile(env)
	require.NoError(t, err)
	require.Equal(t, config, string(got))
}

func TestReplayApplyPartialSave(t *testing.T) {
	s, path, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	// The config file fits, but the writer's temporary name exceeds NAME_MAX.
	s.configPath = filepath.Join(t.TempDir(), strings.Repeat("a", 255))
	replayFixture(t, s, time.Now().Add(-time.Hour), "s", "g", "git reset --hard")
	apply := reviewedReplay(t, s, guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true}}})
	require.Contains(t, replayPut(t, s, apply, 500), "Partial save")
	require.FileExists(t, path)
	require.False(t, guardsEnvEnabled(s.configPath, nil))
	replayPut(t, s, apply, 410)
}

func TestReplayApplyConcurrentSettings(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	replayFixture(t, s, time.Now().Add(-time.Hour), "s", "g", "git reset --hard")
	apply := reviewedReplay(t, s, guardDraft{Enabled: true, Edits: map[string]guardEdit{packGit: {Enabled: true}}})
	data, err := json.Marshal(map[string]any{"replay": apply})
	require.NoError(t, err)
	results := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	settings := ParseSettings(nil)
	settings.Guards = guardsFailClosed
	config, err := json.Marshal(configRequest{Settings: settings})
	require.NoError(t, err)
	for i, body := range []string{string(data), string(config)} {
		wg.Go(func() {
			path := []string{"/api/v1/guards", "/api/v1/config"}[i]
			r := newLocalRequest(http.MethodPut, path, strings.NewReader(body))
			r.Header.Set("Content-Type", "application/json")
			results[i] = httptest.NewRecorder()
			s.ServeHTTP(results[i], r)
		})
	}
	wg.Wait()
	require.Equal(t, 200, results[1].Code, results[1].Body.String())
	require.Contains(t, []int{204, 409}, results[0].Code)
	snap, err := s.guardSnapshot()
	require.NoError(t, err)
	require.True(t, snap.enabled)
	require.Equal(t, results[0].Code == 204, replayPacks(snap.rules)[packGit].Enabled)
}

type pausedGuardsResponse struct {
	*httptest.ResponseRecorder
	reached, release chan struct{}
}

func (w *pausedGuardsResponse) WriteHeader(status int) {
	close(w.reached)
	<-w.release
	w.ResponseRecorder.WriteHeader(status)
}

type guardsBodyReadSignal struct {
	io.Reader
	done chan struct{}
	once sync.Once
}

func (r *guardsBodyReadSignal) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err == io.EOF {
		r.once.Do(func() { close(r.done) })
	}
	return n, err
}

func TestServer_Guards_PutResponseUsesWrittenSnapshot(t *testing.T) {
	rules, err := applyPackUpdates(nil, map[string]bool{"git": true})
	require.NoError(t, err)
	data, err := guardeval.EncodeRules(rules)
	require.NoError(t, err)
	for _, tc := range []struct {
		name     string
		contents []byte
	}{
		{"concurrent_external_edit", []byte("")},
		{"followup_read_failure", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, path, _ := newGuardsServer(t)
			if tc.contents != nil {
				require.NoError(t, os.WriteFile(path, tc.contents, 0o600))
			} else {
				require.NoError(t, os.Mkdir(path, 0o700))
			}
			rr := httptest.NewRecorder()
			s.writeGuardsPutOKLocked(rr, rules, data)
			require.Equal(t, http.StatusOK, rr.Code)
			var got guardsFileResponse
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &got))
			assert.Equal(t, 1, got.Enforcing)
			require.Len(t, got.Rules, 1)
			assert.Equal(t, "pack.git", got.Rules[0].RuleID)
		})
	}
}

func TestServer_Guards_ConfigWriteFailureIsNotSuccess(t *testing.T) {
	s, _, configPath := newGuardsServer(t)
	require.NoError(t, os.Mkdir(configPath, 0o700))
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"enabled":true,"packs":{"git":true}}`)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Contains(t, string(body), "write config:")
}

func TestServer_Guards_PackWriteFailureLeavesEnabledUnchanged(t *testing.T) {
	s, guardsPath, configPath := newGuardsServer(t)
	require.NoError(t, os.WriteFile(configPath, []byte("AGENTO11Y_GUARDS_ENABLED=true\nSIGIL_GUARDS_ENABLED=true\n"), 0o600))
	require.NoError(t, os.RemoveAll(guardsPath))
	require.NoError(t, os.Mkdir(guardsPath, 0o700))

	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"enabled":false}`)
	defer resp.Body.Close()
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)

	env := dotenv.LoadDotenv(configPath, nil)
	assert.Equal(t, "true", env["AGENTO11Y_GUARDS_ENABLED"])
}
