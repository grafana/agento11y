// Package pi implements the pi launcher adapter for the consolidated sigil
// binary. The dispatcher in cmd/agento11y routes `sigil pi [-- args...]` here.
//
// Unlike the hook adapters, this adapter owns the user's terminal. It
// bootstraps the @grafana/agento11y-pi extension in pi's settings file on first
// use, then hands the terminal to the pi process.
package pi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/grafana/agento11y/plugins/agento11y/internal/agentinstall"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/memorytools"
	"github.com/grafana/agento11y/plugins/agento11y/internal/launcher"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
)

const (
	// PluginSource is the canonical npm spec used for fresh installs.
	PluginSource = "npm:@grafana/agento11y-pi"
	// pluginName is the package.json `name` of the extension. Used to detect
	// versioned npm specs (e.g. `npm:@grafana/agento11y-pi@0.1.1`) and
	// local-path installs that point at a checkout of this package.
	pluginName = "@grafana/agento11y-pi"
	// legacyPluginName is the pre-rename package name. Existing settings may
	// still reference it; treating it as installed avoids registering the
	// extension twice under both names.
	legacyPluginName = "@grafana/sigil-pi"
	// legacyPluginSource is the npm spec of the pre-rename package, used for
	// the `pi remove` migration step and the manual recovery hints.
	legacyPluginSource = npmPrefix + legacyPluginName
	npmPrefix          = "npm:"
	// projectConfigDirName is pi's default project config directory. Pi
	// allows overriding this via package.json `piConfig.configDir`, but the
	// default `.pi` covers every shipped install.
	projectConfigDirName = ".pi"
)

// ErrCLINotFound means the pi binary is not available on PATH for the current
// user. Callers can defer setup until the host is installed.
var ErrCLINotFound = errors.New("pi CLI not found")

func init() {
	agentinstall.Register(agentinstall.Spec{
		Name:          "pi",
		Install:       Install,
		IsMissingHost: func(err error) bool { return errors.Is(err, ErrCLINotFound) },
	})
}

// Test seams.
var (
	lookPath   = exec.LookPath
	execFn     = launcher.DefaultExec
	runInstall = defaultRunInstall
	runPi      = defaultRunPi
)

// Launch resolves the `pi` binary on PATH, ensures the @grafana/agento11y-pi
// extension is registered in the user's pi settings (running `pi install`
// once if it is not), and then exec's pi with the supplied args. When
// localEnv is non-nil, the child receives local-mode SIGIL_ENDPOINT,
// SIGIL_OTEL_EXPORTER_OTLP_ENDPOINT and placeholder auth values so it
// talks to the in-process receiver instead of Grafana Cloud. The trailing
// string arg is the sigil build version; the pi adapter does not run
// auto-update checks (pi's own installer handles upgrades) so it is
// accepted to satisfy the launcher signature and ignored.
func Launch(ctx context.Context, args []string, localEnv *local.LaunchEnv, _ io.Reader, _, stderr io.Writer, logger *log.Logger, _ string) error {
	// Rewrite a pre-rename @grafana/sigil-pi npm install to the new package
	// name before probing: the old package is frozen on npm, so a legacy
	// entry would otherwise stay pinned to the last pre-rename release
	// forever. Best-effort — a failure never blocks the launch; a legacy
	// entry that survives keeps working but never updates.
	migrateLegacyInstall(ctx, stderr, logger)
	var endpoint string
	if localEnv != nil {
		endpoint = localEnv.Endpoint
	}
	return launcher.Bootstrap(ctx, launcher.BootstrapSpec{
		BinName:     "pi",
		PluginLabel: PluginSource,
		LookPath:    lookPath,
		ExecFn:      execFn,
		PrepareLaunch: func(args, env []string) ([]string, []string) {
			return memorytools.PrepareLaunch(ctx, "pi", endpoint, args, env)
		},
		Args:   args,
		Env:    local.Environ(localEnv),
		Logger: logger,
		Stderr: stderr,
		// Surface a settings-file probe failure on stderr too so the user
		// can see why we're falling through to install on a file we couldn't
		// read. Treat the case like a missing extension — pi's installer
		// will fail loudly if the file is genuinely broken.
		Probe:           func(context.Context, string) (bool, error) { return pluginInstalled() },
		ProbeErrLog:     "pi settings probe",
		ProbeErrEcho:    true,
		RegisterMessage: fmt.Sprintf("agento11y: installing %s into pi\n", PluginSource),
		Install:         runInstall,
		InstallRecoveryHint: func(w io.Writer) {
			fmt.Fprintf(w, "          pi install %s\n", PluginSource)
		},
		// No Update: pi's own installer handles upgrades.
	})
}

