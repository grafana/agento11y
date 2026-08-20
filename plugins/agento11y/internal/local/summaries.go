package local

import (
	"bytes"
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/autotag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/cwdtag"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
)

// fileSummary holds list, token, and tool projections validated by JSONL
// size and modification time, or by the SQLite conversation revision.
//
// Conversation files are append-only: appendJSONL opens with O_APPEND and
// never O_TRUNC, and nothing in the package rewrites or compacts them. So a
// file whose size and modification time both still match what an entry
// recorded holds the bytes that entry was decoded from, and can be answered
// without reopening the file.
type fileSummary struct {
	size     int64
	modTime  time.Time
	revision string

	// summary is the list projection. ok is false when the file held no
	// decodable record, and the list skips such a file.
	summary ConversationSummary
	ok      bool

	// points includes every generation with a usable timestamp, even if it
	// recorded no usage. first and last are the oldest and the
	// newest point timestamp, so a reader can place the whole file against
	// a requested range without walking the points.
	points []TokenUsagePoint
	first  time.Time
	last   time.Time

	// generations is the narrow per-generation projection used to build
	// period-clipped conversation rows. toolOccurrences holds one timestamped
	// occurrence per call (or orphan result), after calls and results have been
	// paired across generations. languageTouches holds the file paths those
	// calls named, clipped on the same generation timestamp. pushTouches holds
	// each generation's git.pushes value, so branch rows can follow only the
	// pushes made in a period.
	generations     []periodGeneration
	toolOccurrences []toolOccurrence
	languageTouches []languageTouch
	pushTouches     []pushTouch

	// skipped counts the lines no projection could decode. A reader adds it
	// on every hit, so the count it reports describes the store rather than
	// the state of the cache.
	skipped int

	// A malformed output can still have a valid header and token counts.
	unreadableOutputs int
}

// bounds returns the oldest and newest token point in [since, before), and
// whether the entry holds one. Points need not be in timestamp order because
// imports preserve source record order.
func (e *fileSummary) bounds(since, before time.Time) (first, last time.Time, ok bool) {
	if len(e.points) == 0 {
		return time.Time{}, time.Time{}, false
	}
	if before.IsZero() {
		if since.IsZero() || !e.first.Before(since) {
			return e.first, e.last, true
		}
		if e.last.Before(since) {
			return time.Time{}, time.Time{}, false
		}
	}
	for _, p := range e.points {
		if !inPeriod(p.Timestamp, since, before) {
			continue
		}
		if !ok || p.Timestamp.Before(first) {
			first = p.Timestamp
		}
		if !ok || p.Timestamp.After(last) {
			last = p.Timestamp
		}
		ok = true
	}
	return first, last, ok
}

// summaryCache holds one fileSummary per JSONL path or SQLite conversation ID.
// An entry is immutable once stored and is replaced whole, so a caller holding one
// keeps reading a consistent snapshot while another goroutine refreshes the
// same path. The mutex guards the maps alone: decoding runs outside it, so
// a large file cannot block a request that needs a different one.
type summaryCache struct {
	// decode reads one file into an entry. Tests replace it to observe
	// which files a read decoded; a nil value uses the caller's decoder.
	decode func(conversationFile) (*fileSummary, error)

	mu      sync.Mutex
	entries map[string]*fileSummary
	// A decode failure applies only to the revision that produced it.
	inflight map[conversationFile]*summaryDecode
}

// summaryDecode is one decode in progress. entry and err are written
// before done is closed and read only after it, so a waiter needs no lock
// to read them.
type summaryDecode struct {
	done  chan struct{}
	entry *fileSummary
	err   error
}

// matches reports whether the entry was decoded from the bytes f names.
func (e *fileSummary) matches(f conversationFile) bool {
	return e != nil && e.size == f.size && e.modTime.Equal(f.modTime) && e.revision == f.revision && (!f.sql || e.skipped == f.skipped)
}

// get returns the entry for f, decoding the file when no entry exists or
// either validator differs.
//
// One decode per revision runs at a time. The background warm walks the store
// in the same newest-first order a request does, so without this a request
// landing partway through a warm would catch up to the file the warm is on
// and decode every remaining file a second time.
func (c *summaryCache) get(f conversationFile) (*fileSummary, error) {
	return c.getContext(context.Background(), f, nil)
}

