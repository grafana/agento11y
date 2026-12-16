package memorytools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

const (
	ReceiverEnv = "AGENTO11Y_MEMORY_RECEIVER"
	Prefix      = "mcp__agento11y__"
	Search      = "memory_search"
	Save        = "memory_save"
	// Older clients can still bind and call these tools. New sessions never advertise them.
	Find    = "memory_find"
	Propose = "memory_propose"
	// MaxText is the size limit for each argument, in bytes.
	MaxText = 8192
	// SensitiveError is the receiver's reply to text with a secret or an email address.
	SensitiveError = "remove secrets and email addresses"
)

// The receiver refuses these. The MCP server uses the same rule to tell the
// agent why a call failed.
var sensitive = redact.NewWithOptions(redact.Options{RedactEmailAddresses: true})

// Sensitive reports whether text has a secret or an email address that the
// redactor recognizes.
func Sensitive(text string) bool { return sensitive.Redact(text) != text }

// A failed call tells the agent whether different input could work.
const (
	failInput       = "Memory needs non-empty text for each argument."
	failLong        = "Memory accepts up to 8192 UTF-8 bytes per argument. Shorten the text and call again."
	failSensitive   = "Memory does not accept secrets or email addresses. Remove them and call again."
	failUnverified  = "Memory could not verify this call. It works only in sessions that agento11y claude or agento11y codex started. Continue without Memory."
	failUnavailable = "Memory is unavailable. Continue without it."
	// Legacy results can contain six 8 KiB fields. JSON escapes can multiply their size by six.
	responseLimit = 512 << 10
)

var client = &http.Client{
	Transport:     &http.Transport{}, // Never send Memory requests through a proxy.
	Timeout:       2 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func ValidReceiver(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Scheme != "http" || u.User != nil || endpoint != "http://"+u.Host {
		return false
	}
	addr, err := netip.ParseAddrPort(u.Host)
	return err == nil && addr.Addr().IsLoopback() && addr.Port() != 0
}

func post(ctx context.Context, endpoint, action string, body, result any) bool {
	status, _ := send(ctx, endpoint, action, body, result)
	return status == http.StatusOK
}

// send returns 0 without a usable response. For other statuses, it
// returns the receiver's short error text.
func send(ctx context.Context, endpoint, action string, body, result any) (int, string) {
	if !ValidReceiver(endpoint) {
		return 0, ""
	}
	data, err := json.Marshal(body)
	if err != nil {
		return 0, ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/api/v1/memories:"+action, bytes.NewReader(data))
	if err != nil {
		return 0, ""
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return 0, ""
	}
	defer res.Body.Close()
	data, err = io.ReadAll(io.LimitReader(res.Body, responseLimit))
	if err != nil {
		return 0, ""
	}
	if res.StatusCode != http.StatusOK {
		return res.StatusCode, strings.TrimSpace(string(data))
	}
	if json.Unmarshal(data, result) != nil {
		return 0, ""
	}
	return http.StatusOK, ""
}

type Binding struct {
	Host           string          `json:"host"`
	Session        string          `json:"session"`
	Call           string          `json:"call"`
	Turn           string          `json:"turn,omitempty"`
	Directory      string          `json:"directory"`
	Tool           string          `json:"tool"`
	Input          json.RawMessage `json:"input"`
	OriginalDigest string          `json:"original_digest,omitempty"`
	Agent          string          `json:"agent,omitempty"`
}

type BindResult int

const (
	NotMemory BindResult = iota
	BindFailed
	Bound
)

// Only NotMemory can use the generic transform writer. Its explicit allow
// would override the host's permission check even if the binding failed.
//
// Only a launch that registered Memory sets ReceiverEnv. Without it, a
// matching name belongs to another server, which must get the redacted
// arguments like any other tool.
func Bind(ctx context.Context, out io.Writer, b Binding, transformed json.RawMessage) BindResult {
	tool, ok := strings.CutPrefix(b.Tool, Prefix)
	endpoint := os.Getenv(ReceiverEnv)
	if b.Host == "pi" || !ok || toolFields[tool] == nil || !ValidReceiver(endpoint) {
		return NotMemory
	}
	b.Tool = tool
	var input map[string]string
	if !b.Valid() || json.Unmarshal(b.Input, &input) != nil || !ValidFields(tool, input) {
		return BindFailed
	}
	if b.Host == "codex" {
		// Codex requires an explicit allow for updatedInput. It sends the
		// original arguments to MCP, so the receiver applies the transform.
		b.OriginalDigest = InputDigest(input)
	}
	if len(transformed) > 0 {
		b.Input = transformed
		input = nil
		if json.Unmarshal(b.Input, &input) != nil || !ValidFields(tool, input) {
			return BindFailed
		}
	}
	var response struct {
		ID string `json:"id"`
	}
	if !post(ctx, endpoint, "bind", b, &response) || response.ID == "" {
		return BindFailed
	}
	if b.Host == "claude-code" {
		input["_agento11y"] = response.ID
		_ = json.NewEncoder(out).Encode(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "updatedInput": input}})
	}
	return Bound
}