// Install registers the pi extension without starting pi or prompting for
// Agent Observability credentials. The returned value is true only when this
// invocation registered the extension. A legacy extension is first migrated
// using the same best-effort path as Launch so it does not stay frozen on the
// old npm package name.
func Install(ctx context.Context, stdout io.Writer, logger *log.Logger) (bool, error) {
	// A legacy entry is usable but frozen at the pre-rename package name. Do
	// not report it as converged while pi is absent: return missing_host so a
	// later fleet reconciliation retries the migration once the host arrives.
	legacy, err := legacyPluginRegistered()
	if err != nil {
		logger.Printf("pi legacy migration probe: %v", err)
	} else if legacy {
		if _, err := lookPath("pi"); err != nil {
			return false, fmt.Errorf("%w; install pi or run this in the developer's user context", ErrCLINotFound)
		}
	}

	migrateLegacyInstall(ctx, stdout, logger)
	if legacy {
		stillLegacy, err := legacyPluginRegistered()
		if err != nil {
			return false, fmt.Errorf("check pi legacy migration state: %w", err)
		}
		if stillLegacy {
			return false, fmt.Errorf("legacy pi extension %s is still registered after migration; run `pi remove %s` and `pi install %s`", legacyPluginSource, legacyPluginSource, PluginSource)
		}
	}
	installed, probeErr := pluginInstalled()
	if probeErr == nil && installed {
		return false, nil
	}

	bin, err := lookPath("pi")
	if err != nil {
		return false, fmt.Errorf("%w; install pi or run this in the developer's user context", ErrCLINotFound)
	}
	if err := runInstall(ctx, bin, stdout); err != nil {
		return false, err
	}
	return true, nil
}

// legacyPluginRegistered reports whether either pi settings scope still names
// the frozen pre-rename npm package. It deliberately ignores local developer
// checkouts, matching migrateLegacyInstall's migration criteria.
func legacyPluginRegistered() (bool, error) {
	for _, pathFn := range []func() (string, error){settingsPath, projectSettingsPath} {
		path, err := pathFn()
		if err != nil {
			return false, err
		}
		hasLegacy, _, err := scopeLegacyStatus(path)
		if err != nil {
			return false, err
		}
		if hasLegacy {
			return true, nil
		}
	}
	return false, nil
}

func defaultRunInstall(ctx context.Context, bin string, w io.Writer) error {
	return defaultRunPi(ctx, bin, w, "install", PluginSource)
}

// defaultRunPi runs `bin args...` writing the child's output to w. The
// migration uses it for the `pi remove` / `pi install` steps.
func defaultRunPi(ctx context.Context, bin string, w io.Writer, args ...string) error {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdout = w
	cmd.Stderr = w
	return cmd.Run()
}

// migrateLegacyInstall rewrites a legacy npm install of @grafana/sigil-pi to
// the renamed @grafana/agento11y-pi package by running `pi remove` and then
// `pi install` in each settings scope that still references the legacy spec.
// The old package is frozen on npm (releases continue only under the new
// name), so without this rewrite existing installs never see updates again.
// Version pins are dropped deliberately: pre-rename versions do not exist
// under the new package name. Local-path installs whose package.json declares
// the legacy name are developer checkouts, not npm installs, and are left
// alone.
//
// Remove-first is deliberate: if the install step fails, the next probe sees
// no registered plugin and Bootstrap retries the install through its normal
// path. Best-effort per scope — failures are logged and never block the
// launch; remove/install failures also print a manual-recovery hint on
// stderr. When pi itself is missing from PATH the pre-step stays silent and
// leaves the reporting to Bootstrap.
func migrateLegacyInstall(ctx context.Context, stderr io.Writer, logger *log.Logger) {
	bin, err := lookPath("pi")
	if err != nil {
		return
	}
	scopes := []struct {
		pathFn  func() (string, error)
		project bool
	}{
		{settingsPath, false},
		{projectSettingsPath, true},
	}
	for _, scope := range scopes {
		path, err := scope.pathFn()
		if err != nil {
			logger.Printf("pi legacy migration: %v", err)
			continue
		}
		hasLegacy, hasNew, err := scopeLegacyStatus(path)
		if err != nil {
			logger.Printf("pi legacy migration probe: %v", err)
			continue
		}
		if !hasLegacy {
			continue
		}
		migrateScope(ctx, bin, scope.project, hasNew, stderr, logger)
	}
}

