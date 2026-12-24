//go:build !linux && !darwin && !windows && !freebsd && !netbsd

package local

// Without a birth time, a reused inode could identify a different repository.
func memoryDirectoryID(string) string { return "" }