func (c *summaryCache) getContext(ctx context.Context, f conversationFile, reserve func() error) (*fileSummary, error) {
	return c.getWithDecoder(ctx, f, reserve, decodeFileSummaryContext)
}

// getWithDecoder is getContext with the decoder for f's source. The cache's
// own decode, which tests set, takes precedence.
func (c *summaryCache) getWithDecoder(ctx context.Context, f conversationFile, reserve func() error, decode func(context.Context, conversationFile) (*fileSummary, error)) (*fileSummary, error) {
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, flight, owned := c.claim(f)
		if entry != nil {
			return entry, nil
		}
		if !owned {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-flight.done:
			}
			if flight.err != nil {
				return nil, flight.err
			}
			if flight.entry != nil {
				return flight.entry, nil
			}
			// The owner ran out of budget or canceled its request.
			continue
		}
		return c.fill(ctx, f, flight, reserve, decode)
	}
}

// claim resolves one attempt at f under the lock. It returns a valid
// entry, or the decode already running for this revision, or a decode this
// caller owns and must run.
func (c *summaryCache) claim(f conversationFile) (entry *fileSummary, flight *summaryDecode, owned bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := f.cacheKey()
	if held := c.entries[key]; held.matches(f) {
		return held, nil, false
	}
	if running, ok := c.inflight[f]; ok {
		return nil, running, false
	}
	flight = &summaryDecode{done: make(chan struct{})}
	if c.inflight == nil {
		c.inflight = map[conversationFile]*summaryDecode{}
	}
	c.inflight[f] = flight
	return nil, flight, true
}

// fill runs the decode this caller claimed, stores it, and releases the
// callers waiting on it. A failed decode is not cached, so the next read
// retries the file and reports the failure itself.
func (c *summaryCache) fill(ctx context.Context, f conversationFile, flight *summaryDecode, reserve func() error, decode func(context.Context, conversationFile) (*fileSummary, error)) (*fileSummary, error) {
	var entry *fileSummary
	var err error
	if reserve != nil {
		err = reserve()
	}
	if err == nil {
		if c.decode != nil {
			entry, err = c.decode(f)
		} else {
			entry, err = decode(ctx, f)
		}
		// A waiter's budget and cancellation are independent of this request.
		if ctx.Err() == nil {
			flight.entry, flight.err = entry, err
		}
	}

	c.mu.Lock()
	if err == nil {
		if c.entries == nil {
			c.entries = map[string]*fileSummary{}
		}
		c.entries[f.cacheKey()] = entry
	}
	delete(c.inflight, f)
	c.mu.Unlock()

	close(flight.done)
	if err != nil {
		return nil, err
	}
	return entry, nil
}

// invalidate drops the entry for path. The stat validation would catch the
// change on its own; dropping the entry on write removes the dependence on
// how finely the filesystem records modification times.
func (c *summaryCache) invalidate(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.entries, path)
}

// prune drops entries whose file is gone, using the paths the walk already
// found. Building the live set costs a map the size of the store, so it is
// skipped while the cache holds no more paths than the walk did.
//
// That test is a heuristic, not an invariant. Both readers can end their
// walk early, so an entry for a deleted file can survive until a walk sees
// more files than the cache holds. No read serves it, because a deleted
// path never comes back from a walk. It costs memory until then.
func (c *summaryCache) prune(files []conversationFile) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) <= len(files) {
		return
	}
	live := make(map[string]struct{}, len(files))
	for _, f := range files {
		live[f.cacheKey()] = struct{}{}
	}
	for path := range c.entries {
		if _, ok := live[path]; !ok {
			delete(c.entries, path)
		}
	}
}

// periodGeneration is the cached, narrow record used by period analytics.
// Its timestamp is generationTime: this, rather than completion time or file
// modification time, decides whether the generation belongs to a request.
type periodGeneration struct {
	buckets                                TokenBuckets
	inputTokens, outputTokens, totalTokens int64

	model     string
	agent     string
	workspace string
	startedAt time.Time
	timestamp time.Time
	activity  time.Time
	hasError  bool

	// Record numbers count non-empty lines before deduplication. Replays can
	// read just the winning lines without caching their arguments.
	record      int
	outputCalls int
}