// migrateScope runs the pi CLI commands migrating one settings scope. When
// the renamed package is already registered there (hasNew), only the legacy
// entry is removed — installing again would duplicate it. `pi remove` matches
// npm sources by name only, so a pinned legacy spec is removed too.
func migrateScope(ctx context.Context, bin string, project, hasNew bool, stderr io.Writer, logger *log.Logger) {
	suffix := ""
	if project {
		suffix = " -l"
	}
	fmt.Fprintf(stderr, "agento11y: migrating %s to %s in pi\n", legacyPluginSource, PluginSource)
	removeArgs := []string{"remove", legacyPluginSource}
	installArgs := []string{"install", PluginSource}
	if project {
		removeArgs = append(removeArgs, "-l")
		installArgs = append(installArgs, "-l")
	}
	if err := runPi(ctx, bin, stderr, removeArgs...); err != nil {
		logger.Printf("remove %s: %v", legacyPluginSource, err)
		fmt.Fprintf(stderr,
			"agento11y: migration of %s failed: %v\n"+
				"agento11y: continuing with the legacy package. To migrate manually:\n"+
				"          pi remove %s%s\n",
			legacyPluginSource, err, legacyPluginSource, suffix)
		if !hasNew {
			fmt.Fprintf(stderr, "          pi install %s%s\n", PluginSource, suffix)
		}
		return
	}
	if hasNew {
		return
	}
	if err := runPi(ctx, bin, stderr, installArgs...); err != nil {
		logger.Printf("install %s: %v", PluginSource, err)
		fmt.Fprintf(stderr,
			"agento11y: migration install of %s failed: %v\n"+
				"agento11y: to finish the migration manually:\n"+
				"          pi install %s%s\n",
			PluginSource, err, PluginSource, suffix)
	}
}

// scopeLegacyStatus reports whether one pi settings file registers the legacy
// @grafana/sigil-pi package through an npm spec (hasLegacy), and whether the
// renamed package is already registered in the same file through an npm spec
// or a local path (hasNew). Local-path entries whose package.json declares
// the legacy name never count as hasLegacy — they are developer checkouts. A
// missing file means the scope is unused.
func scopeLegacyStatus(path string) (hasLegacy, hasNew bool, err error) {
	sources, err := settingsSources(path)
	if err != nil {
		return false, false, err
	}
	settingsDir := filepath.Dir(path)
	for _, src := range sources {
		if after, ok := strings.CutPrefix(src, npmPrefix); ok {
			switch stripNpmVersion(after) {
			case legacyPluginName:
				hasLegacy = true
			case pluginName:
				hasNew = true
			}
			continue
		}
		if filepath.IsAbs(src) || strings.HasPrefix(src, "./") || strings.HasPrefix(src, "../") {
			p := src
			if !filepath.IsAbs(p) {
				p = filepath.Join(settingsDir, p)
			}
			if name, _, ok := localPackage(p); ok && name == pluginName {
				hasNew = true
			}
		}
	}
	return hasLegacy, hasNew, nil
}

// piSettings is the subset of pi's settings.json this launcher inspects.
type piSettings struct {
	Packages []json.RawMessage `json:"packages"`
}

// pluginInstalled reports whether the @grafana/agento11y-pi extension is
// already registered in pi's settings. Pi reads two settings files: the
// global one under PI_CODING_AGENT_DIR (default ~/.pi/agent) and the
// project one at <cwd>/.pi/settings.json (used when the user runs
// `pi install -l` from a project directory). Either is enough — pi will
// load the extension at startup if it appears in either file.
//
// Settings entries may be plain strings or objects with a `source` field,
// and the source itself may be a bare npm spec (`npm:@grafana/agento11y-pi`),
// a versioned npm spec (`npm:@grafana/agento11y-pi@0.1.1`), or a local path.
// Entries using the legacy @grafana/sigil-pi name also count as installed.
// A missing settings file means that scope is unused — treat as not
// installed in that scope and move on.
func pluginInstalled() (bool, error) {
	_, found, err := installedPluginRecord()
	return found, err
}

