package local

import (
	"fmt"
	"testing"
	"time"
	"unsafe"

	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/require"
)

func TestReplayRunsChargeTransformStorage(t *testing.T) {
	s, path, _ := newGuardsServer(t)
	t.Cleanup(s.Close)
	rules := make([]guardeval.Rule, 200)
	for i := range rules {
		rules[i] = guardeval.Rule{
			RuleID: fmt.Sprintf("r%d", i), Priority: i + 1,
			Transform: &guardeval.TransformConfig{JSONMode: "strings", Patterns: []guardeval.TransformPattern{{
				Regex: fmt.Sprintf("step%03d", i), Replacement: fmt.Sprintf("step%03d", i+1),
			}}},
		}
	}
	require.NoError(t, guardeval.WriteRules(path, rules))
	now := time.Now().UTC()
	commands := make([]string, 10)
	for i := range commands {
		commands[i] = "echo step000"
	}
	replayFixture(t, s, now.Add(-time.Hour), "session", "generation", commands...)
	run := cachedReplay(t, s, now, nil)
	require.Len(t, run.rows, len(commands))
	minimum := cap(run.rows) * int(unsafe.Sizeof(replayRow{}))
	for _, row := range run.rows {
		require.Empty(t, row.Attempt)
		ids := row.Proposed.Transforms
		require.Len(t, ids, len(rules))
		minimum += cap(ids) * int(unsafe.Sizeof(""))
		for _, id := range ids {
			minimum += len(id)
		}
	}
	require.GreaterOrEqual(t, run.rowBytes, minimum)
	require.GreaterOrEqual(t, s.replays.bytes, minimum)
}

func TestReplayRuns(t *testing.T) {
	var c replayRuns
	t.Cleanup(c.clear)
	now := time.Now()
	put := func(id string, size int) error {
		return c.put(&replayRun{RunID: id, replayComparison: &replayComparison{rowBytes: size}}, now)
	}
	require.ErrorIs(t, put("large", maxReplayBytes), errReplayResult)
	require.NoError(t, put("first", maxReplayBytes/3))
	require.NoError(t, put("second", maxReplayBytes/3))
	now = now.Add(9 * time.Minute)
	require.NotNil(t, c.get("first", now))
	require.NoError(t, put("third", maxReplayBytes/3))
	require.Nil(t, c.get("second", now))
	require.NotNil(t, c.get("first", now.Add(time.Minute)))
	require.Nil(t, c.get("third", now.Add(replayIdle)))
	require.Nil(t, c.get("first", now.Add(replayIdle+time.Minute)))
	require.Zero(t, c.bytes)
}
