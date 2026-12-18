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

// fileSummary holds one conversation file's list, token, and tool projections
// against the size and modification time they were decoded at.
//
// Conversation files are append-only: appendJSONL opens with O_APPEND and
// never O_TRUNC, and nothing in the package rewrites or compacts them. So a
// file whose size and modification time both still match what an entry
// recorded holds the bytes that entry was decoded from, and can be answered
// without reopening the file.
type fileSummary struct {
	size    int64
	modTime time.Time

	// summary is the list projection. ok is false when the file held no
	// decodable record, and the list skips such a file.
	summary ConversationSummary
	ok      bool

	// points is the token-chart projection: one point per generation that
	// recorded usage, in file order. first and last are the oldest and the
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

// summaryCache holds one fileSummary per conversation file path. An entry
// is immutable once stored and is replaced whole, so a caller holding one
// keeps reading a consistent snapshot while another goroutine refreshes the
// same path. The mutex guards the maps alone: decoding runs outside it, so
// a large file cannot block a request that needs a different one.
type summaryCache struct {
	// decode reads one file into an entry. Tests replace it to observe
	// which files a read decoded; a nil value uses decodeFileSummary.
	decode func(conversationFile) (*fileSummary, error)

	mu      sync.Mutex
	entries map[string]*fileSummary
	// inflight holds the decode running for a path, so a second caller
	// waits for it rather than repeating it.
	inflight map[string]*summaryDecode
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
	return e != nil && e.size == f.size && e.modTime.Equal(f.modTime)
}

// get returns the entry for f, decoding the file when no entry exists or
// either validator differs.
//
// One decode per path runs at a time. The background warm walks the store
// in the same newest-first order a request does, so without this a request
// landing partway through a warm would catch up to the file the warm is on
// and decode every remaining file a second time.
func (c *summaryCache) get(f conversationFile) (*fileSummary, error) {
	return c.getContext(context.Background(), f, nil)
}

func (c *summaryCache) getContext(ctx context.Context, f conversationFile, reserve func() error) (*fileSummary, error) {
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
			if flight.entry.matches(f) {
				return flight.entry, nil
			}
			// The decode read a different version of the file than this
			// caller stated. Take the next turn rather than answer from it.
			continue
		}
		return c.fill(ctx, f, flight, reserve)
	}
}

// claim resolves one attempt at f under the lock. It returns a valid
// entry, or the decode already running for the path, or a decode this
// caller owns and must run.
func (c *summaryCache) claim(f conversationFile) (entry *fileSummary, flight *summaryDecode, owned bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if held := c.entries[f.path]; held.matches(f) {
		return held, nil, false
	}
	if running, ok := c.inflight[f.path]; ok {
		return nil, running, false
	}
	flight = &summaryDecode{done: make(chan struct{})}
	if c.inflight == nil {
		c.inflight = map[string]*summaryDecode{}
	}
	c.inflight[f.path] = flight
	return nil, flight, true
}

