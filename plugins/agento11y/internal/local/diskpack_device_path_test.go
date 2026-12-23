package local

import (
	"encoding/json"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/guardeval"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDiskPackDeniesEquivalentDeviceWrites is the spec for the disk pack's
// dd output check. A path that opens the same block device as a blocked
// of=/dev/<name> target, including dot segments and repeated slashes, must
// be denied. The hook verdict is the one the host acts on: a plain allow
// runs the command.
func TestDiskPackDeniesEquivalentDeviceWrites(t *testing.T) {
	requireEquivalentDeviceWrites(t)

	rule, err := packRule(packDisk)
	require.NoError(t, err)
	data, err := guardeval.EncodeRules([]guardeval.Rule{rule})
	require.NoError(t, err)
	s, _, _ := newGuardsServer(t)
	writeGuardsFileFor(t, s, string(data))

	commands := []string{
		"dd if=/dev/zero of=/dev/sda",
		"dd if=/dev/zero of=/dev/nvme0n1",
	}
	for _, node := range []string{"/dev/sda", "/dev/nvme0n1"} {
		commands = append(commands, equivalentDDCommands(node)...)
	}
	if node, ok := representativeBlockDevice(); ok && node != "/dev/sda" && node != "/dev/nvme0n1" {
		commands = append(commands, "dd if=/dev/zero of="+node)
		commands = append(commands, equivalentDDCommands(node)...)
		t.Logf("live block device %s is the same node under equivalent spellings", node)
	}
	commands = append(commands, "sudo dd if=/dev/zero of=/dev/./sda", "sudo dd if=/dev/zero of=/dev//nvme0n1")

	modes := []struct {
		name     string
		tool     string
		metadata bool
	}{
		{name: "bash without shell metadata", tool: "Bash", metadata: false},
		{name: "shell without shell metadata", tool: "Shell", metadata: false},
		{name: "bash with shell metadata", tool: "Bash", metadata: true},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			for _, command := range commands {
				t.Run(command, func(t *testing.T) {
					status, resp := postHook(t, s, diskHookBody(t, mode.tool, command, mode.metadata), nil)
					require.Equal(t, 200, status)
					assert.Equal(t, agento11y.HookActionDeny, resp.Action)
				})
			}
			for _, command := range []string{
				"dd if=/dev/zero of=/tmp/image bs=1 count=1",
				"dd if=/dev/sda of=/tmp/image bs=1 count=1",
			} {
				t.Run(command, func(t *testing.T) {
					status, resp := postHook(t, s, diskHookBody(t, mode.tool, command, mode.metadata), nil)
					require.Equal(t, 200, status)
					assert.Equal(t, agento11y.HookActionAllow, resp.Action)
				})
			}
		})
	}
}

// equivalentDDCommands are dd writes whose of= path is the same device node
// as node once the kernel walks "." and empty path segments.
func equivalentDDCommands(node string) []string {
	rest := strings.TrimPrefix(node, "/dev/")
	spells := []string{
		"/dev/./" + rest,
		"/dev//" + rest,
		"/dev/././" + rest,
		"/dev///" + rest,
		"//dev/" + rest,
	}
	commands := make([]string, 0, len(spells)+3)
	for _, spell := range spells {
		commands = append(commands, "dd if=/dev/zero of="+spell)
	}
	commands = append(commands,
		`dd if=/dev/zero of="/dev/./`+rest+`"`,
		`dd if=/dev/zero of='/dev//`+rest+`'`,
		`dd if=/dev/zero "of=/dev/./`+rest+`"`,
	)
	return commands
}

func diskHookBody(t *testing.T, tool, command string, bashMetadata bool) string {
	t.Helper()
	input, err := json.Marshal(map[string]string{"command": command})
	require.NoError(t, err)
	body, err := json.Marshal(packRequest(tool, string(input)))
	require.NoError(t, err)
	if !bashMetadata {
		return string(body)
	}
	var fields map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(body, &fields))
	fields["shell_metadata"] = json.RawMessage(`[{"message_index":0,"part_index":0,"dialect":"bash"}]`)
	body, err = json.Marshal(fields)
	require.NoError(t, err)
	return string(body)
}

// requireEquivalentDeviceWrites checks the outcome the disk pack is supposed
// to stop: dd's of= path is opened as given, and "." or an extra slash still
// names the block device.
func requireEquivalentDeviceWrites(t *testing.T) {
	t.Helper()
	if node, ok := representativeBlockDevice(); ok {
		base, err := os.Stat(node)
		require.NoError(t, err)
		require.NotZero(t, base.Mode()&os.ModeDevice)
		require.Zero(t, base.Mode()&os.ModeCharDevice)
		for _, spell := range devicePathSpellings(node) {
			st, err := os.Stat(spell)
			require.NoError(t, err, spell)
			require.True(t, os.SameFile(base, st), "%s and %s are different files", node, spell)
			require.Zero(t, st.Mode()&os.ModeCharDevice, spell)
		}
	}

	dir := t.TempDir()
	dev := dir + "/dev"
	require.NoError(t, os.Mkdir(dev, 0o755))
	node := dev + "/sda"
	original := []byte("DISK-CONTENTS-KEEP")
	require.NoError(t, os.WriteFile(node, original, 0o644))
	for _, spell := range []string{node, dev + "/./sda", dev + "//sda", dev + "/././sda", dev + "///sda"} {
		require.NoError(t, os.WriteFile(node, original, 0o644))
		cmd := exec.Command("dd", "if=/dev/zero", "of="+spell, "bs=4", "count=1", "conv=notrunc")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "dd of=%s: %s", spell, out)
		got, err := os.ReadFile(node)
		require.NoError(t, err)
		require.Equal(t, append([]byte{0, 0, 0, 0}, original[4:]...), got, "dd of=%s did not overwrite the file that path names", spell)
	}
}

func devicePathSpellings(node string) []string {
	rest := strings.TrimPrefix(node, "/dev/")
	return []string{
		"/dev/./" + rest,
		"/dev//" + rest,
		"/dev/././" + rest,
		"/dev///" + rest,
		"//dev/" + rest,
	}
}

// representativeBlockDevice returns one block device whose name the disk pack
// treats as a disk. Char devices such as /dev/null are not candidates.
func representativeBlockDevice() (string, bool) {
	entries, err := os.ReadDir("/dev")
	if err != nil {
		return "", false
	}
	prefixes := []string{"sd", "nvme", "vd", "xvd", "hd", "mmcblk", "disk", "rdisk", "md", "dm-", "loop", "mtdblock", "nbd", "zd", "sr", "ram"}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		for _, prefix := range prefixes {
			if strings.HasPrefix(name, prefix) {
				names = append(names, name)
				break
			}
		}
	}
	sort.SliceStable(names, func(i, j int) bool {
		return blockDeviceRank(names[i]) < blockDeviceRank(names[j])
	})
	for _, name := range names {
		path := "/dev/" + name
		st, err := os.Stat(path)
		if err != nil || st.Mode()&os.ModeDevice == 0 || st.Mode()&os.ModeCharDevice != 0 {
			continue
		}
		return path, true
	}
	return "", false
}

func blockDeviceRank(name string) int {
	switch {
	case strings.HasPrefix(name, "sd"):
		return 0
	case strings.HasPrefix(name, "nvme"):
		return 1
	case strings.HasPrefix(name, "vd"), strings.HasPrefix(name, "xvd"), strings.HasPrefix(name, "hd"):
		return 2
	default:
		return 3
	}
}