// Status reports whether the @grafana/agento11y-pi extension is registered in
// pi's settings, and which version is installed. It reuses the read-only
// settings probe and never installs — `agento11y doctor` relies on this. An npm
// entry reports the version pi installed, because the entry is usually a bare
// spec (`npm:@grafana/agento11y-pi`) that pins nothing and a pinned spec is only
// the fallback; a local-path entry reports the version its checkout's
// package.json declares. Version metadata belongs to pi, so an absent or
// unreadable tree means the version is unknown, not an error.
func Status(_ context.Context) (installed bool, version string, err error) {
	plugin, found, err := installedPluginRecord()
	if err != nil || !found {
		return false, "", err
	}
	return true, plugin.version(), nil
}

// installedPlugin locates the extension within one pi settings scope: the
// source string that registers it, the version a local-path source declares,
// and the directory npm installed the package into. npmDir is empty for a
// local-path source, since pi loads the checkout and not the npm tree.
type installedPlugin struct {
	source       string
	localVersion string
	npmDir       string
}

// version resolves the installed version, exact source first: the package npm
// installed, then a local checkout's own package.json, then the tail of a
// pinned npm spec. A local-path entry has no npmDir, which localPackage reports
// as unreadable.
func (p installedPlugin) version() string {
	if _, version, ok := localPackage(p.npmDir); ok && version != "" {
		return version
	}
	if p.localVersion != "" {
		return p.localVersion
	}
	return versionFromPiSource(p.source)
}

// installedPluginRecord returns the settings entry registering the
// @grafana/agento11y-pi extension, checking the global settings first and then the
// project-scoped settings (<cwd>/.pi/settings.json, written by `pi install -l`).
func installedPluginRecord() (installedPlugin, bool, error) {
	globalPath, err := settingsPath()
	if err != nil {
		return installedPlugin{}, false, err
	}
	if p, found, err := scopePlugin(globalPath); err != nil {
		return installedPlugin{}, false, err
	} else if found {
		return p, true, nil
	}

	// Pi only consults the literal cwd, no parent walking, so we mirror that.
	// A failure to resolve cwd is exceptionally rare; treat it as "no project
	// settings available" rather than blocking the launch.
	projectPath, err := projectSettingsPath()
	if err != nil {
		return installedPlugin{}, false, nil
	}
	return scopePlugin(projectPath)
}

// scopePlugin loads one pi settings file and returns the entry registering the
// @grafana/agento11y-pi extension, if any. A missing file is not an error —
// that scope is just unused.
func scopePlugin(path string) (installedPlugin, bool, error) {
	sources, err := settingsSources(path)
	if err != nil {
		return installedPlugin{}, false, err
	}
	settingsDir := filepath.Dir(path)
	for _, src := range sources {
		if plugin, ok := matchPluginSource(src, settingsDir); ok {
			return plugin, true, nil
		}
	}
	return installedPlugin{}, false, nil
}

// settingsSources loads one pi settings file and returns the source string of
// every package entry, unwrapping both plain-string and `{"source": ...}`
// object shapes. A missing file is not an error — that scope is just unused.
func settingsSources(path string) ([]string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var s piSettings
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	sources := make([]string, 0, len(s.Packages))
	for _, raw := range s.Packages {
		var src string
		if err := json.Unmarshal(raw, &src); err != nil {
			var asObj struct {
				Source string `json:"source"`
			}
			if err := json.Unmarshal(raw, &asObj); err != nil {
				continue
			}
			src = asObj.Source
		}
		sources = append(sources, src)
	}
	return sources, nil
}

// versionFromPiSource returns the pinned version of an npm-spec source, e.g.
// "0.1.1" from "npm:@grafana/agento11y-pi@0.1.1". Bare specs and local-path
// sources yield "".
func versionFromPiSource(source string) string {
	after, ok := strings.CutPrefix(source, npmPrefix)
	if !ok {
		return ""
	}
	at := strings.LastIndex(after, "@")
	if at <= 0 {
		return ""
	}
	return after[at+1:]
}

