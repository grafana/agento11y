// Package entry implements the shared CLI entrypoint behind the
// cmd/agento11y and cmd/agento11y binaries. Both commands are the same single
// binary used by the Claude Code, Codex, Copilot, Grok Build (formerly
// Cursor), OpenCode, pi, and Vibe agent plugins. It accepts:
//
//	agento11y <agent> hook                                            — dispatch a JSON hook payload on stdin to <agent>
//	agento11y claude   [--local|--no-local] [--tag k=v] [-- args...]  — exec claude after bootstrapping the agento11y-claude-code plugin
//	agento11y codex    [--local|--no-local] [--tag k=v] [-- args...]  — exec codex after bootstrapping the agento11y-codex plugin
//	agento11y copilot  [--local|--no-local] [--tag k=v] [-- args...]  — exec copilot after bootstrapping the sigil-copilot plugin
//	agento11y opencode [--local|--no-local] [--tag k=v] [-- args...]  — exec opencode after bootstrapping the @grafana/agento11y-opencode plugin
//	agento11y pi       [--local|--no-local] [--tag k=v] [-- args...]  — exec pi after bootstrapping the @grafana/agento11y-pi extension
//	agento11y vibe     [--local|--no-local] [--tag k=v] [-- args...]  — exec vibe after installing the sigil hook in vibe's hooks.toml
//	agento11y grok-build install|uninstall                            — wire (or remove) the Grok Build hook in ~/.cursor/hooks.json (`cursor` is an alias)
//	agento11y chatgpt  install [--json]|uninstall                     — register (or remove) the agento11y-codex plugin for the ChatGPT desktop app
//	agento11y claude   install [--json]                               — register the Claude Code plugin without launching or prompting
//	agento11y harbor   [run] -- <harbor run arguments>                — run Harbor with live experiment publishing
//	agento11y harbor   export <job-directory> [flags]                 — publish a completed Harbor job
//	agento11y agents   reconcile --agents all|name[,name...] --json   — reconcile registered noninteractive installers
//	agento11y local start|open|status [--json]|stop|restart           — manage the local capture daemon
//	agento11y history import [agent] [flags]                          — backfill existing local sessions, every agent's by default
//	agento11y skills list|show <name>                                 — print an agent skill bundled into this binary
//	agento11y help                                                    — print the expanded command list
//	agento11y --version                                               — print the build version
//
// --tag is repeatable and adds key=value pairs to SIGIL_TAGS so they land
// on every generation the launched session produces.
//
// --local can also be turned on for every launch, hook dispatch, and history
// import with AGENTO11Y_LOCAL=true in the shell or config.env. --no-local runs
// one session or import against Cloud while that setting stays on.
//
// Unknown agents and unknown verbs exit with code 2 and a usage message on
// stderr. For hook agents the binary must never crash the calling agent
// process; once argv parsing succeeds, all errors are swallowed (and logged
// when SIGIL_DEBUG=true) and the process exits 0. Launcher agents (`claude`,
// `codex`, `copilot`, `opencode`, `pi`, and `vibe`) are invoked by a human,
// so errors surface on stderr with a non-zero exit code.
package entry

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agentinstall"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/agy"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/claudecode"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex"
	codexconfig "github.com/grafana/agento11y/plugins/agento11y/internal/agents/codex/config"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/copilot"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor"
	cursorinstall "github.com/grafana/agento11y/plugins/agento11y/internal/agents/cursor/install"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/kiro"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/opencode"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/pi"
	"github.com/grafana/agento11y/plugins/agento11y/internal/agents/vibe"
	"github.com/grafana/agento11y/plugins/agento11y/internal/browser"
	"github.com/grafana/agento11y/plugins/agento11y/internal/buildversion"
	"github.com/grafana/agento11y/plugins/agento11y/internal/cli"
	"github.com/grafana/agento11y/plugins/agento11y/internal/clihelp"
	"github.com/grafana/agento11y/plugins/agento11y/internal/doctor"
	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	launcherpkg "github.com/grafana/agento11y/plugins/agento11y/internal/launcher"
	"github.com/grafana/agento11y/plugins/agento11y/internal/local"
	"github.com/grafana/agento11y/plugins/agento11y/internal/localhealth"
	"github.com/grafana/agento11y/plugins/agento11y/internal/login"
	"github.com/grafana/agento11y/plugins/agento11y/internal/otel"
	"github.com/grafana/agento11y/plugins/agento11y/internal/skills"
	"github.com/grafana/agento11y/plugins/agento11y/internal/usagestats"
	"github.com/grafana/agento11y/plugins/agento11y/internal/usagestats/capture"
	"github.com/grafana/agento11y/plugins/agento11y/internal/useragent"
)

// renderLocalBanner draws the local-mode banner. envKey names the variable that
// turned local mode on (AGENTO11Y_LOCAL or the legacy SIGIL_LOCAL), and is
// empty when a flag on this command line did.
func renderLocalBanner(w io.Writer, uiURL string, posture local.ForwardPosture, postureErr error, envKey string, guardsEnabled bool) string {
	privacy := localPrivacyLines(posture, postureErr == nil, guardsEnabled)
	lines := make([]string, 0, len(privacy)+3)
	renderer := clihelp.New(w)
	title := renderer.Heading("agento11y local mode")
	if envKey != "" {
		title += "  " + renderer.Detail("(enabled by "+envKey+")")
	}
	lines = append(lines, title)
	for _, line := range privacy {
		lines = append(lines, renderer.Detail(line))
	}
	switch usageStatsMode() {
	case usagestats.ModeEnabled:
		lines = append(lines, renderer.Detail("The CLI sends anonymous usage statistics to Grafana separately, even in local mode."))
	case usagestats.ModeLog:
		lines = append(lines, renderer.Detail("CLI usage statistics are logged locally and not sent."))
	case usagestats.ModeDisabled:
		lines = append(lines, renderer.Detail("CLI usage statistics are disabled."))
	}
	lines = append(lines, "", renderer.Detail("View ")+uiURL)
	return strings.Join(lines, "\n") + "\n\n"
}

// localPrivacyLines describes what leaves the machine in this session. The
// daemon is shared and re-reads config.env, so the claim has to come from the
// posture it reports rather than from the fact that --local was passed.
func localPrivacyLines(posture local.ForwardPosture, known, guardsEnabled bool) []string {
	if !known {
		// The daemon did not answer. Say what is certain (the local store)
		// rather than guess at the forwarding posture.
		return []string{"Captured agent data is recorded on this machine."}
	}

	var lines []string
	switch {
	case !posture.Enabled:
		lines = []string{"Captured agent data stays on this machine."}
	default:
		count := posture.DestinationCount
		if count == 0 {
			count = 1
		} // Older daemons have only the primary destination.
		noun := "destinations"
		if count == 1 {
			noun = "destination"
		}
		lines = []string{
			fmt.Sprintf("Captured agent data is configured for forwarding to %d %s (%s).", count, noun, posture.Mode),
			"Delivery is best-effort, not guaranteed.",
		}
		if posture.Hooks && guardsEnabled {
			lines = append(lines,
				"Guard checks send tool calls and any conversation checked before model submission",
				"only to the primary destination, regardless of capture mode.")
		}
	}
	if posture.ForwardingError != "" {
		lines = append(lines, "Extra forwarding configuration could not be loaded. Check forwarding.toml.")
	}
	if len(posture.Failures) > 0 {
		lines = append(lines, "The daemon reports recent forwarding failures. Check delivery details in the local web UI.")
	}

	// The local ruleset is separate from forwarding and sends nothing. Report
	// whether the child agent will submit checks, because it short-circuits when
	// guardsEnabled is false.
	if posture.LocalRules > 0 {
		noun := "local guard rules are"
		if posture.LocalRules == 1 {
			noun = "local guard rule is"
		}
		claim := "evaluated on this machine."
		if !guardsEnabled {
			claim = "not evaluated: " + envconfig.PreferredKey("GUARDS_ENABLED") + " is off."
		}
		lines = append(lines, fmt.Sprintf("%d %s %s", posture.LocalRules, noun, claim))
	}
	return lines
}

// version is the build version received from the calling main package via
// Main. It stays a package var (defaulting to "dev") so tests can override
// it.
var version = "dev"

// agentHook is the entrypoint each hook agent adapter exposes.
type agentHook func(ctx context.Context, stdin io.Reader, stdout io.Writer, log *log.Logger) error

// agentLauncher is the entrypoint each launcher agent adapter exposes. It
// owns the user's terminal — args after the `--` separator are forwarded
// unchanged to the underlying CLI via process replacement. localEnv is
// non-nil when the caller requested `--local`, in which case the agent's
// child inherits local-mode SIGIL_* env vars from local.LaunchEnv.Apply.
// binaryVersion is the build version forwarded so launchers can stamp
// update-check state with the version that performed the refresh.
type agentLauncher func(ctx context.Context, args []string, localEnv *local.LaunchEnv, stdin io.Reader, stdout, stderr io.Writer, log *log.Logger, binaryVersion string) error