type toolOccurrence struct {
	Timestamp time.Time
	CallID    string
	Name      string
	Failed    bool
}

// toolUsageCounter pairs result events to call occurrences while preserving
// duplicate call IDs. A keyed result consumes the oldest unmatched call with
// that ID; once no call remains, later cumulative copies of the same keyed
// result are ignored. Anonymous results cannot be identified as cumulative,
// so each one consumes one same-name call or becomes its own orphan.
type toolUsageCounter struct {
	occurrences      []toolOccurrence
	pendingByID      map[string][]int
	pendingAnonymous map[string][]int
	seenResultID     map[string]bool
	inputResultsByID map[string][]toolProbeResult
}

// toolEvent is one tool part the counter reads: a result in the request
// input, or a call or result in the output. The SQLite store keeps these per
// generation so summaries can be rebuilt without decoding the transcript.
type toolEvent struct {
	Output bool   `json:"o,omitempty"`
	Call   bool   `json:"c,omitempty"`
	ID     string `json:"i,omitempty"`
	Name   string `json:"n,omitempty"`
	Error  bool   `json:"e,omitempty"`
}

func (e toolEvent) result() toolProbeResult {
	return toolProbeResult{ToolCallID: e.ID, Name: e.Name, IsError: e.Error}
}

func toolEvents(gen summaryGeneration) []toolEvent {
	var events []toolEvent
	for _, message := range gen.ToolInput {
		for _, part := range message.Parts {
			if r := part.ToolResult; r != nil {
				events = append(events, toolEvent{ID: r.ToolCallID, Name: r.Name, Error: r.IsError})
			}
		}
	}
	for _, message := range gen.ToolOutput {
		for _, part := range message.Parts {
			switch {
			case part.ToolCall != nil:
				events = append(events, toolEvent{Output: true, Call: true, ID: part.ToolCall.ID, Name: part.ToolCall.Name})
			case part.ToolResult != nil:
				r := part.ToolResult
				events = append(events, toolEvent{Output: true, ID: r.ToolCallID, Name: r.Name, Error: r.IsError})
			}
		}
	}
	return events
}

func (c *toolUsageCounter) addGeneration(events []toolEvent, timestamp time.Time) (outputCalls int) {
	// Cursor-style results arrive in the next request's input. They must be
	// observed before Pi-style calls/results emitted in this output.
	inputByID := map[string][]toolProbeResult{}
	for _, event := range events {
		if event.Output {
			continue
		}
		id := strings.TrimSpace(event.ID)
		if id == "" {
			c.addResult(event.result(), timestamp)
			continue
		}
		inputByID[id] = append(inputByID[id], event.result())
	}
	if c.inputResultsByID == nil {
		c.inputResultsByID = map[string][]toolProbeResult{}
	}
	for id, current := range inputByID {
		previous := c.inputResultsByID[id]
		common := 0
		for common < len(previous) && common < len(current) && sameToolResult(previous[common], current[common]) {
			common++
		}
		// A pending reused ID does not make an unchanged cumulative result new.
		for _, result := range current[common:] {
			c.addResult(result, timestamp)
		}
		c.inputResultsByID[id] = append([]toolProbeResult(nil), current...)
	}
	// Pi can emit a result in output beside its call; preserve part order so
	// that result pairs to the call immediately before it.
	for _, event := range events {
		switch {
		case !event.Output:
		case event.Call:
			outputCalls++
			c.addCall(toolProbeCall{ID: event.ID, Name: event.Name}, timestamp)
		default:
			c.addResult(event.result(), timestamp)
		}
	}
	return outputCalls
}

