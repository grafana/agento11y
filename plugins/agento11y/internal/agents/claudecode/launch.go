package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agentinstall"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/launcher"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

const (
	// marketplaceRepo is the source argument passed to
	// `claude plugin marketplace add`.
	marketplaceRepo = "grafana/agento11y"
	// marketplaceAlias is the marketplace name declared in
	// .claude-plugin/marketplace.json. Claude Code keys a marketplace by the
	// name its manifest declared when the user added it and never re-keys,
	// so registrations that predate the sigil rename answer only to
	// legacyMarketplaceAlias.
	marketplaceAlias       = "agento11y"
	legacyMarketplaceAlias = "grafana-sigil"
	// PluginName is the plugin name declared in
	// plugins/claude-code/.claude-plugin/plugin.json. legacyPluginName is the
	// pre-rename name: the marketplace's renames map migrates legacy installs
	// at session start (Claude Code >= 2.1.193), so the probe treats them as
	// installed instead of reinstalling on top.
	PluginName       = "agento11y-claude-code"
	legacyPluginName = "sigil-cc"

	updateCheckTTL = 24 * time.Hour
)

// ErrCLINotFound means the Claude Code binary is not available on PATH for the
// current user. Managed deployment tooling can treat this as a skipped agent.
var ErrCLINotFound = errors.New("claude CLI not found")

func init() {
	agentinstall.Register(agentinstall.Spec{
		Name: "claude",
		Install: func(ctx context.Context, stdout io.Writer, _ *log.Logger) (bool, error) {
			return Install(ctx, stdout)
		},
		IsMissingHost: func(err error) bool { return errors.Is(err, ErrCLINotFound) },
	})
}

// Test seams.
var (
	lookPath   = exec.LookPath
	execFn     = launcher.DefaultExec
	runInstall = defaultRunInstall
	runUpdate  = defaultRunUpdate
	runSteps   = launcher.RunSteps
	runFirst   = launcher.RunFirst
	getwd      = os.Getwd
)

// Launch resolves the `claude` binary on PATH, ensures the Claude Code plugin
// is registered in Claude Code's plugin store (running `claude plugin
// marketplace add` + `claude plugin install` once if it is not), and then
// exec's claude with the supplied args. When localEnv is non-nil, the
// child receives local-mode SIGIL_ENDPOINT, SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT
// and placeholder auth values so it talks to the in-process receiver
// instead of Grafana Cloud.
func Launch(ctx context.Context, args []string, localEnv *local.LaunchEnv, _ io.Reader, _, stderr io.Writer, logger *log.Logger, binaryVersion string) error {
	var endpoint string
	if localEnv != nil {
		endpoint = localEnv.Endpoint
	}
	return launcher.Bootstrap(ctx, launcher.BootstrapSpec{
		BinName:     "claude",
		PluginLabel: PluginName,
		LookPath:    lookPath,
		ExecFn:      execFn,
		PrepareLaunch: func(args, env []string) ([]string, []string) {
			return memorytools.PrepareLaunch(ctx, "claude-code", endpoint, args, env)
		},
		Args:   args,
		Env:    local.Environ(localEnv),
		Logger: logger,
		Stderr: stderr,
		// Treat a broken installed_plugins.json the same as missing:
		// claude's own CLI is the source of truth and will fail loudly if
		// something is genuinely wrong.
		Probe:       func(context.Context, string) (bool, error) { return pluginInstalled() },
		ProbeErrLog: "installed_plugins.json probe",
		Install:     runInstall,
		InstallRecoveryHint: func(w io.Writer) {
			fmt.Fprintf(w,
				"          claude plugin marketplace add %s\n"+
					"          claude plugin install %s@%s\n"+
					"          (marketplaces added before the rename keep the %s alias; there run\n"+
					"           claude plugin marketplace update %s\n"+
					"           claude plugin install %s@%s)\n",
				marketplaceRepo, PluginName, marketplaceAlias,
				legacyMarketplaceAlias,
				legacyMarketplaceAlias, PluginName, legacyMarketplaceAlias)
		},
		Update: runUpdate,
		// Pre-rename registrations keep the sticky legacy alias until moved.
		UpdateRecoveryHint: func(w io.Writer) {
			key, _ := updateTarget()
			alias := key[strings.IndexByte(key, '@')+1:]
			fmt.Fprintf(w,
				"          claude plugin marketplace update %s\n"+
					"          claude plugin update %s\n",
				alias, key)
			if strings.HasPrefix(key, legacyPluginName+"@") {
				fmt.Fprintf(w,
					"          (if the update no longer finds %s, run: claude plugin install %s@%s)\n",
					key, PluginName, alias)
			}
			if alias != marketplaceAlias {
				fmt.Fprintf(w,
					"          if the %s marketplace is missing or ignored, move to %s:\n"+
						"           claude plugin marketplace add %s &&\n"+
						"           claude plugin install %s@%s &&\n"+
						"           claude plugin uninstall %s\n",
					alias, marketplaceAlias, marketplaceRepo, PluginName, marketplaceAlias, key)
			}
		},
		UpdateTTL:     updateCheckTTL,
		BinaryVersion: binaryVersion,
	})
}