// agents maps the argv agent name to its adapter Hook. The map is a package
// var so tests can substitute mock hooks.
var agents = map[string]agentHook{
	"claude-code": claudecode.Hook,
	"codex":       codex.Hook,
	"copilot":     copilot.Hook,
	"grok-build":  cursor.Hook,
	"vibe":        vibe.Hook,
	agy.HookAgent: agy.Hook,
	"kiro":        kiro.Hook,
}

// agentAliases maps an older argv agent name to its canonical one. Cursor was
// renamed Grok Build, and every hooks.json entry agento11y has written calls
// `<bin> cursor hook`, so that name keeps working for good.
var agentAliases = map[string]string{
	"cursor": "grok-build",
}

// canonicalAgent resolves an argv agent name through agentAliases.
func canonicalAgent(name string) string {
	if canonical, ok := agentAliases[name]; ok {
		return canonical
	}
	return name
}

// launchers maps the argv name to its launcher adapter. Launchers are
// invoked directly by a human (no JSON on stdin) and replace the current
// process with the target CLI. The launcher name is the target CLI's own
// name (`claude`, `pi`), not the hook agent name (`claude-code`).
var launchers = map[string]agentLauncher{
	"claude":   claudecode.Launch,
	"codex":    codex.Launch,
	"copilot":  copilot.Launch,
	"opencode": opencode.Launch,
	"pi":       pi.Launch,
	"vibe":     vibe.Launch,
	"agy":      agy.Launch,
	"kiro":     kiro.Launch,
}

// launcherPreflight validates one launcher invocation from its forwarded args
// before entry runs any launcher-side setup: the login prompt, the local
// receiver, and SIGIL_TAGS. It must not change any file or start anything the
// user would have to undo; a returned error ends the invocation.
type launcherPreflight func(ctx context.Context, forwarded []string) (preparedLaunch, error)

// preparedLaunch is an invocation a preflight accepted.
type preparedLaunch struct {
	// launch replaces the registered launcher for this invocation. It is bound
	// to what the preflight resolved, so nothing is probed twice.
	launch agentLauncher
	// direct marks a host command that is not an agent session (help,
	// version, plugin maintenance). It runs without the login prompt, the
	// local receiver, or session tags.
	direct bool
}

// launcherPreflights maps a launcher name to its preflight. Launchers without
// one keep their original order: setup first, then the launcher. A package var
// so tests can substitute stubs.
var launcherPreflights = map[string]launcherPreflight{
	"opencode": prepareOpenCode,
}

// prepareOpenCode checks the OpenCode release and the forwarded args. It runs
// `opencode --version` and nothing else.
func prepareOpenCode(ctx context.Context, forwarded []string) (preparedLaunch, error) {
	inv, err := opencode.Prepare(ctx, forwarded)
	if err != nil {
		return preparedLaunch{}, err
	}
	return preparedLaunch{
		launch: func(ctx context.Context, _ []string, localEnv *local.LaunchEnv, _ io.Reader, _, stderr io.Writer, logger *log.Logger, binaryVersion string) error {
			return inv.Launch(ctx, localEnv, stderr, logger, binaryVersion)
		},
		direct: inv.Direct(),
	}, nil
}

// preflightLauncher runs name's preflight, when it has one, and returns the
// launcher the session should use. It parses the launcher-side args without
// side effects first. Misused launcher flags, and forwarded args the
// preflight rejects as usage errors, exit 2; any other preflight error, such
// as an unsupported host release, exits 1. A direct (non-session) host command
// runs right here, without login, the local receiver, or tags. The returned
// bool is false when the invocation is already over.
func preflightLauncher(name string, rest []string, launcher agentLauncher, stdin io.Reader, stdout, stderr io.Writer) (agentLauncher, bool) {
	preflight, has := launcherPreflights[name]
	if !has {
		return launcher, true
	}
	opts, err := parseLauncherOptions(name, rest)
	if err != nil {
		usageError(stderr, name, err.Error())
		exit(2)
		return nil, false
	}
	prepared, err := preflight(context.Background(), opts.forwarded)
	if err != nil {
		if _, usage := errors.AsType[*opencode.ArgumentError](err); usage {
			usageError(stderr, name, err.Error())
			exit(2)
			return nil, false
		}
		_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
		exit(1)
		return nil, false
	}
	if !prepared.direct {
		return prepared.launch, true
	}
	if opts.local || len(opts.tags) > 0 {
		_, _ = fmt.Fprintf(stderr, "agento11y: --local and --tag only apply to %s sessions; running this %[1]s command without agento11y setup\n", name)
	}
	logger, closeLog := cli.InitLogger(name)
	defer closeLog()
	runLauncher(name, prepared.launch, opts.forwarded, nil, stdin, stdout, stderr, logger)
	return nil, false
}

// runLauncher preserves the target agent's exit code when it ran as a child
// process on Windows.
func runLauncher(name string, launch agentLauncher, args []string, localEnv *local.LaunchEnv, stdin io.Reader, stdout, stderr io.Writer, logger *log.Logger) {
	// Launcher panics must surface to the user (non-zero exit, message on
	// stderr) — log to the debug file, then re-panic so the Go runtime
	// reports it. cli.RecoverAndLog would silently swallow the panic and
	// exit 0, which is the hook-agent contract, not the launcher one.
	defer func() {
		if r := recover(); r != nil {
			logger.Printf("launch %s: panic: %v", name, r)
			panic(r)
		}
	}()

	if err := launch(context.Background(), args, localEnv, stdin, stdout, stderr, logger, version); err != nil {
		logger.Printf("launch %s: %v", name, err)
		exitAfterLaunchError(stderr, err)
	}
}

// exit is a package var so tests can intercept termination.
var exit = usageExit

// exitAfterLaunchError exits with the agent's own code when the agent ran and
// failed. The agent has already reported that failure itself, so only an error
// from starting it gets a message here.
func exitAfterLaunchError(stderr io.Writer, err error) {
	if exitErr, ok := errors.AsType[*launcherpkg.ExitError](err); ok {
		exit(exitErr.ExitCode())
		return
	}
	_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
	exit(1)
}

// loginRun is a package var so tests can stub the interactive login flow
// without driving the huh TTY. Production code points at login.Run.
var loginRun = login.Run

// openURL is a package var so local command tests do not launch a browser.
var openURL = browser.Open

// registeredInstallers is a seam for reconciliation tests. Production returns
// every adapter that registered a noninteractive installer at package init.
var registeredInstallers = agentinstall.All

// cursorInstall and cursorUninstall are package vars so tests can stub the
// filesystem-touching `agento11y cursor install`/`uninstall` flow.
var (
	cursorInstall    = cursorinstall.Run
	cursorUninstall  = cursorinstall.Uninstall
	claudeInstall    = claudecode.Install
	copilotInstall   = copilot.Install
	kiroInstall      = kiro.Install
	kiroUninstall    = kiro.Uninstall
	opencodeInstall  = opencode.Install
	piInstall        = pi.Install
	chatgptInstall   = codex.InstallDesktop
	chatgptUninstall = codex.UninstallDesktop
)

// agentInstallers names the hosts `agento11y <agent> install` routes to
// runAgentInstall. a set rather than a chain of comparisons keeps run under the
// gocyclo limit.
var agentInstallers = map[string]bool{
	"agy": true, "kiro": true, "claude": true, "copilot": true, "opencode": true, "pi": true, "chatgpt": true,
}

