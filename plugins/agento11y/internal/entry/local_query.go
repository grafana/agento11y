package entry

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

const (
	defaultCLIShowLimit   = 20
	defaultCLIShowMaxText = 600
)

type localSearchOptions struct {
	limit  int
	asJSON bool
}

func newLocalSearchFlags() (*flag.FlagSet, *localSearchOptions) {
	fs := newCommandFlags("local search")
	opts := &localSearchOptions{}
	fs.IntVar(&opts.limit, "limit", local.DefaultSearchLimit, "Maximum matching conversations to return (0 for unlimited).")
	fs.BoolVar(&opts.asJSON, "json", false, "Emit JSON matching the local viewer search payload.")
	return fs, opts
}

type localShowOptions struct {
	generationID string
	limit        int
	full         bool
	asJSON       bool
}

func newLocalShowFlags() (*flag.FlagSet, *localShowOptions) {
	fs := newCommandFlags("local show")
	opts := &localShowOptions{}
	fs.StringVar(&opts.generationID, "generation", "", "Inspect a single generation by ID in full.")
	fs.IntVar(&opts.limit, "limit", defaultCLIShowLimit, "Maximum generations to print in text output (0 for unlimited).")
	fs.BoolVar(&opts.full, "full", false, "Print full message text and tool payloads without truncation.")
	fs.BoolVar(&opts.asJSON, "json", false, "Emit JSON matching the local viewer conversation payload.")
	return fs, opts
}

// extractFlagName returns the flag name from a -name, --name, -name=v, or
// --name=v token. Bare "-", "--", and triple-dash tokens return false.
func extractFlagName(arg string) (string, bool) {
	if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
		return "", false
	}
	name := arg[1:]
	if strings.HasPrefix(name, "-") {
		name = name[1:]
	}
	if name == "" || strings.HasPrefix(name, "-") {
		return "", false
	}
	name, _, _ = strings.Cut(name, "=")
	return name, name != ""
}

// parseFlagsInterspersed parses flags even when callers place them after
// positional arguments (for example `agento11y local search "foo" --json`).
// Everything after `--` is kept verbatim as positional arguments.
func parseFlagsInterspersed(fs *flag.FlagSet, args []string) ([]string, error) {
	knownFlags := map[string]bool{"h": true, "help": true}
	boolFlags := map[string]bool{"h": true, "help": true}
	fs.VisitAll(func(f *flag.Flag) {
		knownFlags[f.Name] = true
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			boolFlags[f.Name] = true
		}
	})
	var flagArgs, positional []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if len(arg) > 1 && arg[0] == '-' {
			flagArgs = append(flagArgs, arg)
			name, ok := extractFlagName(arg)
			if !ok || strings.Contains(arg, "=") {
				continue
			}
			if knownFlags[name] && !boolFlags[name] && i+1 < len(args) {
				next := args[i+1]
				if next == "--" {
					return nil, fmt.Errorf("flag needs an argument: %s", arg)
				}
				if nextName, nextOK := extractFlagName(next); nextOK && knownFlags[nextName] {
					return nil, fmt.Errorf("flag needs an argument: %s", arg)
				}
				i++
				flagArgs = append(flagArgs, next)
			}
			continue
		}
		positional = append(positional, arg)
	}
	if err := fs.Parse(flagArgs); err != nil {
		return nil, err
	}
	positional = append(positional, fs.Args()...)
	return positional, nil
}

type errWriter struct {
	w   io.Writer
	err error
}

func (ew *errWriter) printf(format string, args ...any) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintf(ew.w, format, args...)
}

func (ew *errWriter) println(args ...any) {
	if ew.err != nil {
		return
	}
	_, ew.err = fmt.Fprintln(ew.w, args...)
}

