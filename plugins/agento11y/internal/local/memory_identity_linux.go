package local

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func memoryDirectoryID(path string) string {
	var st unix.Statx_t
	const required = unix.STATX_TYPE | unix.STATX_INO
	err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, required|unix.STATX_BTIME, &st)
	if err != nil || st.Mask&required != required || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return ""
	}
	// Filesystems can reuse inode numbers after deletion. Include birth time when available.
	return fmt.Sprintf("%d:%d:%d:%d:%d", st.Dev_major, st.Dev_minor, st.Ino, st.Btime.Sec, st.Btime.Nsec)
}