func InputDigest(input map[string]string) string {
	data, _ := json.Marshal(input)
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func (b Binding) Valid() bool {
	if strings.TrimSpace(b.Session) == "" || strings.TrimSpace(b.Call) == "" || !filepath.IsAbs(b.Directory) {
		return false
	}
	switch b.Host {
	case "claude-code", "pi":
		return b.Turn == ""
	case "codex":
		return strings.TrimSpace(b.Turn) != ""
	}
	return false
}

var toolFields = map[string][]string{
	Search:  {"query"},
	Save:    {"content"},
	Find:    {"error"},
	Propose: {"problem", "fix"},
}

// ValidFields checks the exact arguments for a Memory tool. The receiver checks
// size and sensitive text after guards have had a chance to rewrite the input.
func ValidFields(tool string, input map[string]string) bool {
	fields, ok := toolFields[tool]
	if !ok || len(input) != len(fields) {
		return false
	}
	for _, field := range fields {
		if strings.TrimSpace(input[field]) == "" {
			return false
		}
	}
	return true
}

type Request struct {
	ID      string            `json:"id,omitempty"`
	Session string            `json:"session,omitempty"`
	Call    string            `json:"call,omitempty"`
	Turn    string            `json:"turn,omitempty"`
	Tool    string            `json:"tool"`
	Input   map[string]string `json:"input"`
}

// Call returns the receiver's text, or with ok false, a message for the agent.
func Call(ctx context.Context, endpoint, tool string, args json.RawMessage, meta map[string]any) (text string, ok bool) {
	var input map[string]string
	if json.Unmarshal(args, &input) != nil {
		return failInput, false
	}
	req := Request{Tool: tool, Input: input}
	id, bound := input["_agento11y"]
	delete(input, "_agento11y")
	if !ValidFields(tool, input) {
		return failInput, false
	}
	// Don't reject the text before the receiver answers. For Codex, the
	// receiver applies the guard's redaction to these original arguments.
	refused := func() string {
		for _, v := range input {
			switch {
			case strings.TrimSpace(v) == "" || strings.ContainsRune(v, 0):
				return failInput
			case len(v) > MaxText:
				return failLong
			case Sensitive(v):
				return failSensitive
			}
		}
		return failUnverified
	}
	_, hasCall := meta["callId"]
	_, hasTurn := meta["x-codex-turn-metadata"]
	if hasCall || hasTurn {
		turn, _ := meta["x-codex-turn-metadata"].(map[string]any)
		req.Call, _ = meta["callId"].(string)
		req.Session, _ = turn["thread_id"].(string)
		req.Turn, _ = turn["turn_id"].(string)
		if bound || req.Call == "" || req.Session == "" || req.Turn == "" || (meta["threadId"] != nil && meta["threadId"] != req.Session) {
			return failUnverified, false
		}
	} else if req.ID = id; req.ID == "" {
		// The hook binds valid text only, so explain what it refused.
		return refused(), false
	}
	var result struct {
		Text string `json:"text"`
	}
	switch status, reason := send(ctx, endpoint, "call", req, &result); {
	case status == http.StatusOK && result.Text != "":
		return result.Text, true
	case status == http.StatusBadRequest && reason == SensitiveError:
		return failSensitive, false
	case status == http.StatusBadRequest:
		return refused(), false
	}
	return failUnavailable, false
}
