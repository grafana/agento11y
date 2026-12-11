package mapper

import (
	"reflect"
	"testing"
	"time"

	"github.com/grafana/agento11y/go/agento11y"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

// compactionInputs is a preCompact as Cursor documents it, after one exported
// turn in the conversation.
func compactionInputs(trigger string) CompactionInputs {
	return CompactionInputs{
		ConversationID:      "conv-acme",
		GenerationID:        "gen-2",
		Timestamp:           "2026-04-28T12:05:00Z",
		Trigger:             trigger,
		ContextTokens:       new(float64(182000)),
		ContextUsagePercent: new(float64(91.5)),
		ContextWindowSize:   new(float64(200000)),
		MessageCount:        new(float64(48)),
		MessagesToCompact:   new(float64(40)),
		Model:               "claude-sonnet-4-6",
		Provider:            "anthropic",
		Session: &fragment.Session{
			ConversationID:    "conv-acme",
			WorkspaceRoots:    []string{"/work/nordwind"},
			UserEmail:         "robin@example.com",
			CursorVersion:     "2.0.1",
			ConversationTitle: "refactor the billing job",
			LastGenerationID:  "gen-1",
			LastModel:         "gpt-5",
			LastProvider:      "openai",
		},
		ContentCapture: agento11y.ContentCaptureModeFull,
		Now:            fixedTime,
	}
}

func TestMapCompaction_ContractFields(t *testing.T) {
	for _, tc := range []struct {
		trigger, wantReason string
	}{
		{"manual", "manual"},
		{"auto", "auto"},
		{"", "auto"},
	} {
		t.Run(tc.wantReason+"/"+tc.trigger, func(t *testing.T) {
			m := MapCompaction(compactionInputs(tc.trigger))
			g := m.Generation
			at := time.Date(2026, 4, 28, 12, 5, 0, 0, time.UTC)

			if g.ID == "" || g.ID != m.Start.ID {
				t.Fatalf("id = %q, start id = %q", g.ID, m.Start.ID)
			}
			if g.ConversationID != "conv-acme" || g.ConversationTitle != "refactor the billing job" {
				t.Errorf("conversation = %q %q", g.ConversationID, g.ConversationTitle)
			}
			if g.AgentName != AgentName || g.AgentVersion != "2.0.1" || g.UserID != "robin@example.com" {
				t.Errorf("agent = %q %q user = %q", g.AgentName, g.AgentVersion, g.UserID)
			}
			if g.Mode != agento11y.GenerationModeSync || g.OperationName != "generateText" {
				t.Errorf("mode = %q op = %q", g.Mode, g.OperationName)
			}
			if g.Model != (agento11y.ModelRef{Provider: "anthropic", Name: "claude-sonnet-4-6"}) {
				t.Errorf("model = %+v", g.Model)
			}
			if g.Usage != (agento11y.TokenUsage{}) {
				t.Errorf("usage = %+v, want none: Cursor reports no compaction tokens", g.Usage)
			}
			if !g.StartedAt.Equal(at) || !g.CompletedAt.Equal(at) {
				t.Errorf("times = %v %v, want %v", g.StartedAt, g.CompletedAt, at)
			}
			if g.StopReason != "end_turn" {
				t.Errorf("stop reason = %q", g.StopReason)
			}
			if len(g.Input) != 0 || len(g.Output) != 0 {
				t.Errorf("input/output = %v %v, want empty: Cursor exposes no summary", g.Input, g.Output)
			}
			if !reflect.DeepEqual(g.ParentGenerationIDs, []string{"gen-1"}) {
				t.Errorf("parents = %v, want the last exported turn", g.ParentGenerationIDs)
			}
			if g.Tags[CallKindTag] != CallKindCompaction || g.Tags["entrypoint"] != AgentName || g.Tags["cwd"] != "/work/nordwind" {
				t.Errorf("tags = %v", g.Tags)
			}
			want := map[string]any{
				MetaCompactionReason:            tc.wantReason,
				MetaCompactionTokensBefore:      int64(182000),
				MetaCompactionContextUsage:      91.5,
				MetaCompactionContextWindowSize: int64(200000),
				MetaCompactionMessageCount:      int64(48),
				MetaCompactionMessagesToCompact: int64(40),
			}
			if !reflect.DeepEqual(g.Metadata, want) {
				t.Errorf("metadata = %v, want %v", g.Metadata, want)
			}
		})
	}
}

func TestMapCompaction_MetadataOnly(t *testing.T) {
	in := compactionInputs("auto")
	in.ContentCapture = agento11y.ContentCaptureModeMetadataOnly
	g := MapCompaction(in).Generation
	if len(g.Input) != 0 || len(g.Output) != 0 {
		t.Fatalf("input/output = %v %v", g.Input, g.Output)
	}
	if _, ok := g.Tags["cwd"]; ok {
		t.Errorf("cwd tag exported under metadata_only: %v", g.Tags)
	}
	if g.Metadata[MetaCompactionTokensBefore] != int64(182000) {
		t.Errorf("counts must stay under metadata_only: %v", g.Metadata)
	}
}

func TestCompactionID_Stable(t *testing.T) {
	a := MapCompaction(compactionInputs("auto")).Generation.ID
	b := MapCompaction(compactionInputs("auto")).Generation.ID
	if a != b {
		t.Fatalf("same payload gave ids %q and %q", a, b)
	}
	// A second compaction later in the same long turn shares its
	// generation_id, so the timestamp has to tell them apart.
	later := compactionInputs("auto")
	later.Timestamp = "2026-04-28T12:40:00Z"
	if c := MapCompaction(later).Generation.ID; c == a {
		t.Errorf("two compactions in one turn share id %q", c)
	}
	// The id never depends on the clock the hook ran at.
	rerun := compactionInputs("auto")
	rerun.Now = fixedTime.Add(time.Hour)
	if d := MapCompaction(rerun).Generation.ID; d != a {
		t.Errorf("id moved with Now: %q vs %q", d, a)
	}
}

func TestMapCompaction_ModelFallback(t *testing.T) {
	in := compactionInputs("auto")
	in.Model, in.Provider = "", ""
	g := MapCompaction(in).Generation
	if g.Model != (agento11y.ModelRef{Provider: "openai", Name: "gpt-5"}) {
		t.Errorf("model = %+v, want the last turn's", g.Model)
	}
	if g.Metadata[MetaCompactionModelSource] != "session" {
		t.Errorf("model_source = %v", g.Metadata[MetaCompactionModelSource])
	}

	in.Session = nil
	g = MapCompaction(in).Generation
	if g.Model.Name == "" || g.Model.Provider == "" {
		t.Errorf("model must never be empty: %+v", g.Model)
	}
	if g.Metadata[MetaCompactionModelSource] != "unavailable" {
		t.Errorf("model_source = %v", g.Metadata[MetaCompactionModelSource])
	}
	if len(g.ParentGenerationIDs) != 0 {
		t.Errorf("parents = %v without a saved session", g.ParentGenerationIDs)
	}
	// Without a session the payload's own workspace and email apply.
	in.WorkspaceRoots = []string{"/work/acme"}
	in.UserEmail = "robin@example.com"
	g = MapCompaction(in).Generation
	if g.Tags["cwd"] != "/work/acme" || g.UserID != "robin@example.com" || g.ConversationTitle != "conv-acme" {
		t.Errorf("payload fallback: tags=%v user=%q title=%q", g.Tags, g.UserID, g.ConversationTitle)
	}
}

func TestMapCompaction_SkipsCountsCursorDidNotSendAsWholeNumbers(t *testing.T) {
	in := compactionInputs("auto")
	in.ContextTokens = new(float64(1.5))
	in.MessageCount = nil
	g := MapCompaction(in).Generation
	if _, ok := g.Metadata[MetaCompactionTokensBefore]; ok {
		t.Errorf("fractional token count exported: %v", g.Metadata)
	}
	if _, ok := g.Metadata[MetaCompactionMessageCount]; ok {
		t.Errorf("missing message count exported: %v", g.Metadata)
	}
}

func TestMapFragment_ParentGenerationIDs(t *testing.T) {
	frag := basicFragment(t)
	frag.ParentGenerationIDs = []string{"compaction-1"}
	in := Inputs{Fragment: frag, Now: fixedTime}
	m := MapFragment(in)
	if !reflect.DeepEqual(m.Generation.ParentGenerationIDs, []string{"compaction-1"}) ||
		!reflect.DeepEqual(m.Start.ParentGenerationIDs, []string{"compaction-1"}) {
		t.Fatalf("parents = %v / %v", m.Generation.ParentGenerationIDs, m.Start.ParentGenerationIDs)
	}
	frag.ParentGenerationIDs = nil
	if m := MapFragment(in); m.Generation.ParentGenerationIDs != nil {
		t.Errorf("parents = %v, want none", m.Generation.ParentGenerationIDs)
	}
}
