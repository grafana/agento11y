//go:build unix

package local

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// runRmOnTerminal runs the command on a terminal and reports whether the
// write-protected file is still there. answer is written only when the caller
// is refusing a prompt; an empty answer means the caller confirms nothing.
func runRmOnTerminal(t *testing.T, command, answer string) (bool, string) {
	t.Helper()
	rm, err := exec.LookPath("rm")
	require.NoError(t, err)
	version, err := exec.Command(rm, "--version").CombinedOutput()
	require.NoError(t, err)
	require.Contains(t, string(version), "GNU coreutils", "the no-prompt behavior under test is GNU rm")

	dir := writeProtectedTree(t)
	target := filepath.Join(dir, "tree")
	protected := filepath.Join(target, "protected.txt")

	master, slave, err := openPty()
	require.NoError(t, err)
	closed := false
	closeMaster := func() {
		if !closed {
			_ = master.Close()
			closed = true
		}
	}
	t.Cleanup(closeMaster)

	// These spellings are single shell words aside from quotes. The directory
	// comes from TempDir and contains no spaces or quotes.
	fields := strings.Fields(strings.ReplaceAll(command, "'", ""))
	cmd := exec.Command(rm, append(fields[1:], target)...)
	cmd.Stdin = slave
	cmd.Stdout = slave
	cmd.Stderr = slave
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	require.NoError(t, cmd.Start())
	require.NoError(t, slave.Close())

	var transcript bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = cmd.Wait()
	}()
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		buf := make([]byte, 1024)
		answered := answer == ""
		for {
			n, readErr := master.Read(buf)
			if n > 0 {
				transcript.Write(buf[:n])
				if !answered && bytes.Contains(transcript.Bytes(), []byte("?")) {
					_, _ = master.Write([]byte(answer))
					answered = true
				}
			}
			if readErr != nil {
				return
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-done
	}
	closeMaster()
	<-readDone
	_, statErr := os.Stat(protected)
	return statErr == nil, transcript.String()
}

func openPty() (*os.File, *os.File, error) {
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR, 0)
	if err != nil {
		return nil, nil, err
	}
	// TIOCSPTLCK unlocks the slave. TIOCGPTN is a 4-byte read of the pty index.
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	var n uint32
	if err := ioctlPtr(int(master.Fd()), unix.TIOCGPTN, unsafe.Pointer(&n)); err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		_ = master.Close()
		return nil, nil, err
	}
	return master, slave, nil
}

func ioctlPtr(fd int, req uint, arg unsafe.Pointer) error {
	_, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), uintptr(req), uintptr(arg))
	if errno != 0 {
		return errno
	}
	return nil
}
