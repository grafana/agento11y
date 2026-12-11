package local

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/cwdtag"
)

// DefaultSearchLimit caps the number of hits returned when a caller does not
// specify a limit. Shared by the HTTP search endpoint and `local search`.
const DefaultSearchLimit = 100

// snippetMaxLen caps the snippet length the search endpoint returns. The
// viewer clamps to two lines visually, but bounding the bytes keeps the
// response small even when a generation contains a giant tool result.
const snippetMaxLen = 320

// snippetWindow is how much text on either side of a match the snippet
// preserves before truncation. Picked so a typical match still has enough
// context for "rate limit" to make sense without flooding the row.
const snippetWindow = 80

// maxConcurrentSearchDecodes bounds simultaneous full-file JSONL decodes across
// all concurrent SearchConversations requests so rapid viewer queries cannot
// multiply full-conversation memory usage across CPU cores.
const maxConcurrentSearchDecodes = 4

var searchDecodeSem = make(chan struct{}, maxConcurrentSearchDecodes)

// SearchHit is one ranked result for conversation search. The fields mirror
// what ConversationSummary exposes so the viewer can reuse the existing
// row idiom (agent/model pills, last_activity, total_tokens, status) and
// adds search-specific extras: a contextual snippet, the per-conversation
// match count, and the first matching generation id so a future detail
// view can deep-link into the matched turn.
type SearchHit struct {
	ID                  string                  `json:"id"`
	Title               string                  `json:"title,omitempty"`
	Agents              []string                `json:"agents"`
	Models              []string                `json:"models"`
	LastActivity        time.Time               `json:"last_activity"`
	TotalTokens         int64                   `json:"total_tokens"`
	Calls               int                     `json:"calls"`
	Status              string                  `json:"status"`
	Snippet             string                  `json:"snippet,omitempty"`
	MatchCount          int                     `json:"match_count"`
	GenerationID        string                  `json:"generation_id,omitempty"`
	Workspace           string                  `json:"workspace,omitempty"`
	TokenBuckets        TokenBuckets            `json:"token_buckets"`
	TokenBucketsByModel map[string]TokenBuckets `json:"-"`
	TotalTokensByModel  map[string]int64        `json:"-"`
	SkippedRecords      int                     `json:"-"`
}

// SearchConversations runs a case-insensitive full-text search across
// every recorded conversation. The match runs over title, agent and
// model names, plus every text/thinking part and every tool-call input
// and tool-result content in every generation. Hits are ranked by total
// match count, with newer-last-activity as a tiebreak.
//
// query is split into whitespace-delimited terms; a hit must contain
// every term at least once (an AND across terms). An empty or whitespace
// query returns no hits without error, matching the endpoint contract.
// limit ≤ 0 means no cap.
func (s *Storage) SearchConversations(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	hits, _, _, err := s.SearchConversationsWithTotal(ctx, query, limit)
	return hits, err
}

// SearchConversationsWithTotal runs SearchConversations and also returns the
// total number of matching conversations before applying limit and the
// scan-wide count of skipped unparseable records.
func (s *Storage) SearchConversationsWithTotal(ctx context.Context, query string, limit int) ([]SearchHit, int, int, error) {
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil, 0, 0, nil
	}
	dir := filepath.Join(s.dir, ConversationsDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, 0, nil
		}
		return nil, 0, 0, err
	}
	paths := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		paths = append(paths, filepath.Join(dir, e.Name()))
	}
	if len(paths) == 0 {
		return nil, 0, 0, nil
	}

	type fileResult struct {
		hit     SearchHit
		ok      bool
		skipped int
		err     error
	}
	results := make([]fileResult, len(paths))

	workers := max(min(runtime.GOMAXPROCS(0), len(paths), maxConcurrentSearchDecodes), 1)
	var nextIdx atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				idx := int(nextIdx.Add(1) - 1)
				if idx >= len(paths) {
					return
				}
				select {
				case searchDecodeSem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				hit, ok, n, scanErr := searchConversationFile(ctx, paths[idx], terms)
				<-searchDecodeSem
				results[idx] = fileResult{hit: hit, ok: ok, skipped: n, err: scanErr}
			}
		}()
	}
	wg.Wait()

	var skipped int
	defer func() { s.logSkipped("search", skipped) }()
	if err := ctx.Err(); err != nil {
		return nil, 0, 0, err
	}
	out := make([]SearchHit, 0, len(paths))
	for _, r := range results {
		skipped += r.skipped
		if r.err != nil {
			return nil, 0, skipped, r.err
		}
		if r.ok {
			out = append(out, r.hit)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].MatchCount != out[j].MatchCount {
			return out[i].MatchCount > out[j].MatchCount
		}
		// Tiebreak by newest last_activity.
		return out[i].LastActivity.After(out[j].LastActivity)
	})
	total := len(out)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, total, skipped, nil
}

