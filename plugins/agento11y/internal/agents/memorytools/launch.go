package memorytools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/unicode/norm"
)

// The leading underscore keeps Pi's receiver outside the AGENTO11Y_ dotenv allowlist.
const piReceiverEnv = "_AGENTO11Y_PI_MEMORY_RECEIVER"

// PrepareLaunch takes ownership of the child environment. Never inherit a
// binding from a parent session, even when launching without local capture.
// Only the explicit local launch endpoint can opt this session in.
func PrepareLaunch(ctx context.Context, host, endpoint string, args, env []string) ([]string, []string) {
	env = slices.DeleteFunc(env, func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		return strings.EqualFold(key, ReceiverEnv) || strings.EqualFold(key, piReceiverEnv)
	})
	if !ValidReceiver(endpoint) {
		return args, env
	}
	if host == "pi" {
		if memoryEnabled(ctx, host, endpoint) {
			env = append(env, piReceiverEnv+"="+endpoint)
		}
		return args, env
	}
	at := configIndex(host, args)
	if at < 0 {
		return args, env
	}
	binary, err := os.Executable()
	if err != nil {
		return args, env
	}
	config := Args(host, binary, endpoint)
	if len(config) == 0 || !memoryEnabled(ctx, host, endpoint) {
		return args, env
	}
	if host == "claude-code" && !claudeAllowsMCP(env) {
		return args, env
	}
	return slices.Concat(args[:at], config, args[at:]), append(env, ReceiverEnv+"="+endpoint)
}

func memoryEnabled(ctx context.Context, host, endpoint string) bool {
	// A slow or older receiver must not hold up the host launch.
	ctx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	var status map[string]any
	return post(ctx, endpoint, "status", struct{}{}, &status) &&
		status["enabled"] == true && status["notes"] == true && (host != "pi" || status["pi"] == true)
}

// configIndex returns -1 for non-session commands and options whose arity
// we don't know. Guessing could turn a subcommand into an option value.
func configIndex(host string, args []string) int {
	if i := slices.Index(args, "--"); i >= 0 {
		args = args[:i]
	}
	switch host {
	case "claude-code":
		// --mcp-config is variadic. Put it after the prompt, never before
		// a positional argument that Claude could consume as another file.
		if claudeSession(args) {
			return len(args)
		}
	case "codex":
		return codexConfigIndex(args)
	}
	return -1
}

func claudeSession(args []string) bool {
	explicit := false
	var prompt string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "-p", "--print", "-c", "--continue":
			explicit = true
			continue
		case "--no-session-persistence":
			return false
		case "--fork-session", "--verbose", "--strict-mcp-config",
			"--include-partial-messages", "--replay-user-messages", "--disable-slash-commands":
			continue
		case "-r", "--resume":
			explicit = true
			// The session ID is optional (no ID opens the picker).
			if i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
			continue
		case "help", "version", "auth", "login", "logout", "setup-token", "doctor", "install", "update", "upgrade",
			"plugin", "plugins", "mcp", "agents", "config", "remote", "remote-control", "rc", "ssh", "serve", "daemon":
			return false
		}
		if !strings.HasPrefix(arg, "-") {
			if prompt != "" || arg == "" {
				return false
			}
			prompt = arg
			continue
		}
		name, value := valuedOption(args, &i)
		switch name {
		case "--mcp-config":
			if !compatibleClaudeConfig(value) {
				return false
			}
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				// A second bare word might instead be a command or prompt.
				if !strings.HasSuffix(args[i], ".json") && !strings.HasPrefix(strings.TrimSpace(args[i]), "{") {
					return false
				}
				if !compatibleClaudeConfig(args[i]) {
					return false
				}
			}
		case "--allowedTools", "--allowed-tools", "--disallowedTools", "--disallowed-tools", "--tools":
			for i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
			}
		case "--resume", "--model", "--fallback-model", "--session-id", "--agent", "--effort", "--output-format", "--input-format",
			"--system-prompt", "--append-system-prompt", "--settings", "--permission-mode", "--max-turns", "--max-budget-usd",
			"--plugin-dir", "--add-dir":
			explicit = explicit || name == "--resume"
		default:
			return false
		}
	}
	// A bare word could be a new host command. Single-word prompts are
	// unambiguous in an explicit session mode or after the -- separator.
	return explicit || prompt == "" || strings.ContainsAny(prompt, " \t\n")
}

// Claude merges --mcp-config values in order. Our last entry would replace
// a server the caller already named agento11y.
func compatibleClaudeConfig(value string) bool {
	value = strings.TrimSpace(value)
	data := []byte(value)
	if !strings.HasPrefix(value, "{") {
		var err error
		data, err = readClaudeConfig(filepath.Clean(value))
		if err != nil {
			return false
		}
	}
	var config struct {
		Servers map[string]json.RawMessage `json:"mcpServers"`
	}
	return json.Unmarshal(data, &config) == nil && config.Servers != nil && config.Servers["agento11y"] == nil
}

func readClaudeConfig(path string) ([]byte, error) {
	const limit = 2 << 20
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	// Never consume a pipe or a device that Claude needs to read itself.
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, os.ErrInvalid
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if len(data) > limit {
		return nil, os.ErrInvalid
	}
	return data, err
}