// Main is the entrypoint shared by cmd/agento11y and cmd/sigil.
// buildVersion is the caller's main.version. Release builds stamp it through
// ldflags; unstamped builds get their version from Go build metadata.
func Main(buildVersion string) {
	version = buildversion.Resolve(buildVersion)
	// Usage reporting is resolved once per CLI process, including help and errors.
	startUsage(os.Args[1:])
	propagateUsageStatsPreference()
	showUsageNotice(os.Stderr)
	launcherpkg.BeforeExec = func() {
		capture.SetLaunched()
		emitUsageOnce()
	}
	defer func() {
		if r := recover(); r != nil {
			emitUsageOnce()
			panic(r)
		}
		capture.SetCompleted()
		emitUsageOnce()
	}()
	run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) {
	if routeHelp(args, stdout, stderr) {
		return
	}
	if len(args) == 1 && (args[0] == "--version" || args[0] == "-version") {
		_, _ = fmt.Fprintln(stdout, version)
		return
	}

	// `agento11y login` is a top-level subcommand handled before launcher and
	// hook dispatch so it can run without a verb argument and without an
	// agent name. It owns its own flag parsing.
	if args[0] == "login" {
		runLoginCommand(args[1:], stdin, stderr)
		return
	}

	if args[0] == "guards" {
		exit(runGuardsCommand(args[1:], stdin, stdout, stderr))
		return
	}

	if args[0] == "local" {
		runLocalCommand(args[1:], stdout, stderr)
		return
	}

	// `agento11y history import <agent>` backfills sessions an agent wrote
	// before agento11y was installed. It is dispatched here, alongside `local`,
	// because it is a top-level verb rather than an agent name.
	if args[0] == "history" {
		runHistoryCommand(args[1:], stdin, stdout, stderr)
		return
	}

	// `agento11y doctor` is a read-only diagnostic, dispatched before launcher
	// dispatch like `local`. It owns its own flag parsing.
	if args[0] == "doctor" {
		runDoctorCommand(args[1:], stdout, stderr)
		return
	}

	if args[0] == "agents" {
		runAgentsReconcile(args[1:], stdout, stderr)
		return
	}

	if handleWorkspaceUninstall(args, stderr) {
		return
	}

	if handleChatGPTUninstall(args, stdout, stderr) {
		return
	}

	// These installers configure one host without launching it or prompting for
	// Agent Observability credentials. They are safe to invoke from unattended
	// setup after the current user's config.env is in place.
	if len(args) >= 2 && args[1] == "install" && agentInstallers[args[0]] {
		runAgentInstall(args[0], args[2:], stdout, stderr)
		return
	}

	// `agento11y skills` sits next to `doctor`, above launcher and hook
	// dispatch, so an agent named `skills` cannot shadow it.
	if args[0] == skills.Command {
		runSkillsCommand(args[1:], stdout, stderr)
		return
	}

	if args[0] == "harbor" {
		runHarborCommand(args[1:], stderr)
		return
	}

	if len(args) >= 2 && args[0] == "claude" && args[1] == "eval" {
		runClaudeEvalCommand(args[2:], stdout, stderr)
		return
	}

	// Launcher dispatch handles `sigil <launcher> [--local] [-- args...]`
	// before the hook branch because launchers have no verb (single mode
	// of operation).
	//
	// One exception: when a name appears in both maps (today: `codex`,
	// which is both a launcher and a hook agent), the literal verb `hook`
	// always means hook dispatch. Without this guard `agento11y codex hook`
	// would hit the launcher branch, fail parseLauncherArgs because there
	// is no `--`, and exit 2 — breaking every hook fired by
	// plugins/codex/hooks/hooks.json.
	_, isHookAgent := agents[args[0]]
	isHookCall := len(args) >= 2 && args[1] == "hook" && isHookAgent
	if launcher, ok := launchers[args[0]]; ok && !isHookCall {
		// dotenv must run before parseLauncherArgs so XDG_STATE_HOME set
		// only in $XDG_CONFIG_HOME/agento11y/config.env reaches local.StateDir()
		// when --local is used. Otherwise the daemon dir is resolved against
		// the wrong root.
		//
		// The LOCAL family is read around that merge, not after it: ApplyEnv
		// writes the winning value under both spellings, which erases which one
		// the user set, and the banner names that spelling.
		localValue, localKey, inShell := envconfig.LookupEnv("LOCAL")
		fileEnv := dotenv.ApplyEnv(nil)
		if !inShell {
			localValue, localKey, _ = envconfig.LookupMap(fileEnv, "LOCAL")
		}
		envLocal := localEnvRequest{on: envconfig.LocalModeValue(localValue), key: localKey, implicit: localKey == ""}
		shellLocal, shellLocalValid := envconfig.ParseBoolValue(localValue)
		shellCloudOverride := inShell && shellLocalValid && !shellLocal

		// A launcher with a preflight validates its host and forwarded args
		// before any setup below can prompt, start the local receiver, or export
		// --tag values, so a refused launch leaves nothing behind.
		var proceed bool
		if launcher, proceed = preflightLauncher(args[0], args[1:], launcher, stdin, stdout, stderr); !proceed {
			return
		}

		hasCredentials := dotenv.HasCredentials()
		if args[0] == "codex" {
			hasCredentials = codexconfig.HasCredentials()
		}
		envLocal, deferredLocal := deferDefaultLocal(args[0], envLocal, hasCredentials, fileEnv)

		launcherArgs, localEnv, noLocalOverride, protocol, ok := parseLauncherArgs(args[0], args[1:], stderr, envLocal)
		if !ok {
			return
		}
		destinationSet := localDestinationSet()
		keepLocalSetting := noLocalOverride || shellCloudOverride
		deferredLocal = deferredLocal && localEnv == nil && !noLocalOverride

		logger, closeLog := cli.InitLogger(args[0])
		defer closeLog()

		// Run first-time setup before launching. login.Run asks where sessions go
		// before it asks for Cloud credentials. It returns ErrNotInteractive when
		// stdin is not a TTY (e.g. CI, piped input);
		// in that case we silently fall through to exec, matching the
		// previous behaviour where hooks just emit a "missing credentials"
		// line on stderr. A failed or aborted login does not block the
		// launch — the user explicitly asked to start claude/pi, and we
		// don't want sigil to gate that on its own setup.
		//
		// In --local mode we never prompt: the launcher will inject
		// placeholder credentials so the SDK proceeds without contacting
		// Grafana Cloud.
		if needsLauncherLogin(localEnv, protocol, hasCredentials, fileEnv) {
			result, err := loginRun(context.Background(), login.RunOpts{
				Stderr:             stderr,
				Logger:             logger,
				OfferLocal:         !destinationSet,
				OfferLocalDaemon:   true,
				KeepLocalSetting:   keepLocalSetting,
				GenerationProtocol: protocol,
			})
			fallback := launcherSetupFallback(deferredLocal, protocol)
			switch {
			case err == nil, errors.Is(err, login.ErrNotInteractive):
				// either succeeded or no TTY; continue.
			case errors.Is(err, login.ErrAborted):
				_, _ = fmt.Fprintf(stderr, "agento11y: setup aborted; %s\n", fallback)
			case errors.Is(err, login.ErrNotVerified):
				logger.Printf("auto-login: %v", err)
				_, _ = fmt.Fprintf(stderr, "agento11y: credentials not saved; %s\n", fallback)
			default:
				logger.Printf("auto-login: %v", err)
				_, _ = fmt.Fprintf(stderr, "agento11y: setup failed (%v); %s\n", err, fallback)
			}
			if (err == nil && result.UsesLocalDaemon) || (err != nil && deferredLocal) {
				endpoint, otlp, localErr := setupLocalLaunch(stderr, "", protocol)
				if localErr == nil {
					localEnv = &local.LaunchEnv{Endpoint: endpoint, OTLPEndpoint: otlp}
				} else {
					logger.Printf("auto-login: start local receiver: %v", localErr)
				}
			}
		}
		runLauncher(args[0], launcher, launcherArgs, localEnv, stdin, stdout, stderr, logger)
		return
	}

	if len(args) < 2 {
		usageError(stderr, "", "a command is required")
		exit(2)
		return
	}

	agent, verb := canonicalAgent(args[0]), args[1]
	hook, ok := agents[agent]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "agento11y: unknown agent %q\n", agent)
		exit(2)
		return
	}

	// Grok Build has no launcher (it is a GUI app), so `agento11y grok-build
	// install` (or the `cursor` alias) wires its hooks directly. This branch
	// sits before the generic non-`hook` verb rejection below so
	// `install`/`uninstall` reach the installer while `agento11y grok-build
	// hook` still falls through to dispatch.
	if agent == "grok-build" && (verb == "install" || verb == "uninstall") {
		runCursorInstall(verb, stdout, stderr)
		return
	}

	if verb != "hook" {
		_, _ = fmt.Fprintf(stderr, "agento11y: unknown verb %q (only \"hook\" supported)\n", verb)
		exit(2)
		return
	}

	// Propagate the build version to the claude-code adapter so its hook
	// evaluation request carries the right agent_version. Other adapters
	// don't need it yet.
	claudecode.Version = version

	// Propagate the build version to the generation-export User-Agent so each
	// agent plugin identifies itself, e.g. "agento11y-plugin-cursor/<ver> ...".
	useragent.Version = version

	// Apply the dotenv file before initialising the logger so SIGIL_DEBUG=true
	// set only in $XDG_CONFIG_HOME/agento11y/config.env still enables file logging.
	// Cursor (and Codex headless) launch hooks under a stripped environment
	// where the dotenv is the only place SIGIL_DEBUG could come from.
	dotenv.ApplyEnv(nil)
	logger, closeLog := cli.InitLogger(agent)
	defer closeLog()
	defer cli.RecoverAndLog(logger)
	applyLocalHookEnv(logger)

	if err := dispatchHook(args, hook, stdin, stdout, logger); err != nil {
		logger.Printf("hook: %v", err)
	}
}

func dispatchHook(args []string, hook agentHook, stdin io.Reader, stdout io.Writer, logger *log.Logger) error {
	ctx := context.Background()
	if args[0] == agy.HookAgent && len(args) == 3 && (args[2] == "PreInvocation" || args[2] == "PreToolUse") {
		return agy.Guard(ctx, args[2], stdin, stdout, logger)
	}
	return hook(ctx, stdin, stdout, logger)
}

// hookLocalStartTimeout is the same deadline launchers use. It must be
// longer than startDaemon's 5s readiness wait: a shorter context cancels
// that poll, kills a healthy child, and then the failure stamp skips
// retries while the hook still points at a dead loopback URL. Repeat
// start cost after a real failure is bounded by skipLocalHookStart, not
// by shrinking this timeout.
const hookLocalStartTimeout = 10 * time.Second

