//go:build !windows

package memorytools

import (
	"os/user"
	"path/filepath"
	"runtime"
)

func claudeMachineAllowsMCP() bool {
	if runtime.GOOS != "darwin" {
		// WSL can inherit Windows policy. Don't execute a mounted reg.exe to check it.
		return claudeFileAbsent("/mnt/c/Windows/System32/reg.exe") && claudeManagedDirAllowsMCP("/etc/claude-code")
	}
	const prefs = "/Library/Managed Preferences"
	const plist = "com.anthropic.claudecode.plist"
	if !claudeFileAbsent(prefs) {
		u, err := user.Current()
		if err != nil || !claudeFileAbsent(filepath.Join(prefs, u.Username, plist)) || !claudeFileAbsent(filepath.Join(prefs, plist)) {
			return false
		}
	}
	return claudeManagedDirAllowsMCP("/Library/Application Support/ClaudeCode")
}
