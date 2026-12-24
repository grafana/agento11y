package local

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/gitbranch"
)

// ConversationSummary is one row in the viewer's list screen. Numeric
// fields are raw so the client can format them (k/M, ms/s/m) and reuse
// them for tooltips, sort, and the activity histogram.
type ConversationSummary struct {
	ID           string    `json:"id"`
	Title        string    `json:"title,omitempty"`
	StartedAt    time.Time `json:"started_at"`
	LastActivity time.Time `json:"last_activity"`
	// LastCaptureAt is the latest started_at or completed_at of a model call
	// the receiver captured. History imports and receipt times do not count:
	// an import can be stamped with the time it ran, not when the call did.
	LastCaptureAt time.Time `json:"last_capture_at,omitzero"`
	Calls         int       `json:"calls"`
	InputTokens   int64     `json:"input_tokens"`
	OutputTokens  int64     `json:"output_tokens"`
	TotalTokens   int64     `json:"total_tokens"`
	// TokenBuckets sums the disjoint per-generation buckets across the
	// conversation, for the list's token breakdown tooltip.
	TokenBuckets        TokenBuckets            `json:"token_buckets"`
	TokenBucketsByModel map[string]TokenBuckets `json:"token_buckets_by_model,omitempty"`
	Agents              []string                `json:"agents"`
	Models              []string                `json:"models"`
	// Status is "ok" or "err". "err" means at least one generation in
	// the conversation recorded a call_error.
	Status string `json:"status"`
	// Workspace is the session's working directory (the cwd tag); Branch
	// is the git.branch tag. The viewer groups and filters the list by
	// these. Subagents is the number of subagent steps (generations whose
	// agent_name carries a "parent/child" suffix) — a cheap signal for
	// flagging orchestration-heavy conversations in the list.
	Workspace string `json:"workspace,omitempty"`
	Branch    string `json:"branch,omitempty"`
	Subagents int    `json:"subagents,omitempty"`
	// languageFiles counts distinct in-period paths per language id.
	// unclassifiedFiles counts paths that were not a known language.
	// Both stay off the JSON payload; language_rows is the client contract.
	languageFiles     map[string]int
	unclassifiedFiles int
	// repo is the first recorded repo tag. pushes holds the branches the
	// session's generations pushed (the git.pushes tag), one per repo and
	// branch in first-push order, each with its newest known commit. Branch
	// rows use both; neither is on the JSON payload.
	repo   string
	pushes []sessionPush
}

// ConversationMetricsAggregate contains exact KPI totals across every
// conversation matched by a metrics query, before its row limit.
type ConversationMetricsAggregate struct {
	Calls               int                     `json:"calls"`
	Errored             int                     `json:"errored"`
	Agents              int                     `json:"agents"`
	AgentHosts          []string                `json:"agent_hosts"`
	Workspaces          int                     `json:"workspaces"`
	TokenBuckets        TokenBuckets            `json:"token_buckets"`
	TokenBucketsByModel map[string]TokenBuckets `json:"token_buckets_by_model"`
	Models              []string                `json:"models"`
	WorkspaceRows       []WorkspaceAggregate    `json:"workspace_rows"`
	BranchRows          []BranchAggregate       `json:"branch_rows"`
	// LanguageRows splits the same token totals by the files each session
	// touched. LanguageShared is the unattributed remainder. LanguageSessions
	// is the session-share denominator (every matched conversation).
	LanguageRows     []LanguageAggregate `json:"language_rows"`
	LanguageShared   LanguageAggregate   `json:"language_shared"`
	LanguageSessions int                 `json:"language_sessions"`
}

type WorkspaceAggregate struct {
	Path                string                  `json:"path"`
	Sessions            int                     `json:"sessions"`
	TokenBuckets        TokenBuckets            `json:"token_buckets"`
	TokenBucketsByModel map[string]TokenBuckets `json:"token_buckets_by_model"`
	DurationSeconds     float64                 `json:"duration_seconds"`
	LastActivity        time.Time               `json:"last_activity"`
}