// hookStartFailFile / hookStartFailTTL remember a failed start across
// hook processes (Cursor execs a new binary per event). A healthy
// IsRunning check still wins, so a later successful `agento11y local start`
// is picked up without waiting out the TTL.
const (
	hookStartFailFile = "hook-start-failed"
	hookStartFailTTL  = 30 * time.Second
)

var (
	localHookStartMu     sync.Mutex
	localHookStartFailed bool
	// hookLocalReceiverSupported is a test seam for the path taken when
	// local.ReceiverSupported reports false. Every current build target reports true.
	hookLocalReceiverSupported = local.ReceiverSupported
)

// applyLocalHookEnv rewrites the hook process so local mode, which is on
// unless AGENTO11Y_LOCAL (or SIGIL_LOCAL) turns it off, sends generations to
// the local daemon instead of Grafana Cloud. Launchers already do this for
// `agento11y <agent>`; Cursor, Copilot, Vibe, and a plain `claude`/`codex`
// whose agento11y hooks are installed have no launcher wrap, so the hook
// itself applies the same LaunchEnv contract.
//
// The rewrite is silent: hooks fire many times per turn and must not print
// the local-mode banner to the host agent's stderr. A failure to start the
// daemon is logged. When the user set AGENTO11Y_LOCAL=true, the env still
// points at loopback so a down receiver cannot leak the turn to Cloud. When
// local mode is on only by default, the configured endpoint is left in place:
// nobody asked to keep these turns off Cloud, and a down receiver must not
// lose turns the user's Cloud setup would have kept. A later hook in this
// process, or a later process within hookStartFailTTL, skips the start
// attempt unless a receiver is already healthy. When local.ReceiverSupported
// reports false, the configured endpoint is left in place.
func applyLocalHookEnv(logger *log.Logger) {
	on, explicit := envconfig.LocalModeSetting(envconfig.LookupEnv)
	if !on {
		return
	}
	if !hookLocalReceiverSupported() {
		logger.Printf("local hook: receiver not supported on this OS; exporting to the configured endpoint")
		return
	}
	endpoint := fmt.Sprintf("http://127.0.0.1:%d", local.DefaultPort)
	dir := local.StateDir()
	running := false
	if status, err := local.IsRunning(dir); err == nil && status != nil && status.Endpoint != "" {
		endpoint, running = status.Endpoint, true
		clearLocalHookStartFailure(dir)
	} else if !skipLocalHookStart(dir) {
		ctx, cancel := context.WithTimeout(context.Background(), hookLocalStartTimeout)
		status, err := local.EnsureRunning(ctx, dir, logger)
		cancel()
		if err != nil {
			logger.Printf("local hook: failed to start receiver: %v", err)
			markLocalHookStartFailure(dir)
		} else if status != nil && status.Endpoint != "" {
			endpoint, running = status.Endpoint, true
			clearLocalHookStartFailure(dir)
		}
	}
	if !running && !explicit {
		logger.Printf("local hook: receiver not running and local mode is on by default; exporting to the configured endpoint")
		return
	}
	local.LaunchEnv{Endpoint: endpoint, OTLPEndpoint: endpoint + "/otlp"}.ApplyOS()
	logger.Printf("local hook: endpoint=%s", endpoint)
}

func skipLocalHookStart(dir string) bool {
	localHookStartMu.Lock()
	failed := localHookStartFailed
	localHookStartMu.Unlock()
	if failed {
		return true
	}
	raw, err := os.ReadFile(filepath.Join(dir, hookStartFailFile))
	if err != nil {
		return false
	}
	stamped, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(string(raw)))
	if err != nil {
		return false
	}
	return time.Since(stamped) < hookStartFailTTL
}

func markLocalHookStartFailure(dir string) {
	localHookStartMu.Lock()
	localHookStartFailed = true
	localHookStartMu.Unlock()
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, hookStartFailFile), []byte(time.Now().UTC().Format(time.RFC3339Nano)+"\n"), 0o600)
}

func clearLocalHookStartFailure(dir string) {
	localHookStartMu.Lock()
	localHookStartFailed = false
	localHookStartMu.Unlock()
	_ = os.Remove(filepath.Join(dir, hookStartFailFile))
}

func resetLocalHookStartFailureForTest() {
	localHookStartMu.Lock()
	localHookStartFailed = false
	localHookStartMu.Unlock()
}

type loginFlags struct {
	endpoint, tenant, token, otlpEndpoint string
	envFile, protocol                     string
	tokenStdin, noVerify, assumeYes       bool
}

func newLoginFlags() (*flag.FlagSet, *loginFlags) {
	fs := newCommandFlags("login")
	opts := &loginFlags{}
	fs.StringVar(&opts.endpoint, "endpoint", "", "conversations API URL")
	fs.StringVar(&opts.tenant, "tenant", "", "instance ID")
	fs.StringVar(&opts.token, "token", "", "access-policy token with the sigil:write scope")
	fs.BoolVar(&opts.tokenStdin, "token-stdin", false, "read the token from stdin; requires --endpoint and --tenant, or an --env-file that sets them. Cannot be combined with --token.")
	fs.StringVar(&opts.otlpEndpoint, "otlp-endpoint", "", "OTLP endpoint")
	fs.StringVar(&opts.protocol, "protocol", "", "generation transport to save: http, or otel for the default")
	fs.BoolVar(&opts.noVerify, "no-verify", false, "skip the credential check")
	fs.BoolVar(&opts.assumeYes, "yes", false, "save even when the check fails")
	fs.StringVar(&opts.envFile, "env-file", "", "read an environment block from `path` (- for stdin) and save its settings; login names on stderr any key it does not take")
	return fs, opts
}

// runLoginCommand handles `agento11y login`. Values can arrive as flags, on
// stdin (--token-stdin), from an environment block (--env-file), or from the
// prompt; whatever is still missing after the flags is asked for, and a run
// that supplies --endpoint, --tenant, and a token needs no terminal at all.
// Misuse of the flags exits 2, an unreadable block or a refused or failed save
// exits 1.
func runLoginCommand(args []string, stdin io.Reader, stderr io.Writer) {
	fs, opts := newLoginFlags()
	if err := fs.Parse(args); err != nil {
		usageError(stderr, "login", err.Error())
		exit(2)
		return
	}
	if fs.NArg() > 0 {
		usageError(stderr, "login", fmt.Sprintf("unexpected arguments: %v", fs.Args()))
		exit(2)
		return
	}

	saveProtocol := agento11y.GenerationExportProtocol(strings.ToLower(strings.TrimSpace(opts.protocol)))
	switch saveProtocol {
	case "", agento11y.GenerationExportProtocolHTTP, agento11y.GenerationExportProtocolOTel:
	default:
		usageError(stderr, "login", fmt.Sprintf("--protocol must be http or otel, got %q", opts.protocol))
		exit(2)
		return
	}
	if opts.envFile == "-" && opts.tokenStdin {
		usageError(stderr, "login", "--env-file - and --token-stdin both read stdin; pass one")
		exit(2)
		return
	}
	if f, isFile := stdin.(*os.File); opts.envFile == "-" && isFile && term.IsTerminal(int(f.Fd())) {
		// ReadAll would wait for an EOF the user was never told to type.
		usageError(stderr, "login", "--env-file - reads a piped block, for example: op document get <name> | agento11y login --env-file -")
		exit(2)
		return
	}
	var block string
	if opts.envFile != "" {
		var err error
		if block, err = readEnvFile(opts.envFile, stdin, stderr); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y login: %v\n", err)
			exit(1)
			return
		}
	}
	if opts.tokenStdin {
		var ok bool
		opts.token, ok = readTokenStdin(fs, opts.endpoint, opts.tenant, block != "", stdin, stderr)
		if !ok {
			exit(2)
			return
		}
	}

	dotenv.ApplyEnv(nil)
	destinationSet := localDestinationSet()
	logger, closeLog := cli.InitLogger("login")
	defer closeLog()

	result, err := loginRun(context.Background(), login.RunOpts{
		// Only the explicit `agento11y login` shows the “Try sigil claude/pi”
		// hint. The launcher auto-prompt path leaves this false because the
		// launcher is about to exec the agent anyway.
		ShowNextStep:     true,
		OfferLocal:       !destinationSet && !dotenv.HasCredentials(),
		OfferLocalDaemon: true,
		Stderr:           stderr,
		Logger:           logger,
		Endpoint:         opts.endpoint,
		TenantID:         opts.tenant,
		Token:            opts.token,
		OTLPEndpoint:     opts.otlpEndpoint,
		SaveProtocol:     saveProtocol,
		Block:            block,
		SkipVerify:       opts.noVerify,
		AssumeYes:        opts.assumeYes,
	})
	switch {
	case err == nil && result.LocalMode:
		_, _ = fmt.Fprintln(stderr, "Run `agento11y claude`, `agento11y codex`, or another launcher to capture sessions locally.")
		return
	case err == nil:
		return
	case errors.Is(err, login.ErrAborted):
		_, _ = fmt.Fprintln(stderr, "Aborted.")
		return
	case errors.Is(err, login.ErrNotVerified):
		_, _ = fmt.Fprintln(stderr, "agento11y login: nothing was saved. Fix the values and run `agento11y login` again, or pass --yes to save them as they are.")
		exit(1)
		return
	case errors.Is(err, login.ErrNotInteractive):
		_, _ = fmt.Fprintln(stderr, "agento11y login: cannot prompt because stdin is not a terminal. Run from an interactive shell, pass --endpoint, --tenant, --token (or --token-stdin) and --otlp-endpoint, pass the environment block with --env-file (for example op document get <name> | agento11y login --env-file -), or set AGENTO11Y_ENDPOINT, AGENTO11Y_AUTH_TENANT_ID and AGENTO11Y_AUTH_TOKEN in your environment (the legacy SIGIL_* names still work).")
		exit(1)
		return
	default:
		_, _ = fmt.Fprintf(stderr, "agento11y: login failed: %v\n", err)
		exit(1)
		return
	}
}

