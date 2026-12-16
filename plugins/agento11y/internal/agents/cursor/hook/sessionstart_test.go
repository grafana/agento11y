package hook

import (
	"bytes"
	"log"
	"os"
	"testing"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/fragment"
)

func TestSessionStart_PreservesConversationTitle(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)

	if err := fragment.SaveSession(fragment.Session{
		ConversationID:    "conv",
		ConversationTitle: "list go files",
		StartedAt:         "2026-04-28T12:00:00Z",
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	SessionStart(Payload{
		HookEventName:  "sessionStart",
		ConversationID: "conv",
		WorkspaceRoots: []string{"/repo"},
		UserEmail:      "dev@example.com",
		CursorVersion:  "2.0",
		Timestamp:      "2026-04-28T12:01:00Z",
	}, logger)

	got := fragment.LoadSession("conv", logger)
	if got == nil {
		t.Fatal("expected session")
	}
	if got.ConversationTitle != "list go files" {
		t.Errorf("ConversationTitle = %q; want list go files", got.ConversationTitle)
	}
	if got.UserEmail != "dev@example.com" {
		t.Errorf("UserEmail = %q; want the sessionStart payload", got.UserEmail)
	}
	if len(got.WorkspaceRoots) != 1 || got.WorkspaceRoots[0] != "/repo" {
		t.Errorf("WorkspaceRoots = %v; want [/repo]", got.WorkspaceRoots)
	}
}

// TestMain keeps every test off the developer's own app state.
func TestMain(m *testing.M) {
	accountEmail = func() string { return "" }
	os.Exit(m.Run())
}

func stubAccountEmail(t *testing.T, email string) {
	t.Helper()
	prev := accountEmail
	accountEmail = func() string { return email }
	t.Cleanup(func() { accountEmail = prev })
}

func TestSessionStart_HeadlessPayloadUsesSignedInAccount(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stubAccountEmail(t, "seat@example.com")
	logger := log.New(&bytes.Buffer{}, "", 0)

	SessionStart(Payload{
		HookEventName:  "sessionStart",
		ConversationID: "conv",
		CursorVersion:  "headless",
	}, logger)

	got := fragment.LoadSession("conv", logger)
	if got == nil {
		t.Fatal("expected session")
	}
	if got.UserEmail != "seat@example.com" {
		t.Errorf("UserEmail = %q; want the signed-in account", got.UserEmail)
	}
}

func TestSessionStart_PayloadEmailWinsOverSignedInAccount(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	stubAccountEmail(t, "seat@example.com")
	logger := log.New(&bytes.Buffer{}, "", 0)

	SessionStart(Payload{
		HookEventName:  "sessionStart",
		ConversationID: "conv",
		UserEmail:      " dev@example.com ",
	}, logger)

	got := fragment.LoadSession("conv", logger)
	if got == nil {
		t.Fatal("expected session")
	}
	if got.UserEmail != "dev@example.com" {
		t.Errorf("UserEmail = %q; want the payload email", got.UserEmail)
	}
}

func TestSessionStart_FailedAccountLookupKeepsSavedEmail(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	logger := log.New(&bytes.Buffer{}, "", 0)

	if err := fragment.SaveSession(fragment.Session{
		ConversationID: "conv",
		UserEmail:      "seat@example.com",
	}); err != nil {
		t.Fatalf("SaveSession: %v", err)
	}

	SessionStart(Payload{
		HookEventName:  "sessionStart",
		ConversationID: "conv",
		CursorVersion:  "headless",
	}, logger)

	got := fragment.LoadSession("conv", logger)
	if got == nil {
		t.Fatal("expected session")
	}
	if got.UserEmail != "seat@example.com" {
		t.Errorf("UserEmail = %q; want the email beforeSubmit saved", got.UserEmail)
	}
}
