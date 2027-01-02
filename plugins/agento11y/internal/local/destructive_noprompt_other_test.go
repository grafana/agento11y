//go:build !unix

package local

import "testing"

func runRmOnTerminal(t *testing.T, _, _ string) (bool, string) {
	t.Helper()
	t.Fatal("GNU rm terminal checks run only on unix")
	return false, ""
}