func runLocalSearch(args []string, dir string, stdout, stderr io.Writer) {
	fs, opts := newLocalSearchFlags()
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		usageError(stderr, "local search", sanitizeSingleLine(err.Error()))
		exit(2)
		return
	}
	if opts.limit < 0 {
		usageError(stderr, "local search", "--limit must be >= 0")
		exit(2)
		return
	}
	query := strings.TrimSpace(strings.Join(pos, " "))
	if query == "" {
		usageError(stderr, "local search", "missing search query")
		exit(2)
		return
	}

	store, err := local.OpenStorageReadOnly(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: %s\n", sanitizeSingleLine(err.Error()))
		exit(1)
		return
	}
	defer func() { _ = store.Close() }()
	attachCLIDiagnosticLogger(store, stderr, "")
	hits, err := store.SearchConversations(context.Background(), query, opts.limit)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: search local conversations: %s\n", sanitizeSingleLine(err.Error()))
		exit(1)
		return
	}
	if hits == nil {
		hits = []local.SearchHit{}
	}
	if opts.asJSON {
		if err := encodeJSON(stdout, map[string]any{
			"hits": hits,
			"mode": "fts",
		}); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: encode search hits: %s\n", sanitizeSingleLine(err.Error()))
			exit(1)
		}
		return
	}
	ew := &errWriter{w: stdout}
	if len(hits) == 0 {
		ew.println("No matching conversations.")
	} else {
		for i, hit := range hits {
			if i > 0 {
				ew.println()
			}
			when := "-"
			if !hit.LastActivity.IsZero() {
				when = hit.LastActivity.UTC().Format("2006-01-02 15:04Z")
			}
			agents := "-"
			if len(hit.Agents) > 0 {
				agents = strings.Join(hit.Agents, ",")
			}
			models := "-"
			if len(hit.Models) > 0 {
				models = strings.Join(hit.Models, ",")
			}
			ew.printf("%s  %s\n", formatIDForText(hit.ID), formatTitle(hit.Title))
			ew.printf("  last=%s  agents=%s  models=%s  matches=%d  calls=%d  tokens=%d\n",
				when, sanitizeSingleLine(agents), sanitizeSingleLine(models), hit.MatchCount, hit.Calls, hit.TotalTokens)
			if hit.GenerationID != "" {
				ew.printf("  first_match_generation=%s\n", formatIDForText(hit.GenerationID))
			}
			if hit.Snippet != "" {
				ew.printf("  snippet: %s\n", sanitizeSingleLine(hit.Snippet))
			}
		}
	}
	if ew.err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: write search output: %s\n", sanitizeSingleLine(ew.err.Error()))
		exit(1)
	}
}

func runLocalShow(args []string, dir string, stdout, stderr io.Writer) {
	fs, opts := newLocalShowFlags()
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		usageError(stderr, "local show", sanitizeSingleLine(err.Error()))
		exit(2)
		return
	}
	if opts.limit < 0 {
		usageError(stderr, "local show", "--limit must be >= 0")
		exit(2)
		return
	}
	generationSet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "generation" {
			generationSet = true
		}
	})
	if generationSet && strings.TrimSpace(opts.generationID) == "" {
		usageError(stderr, "local show", "--generation must not be empty")
		exit(2)
		return
	}
	if len(pos) != 1 || pos[0] == "" {
		usageError(stderr, "local show", "want exactly one conversation id")
		exit(2)
		return
	}
	id := pos[0]

	store, err := local.OpenStorageReadOnly(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: %s\n", sanitizeSingleLine(err.Error()))
		exit(1)
		return
	}
	defer func() { _ = store.Close() }()
	attachCLIDiagnosticLogger(store, stderr, id)
	detail, err := store.ConversationDetail(id)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: read conversation %q: %s\n", id, sanitizeSingleLine(err.Error()))
		exit(1)
		return
	}
	if detail == nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: conversation %q not found\n", id)
		exit(1)
		return
	}

	if generationSet {
		genID := opts.generationID
		var matched *local.GenerationView
		for i := range detail.Generations {
			if detail.Generations[i].GenerationID == genID {
				matched = &detail.Generations[i]
				break
			}
		}
		if matched == nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: generation %q not found in conversation %q\n", genID, id)
			exit(1)
			return
		}
		if opts.asJSON {
			if err := encodeJSON(stdout, map[string]any{
				"id":         detail.ID,
				"title":      detail.Title,
				"generation": matched,
			}); err != nil {
				_, _ = fmt.Fprintf(stderr, "agento11y: encode generation: %s\n", sanitizeSingleLine(err.Error()))
				exit(1)
			}
			return
		}
		ew := &errWriter{w: stdout}
		renderConversationHeader(ew, detail)
		renderGenerationText(ew, *matched, 0, true)
		if ew.err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: write conversation output: %s\n", sanitizeSingleLine(ew.err.Error()))
			exit(1)
		}
		return
	}

	if opts.asJSON {
		if err := encodeJSON(stdout, detail); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: encode conversation: %s\n", sanitizeSingleLine(err.Error()))
			exit(1)
		}
		return
	}

	ew := &errWriter{w: stdout}
	renderConversationHeader(ew, detail)
	total := len(detail.Generations)
	shown := total
	if opts.limit > 0 && shown > opts.limit {
		shown = opts.limit
	}
	truncatedAny := false
	for i := 0; i < shown; i++ {
		if renderGenerationText(ew, detail.Generations[i], i+1, opts.full) {
			truncatedAny = true
		}
	}
	if shown < total {
		ew.printf("\n... %d more generation(s) omitted (pass --limit 0 or --generation <id>).\n", total-shown)
	}
	if truncatedAny {
		ew.println("\nNote: long messages were truncated (pass --full or --generation <id> for complete output).")
	}
	if ew.err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: write conversation output: %s\n", sanitizeSingleLine(ew.err.Error()))
		exit(1)
	}
}