// readEnvFile reads the environment block for --env-file, from stdin when
// path is "-".
func readEnvFile(path string, stdin io.Reader, stderr io.Writer) (string, error) {
	r, source := stdin, "stdin"
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("could not read the environment block: %w", err)
		}
		defer func() { _ = f.Close() }()
		r, source = f, path
	}
	data, err := readBlock(r, source, stderr)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(data) == "" {
		return "", fmt.Errorf("--env-file %s contained no environment block", path)
	}
	return data, nil
}

// maxBlockBytes caps an environment block. The setup page's block is well
// under 1 KiB; the cap keeps `yes | agento11y login` from reading forever.
const maxBlockBytes = 64 << 10

// blockWaitHint is how long readBlock waits for input before it says what it
// is waiting for. A password manager can sit on an unlock prompt for a while,
// so this only explains the wait and never ends it.
var blockWaitHint = 5 * time.Second

// readBlock reads an environment block of at most maxBlockBytes from source,
// the file path or "stdin".
func readBlock(r io.Reader, source string, stderr io.Writer) (string, error) {
	hint := time.AfterFunc(blockWaitHint, func() {
		_, _ = fmt.Fprintf(stderr, "agento11y login: waiting for the environment block from %s. Press Ctrl-C to stop.\n", source)
	})
	defer hint.Stop()
	data, err := io.ReadAll(io.LimitReader(r, maxBlockBytes+1))
	if err != nil {
		return "", fmt.Errorf("could not read the environment block: %w", err)
	}
	if len(data) > maxBlockBytes {
		return "", fmt.Errorf("the environment block is larger than %d KiB", maxBlockBytes>>10)
	}
	return string(data), nil
}

// readTokenStdin reads the token for --token-stdin. Consuming stdin leaves
// the prompt library without an input source, so the flag is only accepted
// when --endpoint and --tenant supply the other two required values and no
// value has to be asked for. (A failed credential check can still ask "Save
// anyway?" when stderr is a terminal; pass --yes or --no-verify to keep a
// script from stopping there.) --token names a second source for one value,
// so the two flags cannot be combined. ok is false when the caller must exit
// with a usage error.
func readTokenStdin(fs *flag.FlagSet, endpoint, tenant string, hasBlock bool, stdin io.Reader, stderr io.Writer) (string, bool) {
	passed := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { passed[f.Name] = true })
	if passed["token"] {
		usageError(stderr, "login", "--token and --token-stdin are mutually exclusive; pass the token one way only")
		return "", false
	}

	var missing []string
	if strings.TrimSpace(endpoint) == "" {
		missing = append(missing, "--endpoint")
	}
	if strings.TrimSpace(tenant) == "" {
		missing = append(missing, "--tenant")
	}
	// An --env-file block may supply the endpoint and tenant instead; login
	// reports whatever the block and the flags still leave out.
	if len(missing) > 0 && !hasBlock {
		usageError(stderr, "login", fmt.Sprintf("--token-stdin also requires %s", strings.Join(missing, " and ")))
		return "", false
	}

	data, err := io.ReadAll(stdin)
	if err != nil {
		usageError(stderr, "login", fmt.Sprintf("could not read the token from stdin: %v", err))
		return "", false
	}
	// A token is one line. Surrounding whitespace is dropped, which is what
	// login.Run does with every value anyway. An embedded newline is rejected
	// rather than trimmed: the config file stores one value per line, so
	// writing such a token would split the line and corrupt the file.
	token := strings.TrimSpace(string(data))
	if token == "" {
		usageError(stderr, "login", "--token-stdin was passed but stdin contained no token")
		return "", false
	}
	if strings.ContainsAny(token, "\r\n") {
		usageError(stderr, "login", "the token read from stdin spans more than one line")
		return "", false
	}
	return token, true
}

// runCursorInstall handles `agento11y grok-build install` and `agento11y
// grok-build uninstall`, and the same verbs under the `cursor` alias. install wires agento11y's hook into ~/.cursor/hooks.json and, when
// the selected transport's connection is missing, chains the interactive login
// prompt the same way the launchers do; uninstall removes the
// hook entries.
func runCursorInstall(verb string, stdout, stderr io.Writer) {
	// dotenv must run before InitLogger so SIGIL_DEBUG=true set only in
	// $XDG_CONFIG_HOME/agento11y/config.env still enables file logging, and
	// before HasCredentials so dotenv-supplied credentials are visible.
	fileEnv := dotenv.ApplyEnv(nil)
	logger, closeLog := cli.InitLogger("grok-build")
	defer closeLog()

	if verb == "uninstall" {
		if err := cursorUninstall(stdout, stderr, logger); err != nil {
			logger.Printf("grok-build uninstall: %v", err)
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
		}
		return
	}

	protocol, err := selectLaunchTransport("grok-build")
	localMode, explicitLocal := envconfig.LocalModeSetting(envconfig.LookupEnv)
	localOTLP := ""
	// As for a launch, local mode on only by default still checks the
	// configured collector, which the daemon forwards to.
	if localMode && explicitLocal {
		localOTLP = fmt.Sprintf("http://127.0.0.1:%d/otlp", local.DefaultPort)
	}
	if err == nil {
		err = validateSuppliedLaunchTransport(protocol, localOTLP)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
		exit(1)
		return
	}

	if err := cursorInstall(stdout, stderr, logger); err != nil {
		logger.Printf("grok-build install: %v", err)
		_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
		exit(1)
		return
	}

	// A wired hook needs the selected transport's connection or local mode.
	// Chain setup when it is missing. login.Run returns ErrNotInteractive when
	// stdin is not a TTY (CI, piped input); in that case we leave setup for later.
	// A failed or aborted login never fails the install: the hook is already wired.
	// Local mode that is on only by default still gets the question, as a
	// first launch does; the hook captures locally if it goes unanswered.
	if !(localMode && explicitLocal) && needsLauncherLogin(nil, protocol, dotenv.HasCredentials(), fileEnv) {
		result, err := loginRun(context.Background(), login.RunOpts{
			Stderr:             stderr,
			Logger:             logger,
			OfferLocal:         !localDestinationSet(),
			OfferLocalDaemon:   true,
			GenerationProtocol: protocol,
		})
		switch {
		case err == nil && result.LocalMode:
			_, _ = fmt.Fprintln(stderr, "agento11y: Grok Build hook now captures sessions locally")
		case err == nil && result.UsesLocalDaemon:
			_, _ = fmt.Fprintln(stderr, "agento11y: Grok Build hook now captures sessions locally and forwards them to Grafana Cloud")
		case err == nil, errors.Is(err, login.ErrNotInteractive):
			// either succeeded or no TTY; nothing to report.
		case errors.Is(err, login.ErrAborted):
			_, _ = fmt.Fprintln(stderr, "agento11y: setup aborted; run `agento11y login` when ready")
		case errors.Is(err, login.ErrNotVerified):
			logger.Printf("auto-login: %v", err)
			_, _ = fmt.Fprintln(stderr, "agento11y: credentials not saved; run `agento11y login` when ready")
		default:
			logger.Printf("auto-login: %v", err)
			_, _ = fmt.Fprintf(stderr, "agento11y: setup failed (%v); run `agento11y login` when ready\n", err)
		}
	}
}

func newJSONFlags(name string) (*flag.FlagSet, *bool) {
	fs := newCommandFlags(name)
	return fs, fs.Bool("json", false, "print a machine-readable result")
}

func newReconcileFlags() (*flag.FlagSet, *string, *bool) {
	fs := newCommandFlags("agents reconcile")
	return fs, fs.String("agents", "", "comma-separated registered agent installers"), fs.Bool("json", false, "print a machine-readable reconciliation receipt")
}

type agentInstallResult struct {
	Agent  string `json:"agent"`
	Status string `json:"status"`
	Error  string `json:"error,omitempty"`
}

