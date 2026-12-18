package local

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/grafana/agento11y/plugins/agento11y/internal/redact"
)

const replayTextLimit = 200

type replaySegment struct {
	Text  string `json:"text"`
	Match bool   `json:"match,omitempty"`
}

var replayPHI = regexp.MustCompile(`(?is)` + phiPattern)

func replayText(raw string) string {
	// Titles and paths can contain health identifiers even when neither policy checks egress.
	if replayPHI.MatchString(raw) {
		return "[REDACTED:phi]"
	}
	// A cached prefix must not keep the full command or title in memory.
	return strings.Clone(redact.RedactTitleRunes(raw, replayTextLimit))
}

var replayIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func replayIdentifier(raw string) string {
	if len(raw) > replayTextLimit || !replayIDPattern.MatchString(raw) || !validConversationID(raw) ||
		replayPHI.MatchString(raw) || redact.New().Redact(raw) != raw {
		return ""
	}
	return raw
}

func replayAttempt(input json.RawMessage, shell bool, subject string, start, end int) []replaySegment {
	// Check for duplicate keys before ToolPayloadJSON collapses them.
	value, err := generationSpanJSON(string(input), "arguments")
	original, ok := value.(generationSpanJSONObject)
	if err != nil || !ok {
		return nil
	}
	var masked map[string]any
	if json.Unmarshal(redact.New().ToolPayloadJSON(input), &masked) != nil {
		return nil
	}
	key := replayAttemptKey(original.values, shell)
	if key == "" {
		return nil
	}
	field, _ := masked[key].(string)
	text := replayText(field)
	if text == "" {
		return nil
	}

	// Shell projection can remove quotes, split commands or decode nested scripts.
	// Its byte offsets only describe the unchanged command.
	if subject != original.values[key] || subject != field || subject != text || replayIncomplete(text) ||
		start < 0 || start >= end || end > len(text) || !utf8.ValidString(text[start:end]) {
		return []replaySegment{{Text: text}}
	}
	segments := make([]replaySegment, 0, 3)
	if start > 0 {
		segments = append(segments, replaySegment{Text: text[:start]})
	}
	segments = append(segments, replaySegment{Text: text[start:end], Match: true})
	if end < len(text) {
		segments = append(segments, replaySegment{Text: text[end:]})
	}
	return segments
}

func replayAttemptKey(fields map[string]any, shell bool) string {
	var command, path string
	for key := range fields {
		switch strings.ToLower(key) {
		case "command", "cmd", "script", "commandline":
			if command != "" {
				return ""
			}
			command = key
		case "path", "file_path", "filepath", "file_name", "filename", "target_file", "targetfile", "absolutepath":
			if path != "" {
				return ""
			}
			path = key
		}
	}
	// Codex also stores patch contents in command. Only the shell evaluator can identify a shell call.
	if shell {
		return command
	}
	return path
}
