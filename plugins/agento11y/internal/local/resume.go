package local

import (
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	resumeReady       = "ready"
	resumeUnavailable = "unavailable"

	resumeUnsupportedID        = "unsupported_id"
	resumeMissingWorkspace     = "missing_workspace"
	resumeInvalidWorkspace     = "invalid_workspace"
	resumeConflictingWorkspace = "conflicting_workspace"
	resumeAmbiguousAgent       = "ambiguous_agent"
	resumeMissingRoot          = "missing_root"
)

// resumeHosts are the agent names whose native session IDs the viewer can
// hand to a resume command.
var resumeHosts = map[string]bool{
	"claude-code":  true,
	"pi":           true,
	"codex":        true,
	"opencode":     true,
	"copilot":      true,
	"mistral-vibe": true,
	"agy":          true,
	"kiro":         true,
}

// resumeCLISurfaces names the tag and value that mark a record as written
// by the host's CLI. These hosts also run inside IDEs or desktop apps whose
// sessions the CLI command cannot open.
var resumeCLISurfaces = map[string]struct{ tag, value string }{
	"copilot": {"hook.surface", "copilot-cli"},
	"agy":     {"agy.surface", "cli"},
}

// ResumeInfo tells the viewer which native session to resume and from which
// directory. It is a best-effort target: nothing checks that the native
// session still exists on this machine.
type ResumeInfo struct {
	Status    string `json:"status"`
	Agent     string `json:"agent,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// resumeScan collects agent and directory evidence from one conversation's
// generations. The result does not depend on record order.
type resumeScan struct {
	rootHosts  map[string]struct{}
	childHosts map[string]struct{}
	cwds       map[string]struct{}
	// nonCLIRoot is set when a root record of a host in resumeCLISurfaces
	// does not name the CLI surface. Picking a client by record order
	// would guess.
	nonCLIRoot bool
}

func newResumeScan() *resumeScan {
	return &resumeScan{
		rootHosts:  map[string]struct{}{},
		childHosts: map[string]struct{}{},
		cwds:       map[string]struct{}{},
	}
}

func (r *resumeScan) add(gen storedGeneration) {
	if gen.AgentName == "" {
		return
	}
	host, _, _ := strings.Cut(gen.AgentName, "/")
	// OpenCode appends the mode, and one session can switch from plan to
	// build.
	if strings.HasPrefix(host, "opencode:") {
		host = "opencode"
	}
	// Vibe names its children like the root and marks them with session-link
	// tags instead.
	if gen.isChild() ||
		gen.Tags["vibe.parent_session_id"] != "" || gen.Tags["vibe.child_session_id"] != "" {
		r.childHosts[host] = struct{}{}
		return
	}
	r.rootHosts[host] = struct{}{}
	if surface, ok := resumeCLISurfaces[host]; ok && gen.Tags[surface.tag] != surface.value {
		r.nonCLIRoot = true
	}
	if cwd := gen.Tags["cwd"]; cwd != "" {
		r.cwds[cwd] = struct{}{}
	}
}

// isChild reports a subagent run. A Claude sidechain without attribution
// keeps the bare agent name, so the subagent tag is the only sign that it is
// a child.
func (g storedGeneration) isChild() bool {
	return strings.Contains(g.AgentName, "/") || g.Tags["subagent"] == "true"
}

// result returns nil when no supported host recorded the conversation, or
// when a Copilot or Antigravity root record did not come from the CLI.
// conversationID is the native session ID for every host: generation IDs,
// child session IDs, and fork parents are never substitutes.
func (r *resumeScan) result(conversationID string) *ResumeInfo {
	if r.nonCLIRoot || (!anyResumeHost(r.rootHosts) && !anyResumeHost(r.childHosts)) {
		return nil
	}
	unavailable := func(reason string) *ResumeInfo {
		return &ResumeInfo{Status: resumeUnavailable, Reason: reason}
	}
	if len(r.rootHosts) == 0 {
		return unavailable(resumeMissingRoot)
	}
	host, ok := onlyKey(r.rootHosts)
	if !ok || !resumeHosts[host] {
		return unavailable(resumeAmbiguousAgent)
	}
	for child := range r.childHosts {
		if child != host {
			return unavailable(resumeAmbiguousAgent)
		}
	}
	if !resumeSessionID(host, conversationID) {
		return unavailable(resumeUnsupportedID)
	}
	if len(r.cwds) == 0 {
		return unavailable(resumeMissingWorkspace)
	}
	cwd, ok := enclosingWorkspace(r.cwds)
	if !ok {
		return unavailable(resumeConflictingWorkspace)
	}
	if !resumableWorkspace(cwd) {
		return unavailable(resumeInvalidWorkspace)
	}
	return &ResumeInfo{Status: resumeReady, Agent: host, SessionID: conversationID, CWD: cwd}
}

func anyResumeHost(hosts map[string]struct{}) bool {
	for host := range hosts {
		if resumeHosts[host] {
			return true
		}
	}
	return false
}

func onlyKey(set map[string]struct{}) (string, bool) {
	if len(set) != 1 {
		return "", false
	}
	for key := range set {
		return key, true
	}
	return "", false
}

// enclosingWorkspace returns the directory that contains every recorded one.
// Claude Code records the shell's directory on each line, so a session that
// cd'd into a subfolder records the folder it started in and the subfolder.
// Choosing by timestamp or file order instead would guess: imported
// timestamps are approximate.
func enclosingWorkspace(cwds map[string]struct{}) (string, bool) {
	var shortest string
	for cwd := range cwds {
		if shortest == "" || len(cwd) < len(shortest) {
			shortest = cwd
		}
	}
	prefix := shortest
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	for cwd := range cwds {
		if cwd != shortest && !strings.HasPrefix(cwd, prefix) {
			return "", false
		}
	}
	return shortest, true
}

// openCodeSessionID is the form OpenCode generates: "ses_", 12 hex digits of
// time and counter, then 14 random base62 characters
// (packages/schema/src/identifier.ts in OpenCode 3fd77ae).
var openCodeSessionID = regexp.MustCompile(`^ses_[0-9a-f]{12}[0-9A-Za-z]{14}$`)

// resumeSessionID accepts only the full ID form host generates, so a
// shortened ID, a name, or an import collision ID never reaches a command.
func resumeSessionID(host, id string) bool {
	if host == "opencode" {
		return openCodeSessionID.MatchString(id)
	}
	return uuidSessionID(id)
}

// uuidSessionID accepts only the hyphenated 36-character UUID form the other
// hosts generate. uuid.Parse alone also accepts braces, URNs, and the
// unhyphenated form, none of which the hosts look up.
func uuidSessionID(id string) bool {
	if len(id) != 36 || id[8] != '-' || id[13] != '-' || id[18] != '-' || id[23] != '-' {
		return false
	}
	_, err := uuid.Parse(id)
	return err == nil
}

// resumableWorkspace requires an absolute POSIX path that a single pasted
// line can carry unchanged.
func resumableWorkspace(cwd string) bool {
	if !utf8.ValidString(cwd) || !path.IsAbs(cwd) {
		return false
	}
	return strings.IndexFunc(cwd, func(r rune) bool {
		return unicode.IsControl(r) || r == '\u2028' || r == '\u2029'
	}) < 0
}
