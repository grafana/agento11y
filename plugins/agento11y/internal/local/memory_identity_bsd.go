//go:build darwin || freebsd || netbsd

package local

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func memoryDirectoryID(path string) string {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Btim.Sec <= 0 {
		return ""
	}
	return fmt.Sprintf("%d:%d:%d:%d", st.Dev, st.Ino, st.Btim.Sec, st.Btim.Nsec)
}