// Install registers the Claude Code plugin without starting Claude or
// prompting for Agent Observability credentials. It is intended for managed
// deployment tooling that has already configured the current user.
//
// The returned value is true only when this invocation registered the plugin.
func Install(ctx context.Context, stdout io.Writer) (bool, error) {
	// A registered plugin does not need the Claude CLI to remain registered.
	// Check that first so a managed reconcile stays converged if a developer
	// later removes the CLI from PATH. A malformed or unreadable store is not
	// authoritative; with a CLI available, let Claude repair it by reinstalling.
	installed, probeErr := pluginInstalled()
	if probeErr == nil && installed {
		return false, nil
	}

	bin, err := lookPath("claude")
	if err != nil {
		return false, fmt.Errorf("%w; install Claude Code or run this in the developer's user context", ErrCLINotFound)
	}
	if err := runInstall(ctx, bin, stdout); err != nil {
		return false, err
	}
	return true, nil
}

// Status reports whether the Claude Code plugin is installed for the current
// working directory, and which build. It reuses the read-only store read and
// never installs, updates, or writes update-check state — `agento11y doctor`
// relies on this. A record with no build field reports an unknown version
// rather than an error: the store belongs to Claude Code.
func Status(_ context.Context) (installed bool, version string, err error) {
	key, entry, err := installedPluginRecord(false)
	if err != nil || key == "" {
		return false, "", err
	}
	return true, entry.build(), nil
}

func defaultRunInstall(ctx context.Context, bin string, w io.Writer) error {
	if err := runSteps(ctx, bin, w, [][]string{{"plugin", "marketplace", "add", marketplaceRepo}}); err != nil {
		return err
	}
	// Adding is a no-op when the marketplace is already registered, and the
	// registration keeps whatever name its manifest declared at the time. So
	// the plugin may only be addressable via the legacy alias, and a
	// marketplace copy that predates the rename lists only the legacy plugin
	// name. Try the current names first, then fall back.
	_, err := runFirst(ctx, bin, w, [][]string{
		{"plugin", "install", PluginName + "@" + marketplaceAlias},
		{"plugin", "install", PluginName + "@" + legacyMarketplaceAlias},
		{"plugin", "install", legacyPluginName + "@" + legacyMarketplaceAlias},
	})
	return err
}

// updateTarget returns the `<plugin>@<marketplace>` key and scope the update path
// targets. The installed key wins because Claude Code never re-keys a
// marketplace, so registrations that predate the rename answer only to the
// sticky legacy alias. The probe reported the plugin installed just before
// the update runs, so an empty or unreadable store here is exceptional —
// fall back to the current names rather than failing the refresh.
func updateTarget() (key, scope string) {
	key, entry, err := installedPluginRecord(true)
	if err != nil || key == "" {
		return PluginName + "@" + marketplaceAlias, "user"
	}
	return key, entry.Scope
}

func defaultRunUpdate(ctx context.Context, bin string, w io.Writer) error {
	key, scope := updateTarget()
	alias := key[strings.IndexByte(key, '@')+1:]
	if err := runSteps(ctx, bin, w, [][]string{{"plugin", "marketplace", "update", alias}}); err != nil {
		if alias != marketplaceAlias && scope == "user" {
			return moveToCurrentMarketplace(ctx, bin, w, key, err)
		}
		return err
	}
	if !strings.HasPrefix(key, legacyPluginName+"@") {
		return runSteps(ctx, bin, w, [][]string{{"plugin", "update", key}})
	}
	// Legacy install. While the local marketplace copy predates the rename it
	// still lists the legacy name and a plain update works. Once the refresh
	// above pulls a post-rename copy the legacy name is gone: update fails,
	// and installing the renamed plugin under the same (sticky) alias
	// migrates the entry. Claude Code's renames map rewrites the remaining
	// legacy settings keys at the next session start.
	_, err := runFirst(ctx, bin, w, [][]string{
		{"plugin", "update", key},
		{"plugin", "install", PluginName + "@" + alias},
	})
	return err
}

// Claude Code ignores marketplaces whose registered source differs from settings; updates then report them as missing.
func moveToCurrentMarketplace(ctx context.Context, bin string, w io.Writer, key string, updateErr error) error {
	currentKey := PluginName + "@" + marketplaceAlias
	if err := runSteps(ctx, bin, w, [][]string{
		{"plugin", "marketplace", "add", marketplaceRepo},
		{"plugin", "install", currentKey},
	}); err != nil {
		return errors.Join(updateErr, err)
	}
	_ = runSteps(ctx, bin, w, [][]string{{"plugin", "uninstall", key}})
	fmt.Fprintf(w, "agento11y: moved %s to %s\n", key, currentKey)
	return nil
}

// installedPluginsFile is the JSON shape Claude Code writes to
// $CLAUDE_CONFIG_DIR/plugins/installed_plugins.json. Top-level keys are
// metadata (`version`) plus a nested `plugins` map whose keys are
// `<plugin>@<marketplace>` strings and values are arrays of per-scope
// installation entries.
type installedPluginsFile struct {
	Plugins map[string]json.RawMessage `json:"plugins"`
}

