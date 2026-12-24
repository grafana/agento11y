package local

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func memoryDirectoryID(path string) string {
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, memoryStatxMask, &st); err != nil {
		return ""
	}
	return memoryStatxID(&st)
}

const memoryStatxMask = unix.STATX_TYPE | unix.STATX_INO | unix.STATX_BTIME

func memoryStatxID(st *unix.Statx_t) string {
	if st.Mask&memoryStatxMask != memoryStatxMask || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Btime.Sec <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d:%d", st.Dev_major, st.Dev_minor, st.Ino, st.Btime.Sec, st.Btime.Nsec)
}
