package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
)

// claimHarness drives the handlers for one conversation against a backend
// that stores what it accepts. reject makes it refuse a batch.
type claimHarness struct {
	t      *testing.T
	conv   string
	logs   bytes.Buffer
	mu     sync.Mutex
	reject func(id string) bool
	stored []map[string]any
}

func newClaimHarness(t *testing.T, conv string) *claimHarness {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	h := &claimHarness{t: t, conv: conv}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/generations:export" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request struct {
			Generations []map[string]any `json:"generations"`
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid json", http.StatusBadRequest)
			return
		}
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, g := range request.Generations {
			if id, _ := g["id"].(string); h.reject != nil && h.reject(id) {
				http.Error(w, "rejected", http.StatusBadRequest)
				return
			}
		}
		results := make([]map[string]any, 0, len(request.Generations))
		for _, g := range request.Generations {
			h.stored = append(h.stored, g)
			results = append(results, map[string]any{"generation_id": g["id"], "accepted": true})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"results": results})
	}))
	t.Cleanup(server.Close)
	envconfig.PinAliasEnvBlank(t)
	t.Setenv("SIGIL_ENDPOINT", server.URL)
	t.Setenv("SIGIL_AUTH_TENANT_ID", "tenant")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	t.Setenv("SIGIL_PROTOCOL", "http")
	t.Setenv("SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT", "")
	// One retry instead of five keeps a rejected export at 0.1 s, not 3.1 s.
	t.Setenv("AGENTO11Y_MAX_RETRIES", "1")
	return h
}

// swap sets *p to v until restore runs or the test ends, so a failed test
// cannot leave the fake in place.
func swap[T any](t *testing.T, p *T, v T) (restore func()) {
	t.Helper()
	old := *p
	*p = v
	restore = func() { *p = old }
	t.Cleanup(restore)
	return restore
}

func (h *claimHarness) cfg() config.Config {
	return config.Config{ContentCapture: agento11y.ContentCaptureModeMetadataOnly}
}

func (h *claimHarness) logger() *log.Logger { return log.New(&h.logs, "", 0) }

func (h *claimHarness) setReject(fn func(id string) bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.reject = fn
}

func (h *claimHarness) submit(gen, at string) {
	BeforeSubmit(context.Background(), io.Discard, Payload{HookEventName: "beforeSubmitPrompt", ConversationID: h.conv, GenerationID: gen, Prompt: "next step for Acme", Timestamp: at + ":01Z"}, h.cfg(), h.logger())
	AfterAgentResponse(Payload{HookEventName: "afterAgentResponse", ConversationID: h.conv, GenerationID: gen, Text: "done", Model: "gpt-5", Timestamp: at + ":02Z"}, h.cfg(), h.logger())
}

func (h *claimHarness) stop(gen, at string) {
	Stop(Payload{HookEventName: "stop", ConversationID: h.conv, GenerationID: gen, Model: "gpt-5", Status: "completed", Timestamp: at + ":03Z"}, h.cfg(), h.logger())
}

func (h *claimHarness) compact(gen, at string, tokens float64) {
	PreCompact(Payload{HookEventName: "preCompact", ConversationID: h.conv, GenerationID: gen, Model: "gpt-5", Trigger: "auto", ContextTokens: &tokens, Timestamp: at}, h.cfg(), h.logger())
}

func (h *claimHarness) sessionEnd(at string) {
	SessionEnd(Payload{HookEventName: "sessionEnd", ConversationID: h.conv, Timestamp: at}, h.cfg(), h.logger())
}

// parents returns the parent ids of every stored copy of each generation,
// and the first compaction id.
func (h *claimHarness) parents() (map[string][][]string, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string][][]string{}
	compaction := ""
	for _, g := range h.stored {
		id := g["id"].(string)
		var ps []string
		raw, _ := g["parent_generation_ids"].([]any)
		for _, v := range raw {
			s, _ := v.(string)
			ps = append(ps, s)
		}
		out[id] = append(out[id], ps)
		if tags, _ := g["tags"].(map[string]any); compaction == "" && tags["cursor.call_kind"] == "compaction" {
			compaction = id
		}
	}
	return out, compaction
}

// assertNoCycles walks the parent edges of every stored generation and fails
// when one leads back to where it started.
func (h *claimHarness) assertNoCycles() {
	h.t.Helper()
	parents, _ := h.parents()
	state := map[string]int{}
	var walk func(id string) bool
	walk = func(id string) bool {
		switch state[id] {
		case 1:
			return true
		case 2:
			return false
		}
		state[id] = 1
		for _, copies := range parents[id] {
			if slices.ContainsFunc(copies, walk) {
				return true
			}
		}
		state[id] = 2
		return false
	}
	for id := range parents {
		if walk(id) {
			h.t.Errorf("parent edges from %s form a cycle: %v", id, parents)
			return
		}
	}
}