// Claude refuses the entire launch when managed policy forbids --mcp-config.
// A restriction in any source is enough to skip Memory. Only Claude can
// resolve precedence, run policy helpers or refresh server-managed settings.
func claudeAllowsMCP(env []string) bool {
	var dir, home string
	hybrid := "hybrid-settings.json"
	for _, entry := range env {
		key, value, _ := strings.Cut(entry, "=")
		if runtime.GOOS == "windows" {
			key = strings.ToUpper(key)
		}
		switch key {
		case "CLAUDE_CONFIG_DIR":
			if value == "" {
				return false
			}
			dir = value
		case "HOME":
			home = value
		case "CLAUDE_CODE_CUSTOM_OAUTH_URL":
			if value != "" {
				hybrid = "hybrid-settings-custom-oauth.json"
			}
		case "CLAUDE_CODE_MANAGED_SETTINGS_PATH", "CLAUDE_CODE_REMOTE_SETTINGS_PATH":
			if value != "" {
				return false
			}
		}
	}
	if dir == "" {
		if home == "" || runtime.GOOS == "windows" {
			var err error
			home, err = os.UserHomeDir()
			if err != nil {
				return false
			}
		}
		dir = filepath.Join(home, ".claude")
	}
	dir = norm.NFC.String(dir)
	return claudePolicyAllowsMCP(filepath.Join(dir, "remote-settings.json")) &&
		claudePolicyAllowsMCP(filepath.Join(dir, "state", hybrid)) &&
		claudeMachineAllowsMCP()
}

func claudeFileAbsent(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

func claudeManagedDirAllowsMCP(dir string) bool {
	if !claudeFileAbsent(filepath.Join(dir, "managed-mcp.json")) || !claudePolicyAllowsMCP(filepath.Join(dir, "managed-settings.json")) {
		return false
	}
	dropIns := filepath.Join(dir, "managed-settings.d")
	entries, err := os.ReadDir(dropIns)
	if err != nil {
		return os.IsNotExist(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".") && strings.HasSuffix(name, ".json") && !claudePolicyAllowsMCP(filepath.Join(dropIns, name)) {
			return false
		}
	}
	return true
}

func claudePolicyAllowsMCP(path string) bool {
	data, err := readClaudeConfig(path)
	if err != nil {
		return os.IsNotExist(err)
	}
	var policy map[string]json.RawMessage
	if json.Unmarshal(data, &policy) != nil || !claudePolicyAllowsSideloads(policy) {
		return false
	}
	if settings := policy["settings"]; settings != nil {
		var nested map[string]json.RawMessage
		return json.Unmarshal(settings, &nested) == nil && claudePolicyAllowsSideloads(nested)
	}
	return true
}

func claudePolicyAllowsSideloads(policy map[string]json.RawMessage) bool {
	flag := policy["disableSideloadFlags"]
	return policy != nil && (flag == nil || string(flag) == "false") &&
		policy["policyHelper"] == nil && policy["policyHelpers"] == nil
}

func codexConfigIndex(args []string) int {
	// Use the root -c for interactive sessions, and exec's own -c before
	// its optional resume subcommand. Never append options after a prompt.
	at, positional := 0, 0
	resume := false
	for i := 0; i < len(args); i++ {
		arg := args[i]
		switch arg {
		case "--json", "--skip-git-repo-check", "--ephemeral", "--full-auto", "--search", "--oss", "--no-alt-screen", "--no-daemon", "--last", "--all",
			"--dangerously-bypass-hook-trust", "--dangerously-bypass-approvals-and-sandbox":
			continue
		case "exec", "e":
			if at == 0 && !resume && positional == 0 {
				at = i + 1
				continue
			}
		case "resume":
			if !resume && positional == 0 {
				resume = true
				continue
			}
		case "help", "review":
			return -1
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			// At the root, never guess whether a bare word is a prompt or a
			// subcommand. Only exec and resume above are known sessions.
			if at == 0 && !resume && !strings.ContainsAny(arg, " \t\n") {
				return -1
			}
			positional++
			if positional > 2 || (positional > 1 && !resume) {
				return -1
			}
			continue
		}
		name, value := valuedOption(args, &i)
		switch name {
		case "-c", "--config":
			if !compatibleCodexConfig(value) {
				return -1
			}
		case "-m", "--model", "-C", "--cd", "-s", "--sandbox", "-a", "--ask-for-approval", "-p", "--profile",
			"-i", "--image", "--add-dir", "--enable", "--disable", "--local-provider", "--color", "--output-schema", "-o", "--output-last-message":
			continue
		default:
			return -1
		}
	}
	return at
}

// A whole-table override could erase our registration, and overriding a
// user's own agento11y entry could silently undo an explicit opt-out.
func compatibleCodexConfig(value string) bool {
	key, _, assignment := strings.Cut(value, "=")
	if !assignment || strings.TrimSpace(key) == "" {
		return false
	}
	root, path, nested := strings.Cut(key, ".")
	if strings.Trim(root, ` "'`) != "mcp_servers" {
		return true
	}
	server, _, _ := strings.Cut(path, ".")
	return nested && strings.Trim(server, ` "'`) != "agento11y"
}

// valuedOption consumes --name=value or --name value. A missing value
// leaves the option unrecognized rather than borrowing a following flag.
func valuedOption(args []string, i *int) (string, string) {
	name, value, inline := strings.Cut(args[*i], "=")
	if !inline {
		(*i)++
		if *i >= len(args) || strings.HasPrefix(args[*i], "-") {
			return "", ""
		}
		value = args[*i]
	}
	if value == "" {
		return "", ""
	}
	return name, value
}

func Args(host, binary, endpoint string) []string {
	if !filepath.IsAbs(binary) || !ValidReceiver(endpoint) {
		return nil
	}
	args := []string{"local", "memory-mcp", endpoint}
	switch host {
	case "claude-code":
		cfg, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"agento11y": map[string]any{"type": "stdio", "command": binary, "args": args}}})
		return []string{"--mcp-config", string(cfg)}
	case "codex":
		return []string{"-c", fmt.Sprintf(`mcp_servers.agento11y={command=%q,args=["local","memory-mcp",%q]}`, binary, endpoint)}
	}
	return nil
}
