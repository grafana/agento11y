package local

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/history"
)

// HasConversation reports whether the store holds a file for conversation id.
// It checks the file's presence only: a conversation file is created by the
// first turn written to it, live or imported.
func (s *Storage) HasConversation(id string) bool {
	if !validConversationID(id) {
		return false
	}
	info, err := os.Stat(filepath.Join(s.dir, ConversationsDir, id+".jsonl"))
	return err == nil && info.Mode().IsRegular()
}

// HasConversations reports whether the store holds any conversation at all.
// It reads directory entries in small batches and stops at the first
// conversation file, so a large store costs one batch.
func (s *Storage) HasConversations() bool {
	dir, err := os.Open(filepath.Join(s.dir, ConversationsDir))
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	for {
		names, err := dir.Readdirnames(64)
		for _, name := range names {
			if strings.HasSuffix(name, ".jsonl") {
				return true
			}
		}
		if err != nil {
			return false // io.EOF included: the directory has no conversation
		}
	}
}

// FindHistoryGaps reports, per agent, the sessions of the last
// history.DefaultGapWindow that the store at dir never captured. It opens the
// store read-only, so it creates nothing on a machine that has no store, and
// reads session metadata only. Doctor and the viewer both call it, so the two
// report the same gaps.
func FindHistoryGaps(ctx context.Context, dir string, now time.Time) (history.GapReport, error) {
	store, err := OpenStorageReadOnly(dir)
	if err != nil {
		return history.GapReport{}, err
	}
	return store.historyGaps(ctx, now)
}

func (s *Storage) historyGaps(ctx context.Context, now time.Time) (history.GapReport, error) {
	return history.FindGaps(ctx, history.GapOptions{
		Now:      func() time.Time { return now },
		Captured: s.HasConversation,
	})
}
