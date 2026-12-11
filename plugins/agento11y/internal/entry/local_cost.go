package entry

import (
	"context"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

const defaultCLICostQueryLimit = 20

type localCostOptions struct {
	query   string
	byModel bool
	asJSON  bool
	limit   int
}

func newLocalCostFlags() (*flag.FlagSet, *localCostOptions) {
	opts := &localCostOptions{}
	fs := newCommandFlags("local cost")
	fs.StringVar(&opts.query, "query", "", "Report token usage for conversations matching a full-text search query.")
	fs.BoolVar(&opts.byModel, "by-model", false, "Include a per-model token breakdown in text output (always included with --json).")
	fs.BoolVar(&opts.asJSON, "json", false, "Emit machine-readable JSON.")
	fs.IntVar(&opts.limit, "limit", defaultCLICostQueryLimit, "Maximum matching conversations to return with --query (0 for unlimited).")
	return fs, opts
}

type modelTokenBreakdown struct {
	Model        string             `json:"model"`
	TotalTokens  int64              `json:"total_tokens"`
	TokenBuckets local.TokenBuckets `json:"token_buckets"`
}

type localThreadCostResult struct {
	Unit           string                `json:"unit"`
	ID             string                `json:"id"`
	Title          string                `json:"title,omitempty"`
	Workspace      string                `json:"workspace,omitempty"`
	Agents         []string              `json:"agents,omitempty"`
	Models         []string              `json:"models,omitempty"`
	Calls          int                   `json:"calls"`
	TotalTokens    int64                 `json:"total_tokens"`
	TokenBuckets   local.TokenBuckets    `json:"token_buckets"`
	ByModel        []modelTokenBreakdown `json:"by_model,omitempty"`
	SkippedRecords int                   `json:"skipped_records,omitempty"`
}

type localQueryCostResult struct {
	Unit           string                  `json:"unit"`
	Query          string                  `json:"query"`
	MatchedCount   int                     `json:"matched_count"`
	ReturnedCount  int                     `json:"returned_count"`
	Truncated      bool                    `json:"truncated"`
	SubtotalTokens int64                   `json:"subtotal_tokens"`
	SkippedRecords int                     `json:"skipped_records,omitempty"`
	Conversations  []localThreadCostResult `json:"conversations"`
}

func runLocalCost(args []string, dir string, stdout, stderr io.Writer) {
	fs, opts := newLocalCostFlags()
	pos, err := parseFlagsInterspersed(fs, args)
	if err != nil {
		usageError(stderr, "local cost", sanitizeSingleLine(err.Error()))
		exit(2)
		return
	}
	if opts.limit < 0 {
		usageError(stderr, "local cost", "--limit must be >= 0")
		exit(2)
		return
	}

	querySet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "query" {
			querySet = true
		}
	})
	query := strings.TrimSpace(opts.query)
	if querySet && query == "" {
		usageError(stderr, "local cost", "--query must not be empty")
		exit(2)
		return
	}
	hasQuery := querySet
	hasID := len(pos) > 0
	if hasQuery && hasID {
		usageError(stderr, "local cost", "pass either a conversation id or --query, not both")
		exit(2)
		return
	}
	if !hasQuery && len(pos) != 1 {
		usageError(stderr, "local cost", "want one conversation id or --query <text>")
		exit(2)
		return
	}
	if !hasQuery && strings.TrimSpace(pos[0]) == "" {
		usageError(stderr, "local cost", "conversation id must not be empty")
		exit(2)
		return
	}

	store, err := local.OpenStorageReadOnly(dir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: %s\n", sanitizeSingleLine(err.Error()))
		exit(1)
		return
	}
	attachCLIDiagnosticLogger(store, stderr)

	if hasQuery {
		runLocalCostQuery(store, query, opts, stdout, stderr)
		return
	}
	runLocalCostSingle(store, pos[0], opts, stdout, stderr)
}

