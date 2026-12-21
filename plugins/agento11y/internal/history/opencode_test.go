package history

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/opencode/sessiondb"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/opencode/sessiondb/sessiondbtest"
)

func TestOpenCodeRootsAndMatch(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	t.Setenv("HOME", t.TempDir())
	dataDir := filepath.Join(dataHome, "opencode")
	if err := os.MkdirAll(filepath.Join(dataDir, "custom"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"opencode.db", "opencode-beta.db", "opencode-local.db", "notes.db"} {
		if err := os.WriteFile(filepath.Join(dataDir, name), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("OPENCODE_DB", filepath.Join("custom", "history.sqlite"))

	imp := &opencodeImporter{}
	got := imp.Roots()
	want := []string{
		filepath.Join(dataDir, "custom", "history.sqlite"),
		filepath.Join(dataDir, "opencode-beta.db"),
		filepath.Join(dataDir, "opencode-local.db"),
		filepath.Join(dataDir, "opencode.db"),
	}
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("Roots = %v, want %v", got, want)
	}

	tests := []struct {
		path string
		want bool
	}{
		{path: filepath.Join(dataDir, "opencode.db"), want: true},
		{path: filepath.Join(dataDir, "opencode-nightly.db"), want: true},
		{path: filepath.Join(dataDir, "opencode.db-wal"), want: false},
		{path: filepath.Join(dataDir, "opencode.db-shm"), want: false},
		{path: filepath.Join(dataDir, "notes.db"), want: false},
		{path: filepath.Join(dataDir, "custom", "history.sqlite"), want: true},
	}
	for _, tc := range tests {
		if got := imp.Match(tc.path); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestOpenCodeRootsWithoutDataDir(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	absolutePath := filepath.Join(t.TempDir(), "history.sqlite")

	tests := []struct {
		name     string
		override string
		want     []string
	}{
		{name: "absolute override", override: absolutePath, want: []string{absolutePath}},
		{name: "relative override", override: "history.sqlite"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("OPENCODE_DB", tt.override)
			if got := (&opencodeImporter{}).Roots(); !slices.Equal(got, tt.want) {
				t.Fatalf("Roots() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestOpenCodePreviewUsesTheContainerPath(t *testing.T) {
	db := sessiondbtest.New(t)
	now := time.Date(2026, 8, 7, 12, 0, 0, 0, time.UTC)
	db.AddSession("normal", "", "Useful title ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij", "/work/normal", now.Add(-2*time.Hour).UnixMilli(), now.Add(-time.Hour).UnixMilli())
	db.AddSession("placeholder", "", "New session - 2026-08-07T08:54:44.300Z", "/work/placeholder", now.Add(-3*time.Hour).UnixMilli(), now.Add(-2*time.Hour).UnixMilli())
	db.AddSession("abandoned", "", "Abandoned", "/work/abandoned", now.Add(-4*time.Hour).UnixMilli(), now.Add(-3*time.Hour).UnixMilli())
	db.AddSession("empty", "", "Empty", "/work/empty", now.Add(-5*time.Hour).UnixMilli(), now.Add(-4*time.Hour).UnixMilli())
	db.AddMessage("normal-user", "normal", 1, 2, `{"role":"user","time":{"created":1}}`)
	db.AddMessage("normal-assistant", "normal", 2, 3, `{"role":"assistant","time":{"created":2,"completed":3},"modelID":"model","providerID":"provider"}`)
	db.AddPart("normal-text", "normal-assistant", "normal", 1, 2, `{"type":"text","text":"preview-secret"}`)
	db.AddMessage("placeholder-user", "placeholder", 1, 2, `{"role":"user","time":{"created":1}}`)
	db.AddMessage("placeholder-assistant", "placeholder", 2, 3, `{"role":"assistant","time":{"created":2,"completed":3},"modelID":"model","providerID":"provider"}`)
	db.AddMessage("abandoned-user", "abandoned", 1, 2, `{"role":"user","time":{"created":1}}`)

	imp := &opencodeImporter{roots: []string{db.Path}}
	if _, ok, err := imp.Preview(context.Background(), db.Path); err != nil || ok {
		t.Fatalf("Preview = (_, %v, %v), want unused", ok, err)
	}
	got, err := Discover(context.Background(), AgentOpenCode, imp, DiscoverOptions{
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got.Sessions) != 2 {
		t.Fatalf("Discover returned %d sessions, want 2", len(got.Sessions))
	}
	byID := map[string]SessionPreview{}
	for _, sess := range got.Sessions {
		byID[sess.SessionID] = sess
		rendered := fmt.Sprintf("%+v", sess)
		if strings.Contains(rendered, "preview-secret") || strings.Contains(rendered, "Useful title") {
			t.Fatal("preview contains session content")
		}
	}
	normal := byID["normal"]
	if normal.Title != "normal" || normal.Workspace != "/work/normal" || normal.TurnCount != 1 {
		t.Fatalf("normal preview = %+v", normal)
	}
	if normal.SourcePath != db.Path || normal.StartedAt.UnixMilli() != now.Add(-2*time.Hour).UnixMilli() {
		t.Fatalf("normal preview identity = %+v", normal)
	}
	if byID["placeholder"].Title != "placeholder" {
		t.Fatalf("placeholder title = %q", byID["placeholder"].Title)
	}
	if turns := collectTurns(t, imp, normal); len(turns) != 1 || turns[0].Gen.ConversationTitle != "Useful title ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghij" {
		t.Fatalf("selected normal title = %+v", turns)
	}
	if turns := collectTurns(t, imp, byID["placeholder"]); len(turns) != 1 || turns[0].Gen.ConversationTitle != "" {
		t.Fatalf("selected placeholder title = %+v", turns)
	}
	exporter := &recordingExporter{}
	if _, err := RunImport(context.Background(), ImportOptions{
		Agent: AgentOpenCode, Importer: imp, Sessions: []SessionPreview{normal},
		Exporter: exporter, Ledger: testLedger(t),
	}); err != nil {
		t.Fatalf("RunImport: %v", err)
	}
	if len(exporter.got) != 1 || exporter.got[0].Gen.ConversationTitle != "Useful title [REDACTED:github-pat]" {
		t.Fatalf("exported normal title = %+v", exporter.got)
	}
	if _, ok := byID["abandoned"]; ok {
		t.Fatal("session with no importable turns was previewed")
	}
	if _, ok := byID["empty"]; ok {
		t.Fatal("session with no messages was previewed")
	}
}

func TestOpenCodeRunImportReportsTitleTruncation(t *testing.T) {
	db := sessiondbtest.New(t)
	title := strings.Repeat("x", DefaultMaxFieldBytes+1)
	db.AddSession("session", "", title, "/work", 1, 2)
	db.AddMessage("assistant", "session", 1, 2, `{"role":"assistant","time":{"created":1,"completed":2}}`)
	imp := &opencodeImporter{}
	previews, err := imp.Previews(context.Background(), db.Path)
	if err != nil || len(previews) != 1 {
		t.Fatalf("Previews = (%+v, %v)", previews, err)
	}

	exporter := &recordingExporter{}
	_, err = RunImport(context.Background(), ImportOptions{
		Agent: AgentOpenCode, Importer: imp, Sessions: previews,
		Exporter: exporter, Ledger: testLedger(t),
	})
	if err != nil {
		t.Fatalf("RunImport: %v", err)
	}
	if len(exporter.got) != 1 {
		t.Fatalf("exported = %+v", exporter.got)
	}
	got := exporter.got[0]
	if len(got.Gen.ConversationTitle) != DefaultMaxFieldBytes || !got.Quality.Truncated {
		t.Fatalf("exported title bytes=%d quality=%+v", len(got.Gen.ConversationTitle), got.Quality)
	}
}

func TestOpenCodePreviewWarnsOnMalformedMessage(t *testing.T) {
	db := sessiondbtest.New(t)
	db.AddSession("session", "", "Session", "/work", 1, 2)
	db.AddMessage("bad-message", "session", 1, 2, `{`)

	got, err := Discover(context.Background(), AgentOpenCode, &opencodeImporter{roots: []string{db.Path}}, DiscoverOptions{})
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(got.Sessions) != 0 || len(got.Warnings) != 1 {
		t.Fatalf("Discover = %+v, want one warning and no sessions", got)
	}
	if !strings.Contains(got.Warnings[0], "bad-message") || !strings.Contains(got.Warnings[0], db.Path) {
		t.Fatalf("warning = %q", got.Warnings[0])
	}
}

func TestOpenCodeSchemaSelectionAndStalePreviews(t *testing.T) {
	tests := []struct {
		name   string
		opts   []sessiondbtest.Option
		v1Rows bool
		v2Rows bool
		marker string
		// reason is empty when the database is importable.
		reason string
	}{
		{name: "v1", v1Rows: true},
		{
			name:   "v1 with v1.18.29 session_message",
			opts:   []sessiondbtest.Option{sessiondbtest.WithSessionMessage()},
			v1Rows: true,
		},
		{
			name:   "v2",
			opts:   []sessiondbtest.Option{sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2()},
			v2Rows: true,
		},
		{
			name:   "completed mixed v1 and v2",
			opts:   []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			v1Rows: true,
			v2Rows: true,
			marker: `{"phase":"completed"}`,
		},
		{
			name:   "unverified mixed v1 and v2",
			opts:   []sessiondbtest.Option{sessiondbtest.WithSessionV2()},
			v1Rows: true,
			v2Rows: true,
			reason: "legacy session rows require a completed v1-v2 migration",
		},
		{
			name:   "migration in progress",
			opts:   []sessiondbtest.Option{sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState()},
			v2Rows: true,
			marker: `{"phase":"sessions","cursor":"secret"}`,
			reason: "v1-v2 migration is in progress",
		},
		{
			name:   "v1 table missing a column",
			opts:   []sessiondbtest.Option{sessiondbtest.WithoutColumn("part", "data")},
			v1Rows: true,
			reason: "table part is missing column data",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db := sessiondbtest.New(t, tt.opts...)
			if tt.v1Rows {
				db.AddSession("legacy", "", "secret v1 title", "/work/secret-v1", 1, 2)
				db.AddMessage("legacy-assistant", "legacy", 1, 2, `{"role":"assistant","time":{"created":1,"completed":2}}`)
			}
			if tt.v2Rows {
				db.AddSessionV2("current", "secret v2 title", "/work/secret-v2", 3, 4)
				db.AddV2Message("current-assistant", "current", "assistant", 9, 3, 4, `{"time":{"created":3,"completed":4}}`)
			}
			if tt.marker != "" {
				db.SetMigrationState(tt.marker)
			}
			imp := &opencodeImporter{roots: []string{db.Path}}
			schemaErr := "sessiondb: unsupported OpenCode database schema in " + db.Path + ": " + tt.reason +
				"; no sessions were read from this database"

			plan, err := BuildPlan(context.Background(), PlanOptions{Agent: AgentOpenCode, Importer: imp})
			if err != nil {
				t.Fatalf("BuildPlan: %v", err)
			}
			var wantWarnings []string
			wantSessions := 1
			if tt.reason != "" {
				wantWarnings = []string{"read " + db.Path + ": " + schemaErr}
				wantSessions = 0
			}
			if len(plan.Sessions) != wantSessions || !slices.Equal(plan.Warnings, wantWarnings) {
				t.Fatalf("plan sessions = %+v, warnings = %q; want %d sessions, warnings %q", plan.Sessions, plan.Warnings, wantSessions, wantWarnings)
			}

			if tt.v2Rows && tt.reason == "" && plan.Sessions[0].SessionID != "current" {
				t.Fatal("v2 discovery restored legacy rows")
			}
			stale := SessionPreview{Agent: AgentOpenCode, SessionID: "legacy", SourcePath: db.Path}
			exporter := &recordingExporter{}
			result, err := RunImport(context.Background(), ImportOptions{
				Agent: AgentOpenCode, Importer: imp, Sessions: []SessionPreview{stale},
				Exporter: exporter, Ledger: testLedger(t),
			})
			if err != nil {
				t.Fatalf("RunImport: %v", err)
			}
			if tt.reason == "" && !tt.v2Rows {
				if result.Imported != 1 || len(exporter.got) != 1 {
					t.Fatalf("RunImport = %+v, exported %d turns; want 1", result, len(exporter.got))
				}
				return
			}
			if len(exporter.got) != 0 || result.Imported != 0 || result.Failed != 1 {
				t.Fatalf("RunImport = %+v, exported %d turns; want none", result, len(exporter.got))
			}
			if tt.reason == "" {
				schemaErr = "sessiondb: select session legacy from " + db.Path + ": session no longer exists"
			}
			if want := []string{"session legacy: " + schemaErr}; !slices.Equal(result.Warnings, want) {
				t.Fatalf("RunImport warnings = %q, want %q", result.Warnings, want)
			}
			if strings.Contains(fmt.Sprint(plan.Warnings, result.Warnings), "secret") {
				t.Fatal("warning contains session content")
			}
		})
	}
}

func TestOpenCodeV2ClaimActivityAndSelectedSourceChanges(t *testing.T) {
	for _, change := range []string{"claim", "delete", "migration", "schema", "unavailable"} {
		t.Run(change, func(t *testing.T) {
			db := sessiondbtest.New(t, sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2(), sessiondbtest.WithMigrationState())
			db.AddSessionV2("session", "secret-title", "/work", 1, 2)
			db.AddV2Message("assistant", "session", "assistant", 2, 1, 2, `{"time":{"created":1,"completed":2},"content":[{"type":"text","text":"secret-output"}]}`)
			imp := &opencodeImporter{roots: []string{db.Path}}
			claim := int64(1)
			db.SetV2Claim("session", &claim)
			discovery, err := Discover(context.Background(), AgentOpenCode, imp, DiscoverOptions{})
			if err != nil || len(discovery.Sessions) != 1 || !discovery.Sessions[0].Active {
				t.Fatalf("claimed discovery = %+v, %v", discovery, err)
			}
			plan, err := BuildPlan(context.Background(), PlanOptions{Agent: AgentOpenCode, Importer: imp, Filter: NewFilter()})
			if err != nil || len(plan.Sessions) != 0 || len(plan.Skipped) != 1 {
				t.Fatalf("claimed plan = %+v, %v", plan, err)
			}
			db.SetV2Claim("session", nil)
			plan, err = BuildPlan(context.Background(), PlanOptions{Agent: AgentOpenCode, Importer: imp})
			if err != nil || len(plan.Sessions) != 1 {
				t.Fatalf("released plan = %+v, %v", plan, err)
			}
			switch change {
			case "claim":
				db.SetV2Claim("session", &claim)
			case "delete":
				_, err = db.DB.Exec(`delete from session_v2`)
			case "migration":
				db.SetMigrationState(`{"phase":"sessions","cursor":"secret-cursor"}`)
			case "schema":
				_, err = db.DB.Exec(`alter table session_message rename column seq to unused`)
			case "unavailable":
				if err = db.DB.Close(); err == nil {
					err = os.Remove(db.Path)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			exporter := &recordingExporter{}
			result, err := RunImport(context.Background(), ImportOptions{Agent: AgentOpenCode, Importer: imp, Sessions: plan.Sessions, Exporter: exporter, Ledger: testLedger(t)})
			if err != nil || result.Imported != 0 || result.Failed != 1 || len(exporter.got) != 0 || len(result.Warnings) != 1 {
				t.Fatalf("changed source = %+v, %v, exports=%d", result, err, len(exporter.got))
			}
			if strings.Contains(result.Warnings[0], "secret") || !strings.Contains(result.Warnings[0], db.Path) {
				t.Fatalf("warning = %q", result.Warnings[0])
			}
		})
	}
}

func TestOpenCodeV2PartImport(t *testing.T) {
	const first = `{"type":"text","text":"` + openCodeV2ExportSecret + `"}`
	const second = `{"type":"text","text":"second"}`
	atLimit := second + strings.Repeat(" ", sessiondb.MaxPayloadBytes-len(openCodeV2CompletedForTest)-len(first)-len(second))
	for _, tc := range []struct{ name, data, reason string }{
		{"exact limit", atLimit, ""},
		{"malformed", `{"type":"text","text":"` + openCodeV2ExportSecret + `",`, "invalid part JSON projection"},
		{"missing type", `{"text":"` + openCodeV2ExportSecret + `"}`, "invalid part JSON projection"},
		{"null", `null`, "invalid part JSON projection"},
		{"missing text", `{"type":"text"}`, "invalid part JSON projection"},
		{"null reasoning", `{"type":"reasoning","text":null}`, "invalid part JSON projection"},
		{"null tool state", `{"type":"tool","id":"call","name":"read","state":null}`, "invalid part JSON projection"},
		{"missing tool status", `{"type":"tool","id":"call","name":"read","state":{"input":{}}}`, "invalid part JSON projection"},
		{"missing tool id", `{"type":"tool","name":"read","state":{"status":"running","input":{}}}`, "invalid part JSON projection"},
		{"null tool name", `{"type":"tool","id":"call","name":null,"state":{"status":"running","input":{}}}`, "invalid part JSON projection"},
		{"null tool input", `{"type":"tool","id":"call","name":"read","state":{"status":"running","input":null}}`, "invalid part JSON projection"},
		{"combined overflow", atLimit + " ", "limit is"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sessiondbtest.New(t, sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2(), sessiondbtest.WithSessionPart())
			db.AddSessionV2("session", "title", "/work", 1, 2)
			db.AddV2Message("reply", "session", "assistant", 0, 1, 2, openCodeV2CompletedForTest)
			db.AddV2Part("reply", "session", 0, 2, first)
			db.AddV2Part("reply", "session", 1, 3, tc.data)
			db.AddV2Message("later", "session", "assistant", 1, 1, 2, openCodeV2CompletedForTest)
			db.AddSessionV2("good", "title", "/work", 1, 2)
			db.AddV2Message("ok", "good", "assistant", 0, 1, 2, openCodeV2CompletedForTest)
			imp := &opencodeImporter{}
			sessions, err := imp.Previews(context.Background(), db.Path)
			if err != nil || len(sessions) != 2 {
				t.Fatalf("previews = %+v, %v", sessions, err)
			}
			exporter := &recordingExporter{}
			opts := ImportOptions{Agent: AgentOpenCode, Importer: imp, Sessions: sessions, Exporter: exporter, Ledger: testLedger(t)}
			result, err := RunImport(context.Background(), opts)
			if tc.reason == "" {
				if err != nil || result.Imported != 3 || len(result.Warnings) != 0 || !slices.Equal(exporter.turnIDs(), []string{"reply", "later", "ok"}) {
					t.Fatalf("import = %+v, %v, exported %v", result, err, exporter.turnIDs())
				}
				out := exporter.got[0].Gen.Output
				if len(out) != 3 || out[0].Parts[0].Text != "[REDACTED:github-pat]" || out[1].Parts[0].Text != "second" || out[2].Parts[0].Text != "copied prefix" {
					t.Fatalf("boundary output = %+v", out)
				}
				return
			}
			if err != nil || result.Imported != 1 || result.Failed != 1 || !slices.Equal(exporter.turnIDs(), []string{"ok"}) || len(result.Warnings) != 1 {
				t.Fatalf("import = %+v, %v, exported %v", result, err, exporter.turnIDs())
			}
			warning := result.Warnings[0]
			if !strings.Contains(warning, "message reply") || !strings.Contains(warning, tc.reason) || strings.Contains(warning, openCodeV2ExportSecret) || strings.Contains(warning, "copied prefix") {
				t.Fatalf("unexpected part warning: %q", warning)
			}
			if _, err := db.DB.Exec(`update session_part set data = ? where message_id = 'reply' and ordinal = 1`, second); err != nil {
				t.Fatal(err)
			}
			result, err = RunImport(context.Background(), opts)
			if err != nil || result.Imported != 2 || result.Skipped != 1 || !slices.Equal(exporter.turnIDs(), []string{"ok", "reply", "later"}) {
				t.Fatalf("retry after repair = %+v, %v, exported %v", result, err, exporter.turnIDs())
			}
		})
	}
}

func TestOpenCodeCollisionsKeepChildrenWithTheirRoot(t *testing.T) {
	tests := []struct {
		name      string
		roots     [2]string
		rootTurns bool
		v2        bool
	}{
		{name: "v2 same root and child ids", roots: [2]string{"root", "root"}, rootTurns: true, v2: true},
		{name: "v2 same child id under different roots", roots: [2]string{"root-a", "root-b"}, rootTurns: true, v2: true},
		{name: "v2 same omitted root id", roots: [2]string{"root", "root"}, v2: true},
		{name: "same root and child ids", roots: [2]string{"root", "root"}, rootTurns: true},
		{name: "same child id under different roots", roots: [2]string{"root-a", "root-b"}, rootTurns: true},
		{name: "same omitted root id", roots: [2]string{"root", "root"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			imp := &opencodeImporter{}
			rootsByPath := map[string]string{}
			var sessions []SessionPreview
			for i, rootID := range tt.roots {
				var opts []sessiondbtest.Option
				if tt.v2 {
					opts = []sessiondbtest.Option{sessiondbtest.WithoutV1(), sessiondbtest.WithSessionV2()}
				}
				db := sessiondbtest.New(t, opts...)
				if tt.v2 {
					db.AddSessionV2(rootID, "Root", "/work", 1, 10)
					db.AddSessionV2("child", "Child", "/work", 2, 11)
					db.SetV2Lineage("child", rootID, "")
					if tt.rootTurns {
						db.AddV2Message("root-assistant", rootID, "assistant", 2, 3, 4, `{"time":{"created":3,"completed":4}}`)
					}
					db.AddV2Message("child-assistant", "child", "assistant", 4, 5, 6, `{"time":{"created":5,"completed":6}}`)
				} else {
					db.AddSession(rootID, "", "Root", "/work", 1, 10)
					db.AddSession("child", rootID, "Child", "/work", 2, 11)
					if tt.rootTurns {
						db.AddMessage("root-assistant", rootID, 3, 4, `{"role":"assistant","time":{"created":3,"completed":4}}`)
					}
					db.AddMessage("child-assistant", "child", 5, 6, `{"role":"assistant","time":{"created":5,"completed":6}}`)
				}
				previews, err := imp.Previews(context.Background(), db.Path)
				if err != nil {
					t.Fatalf("database %d previews: %v", i, err)
				}
				rootsByPath[db.Path] = rootID
				sessions = append(sessions, previews...)
			}

			exporter := &recordingExporter{}
			_, err := RunImport(context.Background(), ImportOptions{
				Agent:      AgentOpenCode,
				Importer:   imp,
				Sessions:   sessions,
				Collisions: DetectCollisions(sessions),
				Exporter:   exporter,
				Ledger:     testLedger(t),
			})
			if err != nil {
				t.Fatalf("RunImport: %v", err)
			}
			conversations := map[string]map[string]string{}
			for _, gen := range exporter.got {
				bySession := conversations[gen.Source.SourcePath]
				if bySession == nil {
					bySession = map[string]string{}
					conversations[gen.Source.SourcePath] = bySession
				}
				bySession[gen.Source.SessionID] = gen.Gen.ConversationID
			}
			if len(conversations) != 2 {
				t.Fatalf("conversations by source = %v", conversations)
			}
			var rootIDs []string
			for path, bySession := range conversations {
				rootID := rootsByPath[path]
				childConversation := bySession["child"]
				if childConversation == "" {
					t.Fatalf("source %s conversations = %v", path, bySession)
				}
				if rootConversation := bySession[rootID]; rootConversation != "" && rootConversation != childConversation {
					t.Fatalf("source %s conversations = %v", path, bySession)
				}
				rootIDs = append(rootIDs, childConversation)
			}
			if rootIDs[0] == rootIDs[1] {
				t.Fatalf("databases shared conversation %q", rootIDs[0])
			}
		})
	}
}

func TestOpenCodeTurnsReportsMissingSelectedSession(t *testing.T) {
	db := sessiondbtest.New(t)
	sess := SessionPreview{Agent: AgentOpenCode, SessionID: "deleted", SourcePath: db.Path}
	for _, err := range (&opencodeImporter{}).Turns(context.Background(), sess) {
		if err == nil || !strings.Contains(err.Error(), "no longer exists") {
			t.Fatalf("Turns error = %v", err)
		}
		return
	}
	t.Fatal("Turns returned no error")
}

func TestOpenCodeTurnsYieldOnlyTerminalAssistantMessages(t *testing.T) {
	db := sessiondbtest.New(t)
	db.AddSession("session", "", "Session", "/work", 1, 10)
	db.AddMessage("user", "session", 1, 2, `{"role":"user","time":{"created":1}}`)
	db.AddMessage("incomplete", "session", 2, 3, `{"role":"assistant","time":{"created":2},"modelID":"model","providerID":"provider"}`)
	db.AddPart("incomplete-text", "incomplete", "session", 1, 2, `{"type":"text","text":"unfinished"}`)
	db.AddMessage("complete", "session", 3, 4, `{"role":"assistant","time":{"created":3,"completed":4},"modelID":"model","providerID":"provider"}`)
	db.AddMessage("error", "session", 5, 6, `{"role":"assistant","time":{"created":5},"modelID":"model","providerID":"provider","error":{"name":"UnknownError","data":{}}}`)

	imp := &opencodeImporter{}
	sess := SessionPreview{Agent: AgentOpenCode, SessionID: "session", SourcePath: db.Path}
	var got []HistoricalGeneration
	for gen, err := range imp.Turns(context.Background(), sess) {
		if err != nil {
			t.Fatalf("Turns: %v", err)
		}
		got = append(got, gen)
	}
	if len(got) != 2 {
		t.Fatalf("Turns returned %d generations, want 2", len(got))
	}
	if got[0].Source.TurnID != "complete" || got[1].Source.TurnID != "error" {
		t.Fatalf("turn IDs = [%s %s]", got[0].Source.TurnID, got[1].Source.TurnID)
	}
	if got[0].Source.GenerationID() == got[1].Source.GenerationID() {
		t.Fatal("two turns received the same generation ID")
	}

	var again []string
	for gen, err := range imp.Turns(context.Background(), sess) {
		if err != nil {
			t.Fatalf("second Turns: %v", err)
		}
		again = append(again, gen.Source.GenerationID())
	}
	if fmt.Sprint(again) != fmt.Sprint([]string{got[0].Source.GenerationID(), got[1].Source.GenerationID()}) {
		t.Fatalf("second IDs = %v", again)
	}

	if _, err := db.DB.Exec(`update message set data = ? where id = 'incomplete'`,
		`{"role":"assistant","time":{"created":2,"completed":6},"modelID":"model","providerID":"provider"}`); err != nil {
		t.Fatalf("complete earlier message: %v", err)
	}
	for gen, err := range imp.Turns(context.Background(), sess) {
		if err != nil {
			t.Fatalf("Turns after completion: %v", err)
		}
		if gen.Source.TurnID == "complete" && gen.Source.GenerationID() != got[0].Source.GenerationID() {
			t.Fatalf("later completion changed complete generation ID from %s to %s", got[0].Source.GenerationID(), gen.Source.GenerationID())
		}
	}

	if _, err := db.DB.Exec(`delete from message where id = 'incomplete'`); err != nil {
		t.Fatalf("delete earlier message: %v", err)
	}
	for gen, err := range imp.Turns(context.Background(), sess) {
		if err != nil {
			t.Fatalf("Turns after deletion: %v", err)
		}
		if gen.Source.TurnID == "complete" && gen.Source.GenerationID() != got[0].Source.GenerationID() {
			t.Fatalf("earlier deletion changed complete generation ID from %s to %s", got[0].Source.GenerationID(), gen.Source.GenerationID())
		}
	}
}
