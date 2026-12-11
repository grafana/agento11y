package transcript

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

// Compaction is one context compaction the Copilot CLI recorded in
// events.jsonl. The CLI compacts in the background: session.compaction_start
// and session.compaction_complete can be a minute apart, so the complete event
// often lands after the turn that started it has already stopped.
type Compaction struct {
	// EventID and CompletedAt are the complete event's own id and timestamp.
	EventID     string
	CompletedAt string
	// StartedAt is the timestamp of the compaction_start that opened this
	// compaction, when the transcript has one.
	StartedAt string
	Trigger   string
	// Success is nil when the CLI did not say.
	Success          *bool
	RequestID        string
	CheckpointNumber *int64

	PreCompactionTokens  *int64
	PostCompactionTokens *int64
	MessagesRemoved      *int64
	TokensRemoved        *int64
	TokenLimit           *int64

	// Summary is only filled when the caller asked for it; see ReadCompactions.
	Summary string

	// The fields below come from compactionTokensUsed, the only place the CLI
	// reports usage for the compaction call: no session.usage_record is
	// written for it.
	Model            string
	ProviderID       string
	InputTokens      *int64
	OutputTokens     *int64
	CacheReadTokens  *int64
	CacheWriteTokens *int64
	DurationMs       *float64
	RequestCount     *int64
}

// Key is a stable identity for the compaction, used for the generation id and
// for remembering which compactions were exported. The request id is unique
// per compaction call; the event id and checkpoint number are fallbacks for
// transcripts that lack it.
func (c Compaction) Key() string {
	switch {
	case c.RequestID != "":
		return "compaction:" + c.RequestID
	case c.EventID != "":
		return "compaction:event:" + c.EventID
	case c.CheckpointNumber != nil:
		return "compaction:checkpoint:" + strconv.FormatInt(*c.CheckpointNumber, 10)
	default:
		return ""
	}
}

var compactionMarker = []byte(`"session.compaction_`)

type eventLine struct {
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Type      string          `json:"type"`
	Data      json.RawMessage `json:"data"`
}

type compactionCompleteData struct {
	Trigger              string `json:"trigger"`
	Success              *bool  `json:"success"`
	RequestID            string `json:"requestId"`
	CheckpointNumber     *int64 `json:"checkpointNumber"`
	PreCompactionTokens  *int64 `json:"preCompactionTokens"`
	PostCompactionTokens *int64 `json:"postCompactionTokens"`
	MessagesRemoved      *int64 `json:"messagesRemoved"`
	TokensRemoved        *int64 `json:"tokensRemoved"`
	TokenLimit           *int64 `json:"tokenLimit"`
	// SummaryContent is decoded through a RawMessage so a metadata_only read
	// never turns the summary into a Go string.
	SummaryContent       json.RawMessage `json:"summaryContent"`
	CompactionTokensUsed *struct {
		Model            string   `json:"model"`
		InputTokens      *int64   `json:"inputTokens"`
		OutputTokens     *int64   `json:"outputTokens"`
		CacheReadTokens  *int64   `json:"cacheReadTokens"`
		CacheWriteTokens *int64   `json:"cacheWriteTokens"`
		Duration         *float64 `json:"duration"`
		RequestCount     *int64   `json:"requestCount"`
		Provider         *struct {
			ID string `json:"id"`
		} `json:"provider"`
	} `json:"compactionTokensUsed"`
}

// ReadCompactions returns every session.compaction_complete in the transcript,
// oldest first. The summary text is only kept when includeSummary is true, so
// a metadata_only export never holds it.
//
// It scans the file on its own instead of extending readTranscriptSnapshot:
// compactions belong to the session, not to the turn that snapshot matches.
func ReadCompactions(path string, includeSummary bool) ([]Compaction, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	var (
		out        []Compaction
		openedAt   string
		haveOpened bool
	)
	err := scanJSONLines(path, func(raw []byte) error {
		// Cheap pre-filter: most lines are messages and tool events.
		if !bytes.Contains(raw, compactionMarker) {
			return nil
		}
		var item eventLine
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil
		}
		switch item.Type {
		case "session.compaction_start":
			openedAt = strings.TrimSpace(item.Timestamp)
			haveOpened = true
		case "session.compaction_complete":
			var data compactionCompleteData
			if err := json.Unmarshal(item.Data, &data); err != nil {
				return nil
			}
			c := Compaction{
				EventID:              strings.TrimSpace(item.ID),
				CompletedAt:          strings.TrimSpace(item.Timestamp),
				Trigger:              strings.TrimSpace(data.Trigger),
				Success:              data.Success,
				RequestID:            strings.TrimSpace(data.RequestID),
				CheckpointNumber:     data.CheckpointNumber,
				PreCompactionTokens:  data.PreCompactionTokens,
				PostCompactionTokens: data.PostCompactionTokens,
				MessagesRemoved:      data.MessagesRemoved,
				TokensRemoved:        data.TokensRemoved,
				TokenLimit:           data.TokenLimit,
			}
			if haveOpened {
				c.StartedAt = openedAt
				haveOpened = false
			}
			if includeSummary && len(data.SummaryContent) > 0 {
				var summary string
				if err := json.Unmarshal(data.SummaryContent, &summary); err == nil {
					c.Summary = strings.TrimSpace(summary)
				}
			}
			if used := data.CompactionTokensUsed; used != nil {
				c.Model = strings.TrimSpace(used.Model)
				c.InputTokens = used.InputTokens
				c.OutputTokens = used.OutputTokens
				c.CacheReadTokens = used.CacheReadTokens
				c.CacheWriteTokens = used.CacheWriteTokens
				c.DurationMs = used.Duration
				c.RequestCount = used.RequestCount
				if used.Provider != nil {
					c.ProviderID = strings.TrimSpace(used.Provider.ID)
				}
			}
			if c.Key() == "" {
				return nil
			}
			out = append(out, c)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
