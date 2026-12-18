package local

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/grafana/agento11y/go/agento11y"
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
// match count, and the first matching generation id so the detail
// view can deep-link into the matched turn.
type SearchHit struct {
	ID           string       `json:"id"`
	Title        string       `json:"title,omitempty"`
	Agents       []string     `json:"agents"`
	Models       []string     `json:"models"`
	LastActivity time.Time    `json:"last_activity"`
	TotalTokens  int64        `json:"total_tokens"`
	Calls        int          `json:"calls"`
	Status       string       `json:"status"`
	Snippet      string       `json:"snippet,omitempty"`
	MatchCount   int          `json:"match_count"`
	GenerationID string       `json:"generation_id,omitempty"`
	TokenBuckets TokenBuckets `json:"token_buckets"`
}

// SearchConversations runs a case-insensitive full-text search across
// every recorded conversation. The match runs over title, agent and
// model names, plus every text/thinking part and every tool-call input
// and tool-result content in every generation. Hits are ranked by total
// match count, with newer-last-activity as a tiebreak.
//
// Each whitespace-separated term must match somewhere in the conversation.
// A word must start at a word boundary. Punctuation is literal, so "err"
// matches "error" but not "stderr", and "panic:" does not match "panic".
// An empty query returns no hits. A nonpositive limit returns all hits.
func (s *Storage) SearchConversations(ctx context.Context, query string, limit int) ([]SearchHit, error) {
	terms := searchTerms(query)
	if len(terms) == 0 {
		return nil, nil
	}
	v, err := s.beginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer v.close()
	files, err := v.queryConversationFiles()
	if err != nil || len(files) == 0 {
		return nil, err
	}
	if v.tx != nil {
		return v.searchConversationsSQL(files, terms, limit)
	}

	type fileResult struct {
		hit     SearchHit
		ok      bool
		skipped int
		err     error
	}
	results := make([]fileResult, len(files))

	workers := min(runtime.GOMAXPROCS(0), len(files), maxConcurrentSearchDecodes)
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
				if idx >= len(files) {
					return
				}
				select {
				case searchDecodeSem <- struct{}{}:
				case <-ctx.Done():
					return
				}
				hit, ok, n, scanErr := searchConversationFile(ctx, files[idx], terms)
				<-searchDecodeSem
				results[idx] = fileResult{hit: hit, ok: ok, skipped: n, err: scanErr}
			}
		}()
	}
	wg.Wait()

	var skipped int
	defer func() { s.logSkipped("search", skipped) }()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	out := make([]SearchHit, 0, len(files))
	for _, r := range results {
		skipped += r.skipped
		if r.err != nil {
			return nil, r.err
		}
		if r.ok {
			out = append(out, r.hit)
		}
	}
	return rankSearchHits(out, limit), nil
}

func rankSearchHits(hits []SearchHit, limit int) []SearchHit {
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].MatchCount != hits[j].MatchCount {
			return hits[i].MatchCount > hits[j].MatchCount
		}
		if !hits[i].LastActivity.Equal(hits[j].LastActivity) {
			return hits[i].LastActivity.After(hits[j].LastActivity)
		}
		return hits[i].ID < hits[j].ID
	})
	if limit > 0 && len(hits) > limit {
		return hits[:limit]
	}
	return hits
}

// unicode61 treats characters added after Unicode 6.1 as part of a word.
// Separate them in the index when the matcher sees a boundary, so an emoji
// before "error" cannot hide the word. Keep generation.body unchanged.
func ftsIndexText(body string) string {
	return strings.Map(func(r rune) rune {
		if r < utf8.RuneSelf {
			return r
		}
		if !searchWordRune(r) {
			return ' '
		}
		return unicode.ToLower(r)
	}, body)
}

var ftsWord = regexp.MustCompile(`^[a-z0-9]+$`)