func renderConversationHeader(ew *errWriter, detail *local.ConversationDetail) {
	var totalTokens int64
	for _, g := range detail.Generations {
		totalTokens += g.TotalTokens
	}
	ew.printf("Conversation: %s\n", formatIDForText(detail.ID))
	ew.printf("Title:        %s\n", formatTitle(detail.Title))
	ew.printf("Generations:  %d  |  Tokens: %d\n", len(detail.Generations), totalTokens)
}

func renderGenerationText(ew *errWriter, g local.GenerationView, ordinal int, full bool) bool {
	truncated := false
	when := "-"
	if !g.StartedAt.IsZero() {
		when = g.StartedAt.UTC().Format("2006-01-02 15:04:05Z")
	}
	genID := formatIDForText(g.GenerationID)
	header := fmt.Sprintf("\n--- Generation %s", genID)
	if ordinal > 0 {
		header = fmt.Sprintf("\n--- [%d] Generation %s", ordinal, genID)
	}
	ew.printf("%s (%s | agent=%s | model=%s | tokens=%d) ---\n",
		header, when, sanitizeSingleLine(emptyDash(g.AgentName)), sanitizeSingleLine(emptyDash(g.Model)), g.TotalTokens)
	if g.CallError != "" {
		ew.printf("  error: %s\n", sanitizeTerminalText(g.CallError))
	}
	for _, msg := range g.Messages {
		role := sanitizeSingleLine(string(msg.Role))
		if role == "" {
			role = "message"
		}
		for _, p := range msg.Parts {
			switch p.Kind {
			case agento11y.PartKindText:
				if strings.TrimSpace(p.Text) == "" {
					continue
				}
				body, cut := boundText(p.Text, defaultCLIShowMaxText, full)
				truncated = truncated || cut
				ew.printf("  [%s] %s\n", role, body)
			case agento11y.PartKindThinking:
				if strings.TrimSpace(p.Thinking) == "" {
					continue
				}
				body, cut := boundText(p.Thinking, defaultCLIShowMaxText, full)
				truncated = truncated || cut
				ew.printf("  [%s/thinking] %s\n", role, body)
			case agento11y.PartKindToolCall:
				if p.ToolCall == nil {
					continue
				}
				args, cut := boundText(string(p.ToolCall.InputJSON), defaultCLIShowMaxText, full)
				truncated = truncated || cut
				ew.printf("  [tool_call] %s(%s)\n", toolLabel(p.ToolCall.Name, p.ToolCall.ID), args)
			case agento11y.PartKindToolResult:
				if p.ToolResult == nil {
					continue
				}
				raw := p.ToolResult.Content
				jsonRaw := strings.TrimSpace(string(p.ToolResult.ContentJSON))
				switch {
				case raw != "" && jsonRaw != "" && strings.TrimSpace(raw) != jsonRaw:
					raw = raw + " | json=" + jsonRaw
				case raw == "" && jsonRaw != "":
					raw = jsonRaw
				}
				body, cut := boundText(raw, defaultCLIShowMaxText, full)
				truncated = truncated || cut
				errTag := ""
				if p.ToolResult.IsError {
					errTag = " ERROR"
				}
				ew.printf("  [tool_result%s] %s: %s\n", errTag, toolLabel(p.ToolResult.Name, p.ToolResult.ToolCallID), body)
			case agento11y.PartKindMedia:
				if p.Media == nil {
					continue
				}
				label, cut := mediaLabel(p.Media, full)
				truncated = truncated || cut
				ew.printf("  [%s/media] %s\n", role, label)
			}
		}
	}
	return truncated
}

