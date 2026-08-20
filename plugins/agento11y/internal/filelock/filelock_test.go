package filelock

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Both platform locks make two handles in one process contend, so this test
// does not need a helper process.
func TestAcquire(t *testing.T) {
	cases := []struct {
		name         string
		held         bool
		releaseFirst bool
		wantErr      error
	}{
		{name: "a free lock is taken"},
		{name: "a held lock reports the holder", held: true, wantErr: ErrBusy},
		{name: "a released lock is free again", held: true, releaseFirst: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "test.lock")
			if tc.held {
				held, err := Acquire(path, false)
				require.NoError(t, err)
				if tc.releaseFirst {
					held.Release()
				} else {
					t.Cleanup(held.Release)
				}
			}

			lock, err := Acquire(path, false)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				assert.Nil(t, lock, "a refused lock hands back nothing to release")
				return
			}
			require.NoError(t, err)
			require.NotNil(t, lock)
			lock.Release()
		})
	}
}
