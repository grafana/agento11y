// Package transcript describes model invocations in Antigravity CLI JSONL.
package transcript

import (
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/mapperutil"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

type Step[T any] struct {
	Index   int       `json:"step_index"`
	Type    string    `json:"type"`
	Model   string    `json:"model"`
	Created time.Time `json:"created_at"`
	Content string    `json:"content"`
	Fresh   int64     `json:"input_tokens"`
	Cached  int64     `json:"cache_read_tokens"`
	Output  int64     `json:"output_tokens"`
	Calls   []T       `json:"tool_calls"`
}

func (s Step[T]) Usage() agento11y.TokenUsage {
	if s.Fresh == 0 && s.Cached == 0 && s.Output == 0 {
		return agento11y.TokenUsage{}
	}
	return agento11y.TokenUsage{InputTokens: s.Fresh + s.Cached, CacheReadInputTokens: s.Cached, OutputTokens: s.Output, InputSemantics: agento11y.TokenInputSemanticsInclusive}
}
func (s Step[T]) ModelRef() agento11y.ModelRef {
	name := strings.TrimSpace(s.Model)
	provider := mapperutil.InferProvider(name)
	if provider == "" {
		provider = "unknown"
	}
	return agento11y.ModelRef{Provider: provider, Name: name}
}
func GenerationID(id string, idx int) string {
	return mapperutil.DeterministicID("agy", id, strconv.Itoa(idx))
}
func StatePath(id string) string {
	return filepath.Join(xdg.AppStateRoot(), "agy", xdg.SafeComponent(id)+".json")
}

// LiveReceipts contains only confirmed step indices, separated by destination.
type LiveReceipts struct {
	Exported map[string]map[int]bool `json:",omitempty"`
}

// UserRequest extracts the user text without the host-generated metadata.
// It cuts at the last closing tag, as the Cursor importer does for its
// <user_query> wrapper, so a tag quoted inside the typed text stays in it.
func UserRequest(content string) string {
	body, ok := strings.CutPrefix(content, "<USER_REQUEST>\n")
	if !ok {
		return ""
	}
	end := strings.LastIndex(body, "\n</USER_REQUEST>")
	if end < 0 {
		return ""
	}
	return body[:end]
}