// fill runs the decode this caller claimed, stores it, and releases the
// callers waiting on it. A failed decode is not cached, so the next read
// retries the file and reports the failure itself.
func (c *summaryCache) fill(ctx context.Context, f conversationFile, flight *summaryDecode, reserve func() error) (*fileSummary, error) {
	var entry *fileSummary
	var err error
	if reserve != nil {
		err = reserve()
	}
	if err == nil {
		if c.decode != nil {
			entry, err = c.decode(f)
		} else {
			entry, err = decodeFileSummaryContext(ctx, f)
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
		c.entries[f.path] = entry
	}
	delete(c.inflight, f.path)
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
		live[f.path] = struct{}{}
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
	usage     storedUsage
	provider  string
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

func (c *toolUsageCounter) addGeneration(gen summaryGeneration, timestamp time.Time) (outputCalls int) {
	// Cursor-style results arrive in the next request's input. They must be
	// observed before Pi-style calls/results emitted in this output.
	inputByID := map[string][]toolProbeResult{}
	for _, message := range gen.ToolInput {
		for _, part := range message.Parts {
			if part.ToolResult == nil {
				continue
			}
			id := strings.TrimSpace(part.ToolResult.ToolCallID)
			if id == "" {
				c.addResult(*part.ToolResult, timestamp)
				continue
			}
			inputByID[id] = append(inputByID[id], *part.ToolResult)
		}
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
	for _, message := range gen.ToolOutput {
		for _, part := range message.Parts {
			switch {
			case part.ToolCall != nil:
				outputCalls++
				c.addCall(*part.ToolCall, timestamp)
			case part.ToolResult != nil:
				c.addResult(*part.ToolResult, timestamp)
			}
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

type numberedSummary struct {
	summaryRecord
	record        int
	fallbackCalls int
}

func decodeFileSummaryContext(ctx context.Context, f conversationFile) (*fileSummary, error) {
	entry := &fileSummary{size: f.size, modTime: f.modTime}
	agents := map[string]struct{}{}
	models := map[string]struct{}{}
	var sum ConversationSummary
	var tools toolUsageCounter
	var hasError, seen bool

	var record int
	decode := func(line []byte) (numberedSummary, bool) {
		rec, ok := decodeSummaryRecord(line)
		r := numberedSummary{summaryRecord: rec, record: record}
		record++
		// The header fallback drops both message trees, even if only the
		// prompt was malformed. Recover any calls we can still identify.
		if ok && rec.Generation.ToolOutput == nil && bytes.Contains(line, []byte(`"output"`)) {
			r.fallbackCalls = replayOutputCount(line)
		}
		return r, ok
	}
	skipped, err := scanLatestJSONLBytes(ctx, f.path, f.size, decode, numberedSummary.generationID, func(r numberedSummary) {
		gen := r.Generation
		seen = true
		if sum.ID == "" {
			sum.ID = r.ConversationID
		}
		sum.Calls++
		usage := gen.Usage.toSDK()
		sum.InputTokens += usage.InputTokens
		sum.OutputTokens += usage.OutputTokens
		tokens := totalTokensForView(usage, gen.Model.Provider)
		sum.TotalTokens += tokens
		disjoint := disjointTokenUsage(usage, gen.Model.Provider)
		sum.TokenBuckets = sum.TokenBuckets.plus(disjoint)
		name := gen.modelName()
		if sum.TokenBucketsByModel == nil {
			sum.TokenBucketsByModel = make(map[string]TokenBuckets, 1)
		}
		if sum.TotalTokensByModel == nil {
			sum.TotalTokensByModel = make(map[string]int64, 1)
		}
		// The empty key keeps unlabelled usage in the reconciliation total.
		sum.TokenBucketsByModel[name] = sum.TokenBucketsByModel[name].plus(disjoint)
		sum.TotalTokensByModel[name] += tokens

		if !gen.StartedAt.IsZero() && (sum.StartedAt.IsZero() || gen.StartedAt.Before(sum.StartedAt)) {
			sum.StartedAt = gen.StartedAt
		}
		when := recordActivity(gen, r.ReceivedAt)
		if when.After(sum.LastActivity) {
			sum.LastActivity = when
		}
		if gen.Metadata[history.MetaBackfill] != true {
			if captured := explicitActivity(gen); captured.After(sum.LastCaptureAt) {
				sum.LastCaptureAt = captured
			}
		}

		if gen.AgentName != "" {
			agents[gen.AgentName] = struct{}{}
		}
		if name != "" {
			models[name] = struct{}{}
		}
		if sum.Title == "" && gen.title() != "" {
			sum.Title = gen.title()
		}
		if gen.CallError != "" {
			hasError = true
		}
		// The conversation list uses the first workspace and branch. Codex
		// imports can change the working directory between turns.
		if sum.Workspace == "" {
			sum.Workspace = gen.Tags[cwdtag.Key]
		}
		if sum.Branch == "" {
			sum.Branch = gen.Tags["git.branch"]
		}
		if sum.repo == "" {
			sum.repo = gen.Tags[autotag.KeyRepo]
		}
		if strings.Contains(gen.AgentName, "/") {
			sum.Subagents++
		}

		timestamp := generationTime(gen, r.ReceivedAt)
		if value := gen.Tags[autotag.KeyPushes]; value != "" {
			sum.pushes = addPushes(sum.pushes, value, timestamp)
			entry.pushTouches = append(entry.pushTouches, pushTouch{timestamp: timestamp, value: value})
		}
		calls := tools.addGeneration(gen, timestamp)
		if r.fallbackCalls < 0 {
			entry.unreadableOutputs++
		} else {
			calls += r.fallbackCalls
		}
		entry.generations = append(entry.generations, periodGeneration{
			record:      r.record,
			outputCalls: calls,
			usage:       gen.Usage,
			provider:    gen.Model.Provider,
			model:       name,
			agent:       gen.AgentName,
			workspace:   gen.Tags[cwdtag.Key],
			startedAt:   gen.StartedAt,
			timestamp:   timestamp,
			activity:    when,
			hasError:    gen.CallError != "",
		})
		if paths := generationToolPaths(gen); len(paths) > 0 {
			entry.languageTouches = append(entry.languageTouches, languageTouch{Timestamp: timestamp, Paths: paths})
		}

		if p, ok := tokenUsagePoint(r.summaryRecord); ok {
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
	if !seen {
		return entry, nil // empty or all-invalid file
	}
	sum.Agents = sortedKeys(agents)
	sum.Models = sortedKeys(models)
	sum.Status = "ok"
	if hasError {
		sum.Status = "err"
	}
	if sum.ID == "" {
		sum.ID = f.id
	}
	entry.summary = sum
	entry.toolOccurrences = tools.occurrences
	entry.ok = true
	return entry, nil
}

// warmSummaries decodes every conversation file into the cache, newest
// first, so the page the viewer opens on is ready before the older store
// is. It runs in the background and never on a request path. A request that
// reaches a file the warm is decoding waits for that one decode, see get.
//
// Warming is best effort. A file that fails to decode is left uncached for
// a later request to retry and report.
func (s *Storage) warmSummaries(ctx context.Context) {
	files, err := s.conversationFiles()
	if err != nil {
		return
	}
	for _, f := range files {
		if ctx.Err() != nil {
			return
		}
		_, _ = s.summaries.get(f)
	}
}