// BranchAggregate is one branch group in conversation metrics. A branch a
// session pushed is keyed by Repo and Name, whichever checkout pushed it, and
// Workspace is a local checkout of that repo to read merge status in. Any
// other branch is keyed by Workspace and Name, so the same branch name in two
// workspaces stays two rows. See aggregateBranches.
type BranchAggregate struct {
	Name      string `json:"name"`
	Repo      string `json:"repo,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	// Head is the newest commit a session pushed to the branch, when the
	// push recorded one. Merge status uses it once the branch is deleted.
	Head                string                  `json:"head,omitempty"`
	Sessions            int                     `json:"sessions"`
	TokenBuckets        TokenBuckets            `json:"token_buckets"`
	TokenBucketsByModel map[string]TokenBuckets `json:"token_buckets_by_model"`
	DurationSeconds     float64                 `json:"duration_seconds"`
	LastActivity        time.Time               `json:"last_activity"`
	// MergeStatus is default, merged, open, or closed against the
	// workspace's current git default branch. Empty when git cannot tell.
	MergeStatus string `json:"merge_status,omitempty"`
}

// GenerationView is one step in the conversation thread.
//
// Messages is the display-order thread for the local viewer. Input and
// Output keep the raw SDK split: user/tool-result messages on input,
// assistant messages on output. They are empty under the default
// metadata_only mode, in which case the viewer should fall back to the
// token counts and tool preview.
type GenerationView struct {
	CWD             string    `json:"cwd,omitempty"`
	Imported        bool      `json:"imported,omitempty"`
	GenerationID    string    `json:"generation_id"`
	RecordVersion   string    `json:"record_version,omitempty"`
	AgentName       string    `json:"agent_name,omitempty"`
	Model           string    `json:"model,omitempty"`
	Provider        string    `json:"provider,omitempty"`
	StartedAt       time.Time `json:"started_at"`
	CompletedAt     time.Time `json:"completed_at"`
	DurationSeconds float64   `json:"duration_seconds"`
	InputTokens     int64     `json:"input_tokens"`
	OutputTokens    int64     `json:"output_tokens"`
	TotalTokens     int64     `json:"total_tokens"`
	// TokenBuckets is this step's disjoint usage split, so the viewer
	// can show where the step's tokens went (cache hit vs fresh input).
	TokenBuckets TokenBuckets        `json:"token_buckets"`
	Messages     []agento11y.Message `json:"messages,omitempty"`
	Input        []agento11y.Message `json:"input,omitempty"`
	Output       []agento11y.Message `json:"output,omitempty"`
	Tools        []string            `json:"tools,omitempty"`
	ToolPreview  string              `json:"tool_preview,omitempty"`
	// Skills is the on-demand skill set this generation loaded. Unlike
	// Tools (derived from message content) it is read from the
	// generation's `skills` field. Empty for the common no-skill turn.
	Skills     []SkillView `json:"skills,omitempty"`
	StopReason string      `json:"stop_reason,omitempty"`
	CallError  string      `json:"call_error,omitempty"`
	// ParentGenerationIDs links this step to the generation(s) that
	// caused it. A cross-agent edge (parent has a different agent_name)
	// marks a subagent launch; same-agent edges chain a single agent's
	// steps. The viewer uses these to build the subagent tree/timeline.
	ParentGenerationIDs []string `json:"parent_generation_ids,omitempty"`
	// ThinkingEnabled reports that the model reasoned on this step. Claude
	// Code transcripts record the flag but not the reasoning text, so the
	// viewer can note "reasoning used" even when no thinking part exists.
	ThinkingEnabled bool `json:"thinking_enabled,omitempty"`
}

// SkillView is one skill a generation loaded, as shown in the viewer.
// Name is the full invoked string, plugin-qualified for plugin skills
// (e.g. "workflow-toolkit:code-review"); the client splits the plugin
// prefix for display.
type SkillView struct {
	Name        string `json:"name"`
	ID          string `json:"id,omitempty"`
	Description string `json:"description,omitempty"`
	Version     string `json:"version,omitempty"`
}

// ConversationDetail is the payload for the detail screen — the
// conversation header plus its chronological generation list.
type ConversationDetail struct {
	ID          string           `json:"id"`
	Title       string           `json:"title,omitempty"`
	Generations []GenerationView `json:"generations"`
	// Resume is nil for conversations no supported agent recorded.
	Resume *ResumeInfo `json:"resume,omitempty"`
	// ChildGenerationIDs lists the subagent generations in display order.
	// The viewer cannot see the subagent tag, which is the only mark on a
	// Claude sidechain without attribution.
	ChildGenerationIDs []string `json:"child_generation_ids,omitempty"`
}

// ConversationListOptions selects rows for list and metrics queries. Limit
// caps returned rows; exact list filters and metrics aggregation can decode
// the full candidate set before applying it.
type ConversationListOptions struct {
	// Limit caps how many matching conversations are returned. Exact requests
	// apply their filters before a candidate counts toward this cap. ≤ 0 means
	// unbounded.
	Limit int
	// Since is inclusive. Plain list requests without facets compare it with
	// last activity. Exact Sessions, analytics, and faceted list queries compare
	// generation or reconciled tool-observation timestamps. Zero means no lower
	// bound.
	Since time.Time
	// Before is an exclusive generation-time upper bound for analytics and
	// exact Sessions queries.
	Before time.Time
	// Workspace filters analytics and exact Sessions queries when non-nil. A
	// pointer to the empty string selects conversations whose lifetime cwd is
	// unknown.
	Workspace *string
	// Branch selects the sessions behind one Analytics branch row, with the
	// same scope and presence rule as Workspace: exact and case-sensitive, and
	// a pointer to the empty string selects sessions without a recorded
	// branch. Without Repo it is a workspace row: the session's recorded
	// git.branch, for sessions that pushed nothing. With Repo it is a pushed
	// row: see branchRowFilter.
	Branch *string
	// Repo names a pushed branch row's repo, as `owner/name`. It applies only
	// with Branch.
	Repo *string
	// Tool keeps conversations with a matching observation, ignoring capitalization.
	// ConversationMetrics always applies it; ListConversations applies it only
	// when Exact is true. A non-nil pointer to an empty string matches no valid
	// tool.
	Tool *string
	// Skill selects an explicit reconciled skill identity, trimming whitespace
	// but preserving case and namespaces. A present blank value matches nothing.
	// Like Tool, lists apply it only when Exact is true; metrics always do.
	Skill *string
	// Order selects the metrics row order. "tokens" uses tokens in the
	// requested time range, counted once. Empty keeps newest activity first.
	Order string
	// Exact applies the workspace, branch, tool/skill, and half-open generation-time filters
	// before Limit. The plain list leaves this false to retain its bounded
	// file-order fast path.
	Exact bool
	// Agent keeps conversations containing an agent whose name before the first
	// "/" equals this value. For example, "pi" matches "pi/explore". Empty means
	// no filter.
	Agent string
	// Model keeps conversations that recorded this exact model name. Empty
	// means no filter.
	Model string
	// Status keeps conversations whose derived status equals this value, "ok"
	// or "err". Empty means no filter.
	Status string
	// MinSubagents keeps conversations with at least this many subagent steps.
	// Zero means no filter.
	MinSubagents int
	// After resumes the list strictly after this row in file order. Nil starts
	// at the newest file. Only ListConversationsPage reads it.
	After *ConversationCursor
}

// ConversationCursor is the last row of a list page: its file modification
// time, or sort_activity in SQLite, and conversation ID, the pair the list
// orders by.
type ConversationCursor struct {
	ModTime time.Time `json:"t"`
	ID      string    `json:"id"`
}

// precedes reports whether f sorts at or before the cursor row.
func (c ConversationCursor) precedes(f conversationFile) bool {
	if !f.modTime.Equal(c.ModTime) {
		return f.modTime.After(c.ModTime)
	}
	return f.id <= c.ID
}

func (opts ConversationListOptions) matchesFacets(sum ConversationSummary) bool {
	if opts.Agent != "" && !agentHostListed(sum.Agents, opts.Agent) {
		return false
	}
	if opts.Model != "" && !slices.Contains(sum.Models, opts.Model) {
		return false
	}
	if opts.Status != "" && sum.Status != opts.Status {
		return false
	}
	return sum.Subagents >= opts.MinSubagents
}

func (opts ConversationListOptions) hasFacets() bool {
	return opts.Agent != "" || opts.Model != "" || opts.Status != "" || opts.MinSubagents > 0
}

// facetsMatch tests the facets against the period-clipped summary whenever the
// request names a period, and against the lifetime summary otherwise. A tool
// observation without an in-period generation uses the same zero-usage summary
// as ConversationMetrics. Both conversation endpoints answer one Sessions
// screen, so a facet selecting a different set on each would leave a row in the
// table that the totals above it do not count: a conversation whose only
// errored or subagent generation falls outside the window fails the facet on
// both.
func (opts ConversationListOptions) facetsMatch(entry *fileSummary, match *toolMatch) bool {
	if !opts.hasFacets() {
		return true
	}
	if opts.Since.IsZero() && opts.Before.IsZero() {
		return opts.matchesFacets(entry.summary)
	}
	clipped, ok := clippedConversationSummary(entry, opts.Since, opts.Before)
	if !ok && match != nil {
		clipped = toolCallOnlySummary(entry, *match)
		ok = true
	}
	return ok && opts.matchesFacets(clipped)
}

// Keep the split at the first "/" aligned with aggregateConversationMetrics
// and web/src/shell.tsx's agentHosts so the UI and aggregate group agents by
// the same host name.
func agentHostListed(agents []string, host string) bool {
	for _, agent := range agents {
		if name, _, _ := strings.Cut(agent, "/"); name == host {
			return true
		}
	}
	return false
}

// ToolUsage is one tool's totals within a conversation.
type ToolUsage struct {
	Name     string `json:"name"`
	Calls    int    `json:"calls"`
	Failures int    `json:"failures"`
}

// ConversationToolUsage is one row returned by the tool metrics endpoint.
type ConversationToolUsage struct {
	ID    string      `json:"id"`
	Tools []ToolUsage `json:"tools"`
}

// ListConversations produces one ConversationSummary per conversation
// file, newest-first by file modification time, or by stored activity once
// reads use SQLite, with ties broken by conversation id, so paging is
// deterministic. total counts conversation files before filters and Limit,
// so a caller still knows whether the store is empty. A missing directory
// returns an empty slice and a zero total.
//
// A plain list without facets can stop decoding at Limit because file
// modification time and last activity agree. An exact or faceted Sessions
// request instead filters generation or reconciled tool observations before
// Limit; it still returns each matching conversation's lifetime summary.
func (s *Storage) ListConversations(ctx context.Context, opts ConversationListOptions) (page []ConversationSummary, total int, err error) {
	opts.After = nil
	page, _, total, err = s.listConversations(ctx, opts, opts.Limit)
	return page, total, err
}

// ListConversationsPage is ListConversations resumed after opts.After. It
// reads one matching row past Limit, so next is nil exactly when no further
// row matches. Rows changed between pages can move ahead of the cursor: the
// pages are not a snapshot.
func (s *Storage) ListConversationsPage(ctx context.Context, opts ConversationListOptions) (page []ConversationSummary, next *ConversationCursor, total int, err error) {
	want := opts.Limit
	if want > 0 {
		want++
	}
	page, files, total, err := s.listConversations(ctx, opts, want)
	if err != nil {
		return nil, nil, 0, err
	}
	if opts.Limit > 0 && len(page) > opts.Limit {
		page = page[:opts.Limit]
		last := files[opts.Limit-1]
		next = &ConversationCursor{ModTime: last.modTime, ID: last.id}
	}
	return page, next, total, nil
}

// listConversations returns up to limit matching rows and the file each came
// from. limit ≤ 0 is unbounded.
func (s *Storage) listConversations(ctx context.Context, opts ConversationListOptions, limit int) ([]ConversationSummary, []conversationFile, int, error) {
	v, err := s.beginRead(ctx)
	if err != nil {
		return nil, nil, 0, err
	}
	defer v.close()
	if v.tx != nil && !opts.Exact && !opts.hasFacets() {
		return v.listConversationsSQL(ctx, opts, limit)
	}
	files, err := v.queryConversationFiles()
	if err != nil {
		return nil, nil, 0, err
	}
	total := len(files)
	candidates := files
	if opts.After != nil {
		cursor := *opts.After
		candidates = files[sort.Search(len(files), func(i int) bool { return !cursor.precedes(files[i]) }):]
	}
	capacity := len(candidates)
	if limit > 0 && limit < capacity {
		capacity = limit
	}
	out := make([]ConversationSummary, 0, capacity)
	sources := make([]conversationFile, 0, capacity)
	var toolMatches map[string]toolMatch
	var branchRows branchRowFilter
	if opts.Exact {
		toolMatches, err = v.conversationExecutionMatches(ctx, opts)
		if err != nil {
			return nil, nil, 0, err
		}
		branchRows, err = v.branchRows(ctx, opts, workspaceRepos{}, toolMatches)
		if err != nil {
			return nil, nil, 0, err
		}
	}
	var skipped int
	defer func() { s.logSkipped("list conversations", skipped) }()
	for _, f := range candidates {
		// A tool sidecar can be newer than its conversation.
		if opts.Tool == nil && opts.Skill == nil && f.before(opts.Since) {
			continue
		}
		entry, err := v.summaryEntryContext(ctx, f, nil)
		if err != nil {
			return nil, nil, 0, err
		}
		skipped += entry.skipped
		if !entry.ok {
			continue // empty or all-invalid file
		}
		var matchedTool *toolMatch
		if opts.Exact {
			if !workspaceMatches(entry.summary.Workspace, opts.Workspace) || !branchRows.matches(withPeriodPushes(entry, opts.Since, opts.Before)) {
				continue
			}
			if opts.Tool != nil || opts.Skill != nil {
				match, matched := toolMatches[f.id]
				if !matched {
					continue
				}
				matchedTool = &match
			} else if (!opts.Since.IsZero() || !opts.Before.IsZero()) && !entryHasGenerationInPeriod(entry, opts.Since, opts.Before) {
				continue
			}
		}
		if !opts.facetsMatch(entry, matchedTool) {
			continue
		}
		out = append(out, entry.summary)
		sources = append(sources, f)
		if limit > 0 && len(out) == limit {
			break
		}
	}
	return out, sources, total, nil
}

func entryHasGenerationInPeriod(entry *fileSummary, since, before time.Time) bool {
	for _, generation := range entry.generations {
		if inPeriod(generation.timestamp, since, before) {
			return true
		}
	}
	return false
}

// toolMatch records the first and last matching tool/skill observation timestamps.
// Reconciliation can put an observation inside the requested period while all
// generation timestamps are outside it, so metrics use these bounds for the
// resulting zero-usage row.
type toolMatch struct {
	first, last time.Time
}

func (v *readView) conversationExecutionMatches(ctx context.Context, opts ConversationListOptions) (map[string]toolMatch, error) {
	var accepts func(toolObservation) bool
	switch {
	case opts.Skill != nil:
		key := skillNameKey(*opts.Skill)
		accepts = func(observation toolObservation) bool {
			return key != "" && skillObservationName(observation) == key && nanosRepresentable(observation.Timestamp)
		}
	case opts.Tool != nil:
		key := toolNameKey(*opts.Tool)
		accepts = func(observation toolObservation) bool {
			return key != "" && toolNameKey(observation.Name) == key
		}
	default:
		return nil, nil
	}
	observations, err := v.toolObservations(ctx)
	if err != nil {
		return nil, err
	}
	matches := map[string]toolMatch{}
	for _, observation := range observations {
		if observation.HasSession && accepts(observation) && inPeriod(observation.Timestamp, opts.Since, opts.Before) &&
			workspaceMatches(observation.Workspace, opts.Workspace) {
			match, seen := matches[observation.ConversationID]
			if !seen || observation.Timestamp.Before(match.first) {
				match.first = observation.Timestamp
			}
			if observation.Timestamp.After(match.last) {
				match.last = observation.Timestamp
			}
			matches[observation.ConversationID] = match
		}
	}
	return matches, nil
}

// toolCallOnlySummary represents a conversation whose matching tool observation
// is inside the period while all generations are outside it. Observation times
// bound the row. Calls, token usage, agents, models, errors, and subagent counts
// stay empty or zero. The aggregate counts the session but attributes no
// out-of-period usage.
func toolCallOnlySummary(entry *fileSummary, match toolMatch) ConversationSummary {
	return ConversationSummary{
		ID:        entry.summary.ID,
		Title:     entry.summary.Title,
		Workspace: entry.summary.Workspace,
		Branch:    entry.summary.Branch,
		// No generation is in the period, so neither is a push: branch rows
		// follow only the pushes of the period, as withPeriodPushes does.
		repo:                entry.summary.repo,
		Status:              "ok",
		StartedAt:           match.first,
		LastActivity:        match.last,
		Agents:              []string{},
		Models:              []string{},
		TokenBucketsByModel: map[string]TokenBuckets{},
	}
}

// ConversationMetrics returns lifetime conversation metadata. Fields derived
// from generations are clipped to [Since, Before). matched counts
// matching conversations before Limit. Rows use newest activity by default.
// Order "tokens" uses tokens in the requested time range, counted once. IDs
// break ties.
//
// The agent, model, status and subagent facets are tested against the clipped
// summary, so a conversation whose only error or subagent step falls outside
// the period does not match one. ListConversations tests a period request the
// same way, so both endpoints select one set.
//
// A tool or skill filter selects on the observation's own timestamp, which a reconciled
// span can place outside its generation's period. Such a conversation is kept
// with zero usage and the call times as its bounds, so the list and these
// totals still count one set.
func (s *Storage) ConversationMetrics(ctx context.Context, opts ConversationListOptions) ([]ConversationSummary, int, ConversationMetricsAggregate, error) {
	v, err := s.beginRead(ctx)
	if err != nil {
		return nil, 0, ConversationMetricsAggregate{}, err
	}
	defer v.close()
	files, err := v.queryConversationFiles()
	if err != nil {
		return nil, 0, ConversationMetricsAggregate{}, err
	}
	toolMatches, err := v.conversationExecutionMatches(ctx, opts)
	if err != nil {
		return nil, 0, ConversationMetricsAggregate{}, err
	}
	// The branch filter and the aggregate share the checkout reads.
	repos := workspaceRepos{}
	branchRows, err := v.branchRows(ctx, opts, repos, toolMatches)
	if err != nil {
		return nil, 0, ConversationMetricsAggregate{}, err
	}
	out := make([]ConversationSummary, 0, len(files))
	var skipped int
	defer func() { s.logSkipped("conversation metrics", skipped) }()
	for _, f := range files {
		// A tool sidecar can be newer than its conversation file, so a
		// tool/skill-filtered walk must inspect every candidate, as the list does.
		if opts.Tool == nil && opts.Skill == nil && f.before(opts.Since) {
			continue
		}
		entry, err := v.summaryEntryContext(ctx, f, nil)
		if err != nil {
			return nil, 0, ConversationMetricsAggregate{}, err
		}
		skipped += entry.skipped
		if !entry.ok || !workspaceMatches(entry.summary.Workspace, opts.Workspace) {
			continue
		}
		match, matchedTool := toolMatches[f.id]
		if (opts.Tool != nil || opts.Skill != nil) && !matchedTool {
			continue
		}
		summary, ok := clippedConversationSummary(entry, opts.Since, opts.Before)
		if !ok {
			if opts.Tool == nil && opts.Skill == nil {
				continue
			}
			summary = toolCallOnlySummary(entry, match)
		}
		if opts.matchesFacets(summary) && branchRows.matches(summary) {
			out = append(out, summary)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if opts.Order == "tokens" {
			iTokens := out[i].TokenBuckets.total()
			jTokens := out[j].TokenBuckets.total()
			if iTokens != jTokens {
				return iTokens > jTokens
			}
		} else if !out[i].LastActivity.Equal(out[j].LastActivity) {
			return out[i].LastActivity.After(out[j].LastActivity)
		}
		return out[i].ID < out[j].ID
	})
	matched := len(out)
	aggregate := aggregateConversationMetrics(out, repos)
	if opts.Limit > 0 && len(out) > opts.Limit {
		out = out[:opts.Limit]
	}
	return out, matched, aggregate, nil
}

// aggregateConversationMetrics totals rows. repos caches the checkout reads of
// the branch rows; nil starts an empty cache.
func aggregateConversationMetrics(rows []ConversationSummary, repos workspaceRepos) ConversationMetricsAggregate {
	aggregate := ConversationMetricsAggregate{
		AgentHosts:          []string{},
		TokenBucketsByModel: map[string]TokenBuckets{},
		Models:              []string{},
		WorkspaceRows:       []WorkspaceAggregate{},
		BranchRows:          []BranchAggregate{},
	}
	agents := map[string]struct{}{}
	models := map[string]struct{}{}
	workspaces := map[string]*WorkspaceAggregate{}
	for _, row := range rows {
		aggregate.Calls += row.Calls
		if row.Status == "err" {
			aggregate.Errored++
		}
		aggregate.TokenBuckets = aggregate.TokenBuckets.plus(row.TokenBuckets)
		for model, buckets := range row.TokenBucketsByModel {
			aggregate.TokenBucketsByModel[model] = aggregate.TokenBucketsByModel[model].plus(buckets)
		}
		for _, agent := range row.Agents {
			host, _, _ := strings.Cut(agent, "/")
			if host != "" {
				agents[host] = struct{}{}
			}
		}
		for _, model := range row.Models {
			models[model] = struct{}{}
		}
		workspace := workspaces[row.Workspace]
		if workspace == nil {
			workspace = &WorkspaceAggregate{
				Path:                row.Workspace,
				TokenBucketsByModel: map[string]TokenBuckets{},
			}
			workspaces[row.Workspace] = workspace
		}
		workspace.Sessions++
		workspace.TokenBuckets = workspace.TokenBuckets.plus(row.TokenBuckets)
		for model, buckets := range row.TokenBucketsByModel {
			workspace.TokenBucketsByModel[model] = workspace.TokenBucketsByModel[model].plus(buckets)
		}
		if !row.StartedAt.IsZero() && !row.LastActivity.IsZero() && !row.LastActivity.Before(row.StartedAt) {
			workspace.DurationSeconds += row.LastActivity.Sub(row.StartedAt).Seconds()
		}
		if row.LastActivity.After(workspace.LastActivity) {
			workspace.LastActivity = row.LastActivity
		}
	}
	aggregate.AgentHosts = sortedKeys(agents)
	aggregate.Agents = len(aggregate.AgentHosts)
	aggregate.Models = sortedKeys(models)
	aggregate.Workspaces = len(workspaces)
	aggregate.LanguageRows, aggregate.LanguageShared, aggregate.LanguageSessions = aggregateLanguageMix(rows)
	for _, workspace := range workspaces {
		aggregate.WorkspaceRows = append(aggregate.WorkspaceRows, *workspace)
	}
	sort.Slice(aggregate.WorkspaceRows, func(i, j int) bool {
		if !aggregate.WorkspaceRows[i].LastActivity.Equal(aggregate.WorkspaceRows[j].LastActivity) {
			return aggregate.WorkspaceRows[i].LastActivity.After(aggregate.WorkspaceRows[j].LastActivity)
		}
		return aggregate.WorkspaceRows[i].Path < aggregate.WorkspaceRows[j].Path
	})
	aggregate.BranchRows = aggregateBranches(rows, repos)
	return aggregate
}

// annotateBranchMergeStatus fills MergeStatus in two passes. The first reads
// every row by name. The second checks the pushed commit of each row the first
// found closed, which can need several git calls per branch, so it runs only
// after every open branch had its turn, and within its own time limit.
func annotateBranchMergeStatus(rows []BranchAggregate) {
	stop := time.Now().Add(12 * time.Second)
	byWorkspace := map[string]*gitbranch.RepoMerges{}
	for i := range rows {
		workspace := rows[i].Workspace
		state := byWorkspace[workspace]
		if state == nil {
			if time.Now().After(stop) {
				continue
			}
			state = gitbranch.InspectMerges(workspace)
			byWorkspace[workspace] = state
		}
		rows[i].MergeStatus = state.Status(rows[i].Name)
	}
	stop = time.Now().Add(4 * time.Second)
	for _, state := range byWorkspace {
		state.LimitCommitChecks(stop)
	}
	for _, i := range commitCheckOrder(rows, byWorkspace) {
		if time.Now().After(stop) {
			break
		}
		rows[i].MergeStatus = byWorkspace[rows[i].Workspace].StatusAt(rows[i].Name, rows[i].Head)
	}
}

// commitCheckOrder lists the rows whose pushed commit the second pass checks,
// grouped by workspace in the order each first appears, newest first within
// it. A workspace's commit budget is a deadline from its first check, so its
// checks run back to back rather than interleaved with other workspaces'.
func commitCheckOrder(rows []BranchAggregate, states map[string]*gitbranch.RepoMerges) []int {
	var workspaces []string
	byWorkspace := map[string][]int{}
	for i, row := range rows {
		if row.MergeStatus != gitbranch.MergeClosed || row.Head == "" || states[row.Workspace] == nil {
			continue
		}
		if _, ok := byWorkspace[row.Workspace]; !ok {
			workspaces = append(workspaces, row.Workspace)
		}
		byWorkspace[row.Workspace] = append(byWorkspace[row.Workspace], i)
	}
	var order []int
	for _, workspace := range workspaces {
		order = append(order, byWorkspace[workspace]...)
	}
	return order
}

// ToolUsage returns period-clipped per-conversation tool totals. When Tool and
// conversation facets are unset, membership and ordering use the same clipped
// summaries as ConversationMetrics. Result failures remain attributed to their
// call's generation timestamp.
func (s *Storage) ToolUsage(ctx context.Context, opts ConversationListOptions) ([]ConversationToolUsage, error) {
	v, err := s.beginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer v.close()
	files, err := v.queryConversationFiles()
	if err != nil {
		return nil, err
	}
	type candidate struct {
		summary ConversationSummary
		row     ConversationToolUsage
	}
	candidates := make([]candidate, 0, len(files))
	var skipped int
	defer func() { s.logSkipped("tool metrics", skipped) }()
	for _, f := range files {
		if f.before(opts.Since) {
			continue
		}
		entry, err := v.summaryEntryContext(ctx, f, nil)
		if err != nil {
			return nil, err
		}
		skipped += entry.skipped
		if !entry.ok || !workspaceMatches(entry.summary.Workspace, opts.Workspace) {
			continue
		}
		summary, ok := clippedConversationSummary(entry, opts.Since, opts.Before)
		if !ok {
			continue
		}
		tools := toolUsage(entry.toolOccurrences, opts.Since, opts.Before)
		if tools == nil {
			tools = []ToolUsage{}
		}
		candidates = append(candidates, candidate{
			summary: summary,
			row:     ConversationToolUsage{ID: summary.ID, Tools: tools},
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].summary.LastActivity.Equal(candidates[j].summary.LastActivity) {
			return candidates[i].summary.LastActivity.After(candidates[j].summary.LastActivity)
		}
		return candidates[i].summary.ID < candidates[j].summary.ID
	})
	if opts.Limit > 0 && len(candidates) > opts.Limit {
		candidates = candidates[:opts.Limit]
	}
	out := make([]ConversationToolUsage, len(candidates))
	for i := range candidates {
		out[i] = candidates[i].row
	}
	return out, nil
}

func workspaceMatches(workspace string, filter *string) bool {
	return filter == nil || workspace == *filter
}

// inPeriod applies the shared half-open generation-time range. A zero
// timestamp cannot be placed in a period and is therefore never matched.
func inPeriod(timestamp, since, before time.Time) bool {
	if timestamp.IsZero() || (!since.IsZero() && timestamp.Before(since)) {
		return false
	}
	return before.IsZero() || timestamp.Before(before)
}

func clippedConversationSummary(entry *fileSummary, since, before time.Time) (ConversationSummary, bool) {
	sum := ConversationSummary{
		ID:        entry.summary.ID,
		Title:     entry.summary.Title,
		Workspace: entry.summary.Workspace,
		Branch:    entry.summary.Branch,
		repo:      entry.summary.repo,
		pushes:    periodPushes(entry.pushTouches, since, before),
		Status:    "ok",
	}
	agents := map[string]struct{}{}
	models := map[string]struct{}{}
	var seen, hasError bool
	for _, period := range entry.generations {
		if !inPeriod(period.timestamp, since, before) {
			continue
		}
		seen = true
		sum.Calls++
		sum.InputTokens += period.inputTokens
		sum.OutputTokens += period.outputTokens
		sum.TotalTokens += period.totalTokens
		buckets := period.buckets
		sum.TokenBuckets = sum.TokenBuckets.plus(buckets)
		model := period.model
		if sum.TokenBucketsByModel == nil {
			sum.TokenBucketsByModel = map[string]TokenBuckets{}
		}
		sum.TokenBucketsByModel[model] = sum.TokenBucketsByModel[model].plus(buckets)
		startedAt := period.startedAt
		if startedAt.IsZero() {
			startedAt = period.timestamp
		}
		if sum.StartedAt.IsZero() || startedAt.Before(sum.StartedAt) {
			sum.StartedAt = startedAt
		}
		activity := period.activity
		if activity.IsZero() {
			activity = period.timestamp
		}
		if activity.After(sum.LastActivity) {
			sum.LastActivity = activity
		}
		if period.agent != "" {
			agents[period.agent] = struct{}{}
		}
		if model != "" {
			models[model] = struct{}{}
		}
		if period.hasError {
			hasError = true
		}
		if strings.Contains(period.agent, "/") {
			sum.Subagents++
		}
	}
	if !seen {
		return ConversationSummary{}, false
	}
	sum.Agents = sortedKeys(agents)
	sum.Models = sortedKeys(models)
	if hasError {
		sum.Status = "err"
	}
	sum.languageFiles, sum.unclassifiedFiles = countLanguageFiles(entry.languageTouches, since, before)
	return sum, true
}

// modTime orders the list. SQLite clamps future dates for sorting, so a
// period filter must use the actual activity and cannot stop at the first miss.
type conversationFile struct {
	sql      bool
	id       string
	path     string
	size     int64
	modTime  time.Time
	activity time.Time
	revision string
	skipped  int
}

func (f conversationFile) before(since time.Time) bool {
	if since.IsZero() {
		return false
	}
	if f.sql {
		return f.activity.Before(since)
	}
	return f.modTime.Before(since)
}

func (f conversationFile) cacheKey() string {
	if f.sql {
		return f.id
	}
	return f.path
}

// conversationFiles lists the conversation files newest-first by
// modification time, breaking ties by id so a page boundary is stable
// across requests. A missing directory yields no files and no error.
func (s *Storage) conversationFiles() ([]conversationFile, error) {
	dir := filepath.Join(s.dir, ConversationsDir)
	// Windows can list a regular file as an empty directory.
	if info, err := os.Stat(dir); err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	} else if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]conversationFile, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".jsonl" {
			continue
		}
		info, err := e.Info()
		if err != nil {
			if os.IsNotExist(err) {
				continue // removed between ReadDir and Info
			}
			return nil, err
		}
		out = append(out, conversationFile{
			id:      strings.TrimSuffix(e.Name(), ".jsonl"),
			path:    filepath.Join(dir, e.Name()),
			size:    info.Size(),
			modTime: info.ModTime(),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].modTime.Equal(out[j].modTime) {
			return out[i].modTime.After(out[j].modTime)
		}
		return out[i].id < out[j].id
	})
	return out, nil
}

// ConversationDetail returns the chronological generation list for one
// conversation. Returns (nil, nil) when no generations are recorded for
// the given id, so the handler can answer 404 cleanly.
func (s *Storage) ConversationDetail(id string) (*ConversationDetail, error) {
	return s.ConversationDetailContext(context.Background(), id)
}

func (s *Storage) ConversationDetailContext(ctx context.Context, id string) (*ConversationDetail, error) {
	if !validConversationID(id) {
		return nil, errors.New("invalid conversation id")
	}
	v, err := s.beginRead(ctx)
	if err != nil {
		return nil, err
	}
	defer v.close()
	out := &ConversationDetail{ID: id}
	resume := newResumeScan()
	children := map[string]bool{}
	skipped, err := v.scanDetail(ctx, id, func(r scannedGenerationRecord) {
		gen := r.gen
		if out.Title == "" && gen.title() != "" {
			out.Title = gen.title()
		}
		resume.add(gen)
		if gen.isChild() {
			children[gen.ID] = true
		}
		view := generationView(gen)
		view.RecordVersion = r.version
		out.Generations = append(out.Generations, view)
	})
	s.logSkipped("conversation "+id, skipped)
	if err != nil {
		return nil, err
	}
	if len(out.Generations) == 0 {
		if skipped > 0 {
			return nil, fmt.Errorf("conversation %q has %d unreadable record(s) and no decodable generations", id, skipped)
		}
		return nil, nil
	}
	out.Resume = resume.result(id)
	sort.SliceStable(out.Generations, func(i, j int) bool {
		return out.Generations[i].StartedAt.Before(out.Generations[j].StartedAt)
	})
	for _, gen := range out.Generations {
		if children[gen.GenerationID] {
			out.ChildGenerationIDs = append(out.ChildGenerationIDs, gen.GenerationID)
		}
	}

	// A tool result belongs to the step that received it as input, which
	// can be later than the step that issued the call.
	for i := range out.Generations {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out.Generations[i].Messages = threadMessages(out.Generations[i].Input, out.Generations[i].Output)
	}
	return out, nil
}

// TokenBuckets is token usage split into five non-overlapping buckets
// (see disjointTokenUsage). Because they are disjoint, the viewer can
// stack or sum them without double-counting; the chart points, the
// conversation summaries, and the per-step views all share this shape.
type TokenBuckets struct {
	FreshInput int64 `json:"fresh_input"`
	CacheRead  int64 `json:"cache_read"`
	CacheWrite int64 `json:"cache_write"`
	Output     int64 `json:"output"`
	Reasoning  int64 `json:"reasoning"`
}

func (b TokenBuckets) total() int64 {
	return b.FreshInput + b.CacheRead + b.CacheWrite + b.Output + b.Reasoning
}

func (b TokenBuckets) plus(o TokenBuckets) TokenBuckets {
	return TokenBuckets{
		FreshInput: b.FreshInput + o.FreshInput,
		CacheRead:  b.CacheRead + o.CacheRead,
		CacheWrite: b.CacheWrite + o.CacheWrite,
		Output:     b.Output + o.Output,
		Reasoning:  b.Reasoning + o.Reasoning,
	}
}

// TokenUsagePoint is one generation's call count and disjoint token buckets
// tagged with the model/provider that produced them and the time it ran. The
// viewer re-buckets these by time to draw usage charts. The embedded
// TokenBuckets fields flatten into the JSON object.
type TokenUsagePoint struct {
	Timestamp time.Time `json:"t"`
	Model     string    `json:"model,omitempty"`
	Provider  string    `json:"provider,omitempty"`
	Calls     int       `json:"calls"`
	TokenBuckets
}

// TokenUsageOptions bounds one token-metrics request.
type TokenUsageOptions struct {
	// Since is an inclusive generation-time lower bound. Zero means no lower
	// bound.
	Since time.Time
	// Before is an exclusive generation-time upper bound. Zero means no upper
	// bound.
	Before time.Time
	// Workspace filters by the conversation's lifetime cwd when non-nil. The
	// empty string selects conversations with no known cwd.
	Workspace *string
	// Branch and Repo select the sessions behind one branch row, as the
	// ConversationListOptions fields of the same names do.
	Branch *string
	Repo   *string
	// Agent, Model, Status and MinSubagents select sessions with the rules of
	// the ConversationListOptions fields of the same names. A selected session
	// contributes all of its in-period usage, including models other than
	// Model, so the chart sums to the Sessions totals beside it.
	Agent        string
	Model        string
	Status       string
	MinSubagents int
	// Interval is the bucket width. Zero asks for a derived interval that
	// keeps the response under maxTokenUsageBuckets buckets.
	Interval time.Duration
}

// sessionFacets lets the chart select sessions with
// ConversationListOptions.facetsMatch, the rule the Sessions list and totals
// use.
func (opts TokenUsageOptions) sessionFacets() ConversationListOptions {
	return ConversationListOptions{
		Since:        opts.Since,
		Before:       opts.Before,
		Agent:        opts.Agent,
		Model:        opts.Model,
		Status:       opts.Status,
		MinSubagents: opts.MinSubagents,
	}
}

// maxTokenUsageBuckets caps how many buckets a derived interval produces.
// The viewer draws at most CHART_BUCKET_MAX bars, so this is a safety
// bound on the response rather than a display choice.
const maxTokenUsageBuckets = 500

// tokenUsageIntervals is the ladder a derived interval is picked from.
// Every step divides the next, so a client that buckets on one step can
// fold points aggregated on a finer step without splitting a bucket
// across two bars. This list and BUCKET_INTERVALS_MS in web/src/formatters.ts
// must stay equal; TestBucketLaddersAgree checks that.
var tokenUsageIntervals = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	time.Minute,
	5 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
	time.Hour,
	2 * time.Hour,
	4 * time.Hour,
	12 * time.Hour,
	24 * time.Hour,
	7 * 24 * time.Hour,
}

// TokenUsagePoints returns model calls and token usage aggregated per interval
// bucket and model, oldest-first, plus the interval used. The response holds at
// most one point per model and provider per bucket.
//
// A missing conversations dir yields no points (first-launch case).
//
// Session facets and branches need the same period summaries as the list.
// A plain SQLite chart can read the indexed points without decoding a summary.
func (s *Storage) TokenUsagePoints(ctx context.Context, opts TokenUsageOptions) ([]TokenUsagePoint, time.Duration, error) {
	v, err := s.beginRead(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer v.close()
	facets := opts.sessionFacets()
	if v.tx != nil && !facets.hasFacets() && opts.Branch == nil {
		return v.tokenUsagePointsSQL(ctx, opts)
	}
	facets.Workspace, facets.Branch, facets.Repo = opts.Workspace, opts.Branch, opts.Repo
	branchRows, err := v.branchRows(ctx, facets, workspaceRepos{}, nil)
	if err != nil {
		return nil, 0, err
	}
	files, err := v.queryConversationFiles()
	if err != nil {
		return nil, 0, err
	}
	var skipped int
	defer func() { s.logSkipped("token metrics", skipped) }()

	eligible := make([]*fileSummary, 0, len(files))
	var first, last time.Time
	var pointCount int
	for _, f := range files {
		if f.before(opts.Since) {
			continue
		}
		entry, err := v.summaryEntryContext(ctx, f, nil)
		if err != nil {
			return nil, 0, err
		}
		skipped += entry.skipped
		if !entry.ok || !workspaceMatches(entry.summary.Workspace, opts.Workspace) || !branchRows.matches(withPeriodPushes(entry, opts.Since, opts.Before)) {
			continue
		}
		if !facets.facetsMatch(entry, nil) {
			continue
		}
		entryFirst, entryLast, ok := entry.bounds(opts.Since, opts.Before)
		if !ok {
			continue
		}
		if first.IsZero() || entryFirst.Before(first) {
			first = entryFirst
		}
		if entryLast.After(last) {
			last = entryLast
		}
		pointCount += len(entry.points)
		eligible = append(eligible, entry)
	}

	interval := opts.Interval
	if interval <= 0 {
		interval = tokenUsageIntervalFor(last.Sub(first))
	}
	buckets := newTokenUsageBuckets(interval, pointCount)
	for _, entry := range eligible {
		if err := ctx.Err(); err != nil {
			return nil, 0, err
		}
		for _, p := range entry.points {
			if !inPeriod(p.Timestamp, opts.Since, opts.Before) {
				continue
			}
			buckets.add(p)
		}
	}
	return buckets.points(), interval, nil
}

// tokenUsageIntervalFor picks the smallest ladder step that keeps a range
// of the given span under maxTokenUsageBuckets buckets.
func tokenUsageIntervalFor(span time.Duration) time.Duration {
	for _, step := range tokenUsageIntervals {
		if span/step <= maxTokenUsageBuckets {
			return step
		}
	}
	return tokenUsageIntervals[len(tokenUsageIntervals)-1]
}

// tokenUsageBuckets sums points into (bucket start, model, provider)
// groups as they arrive, so a caller can fold a whole store's points in
// without holding them all.
type tokenUsageBuckets struct {
	interval   time.Duration
	indexByKey map[tokenBucketKey]int
	out        []TokenUsagePoint
}

type tokenBucketKey struct {
	start    time.Time
	model    string
	provider string
}

// newTokenUsageBuckets prepares the fold. points is how many will be added;
// it only sizes the first allocation, so an estimate is fine.
func newTokenUsageBuckets(interval time.Duration, points int) *tokenUsageBuckets {
	return &tokenUsageBuckets{
		interval:   interval,
		indexByKey: map[tokenBucketKey]int{},
		// A bucket holds one point per model and provider, so the output is
		// bounded by the bucket count however many generations came in.
		out: make([]TokenUsagePoint, 0, min(points, 4*maxTokenUsageBuckets)),
	}
}

func (b *tokenUsageBuckets) add(p TokenUsagePoint) {
	start := intervalStart(p.Timestamp, b.interval)
	key := tokenBucketKey{start: start, model: p.Model, provider: p.Provider}
	if idx, ok := b.indexByKey[key]; ok {
		b.out[idx].Calls += p.Calls
		b.out[idx].TokenBuckets = b.out[idx].TokenBuckets.plus(p.TokenBuckets)
		return
	}
	b.indexByKey[key] = len(b.out)
	b.out = append(b.out, TokenUsagePoint{
		Timestamp:    start,
		Model:        p.Model,
		Provider:     p.Provider,
		Calls:        p.Calls,
		TokenBuckets: p.TokenBuckets,
	})
}

// points returns the buckets ordered by timestamp then model then provider,
// so the chart reads them in one pass.
func (b *tokenUsageBuckets) points() []TokenUsagePoint {
	out := b.out
	sort.Slice(out, func(i, j int) bool {
		if !out[i].Timestamp.Equal(out[j].Timestamp) {
			return out[i].Timestamp.Before(out[j].Timestamp)
		}
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].Provider < out[j].Provider
	})
	return out
}

// intervalStart floors t onto the interval grid measured from the Unix
// epoch, so a bucket boundary is the same instant for every client that
// divides time the same way. time.Time.Truncate cannot stand in: it
// measures from year 1, which shifts the 7-day step by three days against
// a client flooring from the epoch.
//
// t must be within the range UnixNano covers. The summary fold and point_ns
// drop any generation whose timestamp falls outside that range.
func intervalStart(t time.Time, interval time.Duration) time.Time {
	if interval <= 0 {
		return t.UTC()
	}
	// The first bucket can start before the minimum Unix nanosecond.
	offset := time.Duration(t.UnixNano() % int64(interval))
	if offset < 0 {
		offset += interval
	}
	return t.UTC().Add(-offset)
}

// nanosRepresentable reports whether t is inside the range UnixNano
// covers, roughly the years 1678 to 2262. Outside it UnixNano wraps, and
// bucketing would move the point to a plausible-looking wrong date instead
// of an obviously wrong one. time.Parse accepts years up to 9999.
func nanosRepresentable(t time.Time) bool {
	return !t.Before(time.Unix(0, math.MinInt64)) && !t.After(time.Unix(0, math.MaxInt64))
}

// An exporter can report completion before the start. Use the later time
// so a filter on activity cannot discard a point that generationTime keeps.
func recordActivity(gen summaryGeneration, receivedAt string) time.Time {
	when := explicitActivity(gen)
	if !when.IsZero() {
		return when
	}
	when, _ = time.Parse(time.RFC3339Nano, receivedAt)
	return when
}

func explicitActivity(gen summaryGeneration) time.Time {
	if gen.StartedAt.After(gen.CompletedAt) {
		return gen.StartedAt
	}
	return gen.CompletedAt
}

// generationTime is the wall-clock moment a generation ran, preferring
// started_at, then completed_at, then the receiver's arrival time.
func generationTime(gen summaryGeneration, receivedAt string) time.Time {
	if !gen.StartedAt.IsZero() {
		return gen.StartedAt
	}
	if !gen.CompletedAt.IsZero() {
		return gen.CompletedAt
	}
	when, _ := time.Parse(time.RFC3339Nano, receivedAt)
	return when
}

// disjointTokenUsage splits a generation's usage into five buckets that
// don't overlap, so the viewer can stack them without double-counting.
//
// Usage that carries TokenInputSemanticsInclusive needs no provider name
// on the input axis. The marker says input_tokens already covers every
// input token type, so both cache buckets sit inside input_tokens and
// fresh input is input - cache_read - cache_write for every provider.
// Usage without the marker (legacy records, and exporters that pass
// provider-raw counts through) falls back to the provider-name heuristic
// below.
//
// Providers disagree on how cache and reasoning tokens relate to the
// input/output totals, so both carve-outs are provider-aware:
//
//   - cache_read: Anthropic reports input_tokens as the non-cached input,
//     so cache_read/cache_write are extra on top. OpenAI, Gemini, and
//     codex fold cached tokens into input_tokens, so cache_read is a
//     subset that must be carved back out (see cacheReadInsideInput).
//   - cache_write: OpenAI and codex count cache writes inside input_tokens
//     as well, so cache_write is carved out too (see cacheWriteInsideInput).
//     Every other provider keeps it standalone.
//   - reasoning: OpenAI and codex nest reasoning inside output
//     (completion) tokens, so it's carved out. Gemini reports thoughts as
//     additive (output is just the candidate tokens) and Anthropic
//     doesn't populate it, so for those reasoning stands alone (see
//     reasoningInsideOutput).
//
// For well-formed usage the buckets sum back to what the provider
// reported: inclusive-marked usage input + output; provider-raw Anthropic
// input + cache_read + cache_write + output; OpenAI input + output;
// Gemini input + output + reasoning (its total also
// counts tool-use prompt tokens, which the SDK's TokenUsage has no field
// for). When a subset field exceeds its total, the nonNeg clamps keep
// the subset and zero the remainder, so the sum can exceed what was
// reported.
func disjointTokenUsage(u agento11y.TokenUsage, provider string) TokenBuckets {
	b := TokenBuckets{
		FreshInput: nonNeg(u.InputTokens),
		CacheRead:  nonNeg(u.CacheReadInputTokens),
		CacheWrite: nonNeg(u.CacheWriteInputTokens),
		Output:     nonNeg(u.OutputTokens),
		Reasoning:  nonNeg(u.ReasoningTokens),
	}
	switch {
	case u.InputSemantics == agento11y.TokenInputSemanticsInclusive:
		// Both cache buckets are inside input under the OTel contract, so
		// both come back out; the buckets then sum to the reported total.
		b.FreshInput = nonNeg(b.FreshInput - b.CacheRead - b.CacheWrite)
	case cacheReadInsideInput(provider):
		b.FreshInput = nonNeg(b.FreshInput - b.CacheRead)
		if cacheWriteInsideInput(provider) {
			b.FreshInput = nonNeg(b.FreshInput - b.CacheWrite)
		}
	}
	if reasoningInsideOutput(provider) {
		b.Output = nonNeg(b.Output - b.Reasoning)
	}
	return b
}

// cacheReadInsideInput reports whether the provider counts cache_read
// tokens within input_tokens (subset semantics). This check is the
// fallback for usage that carries no input-semantics marker; usage that
// carries one never reaches it (see disjointTokenUsage). Anthropic keeps them
// separate; OpenAI and Gemini fold them in, and so does codex, the codex
// agent's fallback provider for model names it can't attribute (its
// usage comes from the Responses API). Unknown providers default to
// "separate" so we never subtract tokens we can't account for and end up
// hiding real input.
//
// pi names its own providers ("openai-codex", "google-antigravity",
// "kimi-coding", "grafana", …) and normalizes their usage in its client
// before either the plugin or the importer sees it: cache_read is always
// disjoint from input, and pi's own total is input + output + cache_read +
// cache_write. Measured over 66,119 assistant turns on the development
// machine, that total holds for every turn and cache_read exceeds input on
// 63,701 of them, which subset semantics cannot produce. So none of pi's
// provider strings belong here, however much they look like the OpenAI or
// Gemini names beside them.
func cacheReadInsideInput(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai", "azure", "azure-openai", "azureopenai", "codex",
		"gemini", "google", "googleai", "google-genai", "vertex", "vertexai", "google-vertex":
		return true
	default:
		return false
	}
}

// cacheWriteInsideInput reports whether the provider counts cache_write
// tokens within input_tokens. OpenAI reports cache_write_tokens as part of
// prompt_tokens/input_tokens, and codex usage comes from the Responses
// API. Gemini reports no cache writes, and Anthropic keeps them separate.
// Like cacheReadInsideInput, it only applies to usage without an
// input-semantics marker.
func cacheWriteInsideInput(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai", "azure", "azure-openai", "azureopenai", "codex":
		return true
	default:
		return false
	}
}

// reasoningInsideOutput reports whether the provider counts reasoning
// tokens within output_tokens (subset semantics). OpenAI and codex nest
// reasoning inside completion tokens; Gemini reports thoughts as a
// separate additive count and Anthropic doesn't populate reasoning, so
// both keep it standalone. Unknown providers default to "separate" so we
// never subtract reasoning we can't account for and end up hiding real
// output. pi's provider strings are absent for the reason given on
// cacheReadInsideInput.
func reasoningInsideOutput(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "openai", "azure", "azure-openai", "azureopenai", "codex":
		return true
	default:
		return false
	}
}

func nonNeg(n int64) int64 {
	if n < 0 {
		return 0
	}
	return n
}

// totalTokensForView returns an explicit provider total when present; when
// older records omit it, it falls back to the provider-aware disjoint buckets
// so additive cache fields (notably Anthropic) are not silently dropped.
func totalTokensForView(u agento11y.TokenUsage, provider string) int64 {
	if u.TotalTokens != 0 {
		return u.TotalTokens
	}
	b := disjointTokenUsage(u, provider)
	return b.FreshInput + b.CacheRead + b.CacheWrite + b.Output + b.Reasoning
}

// threadMessages renders one generation's messages in display order: its own
// input — the user prompt, or the tool results the harness fed into THIS
// request — followed by its own output (the assistant's text and tool calls).
// Results are shown on the step that received them (the request after the call
// that produced them), never folded back into the issuing step, so each step
// reflects only the data sent to and produced by that single model call.
func threadMessages(input, output []agento11y.Message) []agento11y.Message {
	if len(input) == 0 && len(output) == 0 {
		return nil
	}
	messages := make([]agento11y.Message, 0, len(input)+len(output))
	messages = append(messages, input...)
	messages = append(messages, output...)
	return messages
}

// scanJSONL walks one per-conversation JSONL file, calling decode on every
// non-empty line and visit on each value decode accepts. A missing file is
// not an error. It returns how many lines decode rejected (a tail truncated
// mid-append is the usual reason), so the caller can report a file the
// viewer is only partly reading.
func scanJSONL[T any](path string, decode func([]byte) (T, bool), visit func(T)) (skipped int, err error) {
	return scanJSONLBytes(context.Background(), path, -1, decode, visit)
}

// A nonnegative size fixes the snapshot at the byte count from the directory listing.
func scanJSONLBytes[T any](ctx context.Context, path string, size int64, decode func([]byte) (T, bool), visit func(T)) (skipped int, err error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer f.Close()
	var reader io.Reader = f
	limit := &io.LimitedReader{R: f, N: size}
	if size >= 0 {
		reader = limit
	}
	sc := bufio.NewScanner(reader)
	// JSONL lines can hold full transcripts; bump the buffer well above
	// the default 64 KiB.
	sc.Buffer(make([]byte, 64*1024), maxJSONLRecordBytes)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return skipped, err
		}
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		value, ok := decode(line)
		if !ok {
			skipped++
			continue
		}
		visit(value)
	}
	if sc.Err() == nil && limit.N > 0 {
		return skipped, io.ErrUnexpectedEOF
	}
	return skipped, sc.Err()
}

// A re-export replaces the earlier generation in its first position. Records
// without a key keep their own positions.
func scanLatestJSONLContext[T any](ctx context.Context, path string, decode func([]byte) (T, bool), keyOf func(T) string, visit func(T)) (int, error) {
	return scanLatestJSONLBytes(ctx, path, -1, decode, keyOf, visit)
}

func scanLatestJSONLBytes[T any](ctx context.Context, path string, size int64, decode func([]byte) (T, bool), keyOf func(T) string, visit func(T)) (int, error) {
	// The migration worker refuses links and pipes. Fallback reads must not
	// follow a link or block shutdown waiting for a writer on a pipe either.
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && !info.Mode().IsRegular() {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	indexByKey := map[string]int{}
	var values []T
	skipped, err := scanJSONLBytes(ctx, path, size, decode, func(value T) {
		key := keyOf(value)
		if key == "" {
			values = append(values, value)
			return
		}
		if idx, ok := indexByKey[key]; ok {
			values[idx] = value
			return
		}
		indexByKey[key] = len(values)
		values = append(values, value)
	})
	if err != nil {
		return skipped, err
	}
	for _, value := range values {
		if err := ctx.Err(); err != nil {
			return skipped, err
		}
		visit(value)
	}
	return skipped, nil
}

type scannedGenerationRecord struct {
	record  generationRecord
	gen     storedGeneration
	version string
}

// decodeGenerationRecord decodes one JSONL line into the full stored
// generation, including the input and output message trees. Only the
// detail view and search need those.
//
// A line whose generation the full struct rejects falls back to the summary
// projection, so the detail view and the list accept the same lines: a
// record with an input tree this build cannot read still shows its header,
// tokens and timings rather than disappearing from a conversation the list
// counted.
func decodeGenerationRecord(line []byte) (scannedGenerationRecord, bool) {
	var rec generationRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return scannedGenerationRecord{}, false
	}
	gen, err := decodeStoredGeneration(rec.Generation, rec.ConversationID)
	if err != nil {
		return scannedGenerationRecord{}, false
	}
	return scannedGenerationRecord{record: rec, gen: gen}, true
}

// A backfill can reuse both the generation ID and the call position. The
// keyed digest lets links detect replacements without exposing the input.
func recordVersion(line []byte) string {
	digest := sha256.Sum256(line)
	return recordVersionFromDigest(digest[:])
}

func recordVersionFromDigest(digest []byte) string {
	h := hmac.New(sha256.New, []byte(replayKey))
	h.Write(digest)
	return hex.EncodeToString(h.Sum(nil))
}

var errGenerationNotObject = errors.New("generation is not a JSON object")

// decodeStoredGeneration decodes a generation. It falls back to the summary
// fields when the message trees do not decode. A value that is not an object,
// such as null, decodes as no generation at all.
func decodeStoredGeneration(raw []byte, convID string) (storedGeneration, error) {
	if trimmed := bytes.TrimSpace(raw); len(trimmed) == 0 || trimmed[0] != '{' {
		return storedGeneration{}, errGenerationNotObject
	}
	var gen storedGeneration
	if err := json.Unmarshal(raw, &gen); err == nil {
		return gen, nil
	}
	var summary summaryGenerationCore
	if err := json.Unmarshal(raw, &summary); err != nil {
		return storedGeneration{}, err
	}
	return storedGeneration{
		summaryGeneration: summaryGeneration{summaryGenerationCore: summary},
		ConversationID:    convID,
	}, nil
}

func (v *readView) scanDetail(ctx context.Context, id string, visit func(scannedGenerationRecord)) (int, error) {
	decode := func(line []byte) (scannedGenerationRecord, bool) {
		r, ok := decodeGenerationRecord(line)
		if ok && len(r.gen.Output) > 0 {
			r.version = recordVersion(line)
		}
		return r, ok
	}
	if v.tx == nil {
		path := filepath.Join(v.dir, ConversationsDir, id+".jsonl")
		return scanLatestJSONLContext(ctx, path, decode, scannedGenerationRecord.generationID, visit)
	}
	var skipped int
	err := v.tx.QueryRowContext(ctx, `SELECT skipped FROM migrated_file WHERE conv_id = ?`, id).Scan(&skipped)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	err = v.scanSQLRecords(ctx, id, func(rowID int, line []byte) error {
		r, ok := decode(line)
		if !ok {
			return fmt.Errorf("local sqlite: invalid generation record %d", rowID)
		}
		visit(r)
		return nil
	})
	return skipped, err
}

func (r scannedGenerationRecord) generationID() string {
	if strings.TrimSpace(r.record.GenerationID) != "" {
		return r.record.GenerationID
	}
	if strings.TrimSpace(r.gen.ID) != "" {
		return r.gen.ID
	}
	return ""
}

func decodeSummaryRecord(line []byte) (summaryRecord, bool) {
	var rec struct {
		ReceivedAt     string             `json:"received_at"`
		GenerationID   string             `json:"generation_id"`
		ConversationID string             `json:"conversation_id"`
		Generation     *summaryGeneration `json:"generation"`
	}
	if err := json.Unmarshal(line, &rec); err == nil {
		if rec.Generation == nil {
			return summaryRecord{}, false
		}
		return summaryRecord{
			ReceivedAt:     rec.ReceivedAt,
			GenerationID:   rec.GenerationID,
			ConversationID: rec.ConversationID,
			Generation:     *rec.Generation,
		}, true
	}
	var fallback struct {
		ReceivedAt     string                 `json:"received_at"`
		GenerationID   string                 `json:"generation_id"`
		ConversationID string                 `json:"conversation_id"`
		Generation     *summaryGenerationCore `json:"generation"`
	}
	if err := json.Unmarshal(line, &fallback); err != nil || fallback.Generation == nil {
		return summaryRecord{}, false
	}
	return summaryRecord{
		ReceivedAt:     fallback.ReceivedAt,
		GenerationID:   fallback.GenerationID,
		ConversationID: fallback.ConversationID,
		Generation:     summaryGeneration{summaryGenerationCore: *fallback.Generation},
	}, true
}

// extractTools walks the assistant's output messages and collects the
// distinct tool names in call order. tool_preview is a short, legible
// snippet of the first call's input: we unwrap common single-field
// shapes (`command`, `query`, `file_path`) and otherwise fall back to
// the raw JSON, truncated.
func extractTools(msgs []agento11y.Message) (names []string, preview string) {
	seen := map[string]struct{}{}
	for _, m := range msgs {
		for _, p := range m.Parts {
			if p.Kind != agento11y.PartKindToolCall || p.ToolCall == nil {
				continue
			}
			name := strings.TrimSpace(p.ToolCall.Name)
			key := toolNameKey(name)
			if _, ok := seen[key]; key != "" && !ok {
				seen[key] = struct{}{}
				names = append(names, name)
			}
			if preview == "" {
				preview = renderToolPreview(p.ToolCall.InputJSON)
			}
		}
	}
	return names, preview
}

const toolPreviewMaxLen = 240

func renderToolPreview(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var m map[string]any
	if err := json.Unmarshal(input, &m); err == nil {
		for _, key := range []string{"command", "cmd", "query", "prompt", "path", "file_path"} {
			if s, ok := m[key].(string); ok && s != "" {
				return truncate(s, toolPreviewMaxLen)
			}
		}
	}
	return truncate(string(input), toolPreviewMaxLen)
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.ValidString(s[:max]) {
		max--
	}
	return s[:max] + "…"
}

func decodeSQLStringList(raw string) ([]string, error) {
	out := []string{}
	if raw == "" {
		return out, nil
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	if out == nil {
		out = []string{}
	}
	return out, nil
}

func sortedKeys(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// listConversationsSQL answers a plain list from the conversation table
// without decoding generations, in the order and with the cursor and total
// listConversations uses.
func (v *readView) listConversationsSQL(ctx context.Context, opts ConversationListOptions, limit int) ([]ConversationSummary, []conversationFile, int, error) {
	var total int
	count := `SELECT (SELECT COUNT(*) FROM conversation) + (SELECT COUNT(*) ` + unlistedMigratedFiles + `)`
	if err := v.tx.QueryRowContext(ctx, count).Scan(&total); err != nil {
		return nil, nil, 0, err
	}
	query := `SELECT ` + conversationColumns + ` FROM conversation WHERE 1`
	var args []any
	// SQLite compares the stored UTC timestamps as text.
	if !opts.Since.IsZero() && opts.Tool == nil && opts.Skill == nil {
		query += ` AND activity >= ?`
		args = append(args, opts.Since.UTC())
	}
	if after := opts.After; after != nil {
		at := after.ModTime.UTC()
		query += ` AND (sort_activity < ? OR (sort_activity = ? AND conv_id > ?))`
		args = append(args, at, at, after.ID)
	}
	query += ` ORDER BY sort_activity DESC, conv_id`
	capacity := total
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
		capacity = min(limit, total)
	}
	rows, err := v.tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, nil, 0, err
	}
	defer rows.Close()
	out := make([]ConversationSummary, 0, capacity)
	files := make([]conversationFile, 0, capacity)
	for rows.Next() {
		row, err := scanSQLConversation(rows)
		if err != nil {
			return nil, nil, 0, err
		}
		agents, err := decodeSQLStringList(row.Agents)
		if err != nil {
			return nil, nil, 0, err
		}
		models, err := decodeSQLStringList(row.Models)
		if err != nil {
			return nil, nil, 0, err
		}
		out = append(out, row.summary(row.ConvID, agents, models, make(map[string]TokenBuckets, 1)))
		files = append(files, conversationFile{sql: true, id: row.ConvID, modTime: row.SortActivity, activity: row.Activity})
	}
	if err := rows.Err(); err != nil {
		return nil, nil, 0, err
	}
	for batch := range slices.Chunk(out, sqlInBatchSize) {
		if err := v.loadSQLModelBuckets(ctx, batch); err != nil {
			return nil, nil, 0, err
		}
	}
	return out, files, total, nil
}

func (v *readView) loadSQLModelBuckets(ctx context.Context, batch []ConversationSummary) error {
	ids := make([]any, len(batch))
	byID := make(map[string]map[string]TokenBuckets, len(batch))
	for i := range batch {
		ids[i] = batch[i].ID
		byID[batch[i].ID] = batch[i].TokenBucketsByModel
	}
	query := `SELECT conv_id, model, SUM(fresh_input), SUM(cache_read), SUM(cache_write), SUM(output), SUM(reasoning)
		FROM generation WHERE conv_id IN (` + strings.Repeat("?,", len(ids)-1) + `?) GROUP BY conv_id, model`
	rows, err := v.tx.QueryContext(ctx, query, ids...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, model string
		var b TokenBuckets
		if err := rows.Scan(&id, &model, &b.FreshInput, &b.CacheRead, &b.CacheWrite, &b.Output, &b.Reasoning); err != nil {
			return err
		}
		byID[id][model] = b
	}
	return rows.Err()
}

func generationView(gen storedGeneration) GenerationView {
	usage := gen.Usage.toSDK()
	input := gen.inputMessages()
	output := gen.outputMessages()
	view := GenerationView{
		CWD:                 gen.Tags["cwd"],
		Imported:            gen.imported(),
		GenerationID:        gen.ID,
		AgentName:           gen.AgentName,
		Model:               gen.modelName(),
		Provider:            gen.Model.Provider,
		StartedAt:           gen.StartedAt,
		CompletedAt:         gen.CompletedAt,
		InputTokens:         usage.InputTokens,
		OutputTokens:        usage.OutputTokens,
		TotalTokens:         totalTokensForView(usage, gen.Model.Provider),
		TokenBuckets:        disjointTokenUsage(usage, gen.Model.Provider),
		Input:               input,
		Output:              output,
		StopReason:          gen.StopReason,
		CallError:           gen.CallError,
		ParentGenerationIDs: gen.ParentGenerationIDs,
		ThinkingEnabled:     gen.ThinkingEnabled,
	}
	if !gen.StartedAt.IsZero() && !gen.CompletedAt.IsZero() {
		view.DurationSeconds = gen.CompletedAt.Sub(gen.StartedAt).Seconds()
	}
	view.Tools, view.ToolPreview = extractTools(output)
	view.Skills = gen.skillViews()
	return view
}

func (v *readView) tokenUsagePointsSQL(ctx context.Context, opts TokenUsageOptions) ([]TokenUsagePoint, time.Duration, error) {
	from := ` FROM generation WHERE point_ns IS NOT NULL`
	var args []any
	// Bounds outside the Unix nanosecond range either exclude every point
	// or impose no restriction. Converting them to nanoseconds would wrap.
	if opts.Since.After(time.Unix(0, math.MaxInt64)) || (!opts.Before.IsZero() && opts.Before.Before(time.Unix(0, math.MinInt64))) {
		from += ` AND 0`
	}
	if nanosRepresentable(opts.Since) {
		from += ` AND point_ns >= ?`
		args = append(args, opts.Since.UnixNano())
	}
	if nanosRepresentable(opts.Before) {
		from += ` AND point_ns < ?`
		args = append(args, opts.Before.UnixNano())
	}
	if opts.Workspace != nil {
		from += ` AND conv_id IN (SELECT conv_id FROM conversation WHERE workspace = ?)`
		args = append(args, *opts.Workspace)
	}
	interval := opts.Interval
	if interval <= 0 {
		var first, last sql.NullInt64
		if err := v.tx.QueryRowContext(ctx, `SELECT MIN(point_ns), MAX(point_ns)`+from, args...).Scan(&first, &last); err != nil {
			return nil, 0, err
		}
		if !first.Valid {
			return []TokenUsagePoint{}, tokenUsageIntervalFor(0), nil
		}
		interval = tokenUsageIntervalFor(time.Unix(0, last.Int64).Sub(time.Unix(0, first.Int64)))
	}
	rows, err := v.tx.QueryContext(ctx, `SELECT point_ns, model, provider, fresh_input, cache_read, cache_write, output, reasoning`+from, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	buckets := newTokenUsageBuckets(interval, 0)
	var ns int64
	p := TokenUsagePoint{Calls: 1}
	for rows.Next() {
		if err := rows.Scan(&ns, &p.Model, &p.Provider, &p.FreshInput, &p.CacheRead, &p.CacheWrite, &p.Output, &p.Reasoning); err != nil {
			return nil, 0, err
		}
		p.Timestamp = time.Unix(0, ns).UTC()
		buckets.add(p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return buckets.points(), interval, nil
}