// A stop whose fragment save fails still claims the compaction once: the next
// turn must not claim it too, and a sweep that retries the turn from the
// copy on disk keeps the edge.
func TestStopClaimSurvivesAFailedFragmentSave(t *testing.T) {
	for _, exportFails := range []bool{false, true} {
		name := "export succeeds"
		if exportFails {
			name = "export fails too"
		}
		t.Run(name, func(t *testing.T) {
			h := newClaimHarness(t, "conv-acme")
			h.submit("gen-1", "2026-11-15T09:00")
			h.stop("gen-1", "2026-11-15T09:00")
			h.submit("gen-2", "2026-11-15T09:10")
			h.compact("gen-2", "2026-11-15T09:10:30Z", 150000)

			restore := swap(t, &saveFragment, func(*fragment.Fragment) error { return errors.New("disk full") })
			if exportFails {
				h.setReject(func(id string) bool { return id == "gen-2" })
			}
			h.stop("gen-2", "2026-11-15T09:10")
			restore()
			h.setReject(nil)
			h.sessionEnd("2026-11-15T09:15:00Z")
			h.submit("gen-3", "2026-11-15T09:20")
			h.stop("gen-3", "2026-11-15T09:20")

			parents, compaction := h.parents()
			if compaction == "" || len(parents["gen-2"]) != 1 || len(parents["gen-3"]) != 1 {
				t.Fatalf("stored %v\nhook log:\n%s", parents, h.logs.String())
			}
			if got := parents["gen-2"][0]; !reflect.DeepEqual(got, []string{compaction}) {
				t.Errorf("gen-2 parents = %v, want the compaction %s", got, compaction)
			}
			if got := parents["gen-3"][0]; len(got) != 0 {
				t.Errorf("gen-3 parents = %v, want none", got)
			}
			h.assertNoCycles()
		})
	}
}

// A compaction whose record cannot be saved still goes out. Once the export
// is confirmed, the next turn links to it and a repeated delivery is not
// exported again.
func TestCompactionWithoutRecordIsStillLinkedAndHandled(t *testing.T) {
	h := newClaimHarness(t, "conv-nordwind")
	h.submit("gen-1", "2026-11-16T09:00")
	h.stop("gen-1", "2026-11-16T09:00")
	h.submit("gen-2", "2026-11-16T09:10")
	restore := swap(t, &saveRecord, func(string, compactionRecord) error { return errors.New("disk full") })
	h.compact("gen-2", "2026-11-16T09:10:30Z", 150000)
	restore()
	h.compact("gen-2", "2026-11-16T09:10:30Z", 150000)
	h.stop("gen-2", "2026-11-16T09:10")

	parents, compaction := h.parents()
	if compaction == "" || len(parents[compaction]) != 1 {
		t.Fatalf("stored %v, want the compaction once\nhook log:\n%s", parents, h.logs.String())
	}
	if got := parents["gen-2"]; len(got) != 1 || !reflect.DeepEqual(got[0], []string{compaction}) {
		t.Errorf("gen-2 parents = %v, want the compaction %s", got, compaction)
	}
	h.assertNoCycles()
}

// A sweep without credentials drops the compactions waiting for a retry.
// One of them must not stay pending, or a later turn would point at a
// generation that never reached the backend.
func TestSweepWithoutCredentialsClearsADroppedPendingCompaction(t *testing.T) {
	h := newClaimHarness(t, "conv-lumen")
	h.submit("gen-1", "2026-11-17T09:00")
	h.stop("gen-1", "2026-11-17T09:00")
	h.setReject(func(id string) bool { return id != "gen-1" && id != "gen-2" })
	h.compact("gen-1", "2026-11-17T09:05:00Z", 140000)
	h.setReject(nil)
	if n := len(fragment.CompactionFilePaths("conv-lumen")); n != 1 {
		t.Fatalf("saved compactions = %d, want one\nhook log:\n%s", n, h.logs.String())
	}
	t.Setenv("SIGIL_AUTH_TOKEN", "")
	h.sessionEnd("2026-11-17T09:10:00Z")
	t.Setenv("SIGIL_AUTH_TOKEN", "token")
	h.submit("gen-2", "2026-11-17T09:20")
	h.stop("gen-2", "2026-11-17T09:20")

	parents, _ := h.parents()
	if len(parents["gen-2"]) != 1 {
		t.Fatalf("stored %v\nhook log:\n%s", parents, h.logs.String())
	}
	if got := parents["gen-2"][0]; len(got) != 0 {
		t.Errorf("gen-2 parents = %v, want none: its compaction was dropped", got)
	}
	h.assertNoCycles()
}