func runLocalCostSingle(store *local.Storage, id string, opts *localCostOptions, stdout, stderr io.Writer) {
	sum, err := store.ConversationSummary(id)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: read conversation %q: %s\n", id, sanitizeSingleLine(err.Error()))
		exit(1)
		return
	}
	if sum == nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: conversation %q not found\n", id)
		exit(1)
		return
	}

	result := newThreadCostResult(
		sum.ID, sum.Title, sum.Workspace, sum.Agents, sum.Models,
		sum.Calls, sum.TotalTokens, sum.TokenBuckets,
		sum.TokenBucketsByModel, sum.TotalTokensByModel, sum.SkippedRecords,
		opts.asJSON || opts.byModel,
	)

	if opts.asJSON {
		if err := encodeJSON(stdout, result); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: encode cost: %s\n", sanitizeSingleLine(err.Error()))
			exit(1)
		}
		return
	}

	ew := &errWriter{w: stdout}
	ew.printf("Conversation: %s\n", formatIDForText(result.ID))
	ew.printf("Title:        %s\n", formatTitle(result.Title))
	ew.printf("Tokens:       %d total (fresh=%d cache_read=%d cache_write=%d out=%d reasoning=%d)\n",
		result.TotalTokens,
		result.TokenBuckets.FreshInput, result.TokenBuckets.CacheRead, result.TokenBuckets.CacheWrite,
		result.TokenBuckets.Output, result.TokenBuckets.Reasoning)
	ew.printf("Calls/Models: %d calls  |  %s\n", result.Calls, sanitizeSingleLine(emptyDash(strings.Join(result.Models, ","))))
	if result.SkippedRecords > 0 {
		ew.printf("Warning:      %d unreadable record(s) skipped; totals may be incomplete\n", result.SkippedRecords)
	}
	if opts.byModel && len(result.ByModel) > 0 {
		ew.println("\nBy model:")
		for _, m := range result.ByModel {
			ew.printf("  %-32s  %10d tokens  fresh=%d cache_read=%d cache_write=%d out=%d reasoning=%d\n",
				sanitizeSingleLine(m.Model), m.TotalTokens,
				m.TokenBuckets.FreshInput, m.TokenBuckets.CacheRead, m.TokenBuckets.CacheWrite,
				m.TokenBuckets.Output, m.TokenBuckets.Reasoning)
		}
	}
	if ew.err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: write cost output: %s\n", sanitizeSingleLine(ew.err.Error()))
		exit(1)
	}
}