func toolNameKey(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

func preferredToolSpelling(counts map[string]int) string {
	preferred := ""
	preferredCalls := -1
	for spelling, calls := range counts {
		if calls > preferredCalls || calls == preferredCalls && spelling < preferred {
			preferred = spelling
			preferredCalls = calls
		}
	}
	return preferred
}

func sameToolResult(a, b toolProbeResult) bool {
	return strings.TrimSpace(a.ToolCallID) == strings.TrimSpace(b.ToolCallID) &&
		toolNameKey(a.Name) == toolNameKey(b.Name) && a.IsError == b.IsError
}

func (c *toolUsageCounter) addCall(call toolProbeCall, timestamp time.Time) {
	id := strings.TrimSpace(call.ID)
	name := strings.TrimSpace(call.Name)
	idx := len(c.occurrences)
	c.occurrences = append(c.occurrences, toolOccurrence{Timestamp: timestamp, CallID: id, Name: name})
	if id != "" {
		if c.pendingByID == nil {
			c.pendingByID = map[string][]int{}
		}
		c.pendingByID[id] = append(c.pendingByID[id], idx)
		return
	}
	if key := toolNameKey(name); key != "" {
		if c.pendingAnonymous == nil {
			c.pendingAnonymous = map[string][]int{}
		}
		c.pendingAnonymous[key] = append(c.pendingAnonymous[key], idx)
	}
}

func (c *toolUsageCounter) addResult(result toolProbeResult, timestamp time.Time) {
	id := strings.TrimSpace(result.ToolCallID)
	name := strings.TrimSpace(result.Name)
	if id != "" {
		if pending := c.pendingByID[id]; len(pending) > 0 {
			idx := pending[0]
			c.pendingByID[id] = pending[1:]
			if c.occurrences[idx].Name == "" {
				c.occurrences[idx].Name = name
			}
			c.occurrences[idx].Failed = c.occurrences[idx].Failed || result.IsError
			if c.seenResultID == nil {
				c.seenResultID = map[string]bool{}
			}
			c.seenResultID[id] = true
			return
		}
		if c.seenResultID[id] {
			return // repeated cumulative result for an already-accounted call
		}
		if c.seenResultID == nil {
			c.seenResultID = map[string]bool{}
		}
		c.seenResultID[id] = true
		c.occurrences = append(c.occurrences, toolOccurrence{Timestamp: timestamp, CallID: id, Name: name, Failed: result.IsError})
		return
	}
	key := toolNameKey(name)
	if pending := c.pendingAnonymous[key]; key != "" && len(pending) > 0 {
		idx := pending[0]
		c.pendingAnonymous[key] = pending[1:]
		c.occurrences[idx].Failed = c.occurrences[idx].Failed || result.IsError
		return
	}
	c.occurrences = append(c.occurrences, toolOccurrence{Timestamp: timestamp, Name: name, Failed: result.IsError})
}

func toolUsage(occurrences []toolOccurrence, since, before time.Time) []ToolUsage {
	type accumulator struct {
		usage     ToolUsage
		spellings map[string]int
	}
	counts := map[string]*accumulator{}
	for _, occurrence := range occurrences {
		name := strings.TrimSpace(occurrence.Name)
		key := toolNameKey(name)
		if !inPeriod(occurrence.Timestamp, since, before) || key == "" {
			continue
		}
		entry := counts[key]
		if entry == nil {
			entry = &accumulator{spellings: map[string]int{}}
			counts[key] = entry
		}
		entry.usage.Calls++
		entry.spellings[name]++
		if occurrence.Failed {
			entry.usage.Failures++
		}
	}
	out := make([]ToolUsage, 0, len(counts))
	for _, entry := range counts {
		entry.usage.Name = preferredToolSpelling(entry.spellings)
		out = append(out, entry.usage)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// pushTouch is one generation's git.pushes value and the generation's time.
type pushTouch struct {
	timestamp time.Time
	value     string
}

// addPushes merges one git.pushes value, from a generation at the given time,
// into refs. A repo and branch keep their first position and take the commit
// of their latest push, because that is the commit its pull request shows.
// Records need not be in time order, since imports keep the source order. A
// latest push recorded without a commit, from a background push or push
// output that named none, clears the commit: an earlier one can be the branch
// point rather than what the pull request merged.
//
// The values of one tag share its generation's time but are in push order,
// newest last (see autotag.AppendPushes), so within a tag a later value always
// wins. laterPush only orders pushes from different records.
func addPushes(refs []sessionPush, value string, at time.Time) []sessionPush {
	inThisTag := map[int]bool{}
	for v := range strings.FieldsSeq(value) {
		ref, ok := gitbranch.ParseRef(v)
		if !ok {
			continue
		}
		i := slices.IndexFunc(refs, func(r sessionPush) bool {
			return r.Repo == ref.Repo && r.Branch == ref.Branch
		})
		switch {
		case i < 0:
			inThisTag[len(refs)] = true
			refs = append(refs, sessionPush{Ref: ref, At: at})
		case inThisTag[i] || laterPush(at, ref.SHA, refs[i].At, refs[i].SHA):
			inThisTag[i] = true
			refs[i].SHA, refs[i].At = ref.SHA, at
		}
	}
	return refs
}

// laterPush reports whether a push at `at` of commit sha, from one record,
// replaces the one at curAt of curSHA, from another. The later push wins.
// Equal times across records do not say which came later, so the tie goes to
// a known commit over none, and otherwise to the greater hash, which keeps the
// result independent of record and row order.
func laterPush(at time.Time, sha string, curAt time.Time, curSHA string) bool {
	if !at.Equal(curAt) {
		return at.After(curAt)
	}
	return sha > curSHA
}

// decodeFileSummary reads one per-conversation JSONL file and fills the
// list, token, and tool projections in a single pass.
func decodeFileSummary(f conversationFile) (*fileSummary, error) {
	return decodeFileSummaryContext(context.Background(), f)
}

// capturedAt is the generation's contribution to LastCaptureAt: history
// imports do not count.
func capturedAt(gen summaryGeneration) time.Time {
	if gen.Metadata[history.MetaBackfill] == true {
		return time.Time{}
	}
	return explicitActivity(gen)
}

// numberedSummary is one generation as the summary decoder sees it. record
// numbers the generation in its JSONL file, counting non-empty lines before
// deduplication.
type numberedSummary struct {
	summaryRecord
	record        int
	fallbackCalls int
}

func decodeNumberedSummary(line []byte, record int) (numberedSummary, bool) {
	rec, ok := decodeSummaryRecord(line)
	r := numberedSummary{summaryRecord: rec, record: record}
	// The header fallback drops both message trees, even if only the
	// prompt was malformed. Recover any calls we can still identify.
	if ok && rec.Generation.ToolOutput == nil && bytes.Contains(line, []byte(`"output"`)) {
		r.fallbackCalls = replayOutputCount(line)
	}
	return r, ok
}

func decodeFileSummaryContext(ctx context.Context, f conversationFile) (*fileSummary, error) {
	return decodeConversationSummary(f, func(visit func(summaryRow)) (int, error) {
		var record int
		decode := func(line []byte) (numberedSummary, bool) {
			r, ok := decodeNumberedSummary(line, record)
			record++
			return r, ok
		}
		return scanLatestJSONLBytes(ctx, f.path, f.size, decode, numberedSummary.generationID, func(r numberedSummary) {
			visit(summaryRowFromRecord(r))
		})
	})
}

// summaryProjection is what a generation adds to its conversation summary
// beyond the columns of the generation table. SQLite stores it as JSON.
type summaryProjection struct {
	Tools  []toolEvent `json:"tools,omitempty"`
	Paths  []string    `json:"paths,omitempty"`
	Pushes string      `json:"pushes,omitempty"`
	// FallbackCalls counts the output calls found after the header fallback.
	// A negative value marks an output nothing could read.
	FallbackCalls int `json:"fallback_calls,omitempty"`
	// Invalid marks a stored record the summary decoder rejects.
	Invalid bool `json:"invalid,omitempty"`
}

// summaryRow is one generation as the summary fold sees it. record is the
// JSONL line number or the SQLite rowid.
type summaryRow struct {
	generationStats
	summaryProjection
	record    int
	provider  string
	timestamp time.Time
}

func summaryRowFromRecord(r numberedSummary) summaryRow {
	gen := r.Generation
	return summaryRow{
		generationStats:   statsForGeneration(gen, r.ReceivedAt),
		summaryProjection: projectSummary(r),
		record:            r.record,
		provider:          gen.Model.Provider,
		timestamp:         generationTime(gen, r.ReceivedAt),
	}
}

func projectSummary(r numberedSummary) summaryProjection {
	gen := r.Generation
	return summaryProjection{
		Tools:         toolEvents(gen),
		Paths:         generationToolPaths(gen),
		Pushes:        gen.Tags[autotag.KeyPushes],
		FallbackCalls: r.fallbackCalls,
	}
}

// The write path folds new rows into the stored totals. Replacements and
// cold reads fold the same fields in first-seen order.
type generationStats struct {
	TokenBuckets
	InputTokens, OutputTokens, TotalTokens                  int64
	StartedAt, Activity, CapturedAt                         time.Time
	Agent, Model, Title, Workspace, Branch, Repo, CallError string
	IsSubagent                                              bool
}

func statsForGeneration(gen summaryGeneration, received string) generationStats {
	usage := gen.Usage.toSDK()
	return generationStats{
		TokenBuckets: disjointTokenUsage(usage, gen.Model.Provider),
		InputTokens:  usage.InputTokens, OutputTokens: usage.OutputTokens,
		TotalTokens: totalTokensForView(usage, gen.Model.Provider),
		StartedAt:   gen.StartedAt, Activity: recordActivity(gen, received), CapturedAt: capturedAt(gen),
		Agent: gen.AgentName, Model: gen.modelName(), Title: gen.title(), CallError: gen.CallError,
		Workspace: gen.Tags[cwdtag.Key], Branch: gen.Tags["git.branch"], Repo: gen.Tags[autotag.KeyRepo],
		IsSubagent: strings.Contains(gen.AgentName, "/"),
	}
}

type conversationTotals struct {
	TokenBuckets
	InputTokens, OutputTokens, TotalTokens int64
	StartedAt, Activity, LastCaptureAt     time.Time
	Title, Workspace, Branch, Repo, Status string
	Calls, Subagents                       int
}

func (c *conversationTotals) add(row *generationStats, agents, models map[string]struct{}) {
	c.Calls++
	c.InputTokens += row.InputTokens
	c.OutputTokens += row.OutputTokens
	c.TotalTokens += row.TotalTokens
	c.TokenBuckets = c.TokenBuckets.plus(row.TokenBuckets)
	if !row.StartedAt.IsZero() && (c.StartedAt.IsZero() || row.StartedAt.Before(c.StartedAt)) {
		c.StartedAt = row.StartedAt
	}
	if row.Activity.After(c.Activity) {
		c.Activity = row.Activity
	}
	if row.CapturedAt.After(c.LastCaptureAt) {
		c.LastCaptureAt = row.CapturedAt
	}
	if row.Agent != "" {
		agents[row.Agent] = struct{}{}
	}
	if row.Model != "" {
		models[row.Model] = struct{}{}
	}
	if c.Title == "" {
		c.Title = row.Title
	}
	// The conversation list uses the first workspace and branch. Codex
	// imports can change the working directory between turns.
	if c.Workspace == "" {
		c.Workspace = row.Workspace
	}
	if c.Branch == "" {
		c.Branch = row.Branch
	}
	if c.Repo == "" {
		c.Repo = row.Repo
	}
	if row.IsSubagent {
		c.Subagents++
	}
	if row.CallError != "" {
		c.Status = "err"
	} else if c.Status == "" {
		c.Status = "ok"
	}
}

func (c conversationTotals) summary(id string, agents, models []string, byModel map[string]TokenBuckets) ConversationSummary {
	return ConversationSummary{
		ID: id, Agents: agents, Models: models, Title: c.Title, Status: c.Status,
		Workspace: c.Workspace, Branch: c.Branch, repo: c.Repo, Calls: c.Calls, Subagents: c.Subagents,
		StartedAt: c.StartedAt, LastActivity: c.Activity, LastCaptureAt: c.LastCaptureAt,
		InputTokens: c.InputTokens, OutputTokens: c.OutputTokens, TotalTokens: c.TotalTokens,
		TokenBuckets: c.TokenBuckets, TokenBucketsByModel: byModel,
	}
}
func decodeConversationSummary(f conversationFile, scan func(func(summaryRow)) (int, error)) (*fileSummary, error) {
	entry := &fileSummary{size: f.size, modTime: f.modTime, revision: f.revision}
	agents := map[string]struct{}{}
	models := map[string]struct{}{}
	var totals conversationTotals
	var pushes []sessionPush
	byModel := make(map[string]TokenBuckets, 1)
	var tools toolUsageCounter

	skipped, err := scan(func(r summaryRow) {
		totals.add(&r.generationStats, agents, models)
		// The empty key keeps unlabelled usage in the reconciliation total.
		byModel[r.Model] = byModel[r.Model].plus(r.TokenBuckets)

		timestamp := r.timestamp
		if r.Pushes != "" {
			pushes = addPushes(pushes, r.Pushes, timestamp)
			entry.pushTouches = append(entry.pushTouches, pushTouch{timestamp: timestamp, value: r.Pushes})
		}
		calls := tools.addGeneration(r.Tools, timestamp)
		if r.FallbackCalls < 0 {
			entry.unreadableOutputs++
		} else {
			calls += r.FallbackCalls
		}
		entry.generations = append(entry.generations, periodGeneration{
			record:       r.record,
			outputCalls:  calls,
			buckets:      r.TokenBuckets,
			inputTokens:  r.InputTokens,
			outputTokens: r.OutputTokens,
			totalTokens:  r.TotalTokens,
			model:        r.Model,
			agent:        r.Agent,
			workspace:    r.Workspace,
			startedAt:    r.StartedAt,
			timestamp:    timestamp,
			activity:     r.Activity,
			hasError:     r.CallError != "",
		})
		if len(r.Paths) > 0 {
			entry.languageTouches = append(entry.languageTouches, languageTouch{Timestamp: timestamp, Paths: r.Paths})
		}

		// A point needs a timestamp that bucketing can place.
		if !timestamp.IsZero() && nanosRepresentable(timestamp) {
			p := TokenUsagePoint{Timestamp: timestamp, Model: r.Model, Provider: r.provider, Calls: 1, TokenBuckets: r.TokenBuckets}
			entry.points = append(entry.points, p)
			if entry.first.IsZero() || p.Timestamp.Before(entry.first) {
				entry.first = p.Timestamp
			}
			if p.Timestamp.After(entry.last) {
				entry.last = p.Timestamp
			}
		}
	})
	entry.skipped = skipped
	if err != nil {
		return nil, err
	}
	if totals.Calls == 0 {
		return entry, nil // empty or all-invalid file
	}
	// The file name determines where a reader can open the conversation,
	// even if an old record names a different conversation in its envelope.
	entry.summary = totals.summary(f.id, sortedKeys(agents), sortedKeys(models), byModel)
	entry.summary.pushes = pushes
	entry.toolOccurrences = tools.occurrences
	entry.ok = true
	return entry, nil
}

// warmSummaries starts with the newest conversations. Failed decodes stay
// uncached so the next request can retry them and report the error.
func (s *Storage) warmSummaries(ctx context.Context) (bool, error) {
	for {
		v, err := s.beginRead(ctx)
		if err != nil {
			return false, err
		}
		files, err := v.queryConversationFiles()
		v.close()
		if err != nil {
			return false, err
		}
		sqlReads := v.tx != nil
		switched := false
		for _, f := range files {
			if err := ctx.Err(); err != nil {
				return sqlReads, err
			}
			if sqlReads {
				s.warmSQLSummary(ctx, f.id)
				continue
			}
			if ready, err := s.sqliteReadsReady(); err != nil {
				return false, err
			} else if ready {
				switched = true
				break
			}
			_, _ = s.summaries.getContext(ctx, f, nil)
		}
		if !switched {
			return sqlReads, ctx.Err()
		}
	}
}

// A transaction across the whole warm would prevent SQLite from recycling
// its write-ahead log. Read the current revision again in each short transaction.
func (s *Storage) warmSQLSummary(ctx context.Context, id string) {
	v, err := s.beginRead(ctx)
	if err != nil {
		return
	}
	defer v.close()
	if f, ok, err := v.conversationFileByID(id); err == nil && ok {
		_, _ = v.summaryEntryContext(ctx, f, nil)
	}
}