// A preCompact with no timestamp and no counts, sent with the conversation
// id as its generation_id, still gives each compaction its own id, so the
// second is not taken for a repeated delivery of the first.
func TestCompactionsWithoutTimestampOrCountsKeepApart(t *testing.T) {
	h := newClaimHarness(t, "conv-birke")
	h.submit("gen-1", "2026-11-18T09:00")
	for range 2 {
		PreCompact(Payload{HookEventName: "preCompact", ConversationID: h.conv, GenerationID: h.conv, Model: "gpt-5", Trigger: "auto"}, h.cfg(), h.logger())
	}
	h.stop("gen-1", "2026-11-18T09:00")

	parents, _ := h.parents()
	compactions := 0
	for id := range parents {
		if id != "gen-1" {
			compactions++
		}
	}
	if compactions != 2 {
		t.Fatalf("stored %v, want two compactions\nhook log:\n%s", parents, h.logs.String())
	}
	h.assertNoCycles()
}

// A long conversation compacts many times. The handled list keeps only the
// newest MaxHandledCompactions ids, so the oldest one goes.
func TestMarkPendingCompactionTrimsTheOldestHandled(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(io.Discard, "", 0)
	handled := make([]string, fragment.MaxHandledCompactions)
	for i := range handled {
		handled[i] = fmt.Sprintf("compaction-%d", i)
	}
	if err := fragment.UpdateSession("conv-acme", logger, func(s *fragment.Session) bool {
		s.HandledCompactions = slices.Clone(handled)
		return true
	}); err != nil {
		t.Fatal(err)
	}

	markPendingCompaction("conv-acme", fragment.PendingCompaction{ID: "compaction-new"}, logger)

	s := fragment.LoadSession("conv-acme", logger)
	if got, want := s.HandledCompactions, append(handled[1:], "compaction-new"); !slices.Equal(got, want) {
		t.Errorf("handled has %d ids, want the newest %d: %v", len(got), len(want), got)
	}
	if s.PendingCompaction == nil || s.PendingCompaction.ID != "compaction-new" {
		t.Errorf("pending = %+v, want compaction-new", s.PendingCompaction)
	}
}

// A compaction whose export failed under full capture is retried by the
// sweep. When the user has switched to metadata_only in between, the retry
// must not export more than metadata_only allows: no conversation title from
// the prompt, no workspace path.
func TestRetriedCompactionHonorsTheCurrentCaptureMode(t *testing.T) {
	h := newClaimHarness(t, "conv-acme")
	full := config.Config{ContentCapture: agento11y.ContentCaptureModeFull}
	BeforeSubmit(context.Background(), io.Discard, Payload{HookEventName: "beforeSubmitPrompt", ConversationID: h.conv, GenerationID: "gen-1", Prompt: "plan the Nordwind invoice export", WorkspaceRoots: []string{"/work/nordwind-billing"}, Timestamp: "2026-11-20T09:00:01Z"}, full, h.logger())
	h.setReject(func(id string) bool { return id != "gen-1" })
	tokens := float64(150000)
	PreCompact(Payload{HookEventName: "preCompact", ConversationID: h.conv, GenerationID: "gen-1", Model: "gpt-5", Trigger: "auto", ContextTokens: &tokens, WorkspaceRoots: []string{"/work/nordwind-billing"}, Timestamp: "2026-11-20T09:00:30Z"}, full, h.logger())
	h.setReject(nil)
	// metadata_only from here on.
	h.sessionEnd("2026-11-20T09:10:00Z")

	h.mu.Lock()
	defer h.mu.Unlock()
	var compaction map[string]any
	for _, g := range h.stored {
		if tags, _ := g["tags"].(map[string]any); tags["cursor.call_kind"] == "compaction" {
			compaction = g
		}
	}
	if compaction == nil {
		t.Fatalf("no compaction stored\nhook log:\n%s", h.logs.String())
	}
	raw, _ := json.Marshal(compaction)
	for _, leak := range []string{"Nordwind invoice", "/work/nordwind-billing"} {
		if bytes.Contains(raw, []byte(leak)) {
			t.Errorf("retried compaction carries %q under metadata_only: %s", leak, raw)
		}
	}
}