// runAgentInstall registers one supported host integration without entering an
// interactive setup flow or starting the host. It is suitable for scripts
// after the current user's config.env has been created.
func runAgentInstall(agent string, args []string, stdout, stderr io.Writer) {
	if routeHelp(append([]string{agent, "install"}, args...), stdout, stderr) {
		return
	}
	fs, jsonFlag := newJSONFlags(agent + " install")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 {
		_, _ = fmt.Fprintf(stderr, "usage: agento11y %s install [--json]\n", agent)
		exit(2)
		return
	}

	asJSON := *jsonFlag
	writer := stdout
	if asJSON {
		writer = io.Discard
	}
	result := agentInstallResult{Agent: agent}
	var changed bool
	var err error
	switch agent {
	case "claude":
		changed, err = claudeInstall(context.Background(), writer)
	case "agy":
		changed, err = agy.Install()
	case "kiro":
		changed, err = kiroInstall()
	case "copilot":
		changed, err = copilotInstall()
	case "opencode":
		logger, closeLog := cli.InitLogger("opencode")
		changed, err = opencodeInstall(context.Background(), writer, logger)
		closeLog()
	case "pi":
		logger, closeLog := cli.InitLogger("pi")
		changed, err = piInstall(context.Background(), writer, logger)
		closeLog()
	case "chatgpt":
		changed, err = chatgptInstall(context.Background(), writer)
	}
	switch {
	case errors.Is(err, claudecode.ErrCLINotFound), errors.Is(err, opencode.ErrCLINotFound), errors.Is(err, pi.ErrCLINotFound), errors.Is(err, codex.ErrDesktopNotFound), errors.Is(err, agy.ErrHostNotFound):
		result.Status = "missing_host"
	case err != nil:
		result.Status, result.Error = "error", err.Error()
	case changed:
		result.Status = "installed"
	default:
		result.Status = "already_installed"
	}

	if asJSON {
		data, err := json.Marshal(result)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y %s install: encode result: %v\n", agent, err)
			exit(1)
			return
		} else {
			_, _ = fmt.Fprintln(stdout, string(data))
		}
	}
	if !asJSON {
		renderer := clihelp.New(stdout)
		status := strings.ReplaceAll(result.Status, "_", " ")
		if result.Status == "error" {
			status = renderer.Error(result.Error)
		} else if result.Status == "missing_host" {
			status = renderer.Warning(status)
		} else {
			status = renderer.Success(status)
		}
		renderer.Rows([]clihelp.Row{{Name: agent, Description: status}})
	}
	if result.Status == "error" {
		exit(1)
	}
}

const agentReconcileSchemaVersion = 1

// agentReconcileReport is a stable, secret-free result for any management
// system or script. Credential and policy lifecycle remain outside the binary.
type agentReconcileReport struct {
	SchemaVersion int                  `json:"schema_version"`
	Status        string               `json:"status"`
	Agento11y     reconcileBinary      `json:"agento11y"`
	Agents        []agentInstallResult `json:"agents"`
}

type reconcileBinary struct {
	Version string `json:"version"`
}

// runAgentsReconcile runs only installers registered by host adapters. Adding
// a noninteractive adapter registration automatically makes it available here;
// this command deliberately has no MDM-, credential-, or policy-specific code.
func runAgentsReconcile(args []string, stdout, stderr io.Writer) {
	if routeHelp(append([]string{"agents"}, args...), stdout, stderr) {
		return
	}
	if len(args) == 0 || args[0] != "reconcile" {
		_, _ = fmt.Fprintln(stderr, "usage: agento11y agents reconcile --agents all|name[,name...] --json")
		exit(2)
		return
	}

	fs, agentsFlag, jsonFlag := newReconcileFlags()
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
		_, _ = fmt.Fprintln(stderr, "usage: agento11y agents reconcile --agents all|name[,name...] --json")
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y agents reconcile: invalid flags: %v\n", err)
		} else {
			_, _ = fmt.Fprintln(stderr, "agento11y agents reconcile: positional arguments are not supported")
		}
		exit(2)
		return
	}

	rawAgents, asJSON := *agentsFlag, *jsonFlag
	specs := registeredInstallers()
	available := make(map[string]agentinstall.Spec, len(specs))
	availableNames := make([]string, 0, len(specs))
	for _, spec := range specs {
		available[spec.Name] = spec
		availableNames = append(availableNames, spec.Name)
	}
	if len(availableNames) == 0 {
		_, _ = fmt.Fprintln(stderr, "agento11y agents reconcile: no noninteractive installers are registered in this binary")
		exit(1)
		return
	}
	if strings.TrimSpace(rawAgents) == "" {
		usageError(stderr, "agents reconcile", fmt.Sprintf("--agents is required; available installers: %s", strings.Join(availableNames, ", ")))
		exit(2)
		return
	}
	if !asJSON {
		usageError(stderr, "agents reconcile", "--json is required so management tooling can parse the reconciliation receipt")
		exit(2)
		return
	}

	selected, ok := parseReconcileAgents(rawAgents, available, availableNames, stderr)
	if !ok {
		return
	}

	report := make([]agentInstallResult, 0, len(selected))
	failed := false
	missingHost := false
	for _, spec := range selected {
		logger, closeLog := cli.InitLogger("reconcile-" + spec.Name)
		changed, err := spec.Install(context.Background(), io.Discard, logger)
		closeLog()
		result := agentInstallResult{Agent: spec.Name}
		switch {
		case err != nil && spec.IsMissingHost != nil && spec.IsMissingHost(err):
			result.Status = "missing_host"
			missingHost = true
		case err != nil:
			result.Status = "error"
			result.Error = fmt.Sprintf("%s install failed: %v", spec.Name, err)
			failed = true
		case changed:
			result.Status = "installed"
		default:
			result.Status = "already_installed"
		}
		report = append(report, result)
	}

	status := "converged"
	if failed {
		status = "error"
	} else if missingHost {
		status = "deferred_missing_host"
	}
	receipt := agentReconcileReport{
		SchemaVersion: agentReconcileSchemaVersion,
		Status:        status,
		Agento11y:     reconcileBinary{Version: version},
		Agents:        report,
	}
	data, err := json.Marshal(receipt)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y agents reconcile: could not encode reconciliation receipt: %v\n", err)
		exit(1)
		return
	}
	_, _ = fmt.Fprintln(stdout, string(data))
	if failed {
		exit(1)
	}
}

func parseReconcileAgents(raw string, available map[string]agentinstall.Spec, availableNames []string, stderr io.Writer) ([]agentinstall.Spec, bool) {
	if strings.TrimSpace(raw) == "all" {
		selected := make([]agentinstall.Spec, 0, len(availableNames))
		for _, name := range availableNames {
			selected = append(selected, available[name])
		}
		return selected, true
	}

	selected := make([]agentinstall.Spec, 0)
	seen := map[string]bool{}
	for name := range strings.SplitSeq(raw, ",") {
		name = strings.TrimSpace(name)
		if name == "" {
			usageError(stderr, "agents reconcile", "--agents contains an empty name; use a comma-separated list such as claude,grok-build")
			exit(2)
			return nil, false
		}
		if name == "all" {
			usageError(stderr, "agents reconcile", "--agents=all must be used by itself; do not combine it with named agents")
			exit(2)
			return nil, false
		}
		name = canonicalAgent(name)
		if seen[name] {
			usageError(stderr, "agents reconcile", fmt.Sprintf("--agents repeats %q; name each agent once", name))
			exit(2)
			return nil, false
		}
		spec, found := available[name]
		if !found {
			usageError(stderr, "agents reconcile", fmt.Sprintf("%q has no noninteractive installer in this binary (available: %s)", name, strings.Join(availableNames, ", ")))
			exit(2)
			return nil, false
		}
		seen[name] = true
		selected = append(selected, spec)
	}
	return selected, true
}

// runDoctorCommand handles `agento11y doctor`. doctor is strictly read-only and
// owns its own flag parsing. The OS environment is snapshotted before dotenv
// is applied so doctor can attribute each value to the OS env vs config.env.
func runDoctorCommand(args []string, stdout, stderr io.Writer) {
	osEnv := doctor.SnapshotEnv()
	dotenv.ApplyEnv(nil)
	code := doctor.Run(context.Background(), args, doctor.Params{
		Version:        version,
		OSEnv:          osEnv,
		Stdout:         stdout,
		Stderr:         stderr,
		UsageStatsMode: string(usageStatsMode()),
	})
	if code != 0 {
		exit(code)
	}
}

func localDestinationSet() bool {
	value, _, set := envconfig.LookupEnv("LOCAL")
	if !set {
		return false
	}
	_, valid := envconfig.ParseBoolValue(value)
	return valid
}

// localEnvRequest is the LOCAL family as the launcher acts on it: whether it
// turns local mode on, the spelling that set it so diagnostics can name a
// variable the user actually set, and whether local mode is on only because
// nothing turned it off. A default session falls back to the configured
// endpoint when the receiver cannot start; one the user asked for does not.
type localEnvRequest struct {
	on       bool
	key      string
	implicit bool
}

type launcherOptions struct {
	local, noLocal bool
	tags           repeatedFlag
	forwarded      []string
}

func newLauncherFlags(name string) (*flag.FlagSet, *launcherOptions) {
	fs := newCommandFlags(name)
	opts := &launcherOptions{}
	fs.BoolVar(&opts.local, "local", false, "capture with the local receiver")
	fs.BoolVar(&opts.noLocal, "no-local", false, "use Cloud even when local mode is enabled")
	fs.Var(&opts.tags, "tag", "add a session tag as `key=value` (repeatable)")
	return fs, opts
}

