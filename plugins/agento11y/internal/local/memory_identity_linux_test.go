package local

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestMemoryStatxID(t *testing.T) {
	st := unix.Statx_t{Mask: unix.STATX_TYPE | unix.STATX_INO, Mode: unix.S_IFDIR, Ino: 42}
	st.Btime.Sec = 1
	require.Empty(t, memoryStatxID(&st))
	st.Mask |= unix.STATX_BTIME
	first := memoryStatxID(&st)
	require.NotEmpty(t, first)
	st.Btime.Nsec++
	require.NotEqual(t, first, memoryStatxID(&st))
	st.Btime = unix.StatxTimestamp{}
	require.Empty(t, memoryStatxID(&st))
}
