package entry

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/grafana/agento11y/plugins/agento11y/internal/doctor"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/skills"
	"github.com/grafana/agento11y/plugins/agento11y/internal/usagestats"
	"github.com/grafana/agento11y/plugins/agento11y/internal/usagestats/capture"
)

// startUsage records only resolved command names and allowlisted flag names.
func startUsage(args []string) {
	capture.SetStart(time.Now())
	if len(args) >= 2 && args[1] == "hook" {
		if _, ok := agents[args[0]]; ok {
			capture.Suppress()
			return
		}
	}
	if len(args) >= 2 && args[0] == "local" && (args[1] == "serve" || args[1] == "memory-mcp") {
		capture.Suppress()
		return
	}
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version") {
		capture.Suppress()
		return
	}

	path, consumed, _ := resolveCommandPath(args)
	surface := usagestats.SurfaceCommand
	agent := ""
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		surface = usagestats.SurfaceHelp
	}
	for _, arg := range args {
		if arg == "--" {
			break
		}
		if arg == "--help" || arg == "-h" {
			surface = usagestats.SurfaceHelp
			break
		}
	}
	if path == "" && (len(args) == 0 || args[0] == "--help" || args[0] == "-h") {
		path = "help"
	}
	if len(args) > 0 && path == args[0] {
		if _, ok := launchers[args[0]]; ok {
			if surface != usagestats.SurfaceHelp {
				surface = usagestats.SurfaceLauncher
			}
			agent = args[0]
		}
	}
	rest := args
	if consumed > 0 {
		rest = args[consumed:]
	}
	capture.SetDispatch(surface, path, agent, usageFlagNames(rest))
	if (path == "skills show" || path == "skills get") && len(rest) > 0 {
		capture.SetSkill(resolveUsageSkill(rest[0]))
	}
}

func usageExit(code int) {
	capture.SetExit(code)
	capture.SetCompleted()
	emitUsageOnce()
	os.Exit(code)
}

// usageStatsConfigValue reads the reporting mode from config.env.
//
// It reads the file directly and never calls dotenv.ApplyEnv: those call sites
// are per-branch because renderLocalBanner and runDoctorCommand both need to
// see the environment before the merge.
var usageStatsConfigValue = newUsageStatsConfigValue()

// newUsageStatsConfigValue builds the memoised reader. It is a constructor so
// tests can rebuild it against the config.env they just wrote, and therefore
// exercise this code rather than a copy of it.
func newUsageStatsConfigValue() func() string {
	return sync.OnceValue(func() string {
		fileEnv, err := dotenv.ReadDotenv(dotenv.FilePath(), nil)
		if err != nil {
			// A file we cannot parse may hold an opt-out, and the default is
			// enabled, so an empty value here would report against the user's
			// wishes. A missing file reads as no error, so first runs still
			// default to enabled.
			return string(usagestats.ModeDisabled)
		}
		value, _, _ := envconfig.LookupMap(fileEnv, usagestats.EnvSuffix)
		return value
	})
}

// usageStatsShell is captured at package init, which runs before run() merges
// config.env into the environment. Reading it later would let a config.env
// value pass for a shell one and override DO_NOT_TRACK.
var usageStatsShell = usagestats.CaptureShellEnv()

func propagateUsageStatsPreference() {
	mode := usagestats.ResolveMode(usageStatsShell, usageStatsConfigValue)
	switch mode {
	case usagestats.ModeEnabled:
		return
	case usagestats.ModeDisabled, usagestats.ModeLog:
		envconfig.SetBothEnv(usagestats.EnvSuffix, string(mode))
	}
}

// usageStatsMode reports remotely only for versioned builds. Unstamped local
// builds resolve to dev or dev-<revision> and may still use log mode.
func usageStatsMode() usagestats.Mode {
	mode := usagestats.ResolveMode(usageStatsShell, usageStatsConfigValue)
	if mode == usagestats.ModeEnabled && !strings.HasPrefix(version, "v") {
		return usagestats.ModeDisabled
	}
	return mode
}

// emitUsage is the test seam. Production points at emitUsageEvent.
var emitUsage = emitUsageEvent

var usageOnce sync.Once

// emitUsageOnce emits at most one event per invocation.
func emitUsageOnce() {
	usageOnce.Do(func() {
		emitUsage(capture.Snapshot(), time.Now())
	})
}

// resetUsageOnceForTest rearms the process-global guard between tests.
func resetUsageOnceForTest() {
	usageOnce = sync.Once{}
}

// emitUsageEvent resolves the mode and either prints the event or sends it.
// Every failure is silent: reporting must not change what the user sees or
// what the process returns.
func emitUsageEvent(inv capture.Invocation, now time.Time) {
	if inv.Suppressed {
		return
	}
	mode := usageStatsMode()
	if mode == usagestats.ModeDisabled {
		return
	}
	event := buildUsageEvent(inv, now)
	if mode == usagestats.ModeLog {
		logUsageEvent(os.Stderr, event)
		return
	}
	usagestats.Export(event, version)
}

// logUsageEvent prints the exact bytes Export would send. Same struct, same
// encoder, so the preview cannot drift from the payload.
func logUsageEvent(w io.Writer, event usagestats.Event) {
	body, err := json.Marshal(event)
	if err != nil {
		return
	}
	_, _ = fmt.Fprintf(w, "%s\n", body)
}