// searchTerms splits the user query into lower-cased terms. Whitespace is
// the only delimiter; punctuation stays in a term so a literal phrase
// like "panic:" still matches itself. Duplicate terms are dropped so a
// query like "limit limit" doesn't inflate the match count.
func searchTerms(query string) []string {
	terms := strings.Fields(strings.ToLower(strings.TrimSpace(query)))
	if len(terms) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(terms))
	out := make([]string, 0, len(terms))
	for _, t := range terms {
		if _, ok := seen[t]; ok {
			continue
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	return out
}

type searchRecordSummary struct {
	dedupKey     string
	convID       string
	genID        string
	agentName    string
	modelName    string
	title        string
	workspace    string
	hasError     bool
	activity     time.Time
	totalTokens  int64
	tokenBuckets TokenBuckets
	termHits     []int
	matchCount   int
	snippet      string
}

// searchConversationFile scans one conversation JSONL file, aggregating
// the same summary fields ListConversations produces while counting
// matches against the search terms. The first text fragment that
// contains a term is captured for the snippet; the first generation
// containing any term is captured for the matched generation id.
//
// ok is false when the file has no decodable records OR when at least one
// term does not appear anywhere in the conversation (so the result
// satisfies the AND semantics across terms). The third result counts the
// lines no projection could decode.
func searchConversationFile(ctx context.Context, path string, terms []string) (SearchHit, bool, int, error) {
	hit := SearchHit{}
	agents := map[string]struct{}{}
	models := map[string]struct{}{}
	termHits := make([]int, len(terms))
	var snippet string
	var snippetGenID string
	var seen, hasError bool
	var lastActivity time.Time

	// Decode and match each JSONL record into a compact per-generation summary
	// before deduplicating by generation ID, so the full message trees are
	// eligible for GC immediately instead of pinning up to 4 whole conversations.
	decodeSummary := func(line []byte) (searchRecordSummary, bool) {
		rec, ok := decodeGenerationRecord(line)
		if !ok {
			return searchRecordSummary{}, false
		}
		r, gen := rec.record, rec.gen
		usage := gen.Usage.toSDK()
		when := gen.CompletedAt
		if when.IsZero() {
			when = gen.StartedAt
		}
		if when.IsZero() {
			when, _ = time.Parse(time.RFC3339Nano, r.ReceivedAt)
		}
		sum := searchRecordSummary{
			dedupKey:     rec.generationID(),
			convID:       r.ConversationID,
			genID:        gen.ID,
			agentName:    gen.AgentName,
			modelName:    gen.modelName(),
			title:        gen.title(),
			workspace:    gen.Tags[cwdtag.Key],
			hasError:     gen.CallError != "",
			activity:     when,
			totalTokens:  totalTokensForView(usage, gen.Model.Provider),
			tokenBuckets: disjointTokenUsage(usage, gen.Model.Provider),
		}
		visit := func(text string) {
			if text == "" {
				return
			}
			lower := strings.ToLower(text)
			for i, term := range terms {
				count := strings.Count(lower, term)
				if count == 0 {
					continue
				}
				if sum.termHits == nil {
					sum.termHits = make([]int, len(terms))
				}
				sum.termHits[i] += count
				sum.matchCount += count
				if sum.snippet == "" {
					sum.snippet = buildSnippet(text, lower, term)
				}
			}
		}
		visit(gen.AgentName)
		visit(sum.modelName)
		visit(sum.title)
		for _, msg := range gen.inputMessages() {
			visitMessageParts(msg, visit)
		}
		for _, msg := range gen.outputMessages() {
			visitMessageParts(msg, visit)
		}
		return sum, true
	}

	skipped, err := scanLatestJSONLContext(ctx, path, decodeSummary, func(s searchRecordSummary) string {
		return s.dedupKey
	}, func(s searchRecordSummary) {
		seen = true
		if hit.ID == "" {
			hit.ID = s.convID
		}
		hit.Calls++
		hit.TotalTokens += s.totalTokens
		hit.TokenBuckets = hit.TokenBuckets.plus(s.tokenBuckets)
		if hit.TokenBucketsByModel == nil {
			hit.TokenBucketsByModel = make(map[string]TokenBuckets, 1)
		}
		if hit.TotalTokensByModel == nil {
			hit.TotalTokensByModel = make(map[string]int64, 1)
		}
		hit.TokenBucketsByModel[s.modelName] = hit.TokenBucketsByModel[s.modelName].plus(s.tokenBuckets)
		hit.TotalTokensByModel[s.modelName] += s.totalTokens
		if s.agentName != "" {
			agents[s.agentName] = struct{}{}
		}
		if s.modelName != "" {
			models[s.modelName] = struct{}{}
		}
		if hit.Title == "" && s.title != "" {
			hit.Title = s.title
		}
		if hit.Workspace == "" && s.workspace != "" {
			hit.Workspace = s.workspace
		}
		if s.hasError {
			hasError = true
		}
		if s.activity.After(lastActivity) {
			lastActivity = s.activity
		}
		if s.matchCount > 0 {
			hit.MatchCount += s.matchCount
			for i, c := range s.termHits {
				termHits[i] += c
			}
			if snippet == "" && s.snippet != "" {
				snippet = s.snippet
				snippetGenID = s.genID
			}
		}
	})
	if err != nil {
		return SearchHit{}, false, skipped, err
	}
	if !seen {
		return SearchHit{}, false, skipped, nil
	}
	// AND across terms: every term must have contributed at least once.
	for i := range terms {
		if termHits[i] == 0 {
			return SearchHit{}, false, skipped, nil
		}
	}
	hit.Agents = sortedKeys(agents)
	hit.Models = sortedKeys(models)
	hit.LastActivity = lastActivity
	hit.Status = "ok"
	if hasError {
		hit.Status = "err"
	}
	hit.Snippet = snippet
	hit.GenerationID = snippetGenID
	hit.SkippedRecords = skipped
	return hit, true, skipped, nil
}

// visitMessageParts walks one message's parts and feeds every searchable
// string fragment into visit. Tool-call inputs and tool-result JSON
// bodies are passed through as raw JSON so a search for a key or value
// inside an arguments blob still matches.
func visitMessageParts(msg agento11y.Message, visit func(string)) {
	for _, p := range msg.Parts {
		switch p.Kind {
		case agento11y.PartKindText:
			visit(p.Text)
		case agento11y.PartKindThinking:
			visit(p.Thinking)
		case agento11y.PartKindToolCall:
			if p.ToolCall != nil {
				visit(p.ToolCall.Name)
				if len(p.ToolCall.InputJSON) > 0 {
					visit(string(p.ToolCall.InputJSON))
				}
			}
		case agento11y.PartKindToolResult:
			if p.ToolResult != nil {
				visit(p.ToolResult.Name)
				visit(p.ToolResult.Content)
				if len(p.ToolResult.ContentJSON) > 0 {
					visit(string(p.ToolResult.ContentJSON))
				}
			}
		default:
			// Media parts carry no searchable prose.
		}
	}
}

// buildSnippet returns a short region of text containing the first match
// of term in textLower. The snippet preserves up to snippetWindow bytes of
// surrounding context on each side on UTF-8 rune boundaries and is then
// UTF-8-safely truncated to snippetMaxLen so the JSON payload stays bounded.
// text carries the original casing; textLower is the lower-cased copy used for
// the match.
func buildSnippet(text, textLower, term string) string {
	before, _, found := strings.Cut(textLower, term)
	if !found {
		return strings.Clone(truncate(strings.TrimSpace(text), snippetMaxLen))
	}
	// Map the match into rune coordinates in text first so Unicode case folding
	// that changes byte length (e.g. Ⱥ -> ⱥ or İ -> i) cannot panic or slice mid-rune.
	textRunes := utf8.RuneCountInString(text)
	matchStartRune := min(utf8.RuneCountInString(before), textRunes)
	matchEndRune := min(matchStartRune+utf8.RuneCountInString(term), textRunes)
	matchStart, matchEnd := runeByteBounds(text, matchStartRune, matchEndRune)

	start := max(matchStart-snippetWindow, 0)
	for start < matchStart && !utf8.RuneStart(text[start]) {
		start++
	}
	end := min(matchEnd+snippetWindow, len(text))
	for end > matchEnd && end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	frag := strings.TrimSpace(text[start:end])
	if start > 0 {
		frag = "…" + frag
	}
	return strings.Clone(truncate(frag, snippetMaxLen))
}

// runeByteBounds returns the byte [start, end) covering runes [startRune, endRune)
// in s, clamping cleanly to [0, len(s)] on UTF-8 rune boundaries.
func runeByteBounds(s string, startRune, endRune int) (startByte, endByte int) {
	startByte = len(s)
	endByte = len(s)
	rIdx := 0
	for bIdx := range s {
		if rIdx == startRune {
			startByte = bIdx
		}
		if rIdx == endRune {
			endByte = bIdx
			break
		}
		rIdx++
	}
	if startByte > endByte {
		startByte = endByte
	}
	return startByte, endByte
}
