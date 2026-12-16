package memorytools

import (
	"errors"

	"golang.org/x/sys/windows/registry"
)

func claudeMachineAllowsMCP() bool {
	for _, hive := range []registry.Key{registry.LOCAL_MACHINE, registry.CURRENT_USER} {
		key, err := registry.OpenKey(hive, `SOFTWARE\Policies\ClaudeCode`, registry.QUERY_VALUE|registry.WOW64_64KEY)
		if errors.Is(err, registry.ErrNotExist) {
			continue
		}
		if err != nil {
			return false
		}
		_, _, err = key.GetValue("Settings", nil)
		_ = key.Close()
		if !errors.Is(err, registry.ErrNotExist) {
			return false
		}
	}
	return claudeManagedDirAllowsMCP(`C:\Program Files\ClaudeCode`)
}
