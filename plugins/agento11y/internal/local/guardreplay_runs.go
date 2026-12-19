package local

import (
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"
)

const (
	replayIdle     = 10 * time.Minute
	replayPageSize = 8
)

var (
	errReplayRequest  = errors.New("Invalid replay request. Check the selection and try again.")
	errReplayExpired  = errors.New("This replay expired. Run the comparison again.")
	errReplayConflict = errors.New("The local guards changed. Reload Security and replay the draft again.")
)

type replayRun struct {
	*replayComparison
	RunID    string      `json:"runId"`
	Revision string      `json:"revision"`
	Scope    replayScope `json:"scope"`
	Review   guardReview `json:"review"`
	Elapsed  int64       `json:"elapsedMs"`
}

type replayEntry struct {
	run   *replayRun
	size  int
	last  time.Time
	timer *time.Timer
}

// Runs are immutable after publication. Searching a page never holds the cache lock.
type replayRuns struct {
	scan    sync.Mutex
	mu      sync.Mutex
	entries []*replayEntry
	bytes   int
}

func (c *replayRuns) remove(i int) {
	e := c.entries[i]
	e.timer.Stop()
	c.bytes -= e.size
	c.entries = slices.Delete(c.entries, i, i+1)
}

func (c *replayRuns) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for len(c.entries) > 0 {
		c.remove(len(c.entries) - 1)
	}
}

func (c *replayRuns) touch(e *replayEntry, now time.Time) {
	if e.timer != nil {
		e.timer.Stop()
	}
	e.last = now
	var timer *time.Timer
	timer = time.AfterFunc(replayIdle, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if i := slices.Index(c.entries, e); i >= 0 && e.timer == timer {
			c.remove(i)
		}
	})
	e.timer = timer
	c.entries = append(c.entries, e)
}

func (r *replayComparison) addRow(row replayRow) error {
	encoded, err := json.Marshal(row)
	if err != nil {
		return err
	}
	// JSON covers the string contents. The cache also retains the backing arrays,
	// including unused capacity and a string header for every transform ID.
	previous := cap(r.rows)
	r.rows = append(r.rows, row)
	r.rowBytes += len(encoded) + (cap(r.rows)-previous)*int(unsafe.Sizeof(row)) +
		cap(row.Attempt)*int(unsafe.Sizeof(replaySegment{})) +
		(cap(row.Current.Transforms)+cap(row.Proposed.Transforms))*int(unsafe.Sizeof(""))
	if r.rowBytes > maxReplayBytes {
		return errReplayResult
	}
	return nil
}

func (c *replayRuns) put(run *replayRun, now time.Time) error {
	metadata, err := json.Marshal(run)
	if err != nil {
		return err
	}
	// Account for the row storage separately from maps, slices and fixed overhead.
	size := run.rowBytes + 4*len(metadata) + 4096
	if size > maxReplayBytes {
		return errReplayResult
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for c.bytes+size > maxReplayBytes {
		c.remove(0)
	}
	c.touch(&replayEntry{run: run, size: size}, now)
	c.bytes += size
	return nil
}

func (c *replayRuns) get(id string, now time.Time) *replayRun {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, e := range c.entries {
		if e.run.RunID == id {
			if now.Sub(e.last) >= replayIdle {
				c.remove(i)
				return nil
			}
			c.entries = slices.Delete(c.entries, i, i+1)
			c.touch(e, now)
			return e.run
		}
	}
	return nil
}

type replayPage struct {
	Rows   []replayRow `json:"rows"`
	Total  int         `json:"total"`
	Cursor string      `json:"cursor,omitempty"`
}

func (r replayRow) contains(search string) bool {
	if search == "" {
		return true
	}
	for _, field := range []string{r.Title, r.Tool, r.Project, r.Agent, r.Guard, r.Command, r.Explanation} {
		if strings.Contains(strings.ToLower(field), search) {
			return true
		}
	}
	var attempt strings.Builder
	for _, segment := range r.Attempt {
		attempt.WriteString(segment.Text)
	}
	return strings.Contains(strings.ToLower(attempt.String()), search)
}

func (run *replayRun) page(search, filter, cursor string) (replayPage, error) {
	out := replayPage{Rows: []replayRow{}}
	if len(search) > 1024 || !slices.Contains([]string{"", replayAllowed, replayBlocked, replayRedacted}, filter) {
		return out, errReplayRequest
	}
	search = strings.ToLower(strings.TrimSpace(search))
	cursorFor := func(offset int) string {
		return strconv.Itoa(offset) + ":" + replayDigest(run.RunID, search, filter, offset)
	}
	offset := 0
	if cursor != "" {
		n, _, _ := strings.Cut(cursor, ":")
		var err error
		offset, err = strconv.Atoi(n)
		if err != nil || offset <= 0 || cursor != cursorFor(offset) {
			return out, errReplayRequest
		}
	}
	for _, row := range run.rows {
		if (filter != "" && filter != row.Proposed.Outcome) || !row.contains(search) {
			continue
		}
		if out.Total >= offset && len(out.Rows) < replayPageSize {
			out.Rows = append(out.Rows, row)
		}
		out.Total++
	}
	if out.Total > offset+len(out.Rows) {
		out.Cursor = cursorFor(offset + len(out.Rows))
	}
	return out, nil
}

type replayDetail struct {
	Row       replayRow       `json:"row"`
	Frequency replayFrequency `json:"frequency"`
}

func (run *replayRun) detail(key string) (replayDetail, error) {
	for _, row := range run.rows {
		if row.Key != key {
			continue
		}
		freq := run.Stats.Guards[row.Guard]
		if row.Command != "" {
			id, _ := packIDFromRule(row.Guard)
			freq = run.Stats.Commands[id+":"+row.Command]
		}
		return replayDetail{row, freq}, nil
	}
	return replayDetail{}, errReplayRequest
}