// matchPluginSource reports whether a pi settings source identifies the
// @grafana/agento11y-pi extension (or its legacy @grafana/sigil-pi name), and
// returns the record describing where its version can be read. It handles three
// shapes:
//   - bare npm specs: `npm:@grafana/agento11y-pi`
//   - versioned npm specs: `npm:@grafana/agento11y-pi@<version-or-tag>`
//   - local paths (absolute or relative to settingsDir) that point at a
//     directory whose package.json declares `name: "@grafana/agento11y-pi"`
//
// git: / https: / ssh: sources are never matched — we don't publish there.
func matchPluginSource(source, settingsDir string) (installedPlugin, bool) {
	if source == "" {
		return installedPlugin{}, false
	}
	if after, ok := strings.CutPrefix(source, npmPrefix); ok {
		name := stripNpmVersion(after)
		if !matchesPluginName(name) {
			return installedPlugin{}, false
		}
		// Pi installs npm packages next to the settings file that asked for them:
		// ~/.pi/agent/npm for the global scope, <cwd>/.pi/npm for a project one.
		// A scoped name carries a `/`, so convert it to the OS separator to get
		// npm's two-segment layout on Windows too.
		npmDir := filepath.Join(settingsDir, "npm", "node_modules", filepath.FromSlash(name))
		return installedPlugin{source: source, npmDir: npmDir}, true
	}
	if filepath.IsAbs(source) || strings.HasPrefix(source, "./") || strings.HasPrefix(source, "../") {
		path := source
		if !filepath.IsAbs(path) {
			path = filepath.Join(settingsDir, path)
		}
		name, version, ok := localPackage(path)
		if !ok || !matchesPluginName(name) {
			return installedPlugin{}, false
		}
		// A local checkout is what pi loads, so the npm tree is not consulted even
		// when an earlier npm install left one behind.
		return installedPlugin{source: source, localVersion: version}, true
	}
	return installedPlugin{}, false
}

// stripNpmVersion returns the package name portion of an npm spec, stripping
// the trailing `@<version>` segment if present. Scoped packages start with
// `@scope/...`; the leading `@` (index 0) is part of the name, not a version
// separator, so we look for the LAST `@` after index 0.
func stripNpmVersion(spec string) string {
	at := strings.LastIndex(spec, "@")
	if at <= 0 {
		return spec
	}
	return spec[:at]
}

// matchesPluginName reports whether name is the extension's package name,
// accepting the legacy pre-rename name so existing installs are not
// duplicated under the new name.
func matchesPluginName(name string) bool {
	return name == pluginName || name == legacyPluginName
}

// localPackage returns the name and version a package directory's package.json
// declares, for both a local source and the tree npm installed. Any IO/parse
// failure means we can't confirm them — treat as unknown rather than an error,
// since these files belong to pi or to a checkout we don't own. A package.json
// with no `version` reports an empty version.
func localPackage(path string) (name, version string, ok bool) {
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", "", false
	}
	data, err := os.ReadFile(filepath.Join(path, "package.json"))
	if err != nil {
		return "", "", false
	}
	var pkg struct {
		Name    string `json:"name"`
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return "", "", false
	}
	return pkg.Name, pkg.Version, true
}

// settingsPath returns the path to pi's global settings.json, honouring
// PI_CODING_AGENT_DIR (default $HOME/.pi/agent) per `pi --help`. Errors
// resolving the user's home directory are surfaced so callers don't probe a
// path silently rooted at CWD.
func settingsPath() (string, error) {
	dir := os.Getenv("PI_CODING_AGENT_DIR")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home dir for pi settings: %w", err)
		}
		dir = filepath.Join(home, ".pi", "agent")
	}
	return filepath.Join(dir, "settings.json"), nil
}

// projectSettingsPath returns the path to pi's project-scoped settings.json
// (<cwd>/.pi/settings.json). Pi only consults the literal cwd — it does not
// walk up parent directories — so we don't either.
func projectSettingsPath() (string, error) {
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve cwd for pi project settings: %w", err)
	}
	return filepath.Join(cwd, projectConfigDirName, "settings.json"), nil
}