func (v *readView) searchConversationsSQL(files []conversationFile, terms []string, limit int) ([]SearchHit, error) {
	// unicode61 splits punctuation and folds accents. Use one plain prefix to
	// narrow conversations, not generations: another turn can match the other terms.
	var prefix string
	for _, term := range terms {
		if len(term) > len(prefix) && ftsWord.MatchString(term) {
			prefix = term
		}
	}
	query := `SELECT rowid, conv_id, body FROM generation`
	var args []any
	if prefix != "" {
		query += ` WHERE conv_id IN (SELECT conv_id FROM gen_fts WHERE gen_fts MATCH ?)`
		args = append(args, `"`+prefix+`"*`)
	}
	rows, err := v.tx.QueryContext(v.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	scores, err := scoreSearchRows(rows, terms)
	if err != nil {
		return nil, err
	}
	var skipped int
	hits := make([]SearchHit, 0, len(scores))
	for _, f := range files {
		skipped += f.skipped
		if score := scores[f.id]; score.matchesAll() {
			hits = append(hits, SearchHit{ID: f.id, MatchCount: score.count, LastActivity: f.activity})
		}
	}
	v.logSkipped("search", skipped)
	hits = rankSearchHits(hits, limit)
	for batch := range slices.Chunk(hits, sqlInBatchSize) {
		if err := v.loadSearchHits(batch, scores, terms); err != nil {
			return nil, err
		}
	}
	return hits, nil
}

type sqlSearchScore struct {
	searchScore
	firstRowID int64
}

func scoreSearchRows(rows *sql.Rows, terms []string) (map[string]sqlSearchScore, error) {
	defer rows.Close()
	scores := map[string]sqlSearchScore{}
	for rows.Next() {
		var rowID int64
		var id, body string
		if err := rows.Scan(&rowID, &id, &body); err != nil {
			return nil, err
		}
		score := scores[id]
		if !score.match(body, terms, nil) {
			continue
		}
		// Keep the first matching turn without asking SQLite to sort the bodies.
		if score.firstRowID == 0 || rowID < score.firstRowID {
			score.firstRowID = rowID
		}
		scores[id] = score
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return scores, nil
}

func (v *readView) loadSearchHits(hits []SearchHit, scores map[string]sqlSearchScore, terms []string) error {
	byID := make(map[string]*SearchHit, len(hits))
	args := make([]any, len(hits))
	for i := range hits {
		byID[hits[i].ID] = &hits[i]
		args[i] = hits[i].ID
	}
	in := `(?` + strings.Repeat(",?", len(hits)-1) + `)`
	rows, err := v.tx.QueryContext(v.ctx, `SELECT `+conversationColumns+` FROM conversation WHERE conv_id IN `+in, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		summary, err := scanSQLConversation(rows)
		if err != nil {
			return err
		}
		hit := byID[summary.ConvID]
		hit.Title = summary.Title
		hit.TotalTokens = summary.TotalTokens
		hit.Calls = summary.Calls
		hit.Status = summary.Status
		hit.TokenBuckets = summary.TokenBuckets
		hit.Agents, err = decodeSQLStringList(summary.Agents)
		if err != nil {
			return err
		}
		hit.Models, err = decodeSQLStringList(summary.Models)
		if err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for i := range hits {
		args[i] = scores[hits[i].ID].firstRowID
	}
	rows, err = v.tx.QueryContext(v.ctx, `SELECT conv_id, raw_codec, raw FROM generation WHERE rowid IN `+in, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, codec string
		var raw []byte
		if err := rows.Scan(&id, &codec, &raw); err != nil {
			return err
		}
		line, err := decodeSQLRaw(codec, raw)
		if err != nil {
			return err
		}
		rec, ok := decodeGenerationRecord(line)
		if !ok {
			return fmt.Errorf("local sqlite: invalid generation record %d", scores[id].firstRowID)
		}
		hit := byID[id]
		hit.GenerationID = rec.gen.ID
		var score searchScore
		hit.Snippet = score.matchGeneration(rec.gen, terms)
	}
	return rows.Err()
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

type searchScore struct {
	seen  []bool
	count int
}

func (s searchScore) matchesAll() bool {
	return s.count > 0 && !slices.Contains(s.seen, false)
}

func (s *searchScore) matchGeneration(gen storedGeneration, terms []string) string {
	var snippet string
	visitGenerationSearchText(gen, func(text string) {
		s.match(text, terms, &snippet)
	})
	return snippet
}

// Keep the word boundary in sync with highlightTerms in web/src/routing.tsx.
// A leading punctuation mark can match anywhere, including the colon in "panic:".
func searchWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.IsMark(r) || unicode.Is(unicode.Co, r)
}

func (s *searchScore) match(text string, terms []string, snippet *string) bool {
	if text == "" {
		return false
	}
	lower := strings.ToLower(text)
	first, end := len(lower), 0
	for i, term := range terms {
		r, _ := utf8.DecodeRuneInString(term)
		word := searchWordRune(r)
		for from := 0; from < len(lower); {
			at := strings.Index(lower[from:], term)
			if at < 0 {
				break
			}
			at += from
			if word && at > 0 {
				prev, _ := utf8.DecodeLastRuneInString(lower[:at])
				if searchWordRune(prev) {
					from = at + 1
					continue
				}
			}
			if s.seen == nil {
				s.seen = make([]bool, len(terms))
			}
			s.seen[i] = true
			s.count++
			from = at + len(term)
			if at < first || at == first && from > end {
				first, end = at, from
			}
		}
	}
	if end > 0 && snippet != nil && *snippet == "" {
		*snippet = buildSnippet(text, lower, first, end)
	}
	return end > 0
}

type searchRecordSummary struct {
	dedupKey     string
	genID        string
	agentName    string
	modelName    string
	title        string
	hasError     bool
	activity     time.Time
	totalTokens  int64
	tokenBuckets TokenBuckets
	score        searchScore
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
func searchConversationFile(ctx context.Context, file conversationFile, terms []string) (SearchHit, bool, int, error) {
	hit := SearchHit{ID: file.id}
	agents := map[string]struct{}{}
	models := map[string]struct{}{}
	score := searchScore{seen: make([]bool, len(terms))}
	var hasError bool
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
		sum := searchRecordSummary{
			dedupKey:     rec.generationID(),
			genID:        gen.ID,
			agentName:    gen.AgentName,
			modelName:    gen.modelName(),
			title:        gen.title(),
			hasError:     gen.CallError != "",
			activity:     recordActivity(gen.summaryGeneration, r.ReceivedAt),
			totalTokens:  totalTokensForView(usage, gen.Model.Provider),
			tokenBuckets: disjointTokenUsage(usage, gen.Model.Provider),
		}
		sum.snippet = sum.score.matchGeneration(gen, terms)
		return sum, true
	}

	skipped, err := scanLatestJSONLBytes(ctx, file.path, file.size, decodeSummary, func(s searchRecordSummary) string {
		return s.dedupKey
	}, func(s searchRecordSummary) {
		hit.Calls++
		hit.TotalTokens += s.totalTokens
		hit.TokenBuckets = hit.TokenBuckets.plus(s.tokenBuckets)
		if s.agentName != "" {
			agents[s.agentName] = struct{}{}
		}
		if s.modelName != "" {
			models[s.modelName] = struct{}{}
		}
		if hit.Title == "" && s.title != "" {
			hit.Title = s.title
		}
		if s.hasError {
			hasError = true
		}
		if s.activity.After(lastActivity) {
			lastActivity = s.activity
		}
		score.count += s.score.count
		for i, seen := range s.score.seen {
			score.seen[i] = score.seen[i] || seen
		}
		if hit.Snippet == "" && s.snippet != "" {
			hit.Snippet = s.snippet
			hit.GenerationID = s.genID
		}
	})
	if err != nil || !score.matchesAll() {
		return SearchHit{}, false, skipped, err
	}
	hit.MatchCount = score.count
	hit.Agents = sortedKeys(agents)
	hit.Models = sortedKeys(models)
	hit.LastActivity = lastActivity
	hit.Status = "ok"
	if hasError {
		hit.Status = "err"
	}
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

func buildSnippet(text, lower string, first, last int) string {
	// Lowercasing can change the byte length of a rune, as in İ and i.
	matchStartRune := utf8.RuneCountInString(lower[:first])
	matchEndRune := matchStartRune + utf8.RuneCountInString(lower[first:last])
	matchStart, matchEnd := runeByteBounds(text, matchStartRune, matchEndRune)

	start := max(matchStart-snippetWindow, 0)
	for start < matchStart && !utf8.RuneStart(text[start]) {
		start++
	}
	// Cutting "stderr" to "…err" would give the viewer a false word boundary.
	if prev, _ := utf8.DecodeLastRuneInString(text[:start]); searchWordRune(prev) {
		for start < matchStart {
			r, size := utf8.DecodeRuneInString(text[start:])
			if !searchWordRune(r) {
				break
			}
			start += size
		}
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