func parseLauncherOptions(name string, rest []string) (*launcherOptions, error) {
	fs, opts := newLauncherFlags(name)
	side := rest
	separated := false
	for i, arg := range rest {
		if arg == "--" {
			side, opts.forwarded, separated = rest[:i], rest[i+1:], true
			break
		}
	}
	if err := fs.Parse(side); err != nil {
		if strings.HasPrefix(err.Error(), "flag provided but not defined:") {
			if !separated {
				return nil, fmt.Errorf("%w; use `agento11y %s -- <args>` to forward args to %[2]s", err, name)
			}
			unknown := "--" + strings.TrimSpace(strings.TrimPrefix(err.Error(), "flag provided but not defined: -"))
			return nil, fmt.Errorf("unknown options before `--`: [%s]", unknown)
		}
		if err.Error() == "flag needs an argument: -tag" {
			return nil, errors.New("--tag requires a key=value argument")
		}
		return nil, err
	}
	if fs.NArg() > 0 {
		if !separated {
			return nil, fmt.Errorf("use `agento11y %s -- <args>` to forward args to %[1]s", name)
		}
		return nil, fmt.Errorf("unknown options before `--`: %v", fs.Args())
	}
	for i, raw := range opts.tags {
		normalized, ok := normalizeTag(raw)
		if !ok {
			return nil, fmt.Errorf("invalid --tag %q (want key=value)", raw)
		}
		opts.tags[i] = normalized
	}
	return opts, nil
}

// parseLauncherArgs splits sigil-side tokens from forwarded args at the
// first `--`. Recognised sigil-side flags are:
//   - `--local`, which redirects the launched agent at the local receiver.
//     envLocal carries the same request from the LOCAL env family, which the
//     caller resolves across the shell and config.env.
//   - `--no-local`, which forces a Cloud session for this run. It wins over
//     both `--local` and the env family, whatever the argument order, so a
//     user with local mode on by default can opt out once.
//   - `--tag key=value` (repeatable; also `--tag=key=value`), which adds
//     a tag to SIGIL_TAGS so it lands on every generation the session
//     produces. Flag tags merge onto (and override) any SIGIL_TAGS already
//     in the environment.
//
// Any other token before `--` is an error.
//
// Returns the forwarded args, a non-nil *local.LaunchEnv when the session is
// local, and whether --no-local forced Cloud for this run. The env values point
// at the local daemon. When --tag is used,
// SIGIL_TAGS is updated in the current process environment so the exec'd
// child (which inherits os.Environ via local.Environ) sees it.
//
// Diagnostics distinguish two cases:
//   - No `--` and there are unrecognised tokens: the user probably
//     forgot the separator, so we point them at `agento11y <name> -- <args>`.
//   - `--` is present but unrecognised tokens precede it: those are
//     genuinely unknown sigil-side options, so we name them explicitly.
func parseLauncherArgs(name string, rest []string, stderr io.Writer, envLocal localEnvRequest) ([]string, *local.LaunchEnv, bool, agento11y.GenerationExportProtocol, bool) {
	opts, err := parseLauncherOptions(name, rest)
	if err != nil {
		usageError(stderr, name, err.Error())
		exit(2)
		return nil, nil, false, "", false
	}
	forwarded, localFlag, noLocalFlag, flagTags := opts.forwarded, opts.local, opts.noLocal, opts.tags
	localMode := !noLocalFlag && (localFlag || envLocal.on)
	localOTLP := ""
	if localMode && (localFlag || !envLocal.implicit) {
		// Managed local launches replace the collector before capture starts.
		// Local mode that is on only by default still checks the configured
		// collector: the daemon forwards to it, and the launch falls back to it
		// when the receiver cannot start.
		localOTLP = fmt.Sprintf("http://127.0.0.1:%d/otlp", local.DefaultPort)
	}
	protocol, err := selectLaunchTransport(name)
	if err == nil {
		err = validateSuppliedLaunchTransport(protocol, localOTLP)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
		exit(1)
		return nil, nil, false, "", false
	}

	if len(flagTags) > 0 {
		// Merge onto the effective selected tags and write the result under
		// both branded spellings so old child processes see it too.
		envconfig.SetBothEnv("TAGS", mergeTags(envconfig.Getenv("TAGS"), flagTags))
	}

	if noLocalFlag {
		// The agent, its hooks, and any nested agento11y call inherit this
		// environment, where dotenv already materialized the family under both
		// spellings. Leaving it true there would describe a session that is not
		// local. --tag writes back for the same reason.
		envconfig.SetBothEnv("LOCAL", "false")
	}

	var localEnv *local.LaunchEnv
	if localMode {
		// An explicit --local speaks for itself, so name the variable only when
		// it is what turned local mode on.
		sourceKey := envLocal.key
		if localFlag {
			sourceKey = ""
		}
		endpoint, otlp, err := setupLocalLaunch(stderr, sourceKey, protocol)
		switch {
		case err == nil:
			localEnv = &local.LaunchEnv{Endpoint: endpoint, OTLPEndpoint: otlp}
		case envLocal.implicit && !localFlag:
			// Nobody asked for this session to stay local, so a receiver that
			// cannot start must not stop the launch.
			_, _ = fmt.Fprintln(stderr, "agento11y: running this session against the configured endpoint instead")
		default:
			exit(1)
			return nil, nil, false, "", false
		}
	}
	return forwarded, localEnv, noLocalFlag, protocol, true
}

// launcherSetupFallback says where sessions go when first-run setup does not
// finish.
func launcherSetupFallback(deferredLocal bool, protocol agento11y.GenerationExportProtocol) string {
	switch {
	case deferredLocal:
		return "sessions go to the local viewer"
	case protocol == agento11y.GenerationExportProtocolOTel && otel.EndpointFromEnv() != "":
		// Hooks still fall back to a shell-only OTLP endpoint.
		return "sessions go to the collector in OTEL_EXPORTER_OTLP_ENDPOINT"
	default:
		return "continuing without capture"
	}
}

// deferDefaultLocal holds back local mode that is on only by default while a
// first launch with no saved destination still has to ask where sessions go,
// as it did before the default changed. The default applies once that
// question goes unanswered: no terminal, an aborted setup, or a failed one.
// deferred reports that the caller owes the session that default.
func deferDefaultLocal(name string, envLocal localEnvRequest, hasCredentials bool, fileEnv map[string]string) (_ localEnvRequest, deferred bool) {
	if !envLocal.implicit || !envLocal.on {
		return envLocal, false
	}
	protocol, err := selectLaunchTransport(name)
	if err != nil || !needsLauncherLogin(nil, protocol, hasCredentials, fileEnv) {
		return envLocal, false
	}
	envLocal.on = false
	return envLocal, true
}

func needsLauncherLogin(localEnv *local.LaunchEnv, protocol agento11y.GenerationExportProtocol, hasCredentials bool, fileEnv map[string]string) bool {
	if localEnv != nil {
		return false
	}
	if protocol == agento11y.GenerationExportProtocolOTel {
		return savedOTLPEndpoint(fileEnv) == ""
	}
	return !hasCredentials
}

