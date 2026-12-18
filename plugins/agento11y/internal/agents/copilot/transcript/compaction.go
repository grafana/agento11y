package transcript

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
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

	// Summary is only filled when the caller asked for it; see
	// CompactionScanOptions.IncludeSummary.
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

// CompactionScan is how far [ScanCompactions] has read a transcript and what
// it needs to carry on from there. The hook saves it in the session state, so
// each Stop reads only the lines written since the last one. Rereading the
// whole file each time would pass the byte budget in a long session, which is
// the kind that compacts, and lose every compaction from then on.
type CompactionScan struct {
	Path   string `json:"path,omitempty"`
	Offset int64  `json:"offset,omitempty"`
	// OpenedAt is the timestamp of a compaction_start whose complete event
	// has not been read yet.
	OpenedAt string `json:"openedAt,omitempty"`
}

// CompactionScanOptions bounds one [ScanCompactions] call.
type CompactionScanOptions struct {
	// Deadline leaves any unfinished line for the next scan. Zero disables it.
	Deadline time.Time
	// MaxBytes caps the bytes one call reads; the next call goes on from
	// there. Zero means no cap.
	MaxBytes int64
	// MaxLineBytes caps a single line. A longer line is skipped, never
	// buffered. Zero uses the turn reader's cap.
	MaxLineBytes int
	// IncludeSummary keeps the summary text. A metadata_only export leaves it
	// out, so the summary is never held in memory.
	IncludeSummary bool
}

// LiveCompactionScanOptions are the budgets the hook uses, the same as the
// turn reader's.
func LiveCompactionScanOptions(includeSummary bool) CompactionScanOptions {
	return CompactionScanOptions{MaxBytes: maxTranscriptBytes, MaxLineBytes: maxLineBytes, IncludeSummary: includeSummary}
}

// ScanCompactions reads the transcript from where scan stopped and returns the
// session.compaction_complete events on the way, oldest first, with the state
// for the next call. A line still being written (no newline yet) is left for
// the next call. A line over the cap and a line that does not decode are
// skipped, so one large event costs only itself. A scan of another path, or
// of a file shorter than the saved offset, starts over.
//
// It reads the file on its own instead of extending readTranscriptSnapshot:
// compactions belong to the session, not to the turn that snapshot matches.
func ScanCompactions(path string, scan CompactionScan, opts CompactionScanOptions) ([]Compaction, CompactionScan, error) {
	if strings.TrimSpace(path) == "" {
		return nil, scan, nil
	}
	// Windows hooks may alternate slash styles or drive-letter case. Compare
	// file identity before discarding progress on a differently spelled path.
	if scan.Path != "" && scan.Path != path {
		previous, errOld := os.Stat(scan.Path)
		current, errNew := os.Stat(path)
		if errOld == nil && errNew == nil && os.SameFile(previous, current) {
			scan.Path = path
		}
	}
	if scan.Path != path || scan.Offset > fileSize(path) {
		scan = CompactionScan{Path: path}
	}
	maxLine := opts.MaxLineBytes
	if maxLine <= 0 {
		maxLine = maxLineBytes
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, scan, err
	}
	defer func() { _ = f.Close() }()
	if scan.Offset > 0 {
		if _, err := f.Seek(scan.Offset, io.SeekStart); err != nil {
			return nil, scan, fmt.Errorf("copilot transcript: seek: %w", err)
		}
	}

	var (
		out  []Compaction
		read int64
	)
	next := scan
	r := bufio.NewReaderSize(f, 64*1024)
	for {
		raw, consumed, tooLong, terminated, err := readLine(r, maxLine, opts.Deadline)
		if errors.Is(err, io.EOF) || (err == nil && !terminated) {
			break
		}
		if err != nil {
			return out, next, fmt.Errorf("copilot transcript: scan: %w", err)
		}
		read += consumed
		next.Offset += consumed
		if !tooLong {
			if c, ok := next.visit(raw, opts.IncludeSummary); ok {
				out = append(out, c)
			}
		}
		if opts.MaxBytes > 0 && read >= opts.MaxBytes {
			break
		}
	}
	return out, next, nil
}

// visit reads one line and returns the compaction it completes, if any.
func (scan *CompactionScan) visit(raw []byte, includeSummary bool) (Compaction, bool) {
	// Cheap pre-filter: most lines are messages and tool events.
	if !bytes.Contains(raw, compactionMarker) {
		return Compaction{}, false
	}
	var item eventLine
	if err := json.Unmarshal(raw, &item); err != nil {
		return Compaction{}, false
	}
	switch item.Type {
	case "session.compaction_start":
		scan.OpenedAt = strings.TrimSpace(item.Timestamp)
	case "session.compaction_complete":
		var data compactionCompleteData
		if err := json.Unmarshal(item.Data, &data); err != nil {
			return Compaction{}, false
		}
		c := Compaction{
			EventID:              strings.TrimSpace(item.ID),
			CompletedAt:          strings.TrimSpace(item.Timestamp),
			StartedAt:            scan.OpenedAt,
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
		scan.OpenedAt = ""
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
		if c.Key() != "" {
			return c, true
		}
	}
	return Compaction{}, false
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// readLine returns the next line without its newline, and the bytes consumed
// including the newline. A line longer than max streams past without being
// buffered and comes back with tooLong set, so it costs itself and nothing
// after it; bufio.Scanner's ErrTooLong would end the scan there. terminated
// reports whether the line ended in a newline. io.EOF is returned only when
// nothing remains. It follows the Codex reader (codexlog.readLine).
func readLine(r *bufio.Reader, max int, deadline time.Time) (line []byte, consumed int64, tooLong, terminated bool, err error) {
	var buf []byte
	for {
		if !deadline.IsZero() && !time.Now().Before(deadline) {
			return nil, consumed, tooLong, false, nil
		}
		chunk, rerr := r.ReadSlice('\n')
		consumed += int64(len(chunk))
		if !tooLong {
			if len(buf)+len(chunk) > max {
				tooLong = true
				buf = nil
			} else {
				buf = append(buf, chunk...)
			}
		}
		if rerr == nil {
			terminated = true
			break
		}
		if errors.Is(rerr, bufio.ErrBufferFull) {
			continue
		}
		if errors.Is(rerr, io.EOF) {
			if consumed == 0 {
				return nil, 0, false, false, io.EOF
			}
			break
		}
		return nil, consumed, tooLong, false, rerr
	}
	line = bytes.TrimSuffix(buf, []byte("\n"))
	line = bytes.TrimSuffix(line, []byte("\r"))
	return line, consumed, tooLong, terminated, nil
}