// buildUsageEvent assembles the event from the recorded invocation.
//
// Argv-derived fields arrive already resolved against a closed vocabulary by
// the dispatch branch that recorded them. This must not read os.Args: that is
// what keeps "no argument value reaches the wire" a property of the code.
func buildUsageEvent(inv capture.Invocation, now time.Time) usagestats.Event {
	installID, persisted := usagestats.InstallID()
	ciProvider, isCI := usagestats.DetectCI()
	outcome, errorKind := usageOutcome(inv)

	command := inv.Command
	if command == "" {
		command = usagestats.CommandUnknown
	}

	return usagestats.Event{
		Service:            usagestats.ServiceName,
		Version:            version,
		OS:                 runtime.GOOS,
		Arch:               runtime.GOARCH,
		InstallID:          installID,
		InstallIDPersisted: persisted,
		Command:            command,
		Surface:            inv.Surface,
		Agent:              inv.Agent,
		Skill:              inv.Skill,
		Flags:              inv.Flags,
		Outcome:            outcome,
		ExitCode:           inv.ExitCode,
		ErrorKind:          errorKind,
		DurationMS:         inv.Duration(now).Milliseconds(),
		IsTTY:              stdoutIsTTY(),
		IsCI:               isCI,
		CIProvider:         ciProvider,
	}
}

// usageOutcome maps the invocation to an outcome and a coarse error kind.
//
// Launched is terminal: after the execve handoff no later fact about this
// process is meaningful. A missing Completed means the dispatcher never
// returned, which detects a panic without calling recover().
func usageOutcome(inv capture.Invocation) (outcome, errorKind string) {
	switch {
	case inv.Launched:
		return usagestats.OutcomeLaunched, ""
	case !inv.Completed:
		return usagestats.OutcomePanic, usagestats.ErrorKindRuntime
	case inv.ExitCode == 2:
		return usagestats.OutcomeUsageError, usagestats.ErrorKindUsage
	case inv.ExitCode != 0:
		return usagestats.OutcomeError, usagestats.ErrorKindRuntime
	case inv.Surface == usagestats.SurfaceHelp:
		return usagestats.OutcomeHelp, ""
	default:
		return usagestats.OutcomeOK, ""
	}
}

// stdoutIsTTY reports whether stdout is an interactive terminal.
//
// term.IsTerminal, not a ModeCharDevice check: /dev/null and Windows NUL are
// character devices too, so the mode bit reports `>/dev/null` as interactive.
// The rest of the binary already asks isatty (clihelp, history).
func stdoutIsTTY() bool {
	return term.IsTerminal(int(os.Stdout.Fd()))
}

// resolveUsageSkill returns name when it is a bundled skill, else "".
// The bundled set is embedded at build time, so a member of it is not user
// input. Anything else is dropped.
func resolveUsageSkill(name string) string {
	if name == "" {
		return ""
	}
	if slices.Contains(skills.Names(), name) {
		return name
	}
	return ""
}

// usageFlagNames returns the allowlisted flag names in args, sorted and
// comma-joined.
//
// Parsing stops at the first bare "--" so arguments forwarded to the wrapped
// CLI cannot reach the event, and a name survives only if this binary defines
// it somewhere. Values are discarded in every form.
func usageFlagNames(args []string) string {
	allowed := usageFlagAllowlist()
	var names []string
	for _, arg := range args {
		if arg == "--" {
			break
		}
		name, ok := flagName(arg)
		if !ok || !allowed[name] {
			continue
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return strings.Join(names, ",")
}

// flagName returns a flag argument's bare name, without dashes or value.
func flagName(arg string) (string, bool) {
	if !strings.HasPrefix(arg, "-") || arg == "-" || arg == "--" {
		return "", false
	}
	trimmed := strings.TrimLeft(arg, "-")
	if i := strings.IndexByte(trimmed, '='); i >= 0 {
		trimmed = trimmed[:i]
	}
	if trimmed == "" {
		return "", false
	}
	return trimmed, true
}

// usageFlagAllowlist is the union of every flag name the binary defines,
// derived from the flag sets themselves so a new flag is covered as soon as it
// is defined rather than when someone remembers to list it.
//
// The help-page registry is not sufficient on its own: helpFlags returns nil
// for doctor and `guards test`, which own their flag sets elsewhere, so those
// are added from their own constructors.
var usageFlagAllowlist = sync.OnceValue(func() map[string]bool {
	allowed := map[string]bool{}
	add := func(fs *flag.FlagSet) {
		fs.VisitAll(func(f *flag.Flag) { allowed[f.Name] = true })
	}

	for path := range publicHelpPages() {
		fs := helpFlags(path)
		if fs == nil {
			fs = newCommandFlags(path)
		}
		add(fs)
	}

	var guardsOpts guardsTestOptions
	add(newGuardsTestFlags(&guardsOpts))
	for _, name := range doctor.FlagNames() {
		allowed[name] = true
	}

	// Answered before any command flag set is built, so not in the registry.
	for _, name := range []string{"help", "h", "version"} {
		allowed[name] = true
	}
	return allowed
})