func toolLabel(name, id string) string {
	name = sanitizeSingleLine(strings.TrimSpace(name))
	id = sanitizeSingleLine(strings.TrimSpace(id))
	switch {
	case name != "" && id != "":
		return fmt.Sprintf("%s [%s]", name, id)
	case name != "":
		return name
	case id != "":
		return id
	default:
		return "-"
	}
}

func sanitizeSingleLine(s string) string {
	return strings.Join(strings.Fields(sanitizeTerminalText(s)), " ")
}

// formatIDForText renders a stored identifier safely for text output while
// keeping leading/trailing/repeated whitespace unambiguous via Go quoting.
func formatIDForText(id string) string {
	if id == "" {
		return "-"
	}
	if strings.TrimSpace(id) != id || strings.Contains(id, "  ") {
		return strconv.Quote(id)
	}
	for _, r := range id {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) || r == '\t' || r == '\n' || r == '\r' || r == '"' || r == '\\' {
			return strconv.Quote(id)
		}
	}
	return id
}

func mediaLabel(m *agento11y.Media, full bool) (string, bool) {
	var parts []string
	if k := sanitizeSingleLine(m.Kind); k != "" {
		parts = append(parts, k)
	}
	if mime := sanitizeSingleLine(m.MIMEType); mime != "" {
		parts = append(parts, mime)
	}
	if name := sanitizeSingleLine(m.Name); name != "" {
		parts = append(parts, name)
	}
	truncated := false
	if rawURL := strings.TrimSpace(m.URL); rawURL != "" {
		bounded, cut := boundText(rawURL, defaultCLIShowMaxText, full)
		truncated = cut
		if bounded != "" {
			parts = append(parts, sanitizeSingleLine(bounded))
		}
	}
	if len(parts) == 0 {
		return "(media)", truncated
	}
	return strings.Join(parts, " "), truncated
}

type sanitizingLineWriter struct {
	w io.Writer
}

func (sw *sanitizingLineWriter) Write(p []byte) (int, error) {
	cleaned := sanitizeTerminalText(string(p))
	_, err := io.WriteString(sw.w, cleaned)
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func attachCLIDiagnosticLogger(store *local.Storage, stderr io.Writer, id string) {
	logger := log.New(&sanitizingLineWriter{w: stderr}, "agento11y: warning: ", 0)
	store.SetLogger(logger)
	if err := store.LegacyWarning(id); err != nil {
		logger.Print(err)
	}
}

func encodeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func boundText(s string, maxRunes int, full bool) (string, bool) {
	s = sanitizeTerminalText(s)
	if full {
		return s, false
	}
	trimmed := strings.TrimSpace(s)
	if maxRunes <= 0 || utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed, false
	}
	runes := []rune(trimmed)
	return string(runes[:maxRunes]) + "...", true
}

func formatTitle(raw string) string {
	title := sanitizeSingleLine(raw)
	if title == "" {
		return "(untitled)"
	}
	return title
}

// sanitizeTerminalText escapes C0/C1 terminal control characters (including ESC
// sequences) before printing stored transcript text to stdout, preserving
// ordinary newlines and tabs so formatted message bodies stay readable.
func sanitizeTerminalText(s string) string {
	var b strings.Builder
	for i, r := range s {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			if b.Len() == 0 {
				b.Grow(len(s) + 8)
				b.WriteString(s[:i])
			}
			fmt.Fprintf(&b, "\\x%02x", r)
			continue
		}
		if b.Len() > 0 {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return s
	}
	return b.String()
}

func emptyDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}