func runLocalCostQuery(store *local.Storage, query string, opts *localCostOptions, stdout, stderr io.Writer) {
	hits, matched, scanSkipped, err := store.SearchConversationsWithTotal(context.Background(), query, opts.limit)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: search local conversations: %s\n", sanitizeSingleLine(err.Error()))
		exit(1)
		return
	}

	rows := make([]localThreadCostResult, 0, len(hits))
	var sumTokens int64
	for _, hit := range hits {
		sumTokens += hit.TotalTokens
		rows = append(rows, newThreadCostResult(
			hit.ID, hit.Title, hit.Workspace, hit.Agents, hit.Models,
			hit.Calls, hit.TotalTokens, hit.TokenBuckets,
			hit.TokenBucketsByModel, hit.TotalTokensByModel, hit.SkippedRecords,
			opts.asJSON || opts.byModel,
		))
	}

	out := localQueryCostResult{
		Unit:           "tokens",
		Query:          query,
		MatchedCount:   matched,
		ReturnedCount:  len(rows),
		Truncated:      matched > len(rows),
		SubtotalTokens: sumTokens,
		SkippedRecords: scanSkipped,
		Conversations:  rows,
	}

	if opts.asJSON {
		if err := encodeJSON(stdout, out); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: encode query cost: %s\n", sanitizeSingleLine(err.Error()))
			exit(1)
		}
		return
	}

	ew := &errWriter{w: stdout}
	if len(rows) == 0 {
		if scanSkipped > 0 {
			ew.printf("No matching conversations.  (%d unreadable record(s) skipped)\n", scanSkipped)
		} else {
			ew.println("No matching conversations.")
		}
		if ew.err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: write cost output: %s\n", sanitizeSingleLine(ew.err.Error()))
			exit(1)
		}
		return
	}
	for i, row := range rows {
		if i > 0 {
			ew.println("")
		}
		ew.printf("%10d tokens  %s  %s\n", row.TotalTokens, formatIDForText(row.ID), formatTitle(row.Title))
		ew.printf("  calls=%d  fresh=%d cache_read=%d cache_write=%d out=%d reasoning=%d  models=%s\n",
			row.Calls,
			row.TokenBuckets.FreshInput, row.TokenBuckets.CacheRead, row.TokenBuckets.CacheWrite,
			row.TokenBuckets.Output, row.TokenBuckets.Reasoning,
			sanitizeSingleLine(emptyDash(strings.Join(row.Models, ","))))
		if opts.byModel && len(row.ByModel) > 0 {
			for _, m := range row.ByModel {
				ew.printf("    - %-28s %d tokens\n", sanitizeSingleLine(m.Model), m.TotalTokens)
			}
		}
	}
	ew.println("")
	qualifiers := []string{}
	if out.Truncated {
		qualifiers = append(qualifiers, fmt.Sprintf("showing %d of %d matched; pass --limit 0 for all", out.ReturnedCount, out.MatchedCount))
	}
	if scanSkipped > 0 {
		qualifiers = append(qualifiers, fmt.Sprintf("%d unreadable record(s) skipped", scanSkipped))
	}
	suffix := ""
	if len(qualifiers) > 0 {
		suffix = "  (" + strings.Join(qualifiers, "; ") + ")"
	}
	ew.printf("Subtotal (%d conversation(s)): %d tokens%s\n", out.ReturnedCount, out.SubtotalTokens, suffix)
	if ew.err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: write cost output: %s\n", sanitizeSingleLine(ew.err.Error()))
		exit(1)
	}
}

func newThreadCostResult(
	id, title, workspace string,
	agents, models []string,
	calls int,
	totalTokens int64,
	buckets local.TokenBuckets,
	bucketsByModel map[string]local.TokenBuckets,
	totalsByModel map[string]int64,
	skipped int,
	includeByModel bool,
) localThreadCostResult {
	var byModel []modelTokenBreakdown
	if includeByModel {
		byModel = tokenBreakdownByModel(bucketsByModel, totalsByModel)
	}
	return localThreadCostResult{
		Unit:           "tokens",
		ID:             id,
		Title:          title,
		Workspace:      workspace,
		Agents:         agents,
		Models:         models,
		Calls:          calls,
		TotalTokens:    totalTokens,
		TokenBuckets:   buckets,
		ByModel:        byModel,
		SkippedRecords: skipped,
	}
}

func tokenBreakdownByModel(byModel map[string]local.TokenBuckets, totalsByModel map[string]int64) []modelTokenBreakdown {
	keys := make(map[string]struct{}, len(byModel)+len(totalsByModel))
	for m := range byModel {
		keys[m] = struct{}{}
	}
	for m := range totalsByModel {
		keys[m] = struct{}{}
	}
	out := make([]modelTokenBreakdown, 0, len(keys))
	for m := range keys {
		b := byModel[m]
		total := totalsByModel[m]
		if total == 0 {
			continue
		}
		label := m
		if label == "" {
			label = "(unknown)"
		}
		out = append(out, modelTokenBreakdown{
			Model:        label,
			TotalTokens:  total,
			TokenBuckets: b,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].TotalTokens != out[j].TotalTokens {
			return out[i].TotalTokens > out[j].TotalTokens
		}
		return out[i].Model < out[j].Model
	})
	return out
}
