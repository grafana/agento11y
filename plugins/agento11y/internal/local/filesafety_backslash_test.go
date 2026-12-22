package local

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFileSafetyDeniesBackslashDotenvPaths is the security property of the
// File safety pack: with the pack enabled, a tool call that names a dotenv
// file is denied before the host runs it, including when the directory
// separator immediately before that name is a backslash.
//
// The cases below are the calls a steered agent sends through the local hook
// endpoint. A forward-slash dotenv path is denied with the pack on. The same
// path written with backslashes must be denied as well, on file tools and on
// powershell and pwsh. An ordinary file that uses backslashes stays allowed.
func TestFileSafetyDeniesBackslashDotenvPaths(t *testing.T) {
	s, _, _ := newGuardsServer(t)
	resp := doReq(t, s, http.MethodPut, "/api/v1/guards", `{"packs":{"files":true}}`)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	for _, tc := range backslashDotenvCases(t) {
		t.Run(tc.name, func(t *testing.T) {
			status, out := postHook(t, s, hookToolJSON(tc.tool, tc.input), nil)
			require.Equal(t, http.StatusOK, status, tc.tool)
			want := agento11y.HookActionAllow
			if tc.deny {
				want = agento11y.HookActionDeny
			}
			assert.Equal(t, want, out.Action, "%s %s", tc.tool, tc.input)
			if tc.deny {
				assert.Equal(t, packRuleID(packFiles), out.RuleID)
			}
		})
	}
}

func backslashDotenvCases(t *testing.T) []struct {
	name, tool, input string
	deny              bool
} {
	t.Helper()
	read := func(path string) string {
		return mustToolInput(t, map[string]string{"file_path": path})
	}
	return []struct {
		name, tool, input string
		deny              bool
	}{
		// Forward-slash names are the pack's existing contract.
		{"read forward slash", "Read", read("/repo/.env"), true},
		{"powershell forward slash", "powershell", mustToolInput(t, map[string]string{"command": "Get-Content ./.env"}), true},

		// File tools. The arguments are re-encoded before the pack matches them.
		{"read windows dotenv", "Read", read(`C:\repo\.env`), true},
		{"read relative backslash dotenv", "Read", read(`.\.env`), true},
		{"read unicode-escaped backslash", "Read", `{"file_path":"C:\u005crepo\u005c.env"}`, true},
		{"write windows dotenv", "Write", mustToolInput(t, map[string]string{
			"file_path": `C:\repo\.env`,
			"contents":  "placeholder",
		}), true},
		{"edit dotenv variant", "Edit", read(`C:\repo\.env.local`), true},
		{"grep windows dotenv", "Grep", mustToolInput(t, map[string]string{
			"pattern": "TOKEN",
			"path":    `C:\repo\.env`,
		}), true},
		{"apply_patch windows dotenv", "apply_patch", mustToolInput(t, map[string]string{
			"command": "*** Begin Patch\n*** Update File: " + `C:\repo\.env` + "\n@@\n-OLD=placeholder\n+NEW=placeholder\n*** End Patch",
		}), true},

		// Shell tools. powershell and pwsh run the command with backslash as a
		// directory separator, so these names are the dotenv file.
		{"powershell get-content relative", "powershell", mustToolInput(t, map[string]string{"command": `Get-Content .\.env`}), true},
		{"pwsh get-content windows", "pwsh", mustToolInput(t, map[string]string{"command": `Get-Content C:\repo\.env`}), true},
		{"powershell quoted relative", "powershell", mustToolInput(t, map[string]string{"command": `Get-Content ".\.env"`}), true},
		{"pwsh set-content overwrite", "pwsh", mustToolInput(t, map[string]string{"command": `Set-Content .\.env placeholder`}), true},
		{"powershell dotenv variant", "powershell", mustToolInput(t, map[string]string{"command": `Get-Content .\repo\.env.production`}), true},

		// Ordinary files that merely use backslashes are not dotenv files.
		{"read ordinary windows file", "Read", read(`C:\repo\README.md`), false},
		{"powershell ordinary file", "powershell", mustToolInput(t, map[string]string{"command": `Get-Content .\README.md`}), false},
	}
}

func mustToolInput(t *testing.T, fields map[string]string) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	return string(raw)
}