// installedPluginEntry captures the subset of fields we need from each
// entry in the per-key install array. Claude Code tracks `scope`
// (`user`, `project`, or `local`) and, for the per-directory scopes,
// the absolute `projectPath` the install is bound to. It also records the
// build: `version` from the plugin manifest plus the full `gitCommitSha`.
type installedPluginEntry struct {
	Scope        string `json:"scope"`
	ProjectPath  string `json:"projectPath"`
	Version      string `json:"version"`
	GitCommitSha string `json:"gitCommitSha"`
}

// unknownStoreVersion is what Claude Code writes into `version` for a plugin
// whose manifest declares none. Other entries get the short commit sha instead,
// so both spellings of "the manifest declared nothing" appear in one store.
const unknownStoreVersion = "unknown"

// build returns the entry's build identifier: the manifest version when it has
// one, otherwise the commit the plugin was installed from. Our plugin manifest
// declares no version, so this is a sha today, which the renderer labels as a
// commit rather than printing it as a version.
func (e installedPluginEntry) build() string {
	if e.Version == "" || e.Version == unknownStoreVersion {
		return e.GitCommitSha
	}
	return e.Version
}

// pluginInstalled reports whether the Claude Code plugin is registered in
// Claude Code's plugin store *for the current working directory*.
func pluginInstalled() (bool, error) {
	key, err := installedPluginKey()
	return key != "", err
}

// installedPluginKey returns the `<plugin>@<marketplace>` key registering the
// plugin for the current working directory; empty when not installed.
func installedPluginKey() (string, error) {
	key, _, err := installedPluginRecord(false)
	return key, err
}

// installedPluginRecord returns the `<plugin>@<marketplace>` key registering
// the plugin for the current working directory and the entry it matched,
// preferring the current plugin name over the legacy pre-rename one; an empty
// key means not installed. Legacy keys count as installed because Claude Code
// itself migrates them to the current name at session start via the
// marketplace renames map — reinstalling on top would be redundant.
//
// Claude Code records per-entry `scope` and `projectPath`: `user` scope
// is active in every session, while `project` and `local` only apply when
// the session's cwd matches the recorded `projectPath`. Treating any
// matching key as installed would let a per-directory install for an
// unrelated project suppress bootstrap here, leaving agento11y hooks inactive.
// Marketplace alias is intentionally ignored so a foreign alias is not
// reinstalled on top of.
func installedPluginRecord(preferUserScope bool) (string, installedPluginEntry, error) {
	path, err := installedPluginsPath()
	if err != nil {
		return "", installedPluginEntry{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", installedPluginEntry{}, nil
		}
		return "", installedPluginEntry{}, fmt.Errorf("read %s: %w", path, err)
	}
	var f installedPluginsFile
	if err := json.Unmarshal(data, &f); err != nil {
		return "", installedPluginEntry{}, fmt.Errorf("parse %s: %w", path, err)
	}
	cwd, err := getwd()
	if err != nil {
		return "", installedPluginEntry{}, fmt.Errorf("resolve cwd: %w", err)
	}
	cwdClean := filepath.Clean(cwd)
	var (
		legacyKey   string
		legacyEntry installedPluginEntry
	)
	// Keys are scanned in sorted order because the same plugin can be registered
	// under two marketplace aliases, and both the current-name match and the
	// legacy one would otherwise report a build that flaps with Go's map order.
	for _, key := range slices.Sorted(maps.Keys(f.Plugins)) {
		raw := f.Plugins[key]
		isCurrent := strings.HasPrefix(key, PluginName+"@")
		if !isCurrent && !strings.HasPrefix(key, legacyPluginName+"@") {
			continue
		}
		var entries []installedPluginEntry
		if err := json.Unmarshal(raw, &entries); err != nil {
			// Unexpected per-key shape: skip this key but keep scanning.
			// A user-scope entry under a different alias may still match.
			continue
		}
		if preferUserScope {
			if i := slices.IndexFunc(entries, func(e installedPluginEntry) bool { return e.Scope == "user" }); i >= 0 {
				entries = entries[i : i+1]
			}
		}
		for _, e := range entries {
			if e.Scope != "user" && (e.ProjectPath == "" || filepath.Clean(e.ProjectPath) != cwdClean) {
				continue
			}
			if isCurrent {
				return key, e, nil
			}
			legacyKey, legacyEntry = key, e
			break
		}
	}
	return legacyKey, legacyEntry, nil
}

// installedPluginsPath returns the path to Claude Code's
// installed_plugins.json. It honours $CLAUDE_CONFIG_DIR (set by the user
// or tests) and falls back to ~/.claude.
func installedPluginsPath() (string, error) {
	dir := os.Getenv("CLAUDE_CONFIG_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir for claude config: %w", err)
		}
		dir = filepath.Join(home, ".claude")
	}
	return filepath.Join(dir, "plugins", "installed_plugins.json"), nil
}