// savedOTLPEndpoint applies login's rule: a raw OTEL_EXPORTER_OTLP_ENDPOINT
// exported only in the shell may belong to another collector, so it is not a
// saved connection. Call after dotenv.ApplyEnv, which merges the branded keys
// from config.env into the process env.
func savedOTLPEndpoint(fileEnv map[string]string) string {
	return cmp.Or(envconfig.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"), strings.TrimSpace(fileEnv["OTEL_EXPORTER_OTLP_ENDPOINT"]))
}

// Pi and OpenCode live capture supports only HTTP, so an unset protocol
// selects HTTP for those launches. Go hooks and imports default to OTel.
func selectLaunchTransport(name string) (agento11y.GenerationExportProtocol, error) {
	protocol, err := envconfig.SelectGenerationTransportWith(envconfig.LookupEnv)
	if err != nil {
		return "", err
	}
	if name == "pi" || name == "opencode" {
		if strings.TrimSpace(envconfig.Getenv("PROTOCOL")) == "" {
			return agento11y.GenerationExportProtocolHTTP, nil
		}
		if protocol == agento11y.GenerationExportProtocolOTel {
			return "", fmt.Errorf("%s live capture does not support OTel generation export. Set AGENTO11Y_PROTOCOL=http for this launch; Go history imports support OTel.", name)
		}
	}
	return protocol, nil
}

// Missing settings are repairable by setup; malformed supplied settings are not.
func validateSuppliedLaunchTransport(protocol agento11y.GenerationExportProtocol, localOTLP string) error {
	if localOTLP == "" && otel.EndpointFromEnv() == "" {
		return nil
	}
	return validateLaunchTransport(protocol, localOTLP)
}

// validateLaunchTransport checks the endpoint OTel generation export will use:
// localOTLP when the launch uses the local receiver, else the configured one.
func validateLaunchTransport(protocol agento11y.GenerationExportProtocol, localOTLP string) error {
	if protocol != agento11y.GenerationExportProtocolOTel {
		return nil
	}
	return envconfig.ValidateGenerationOTLPEndpoint(cmp.Or(localOTLP, otel.EndpointFromEnv()))
}

// normalizeTag validates a `--tag` value and returns it as a trimmed
// `key=value` pair. The key must be non-empty; the value may be empty
// (matching the SDK's SIGIL_TAGS parser, which keeps empty values). ok is
// false when the token has no `=` or an empty key.
func normalizeTag(raw string) (string, bool) {
	rawKey, rawValue, ok := strings.Cut(raw, "=")
	if !ok {
		return "", false
	}
	key := strings.TrimSpace(rawKey)
	if key == "" {
		return "", false
	}
	return key + "=" + strings.TrimSpace(rawValue), true
}

// mergeTags layers flag-supplied `key=value` tags onto an existing
// SIGIL_TAGS CSV value and returns the merged CSV. Existing keys keep their
// position but take the flag's value (flags win); new keys are appended in
// flag order. Malformed existing entries (no `=`, empty key) are dropped,
// matching the SDK's parseCSVKV. flagTags entries are assumed already
// normalised by normalizeTag.
func mergeTags(existing string, flagTags []string) string {
	var order []string
	vals := map[string]string{}
	add := func(k, v string) {
		if _, seen := vals[k]; !seen {
			order = append(order, k)
		}
		vals[k] = v
	}
	for part := range strings.SplitSeq(existing, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		rawKey, rawValue, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(rawKey)
		if key == "" {
			continue
		}
		add(key, strings.TrimSpace(rawValue))
	}
	for _, t := range flagTags {
		key, value, _ := strings.Cut(t, "=")
		add(key, value)
	}
	parts := make([]string, 0, len(order))
	for _, k := range order {
		parts = append(parts, k+"="+vals[k])
	}
	return strings.Join(parts, ",")
}

// setupLocalLaunch starts the local receiver if needed and returns the
// endpoint URLs the launcher should pass to the agent. envKey names the
// variable that turned local mode on, or is empty when a flag did.
func setupLocalLaunch(stderr io.Writer, envKey string, protocol agento11y.GenerationExportProtocol) (endpoint, otlp string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dir := local.StateDir()
	status, err := local.EnsureRunning(ctx, dir, nil)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: failed to start local receiver: %v\n", err)
		if envKey != "" {
			// The user did not ask for local mode in this command, so the
			// failure looks like the launcher is broken. Name the setting and
			// the way past it.
			_, _ = fmt.Fprintf(stderr, "agento11y: local mode is on because %s is set; pass --no-local to run this session against Grafana Cloud\n", envKey)
		}
		return "", "", err
	}

	endpoint = status.Endpoint
	otlp = status.Endpoint + "/otlp"
	err = validateLaunchTransport(protocol, otlp)
	if err == nil && protocol == agento11y.GenerationExportProtocolOTel {
		err = localhealth.RequireGenerationIngest(ctx, otlp)
	}
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
		return "", "", err
	}

	posture, postureErr := local.FetchForwardPosture(ctx, status.Endpoint)
	if postureErr != nil {
		// The banner falls back to wording that is true in every posture, which
		// on its own reads like "nothing is forwarded". Say why it is hedged.
		_, _ = fmt.Fprintf(stderr, "agento11y: could not read the daemon's forwarding posture: %v\n", postureErr)
	}
	// dotenv.ApplyEnv has already merged config.env into this process, and the
	// agent child inherits it, so this resolution is the one that decides whether
	// a guard check is made at all.
	guardsEnabled := envconfig.ResolveGuards(nil).Enabled
	_, _ = fmt.Fprintln(stderr, renderLocalBanner(stderr, status.Endpoint, posture, postureErr, envKey, guardsEnabled))
	return endpoint, otlp, nil
}

// localStatusPayload is the `agento11y local status --json` result. The
// in-process pi and OpenCode plugins parse it to attach to a running
// receiver, so the field names must stay stable and `running` must stay
// unconditional: they read it as the running/stopped signal, and the other
// fields are omitempty.
type localStatusPayload struct {
	Running   bool   `json:"running"`
	PID       int    `json:"pid,omitempty"`
	Port      int    `json:"port,omitempty"`
	Endpoint  string `json:"endpoint,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
}

func writeLocalStatusJSON(stdout io.Writer, status *local.Status) error {
	payload := localStatusPayload{}
	if status != nil {
		payload = localStatusPayload{
			Running:   true,
			PID:       status.PID,
			Port:      status.Port,
			Endpoint:  status.Endpoint,
			StartedAt: status.StartedAt,
		}
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(stdout, string(data))
	return nil
}

// runLocalCommand dispatches `agento11y local <verb>` subcommands.
func runLocalCommand(args []string, stdout, stderr io.Writer) {
	if routeHelp(append([]string{"local"}, args...), stdout, stderr) {
		return
	}
	// Apply dotenv before resolving the state dir so XDG_STATE_HOME set
	// only in $XDG_CONFIG_HOME/agento11y/config.env reaches local.StateDir().
	// Each stateful verb relies on that resolution.
	dotenv.ApplyEnv(nil)
	dir := local.StateDir()
	switch args[0] {
	case "start":
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status, err := local.EnsureRunning(ctx, dir, nil)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
			return
		}
		_, _ = fmt.Fprintln(stdout, clihelp.New(stdout).Success(fmt.Sprintf("agento11y local receiver running at %s (pid %d)", status.Endpoint, status.PID)))
	case "open":
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status, err := local.EnsureRunning(ctx, dir, nil)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
			return
		}
		_, _ = fmt.Fprintln(stdout, status.Endpoint)
		if err := openURL(status.Endpoint); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: could not open browser: %v\n", err)
		}
	case "status":
		fs, asJSON := newJSONFlags("local status")
		if err := fs.Parse(args[1:]); err != nil || fs.NArg() != 0 {
			_, _ = fmt.Fprintln(stderr, "usage: agento11y local status [--json]")
			exit(2)
			return
		}
		status, err := local.IsRunning(dir)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
			return
		}
		if *asJSON {
			if err := writeLocalStatusJSON(stdout, status); err != nil {
				_, _ = fmt.Fprintf(stderr, "agento11y: encode status: %v\n", err)
				exit(1)
			}
			return
		}
		if status == nil {
			_, _ = fmt.Fprintln(stdout, clihelp.New(stdout).Detail("agento11y local receiver: not running"))
			return
		}
		_, _ = fmt.Fprintln(stdout, clihelp.New(stdout).Success(fmt.Sprintf("agento11y local receiver: running at %s (pid %d, started %s)", status.Endpoint, status.PID, status.StartedAt)))
	case "stop":
		stopped, err := local.Stop(dir)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
			return
		}
		if !stopped {
			_, _ = fmt.Fprintln(stdout, clihelp.New(stdout).Detail("agento11y local receiver: not running"))
			return
		}
		_, _ = fmt.Fprintln(stdout, clihelp.New(stdout).Success("agento11y local receiver stopped"))
	case "restart":
		// `stop` errors only when the daemon is running but unkillable;
		// treat "not running" as already-stopped and proceed to start.
		if _, err := local.Stop(dir); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		status, err := local.EnsureRunning(ctx, dir, nil)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
			return
		}
		_, _ = fmt.Fprintln(stdout, clihelp.New(stdout).Success(fmt.Sprintf("agento11y local receiver running at %s (pid %d)", status.Endpoint, status.PID)))
	case "search":
		runLocalSearch(args[1:], dir, stdout, stderr)
	case "show":
		runLocalShow(args[1:], dir, stdout, stderr)
	case "serve":
		// Internal: invoked by the daemon child. Blocks until SIGTERM.
		logger, closeLog := cli.InitLogger("local")
		defer closeLog()
		ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
		defer cancel()
		if err := local.Serve(ctx, dir, local.DefaultPort, logger); err != nil {
			_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
			exit(1)
			return
		}
	default:
		_, _ = fmt.Fprintf(stderr, "agento11y: unknown local verb %q\n", args[0])
		exit(2)
	}
}

// handleWorkspaceUninstall routes removal before the launcher can forward the verb.
func handleWorkspaceUninstall(args []string, stderr io.Writer) bool {
	if len(args) < 2 || (args[0] != "kiro" && args[0] != "agy") || args[1] != "uninstall" {
		return false
	}
	if len(args) != 2 {
		usageError(stderr, args[0]+" uninstall", "unexpected arguments")
		exit(2)
		return true
	}
	uninstall := kiroUninstall
	if args[0] == "agy" {
		uninstall = agy.Uninstall
	}
	if err := uninstall(); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		exit(1)
	}
	return true
}

// handleChatGPTUninstall removes the codex plugin through the chatgpt desktop
// app's bundled cli. chatgpt has no launcher, so this only needs to run before
// the unknown-agent check.
func handleChatGPTUninstall(args []string, stdout, stderr io.Writer) bool {
	if len(args) < 2 || args[0] != "chatgpt" || args[1] != "uninstall" {
		return false
	}
	if len(args) != 2 {
		usageError(stderr, "chatgpt uninstall", "unexpected arguments")
		exit(2)
		return true
	}
	if err := chatgptUninstall(context.Background(), stdout); err != nil {
		_, _ = fmt.Fprintf(stderr, "agento11y: %v\n", err)
		exit(1)
	}
	return true
}
