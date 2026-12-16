package history

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"
)

// previewWorkers is how many files are previewed at once. Preview is bounded
// I/O against thousands of small files, where the per-file open dominates, so
// overlapping them cuts discovery several times over on a machine with a warm
// page cache. The cap keeps an import from saturating a laptop's disk queue.
func previewWorkers() int {
	return min(max(runtime.GOMAXPROCS(0), 1)*2, 16)
}

// DiscoverOptions tunes the shared discovery driver. The zero value is the
// production configuration.
type DiscoverOptions struct {
	// Now supplies the clock used for active-session detection. nil uses
	// time.Now.
	Now func() time.Time
	// ActiveWindow is how recently a file must have been written for its
	// session to count as in-progress. Zero uses defaultActiveWindow.
	ActiveWindow time.Duration
	// Roots overrides the importer's roots. Tests set it; production leaves it
	// empty so the importer decides.
	Roots []string
	// ModifiedSince skips a source file last written before it, without
	// previewing it. A session cannot have been active after its file was
	// last written, so a caller that only wants recent sessions pays one stat
	// per old file instead of a preview. Zero previews every file.
	ModifiedSince time.Time
}

// Discover walks the importer's roots, previews every matching file, and
// returns the sessions sorted most-recent-first.
//
// It is the only discovery implementation. Each importer contributes roots,
// path matching, previewing, and turn decoding. Walking, cancellation, warning
// collection, active-session detection, and ordering are shared.
func Discover(ctx context.Context, agent AgentID, imp Importer, opts DiscoverOptions) (Discovery, error) {
	if imp == nil {
		return Discovery{}, fmt.Errorf("history: no importer for %q", agent)
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	window := opts.ActiveWindow
	if window == 0 {
		window = defaultActiveWindow
	}
	roots := opts.Roots
	if len(roots) == 0 {
		roots = imp.Roots()
	}

	d := Discovery{Agent: agent}
	at := now()
	var paths []string
	seen := map[string]bool{}
	for _, root := range roots {
		if err := ctx.Err(); err != nil {
			return d, err
		}
		files, err := walkFiles(ctx, root, imp.Match)
		if err != nil {
			if ctx.Err() != nil {
				return d, ctx.Err()
			}
			d.Warnings = append(d.Warnings, fmt.Sprintf("scan %s: %v", root, err))
		}
		for _, path := range files {
			if seen[path] {
				continue // overlapping roots must not double-import a session
			}
			seen[path] = true
			if !opts.ModifiedSince.IsZero() {
				if info, err := os.Stat(path); err == nil && info.ModTime().Before(opts.ModifiedSince) {
					continue
				}
			}
			paths = append(paths, path)
		}
	}

	sessions, warnings, err := previewAll(ctx, agent, imp, paths, at, window)
	d.Warnings = append(d.Warnings, warnings...)
	if err != nil {
		return d, err
	}
	d.Sessions = sessions

	// Most recent first, with content-free identity fields as stable ties.
	sort.SliceStable(d.Sessions, func(i, j int) bool {
		a, b := d.Sessions[i], d.Sessions[j]
		if !a.LastActivityAt.Equal(b.LastActivityAt) {
			return a.LastActivityAt.After(b.LastActivityAt)
		}
		if a.SourcePath != b.SourcePath {
			return a.SourcePath < b.SourcePath
		}
		return a.SessionID < b.SessionID
	})
	return d, nil
}

// previewAll previews paths concurrently and returns the usable sessions plus
// one warning per unreadable file. Results are gathered by index, so the order
// does not depend on which worker finished first.
func previewAll(ctx context.Context, agent AgentID, imp Importer, paths []string, at time.Time, window time.Duration) ([]SessionPreview, []string, error) {
	type slot struct {
		previews []SessionPreview
		warning  string
	}
	slots := make([]slot, len(paths))

	var wg sync.WaitGroup
	next := make(chan int)
	wg.Go(func() {
		defer close(next)
		for i := range paths {
			select {
			case next <- i:
			case <-ctx.Done():
				return
			}
		}
	})

	for range min(previewWorkers(), max(len(paths), 1)) {
		wg.Go(func() {
			for i := range next {
				if ctx.Err() != nil {
					return
				}
				path := paths[i]
				if multi, ok := imp.(MultiSessionImporter); ok {
					previews, err := multi.Previews(ctx, path)
					if err != nil {
						if ctx.Err() == nil {
							slots[i] = slot{warning: fmt.Sprintf("read %s: %v", path, err)}
						}
						continue
					}
					for j := range previews {
						previews[j].Agent = agent
						previews[j].SourcePath = path
						previews[j].Active = previews[j].Active || isActiveMod(previews[j].LastActivityAt, at, window)
					}
					slots[i] = slot{previews: previews}
					continue
				}

				preview, ok, err := imp.Preview(ctx, path)
				if err != nil {
					if ctx.Err() == nil {
						slots[i] = slot{warning: fmt.Sprintf("read %s: %v", path, err)}
					}
					continue
				}
				if !ok {
					continue
				}
				preview.Agent = agent
				preview.SourcePath = path
				if info, statErr := os.Stat(path); statErr == nil {
					if preview.SizeBytes == 0 {
						preview.SizeBytes = info.Size()
					}
					if preview.LastActivityAt.IsZero() {
						preview.LastActivityAt = info.ModTime()
					}
					// A preview may know a more recent write than the session file
					// itself: a Cursor session's bytes go to a sidecar log, and its
					// store.db can be hours stale while the agent is still writing.
					// Take the later of the two, so SkipActive still holds back a
					// session in progress.
					written := info.ModTime()
					if preview.LastActivityAt.After(written) {
						written = preview.LastActivityAt
					}
					preview.Active = isActiveMod(written, at, window)
				}
				slots[i] = slot{previews: []SessionPreview{preview}}
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	sessions := make([]SessionPreview, 0, len(slots))
	var warnings []string
	for _, s := range slots {
		if s.warning != "" {
			warnings = append(warnings, s.warning)
			continue
		}
		sessions = append(sessions, s.previews...)
	}
	return sessions, warnings, nil
}
