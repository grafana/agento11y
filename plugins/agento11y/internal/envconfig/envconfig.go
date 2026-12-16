// Package envconfig collects small helpers for reading the sigil plugin's
// branded environment variables. Alias families use the preferred
// AGENTO11Y_<suffix> spelling with a SIGIL_<suffix> legacy fallback kept during
// the compatibility period. The experimental opt-in is preferred-only.
package envconfig

import (
	"fmt"
	"log"
	"maps"
	"net"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/grafana/agento11y/go/agento11y"
)

// PreferredKey and LegacyKey are the two spellings of one branded variable.
func PreferredKey(suffix string) string { return "AGENTO11Y_" + suffix }
func LegacyKey(suffix string) string    { return "SIGIL_" + suffix }

// AliasSuffixes is the launcher's supported alias families. Dotenv resolution
// materializes exactly these; keys outside this list keep exact-key semantics.
var AliasSuffixes = []string{
	"ENDPOINT",
	"PROTOCOL",
	"INSECURE",
	"HEADERS",
	"EXPORT_TIMEOUT_MS",
	"AUTH_MODE",
	"AUTH_TENANT_ID",
	"AUTH_TOKEN",
	"AGENT_NAME",
	"AGENT_VERSION",
	"USER_ID",
	"TAGS",
	AutoTagsSuffix,
	AutoTagNamesSuffix,
	"CONTENT_CAPTURE_MODE",
	"DEBUG",
	"REDACT_INPUT_MESSAGES",
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"OTEL_EXPORTER_OTLP_INSECURE",
	"OTEL_AUTH_TOKEN",
	"GUARDS_ENABLED",
	"GUARDS_FAIL_OPEN",
	"GUARDS_TIMEOUT_MS",
	"AUTO_UPDATE",
	"THEME",
	"USER_ID_SOURCE",
	"BIN",
	"COPILOT_HOOK_SURFACE",
	"LOCAL",                 // default launches and agento11y hooks to local mode, as if --local was passed
	"LOCAL_FORWARD",         // opt a --local daemon into forwarding to Cloud
	"LOCAL_ALLOWED_HOSTS",   // let the local receiver accept named forwarded hosts
	"ANONYMOUS_USAGE_STATS", // report usage statistics about the CLI itself: enabled, disabled, or log
}

// LookupEnv resolves a branded variable from the process env: the first
// nonblank of AGENTO11Y_<suffix>, SIGIL_<suffix>. Blank or whitespace-only
// values are treated as unset. The returned key names the spelling the value
// came from so diagnostics can report what the user actually set.
func LookupEnv(suffix string) (value, key string, ok bool) {
	for _, k := range []string{PreferredKey(suffix), LegacyKey(suffix)} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v, k, true
		}
	}
	return "", "", false
}

// Lookup resolves an alias family to its value and the spelling that won.
// LookupEnv is the process-env implementation; doctor supplies one backed by
// its pre-merge snapshot so it can attribute a value to the shell or
// config.env.
type Lookup func(suffix string) (value, key string, ok bool)

// LookupMap resolves a branded variable from a config map (as returned by
// dotenv.LoadDotenv) with the same preferred-first precedence LookupEnv
// applies to the process environment. The returned key names the spelling the
// value came from.
func LookupMap(env map[string]string, suffix string) (value, key string, ok bool) {
	for _, k := range []string{PreferredKey(suffix), LegacyKey(suffix)} {
		if v := strings.TrimSpace(env[k]); v != "" {
			return v, k, true
		}
	}
	return "", "", false
}

// LocalMode reports whether the LOCAL family turns local mode on, which sends
// hook generations to the local receiver. Hooks pass LookupEnv after
// dotenv.ApplyEnv; a program that hosts the receiver passes a lookup over
// dotenv.Resolve, so both make the same decision.
func LocalMode(look Lookup) bool {
	on, _ := LocalModeSetting(look)
	return on
}

// LocalModeSetting reports whether the LOCAL family turns local mode on and
// whether a value was set at all. Local mode is on by default: an unset or
// blank family means on, a recognised boolean means what it says, and any
// other value means off, as it did before the default changed. Callers use
// explicit to tell a user's choice from the default, for instance to fall back
// to the configured endpoint when the receiver cannot start.
func LocalModeSetting(look Lookup) (on, explicit bool) {
	value, _, ok := look("LOCAL")
	return LocalModeValue(value), ok && strings.TrimSpace(value) != ""
}

// LocalModeValue parses a LOCAL value with the default applied: blank means on.
func LocalModeValue(raw string) bool {
	if strings.TrimSpace(raw) == "" {
		return true
	}
	return ParseBool(raw)
}

// Getenv returns the resolved branded value, or "" when neither spelling is
// set.
func Getenv(suffix string) string {
	v, _, _ := LookupEnv(suffix)
	return v
}

// SetBothEnv writes value under both spellings so old and new readers (and
// child processes) observe the same configuration.
func SetBothEnv(suffix, value string) {
	_ = os.Setenv(PreferredKey(suffix), value)
	_ = os.Setenv(LegacyKey(suffix), value)
}

// EnvSetter is the subset of testing.TB PinAliasEnvBlank needs. Declared
// locally so this package does not import testing.
type EnvSetter interface {
	Setenv(key, value string)
}

// PinAliasEnvBlank pins both spellings of every alias family to "" for the
// duration of a test. Materialization helpers (dotenv.ApplyEnv, SetBothEnv)
// write through os.Setenv with no cleanup, so without pinning a value from an
// earlier test in the same process would leak into later ones.
func PinAliasEnvBlank(t EnvSetter) {
	for _, suffix := range AliasSuffixes {
		t.Setenv(PreferredKey(suffix), "")
		t.Setenv(LegacyKey(suffix), "")
	}
}

// ExpandAliases returns updates with every branded key mirrored under its
// other spelling carrying the same value. Managed writers use this to write
// both names at once; an empty value deletes both. Keys already present in
// updates are not overwritten; non-branded keys pass through unchanged.
func ExpandAliases(updates map[string]string) map[string]string {
	out := make(map[string]string, len(updates)*2)
	maps.Copy(out, updates)
	for k, v := range updates {
		var mirror string
		if suffix, ok := strings.CutPrefix(k, "AGENTO11Y_"); ok {
			mirror = LegacyKey(suffix)
		} else if suffix, ok := strings.CutPrefix(k, "SIGIL_"); ok {
			mirror = PreferredKey(suffix)
		} else {
			continue
		}
		if _, exists := out[mirror]; !exists {
			out[mirror] = v
		}
	}
	return out
}

// UpdateExistingLegacyAliases mirrors preferred updates only when the legacy
// key already exists in the stored config. Explicit legacy updates win.
func UpdateExistingLegacyAliases(current, updates map[string]string) map[string]string {
	out := make(map[string]string, len(updates)*2)
	maps.Copy(out, updates)
	for k, v := range updates {
		suffix, ok := strings.CutPrefix(k, "AGENTO11Y_")
		if !ok {
			continue
		}
		legacy := LegacyKey(suffix)
		if _, exists := current[legacy]; !exists {
			continue
		}
		if _, exists := out[legacy]; !exists {
			out[legacy] = v
		}
	}
	return out
}

// ParseBoolValue parses a boolean config value against the 1/true/yes/on and
// 0/false/no/off whitelist. ok is false for anything else, so a caller can tell
// an unrecognised value from a false one and report it.
func ParseBoolValue(raw string) (value, ok bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// ParseBool mirrors the SDK's parseBool whitelist (1/true/yes/on). Every other
// value is false, whether it is a recognised negative or a typo.
func ParseBool(raw string) bool {
	value, _ := ParseBoolValue(raw)
	return value
}

// ParseBoolDefault parses a boolean config value, returning def when the value
// is empty or unrecognised. It honours the same whitelist as resolveGuardsBool,
// so callers that read SIGIL_* booleans from a dotenv map (rather than
// os.Getenv) get identical semantics.
func ParseBoolDefault(raw string, def bool) bool {
	value, ok := ParseBoolValue(raw)
	if !ok {
		return def
	}
	return value
}

// EnvOr returns the value of key if non-empty (after trimming), else fallback.
func EnvOr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

// IsLocalEndpoint reports whether endpoint points at the local receiver.
// Local URLs never need real Cloud credentials. The check uses URL parsing
// so attacker-controlled hostnames like localhost.attacker.com do not match.
//
// Callers decide by it whether an import carries the forward marker that keeps
// the daemon from relaying it to Cloud, so it matches the receiver's address
// however it is spelled: localhost in any letter case, and 127.0.0.1 or ::1 in
// any notation net.ParseIP reads, such as [0:0:0:0:0:0:0:1] or
// [::ffff:127.0.0.1]. A fully qualified localhost. does not count: Go's own
// resolver, which release builds use on Linux, sends it to DNS rather than to
// the hosts file. An https URL never counts, because the receiver serves plain
// HTTP.
func IsLocalEndpoint(endpoint string) bool {
	e := strings.TrimSpace(endpoint)
	if e == "" {
		return false
	}
	u, err := url.Parse(e)
	if err != nil || u.Scheme != "http" {
		return false
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback))
}

// LocalAuthPlaceholder is the stand-in credential used for local endpoints,
// which do not validate auth. Consumers that must distinguish a placeholder
// from a real credential (the local daemon's Cloud forwarder refuses to ship
// to a Cloud tenant with it) compare against this constant.
const LocalAuthPlaceholder = "local"

// LocalAuthPlaceholders returns non-empty stand-in auth values for local
// endpoints. The local server does not validate auth, but hook/export code
// still expects these variables to be populated before it proceeds.
func LocalAuthPlaceholders(endpoint, tenantID, authToken string) (string, string) {
	if !IsLocalEndpoint(endpoint) {
		return tenantID, authToken
	}
	if strings.TrimSpace(tenantID) == "" {
		tenantID = LocalAuthPlaceholder
	}
	if strings.TrimSpace(authToken) == "" {
		authToken = LocalAuthPlaceholder
	}
	return tenantID, authToken
}

// ApplyLocalAuthPlaceholders writes local endpoint auth placeholders to the
// process environment. Use this after dotenv loading and before credential
// checks or SDK client construction. Any resolved (or placeholder) value is
// materialized under both branded spellings so a consumer that reads only one
// spelling — such as an older SDK — sees the same credential.
func ApplyLocalAuthPlaceholders() {
	endpoint := Getenv("ENDPOINT")
	tenantID, authToken := LocalAuthPlaceholders(endpoint, Getenv("AUTH_TENANT_ID"), Getenv("AUTH_TOKEN"))
	if tenantID != "" {
		SetBothEnv("AUTH_TENANT_ID", tenantID)
	}
	if authToken != "" {
		SetBothEnv("AUTH_TOKEN", authToken)
	}
}

// MissingEnvVars returns the keys of vars whose values are empty, in the
// order they appear in `order`. Keys not present in `vars` are ignored.
func MissingEnvVars(order []string, vars map[string]string) []string {
	var out []string
	for _, k := range order {
		if v, ok := vars[k]; ok && strings.TrimSpace(v) == "" {
			out = append(out, k)
		}
	}
	return out
}

// ParseExtraTags parses a comma-separated "key=value" string into a tag map.
// Malformed entries (empty keys, missing '=', empty values) are silently
// skipped. Empty input returns nil so callers can short-circuit on the
// zero-extras path.
func ParseExtraTags(s string) map[string]string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	out := make(map[string]string)
	for pair := range strings.SplitSeq(s, ",") {
		k, v, ok := strings.Cut(pair, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if k == "" || v == "" {
			continue
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func ResolveGenerationTransport() (agento11y.GenerationExportProtocol, error) {
	return ResolveGenerationTransportWith(LookupEnv, os.Getenv)
}

func SelectGenerationTransportWith(look Lookup) (agento11y.GenerationExportProtocol, error) {
	raw, key, _ := look("PROTOCOL")
	protocol := agento11y.GenerationExportProtocol(strings.ToLower(strings.TrimSpace(raw)))
	switch protocol {
	case agento11y.GenerationExportProtocolHTTP, agento11y.GenerationExportProtocolGRPC, agento11y.GenerationExportProtocolNone:
		// SDK-only transport choices must not disable shared-binary capture.
		return agento11y.GenerationExportProtocolHTTP, nil
	case "", agento11y.GenerationExportProtocolOTel:
		return agento11y.GenerationExportProtocolOTel, nil
	default:
		if key == "" {
			key = PreferredKey("PROTOCOL")
		}
		return "", fmt.Errorf("unsupported %s=%q: expected http or otel", key, raw)
	}
}

// look resolves branded aliases; exact reads literal keys from the same snapshot.
func ResolveGenerationTransportWith(look Lookup, exact func(string) string) (agento11y.GenerationExportProtocol, error) {
	protocol, err := SelectGenerationTransportWith(look)
	if err != nil {
		return "", err
	}
	if protocol == agento11y.GenerationExportProtocolOTel {
		endpoint, _, _ := look("OTEL_EXPORTER_OTLP_ENDPOINT")
		if strings.TrimSpace(endpoint) == "" {
			endpoint = exact("OTEL_EXPORTER_OTLP_ENDPOINT")
		}
		if err := ValidateGenerationOTLPEndpoint(endpoint); err != nil {
			return "", err
		}
	}
	return protocol, nil
}

// ValidateGenerationOTLPEndpoint requires an explicit HTTP(S) base URL for
// generation export. Do not include the URL in errors: it may contain secrets.
// url.Parse leaves Fragment empty for a bare '#', but appended signal paths become fragments.
func ValidateGenerationOTLPEndpoint(endpoint string) error {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") ||
		u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(endpoint, "#") || u.Opaque != "" {
		return fmt.Errorf("otel generation export requires a valid configured HTTP(S) OTLP base endpoint (AGENTO11Y_OTEL_EXPORTER_OTLP_ENDPOINT or OTEL_EXPORTER_OTLP_ENDPOINT); to export over HTTP, set AGENTO11Y_PROTOCOL=http")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("otel generation export OTLP base endpoint has an invalid port")
		}
	}
	return nil
}

// ResolveAgentName returns the agent identity to attach to generations and
// guard requests: AGENTO11Y_AGENT_NAME, then SIGIL_AGENT_NAME, then def. A
// value that is empty or only whitespace counts as unset, and the returned
// value is trimmed, so a caller never has to trim it again.
//
// def is each adapter's product name, so an unset variable keeps the name
// dashboards and guard rules already filter on. Setting the variable gives a
// single run its own agent name, which is how a test harness keeps its
// generations out of the operator's own data.
func ResolveAgentName(def string) string {
	if v, _, ok := LookupEnv("AGENT_NAME"); ok {
		return v
	}
	return def
}

// ResolveAgentVersion returns the AGENT_VERSION override when one is set in
// either branded family, or def, the version the host reported. It exists so
// a plugin whose host always reports a version (Claude Code's transcript,
// Cursor's session) can still honor the same variable the SDK's client
// falls back to when a generation carries no version at all.
func ResolveAgentVersion(def string) string {
	if v, _, ok := LookupEnv("AGENT_VERSION"); ok {
		return v
	}
	return def
}

// AutoTag names one value the launcher can resolve for the session and attach
// as a client tag. Two variables drive it, both off by default:
// AGENTO11Y_AUTO_CODING_AGENT_TAGS turns the mechanism on, and
// AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES narrows it to some of the supported
// names. With the switch on and no list, every supported name applies.
type AutoTag string

// Suffixes of the two alias families that drive the automatic client tags.
// AutoTagsSuffix is the on/off switch; AutoTagNamesSuffix is the optional
// allowlist. Declared as constants because doctor, the resolver, and the alias
// list all name them.
const (
	AutoTagsSuffix     = "AUTO_CODING_AGENT_TAGS"
	AutoTagNamesSuffix = "AUTO_CODING_AGENT_TAGS_NAMES"
)

const (
	AutoTagUser   AutoTag = "user"
	AutoTagRepo   AutoTag = "repo"
	AutoTagBranch AutoTag = "branch"
)

// AutoTagAll is the shorthand that enables every supported name.
const AutoTagAll = "all"

// AutoTagOrder lists the supported names in the order diagnostics print them.
var AutoTagOrder = []AutoTag{AutoTagUser, AutoTagRepo, AutoTagBranch}

// AllAutoTags returns the set with every supported name enabled. That is what
// the switch means on its own: AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES only
// narrows the set, so leaving it unset resolves all of them.
func AllAutoTags() map[AutoTag]bool {
	out := make(map[AutoTag]bool, len(AutoTagOrder))
	for _, t := range AutoTagOrder {
		out[t] = true
	}
	return out
}

// ParseAutoTags parses AGENTO11Y_AUTO_CODING_AGENT_TAGS_NAMES ("user,repo")
// into the set of enabled names. Matching is case-insensitive and surrounding
// whitespace is trimmed. "all" enables every supported name, which is also
// what an unset list means. Empty entries are skipped; unrecognized names are
// returned separately, lowercased, so a caller can log them and keep going
// with the names it did recognize. Both return values are nil when nothing is
// enabled and nothing was rejected.
func ParseAutoTags(s string) (enabled map[AutoTag]bool, unknown []string) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	for field := range strings.SplitSeq(s, ",") {
		name := strings.ToLower(strings.TrimSpace(field))
		if name == "" {
			continue
		}
		if name == AutoTagAll {
			if enabled == nil {
				enabled = make(map[AutoTag]bool, len(AutoTagOrder))
			}
			maps.Copy(enabled, AllAutoTags())
			continue
		}
		if !slices.Contains(AutoTagOrder, AutoTag(name)) {
			unknown = append(unknown, name)
			continue
		}
		if enabled == nil {
			enabled = make(map[AutoTag]bool, len(AutoTagOrder))
		}
		enabled[AutoTag(name)] = true
	}
	return enabled, unknown
}

// ResolveContentMode returns the effective ContentCaptureMode from
// AGENTO11Y_CONTENT_CAPTURE_MODE (SIGIL_ fallback). Empty values and the
// Default zero-value enum resolve to metadata_only so the explicit fall-back
// is the same regardless of whether the caller forgot to set the variable or
// set it to an unknown label. An invalid preferred value never falls back to
// the legacy spelling.
//
// Invalid (non-empty, unparseable) values are reported via logger when
// non-nil so a typo doesn't silently downgrade behaviour. Hooks must not
// write to stderr, so callers pass their adapter logger here — the helper
// never touches stderr itself.
func ResolveContentMode(logger *log.Logger) agento11y.ContentCaptureMode {
	v, key, _ := LookupEnv("CONTENT_CAPTURE_MODE")
	return ResolveContentModeValue(logger, key, v)
}

// ResolveContentModeValue resolves a ContentCaptureMode from an explicit raw
// value, applying the same empty/unknown -> metadata_only fall-back as
// ResolveContentMode. key names the spelling raw came from and is used only in
// the diagnostic message; an empty key falls back to the preferred spelling.
func ResolveContentModeValue(logger *log.Logger, key, raw string) agento11y.ContentCaptureMode {
	v := strings.TrimSpace(raw)
	if v == "" {
		return agento11y.ContentCaptureModeMetadataOnly
	}
	var mode agento11y.ContentCaptureMode
	if err := mode.UnmarshalText([]byte(v)); err != nil {
		if logger != nil {
			if key == "" {
				key = PreferredKey("CONTENT_CAPTURE_MODE")
			}
			logger.Printf("config: unknown %s=%q; using metadata_only", key, v)
		}
		return agento11y.ContentCaptureModeMetadataOnly
	}
	if mode == agento11y.ContentCaptureModeDefault {
		return agento11y.ContentCaptureModeMetadataOnly
	}
	return mode
}

// ResolveRedactInput reports whether user prompt text should be redacted
// before export. Reads AGENTO11Y_REDACT_INPUT_MESSAGES (SIGIL_ fallback) and
// defaults to true, so prompts are scrubbed without configuration. An
// unrecognised value is reported via logger when non-nil and keeps redaction
// on, so a typo cannot silently disable it. The flag covers the user prompt and
// nothing else. Mirrors plugins/pi/src/config.ts and the OpenCode plugin so one
// ~/.config/agento11y/config.env drives every launcher.
func ResolveRedactInput(logger *log.Logger) bool {
	return ResolveRedactInputWith(logger, LookupEnv)
}

// ResolveRedactInputWith resolves the prompt-redaction flag from an arbitrary
// lookup, applying the same default and diagnostics as ResolveRedactInput.
// Doctor passes a lookup backed by its env snapshot so it reports the value the
// hooks resolve and can name the variable it came from.
func ResolveRedactInputWith(logger *log.Logger, look Lookup) bool {
	return resolveBool(logger, look, "REDACT_INPUT_MESSAGES", true)
}

// GuardsConfig is the resolved guard feature flags for a hook handler.
// Mirrors plugins/pi/src/config.ts::GuardsFeatureConfig so a single
// ~/.config/agento11y/config.env drives both plugins.
type GuardsConfig struct {
	Enabled   bool
	TimeoutMs int
	FailOpen  bool
}

// DefaultGuardsTimeoutMs is the guard check timeout applied when
// SIGIL_GUARDS_TIMEOUT_MS is unset, non-numeric, or non-positive. Exported so
// callers writing config.env (sigil login, the local Settings page) can treat
// this value as "use the default" and omit the key.
const DefaultGuardsTimeoutMs = 1500

const (
	defaultGuardsEnabled  = false
	defaultGuardsFailOpen = true
)

// ResolveGuards reads the GUARDS_ENABLED / GUARDS_TIMEOUT_MS / GUARDS_FAIL_OPEN
// alias families and returns the effective guard configuration. Unset or empty
// values fall back to the defaults (off / 1500ms / fail-open). Unrecognised
// boolean values and non-numeric, zero, or negative timeout values are
// reported via logger when non-nil and fall back to the default — matching
// pi's resolveGuards behaviour so the shared config.env produces identical
// results across plugins. Hooks must not write to stderr, so callers pass
// their adapter logger here.
func ResolveGuards(logger *log.Logger) GuardsConfig {
	return ResolveGuardsWith(logger, LookupEnv)
}

// ResolveGuardsWith resolves the guard configuration from an arbitrary lookup,
// applying the same defaults and diagnostics as ResolveGuards. Doctor passes a
// lookup backed by its env snapshot so it reports the values the hooks resolve
// and can name the variable each one came from.
func ResolveGuardsWith(logger *log.Logger, look Lookup) GuardsConfig {
	cfg := GuardsConfig{
		Enabled:   resolveBool(logger, look, "GUARDS_ENABLED", defaultGuardsEnabled),
		TimeoutMs: DefaultGuardsTimeoutMs,
		FailOpen:  resolveBool(logger, look, "GUARDS_FAIL_OPEN", defaultGuardsFailOpen),
	}
	if v, key, ok := look("GUARDS_TIMEOUT_MS"); ok {
		cfg.TimeoutMs = IntValue(logger, key, v, DefaultGuardsTimeoutMs)
	}
	return cfg
}

// resolveBool reads a boolean config key from a branded alias family through
// look. Unset returns def; an unrecognised value is reported via logger when
// non-nil and also returns def.
func resolveBool(logger *log.Logger, look Lookup, suffix string, def bool) bool {
	raw, key, ok := look(suffix)
	if !ok {
		return def
	}
	return BoolValue(logger, key, raw, def)
}

// IntValue parses a positive config integer from raw. Empty returns def; a
// non-numeric, zero, or negative value is reported via logger (when non-nil)
// and returns def. key is used only in the diagnostic message.
func IntValue(logger *log.Logger, key, raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, ok := ParseIntValue(raw)
	if !ok {
		if logger != nil {
			logger.Printf("config: invalid %s=%q; using %d", key, raw, def)
		}
		return def
	}
	return n
}

// ParseIntValue parses a positive config integer. ok is false for a
// non-numeric, zero, or negative value, which is what IntValue reports and
// falls back on. A caller that only needs to know whether a value would be
// rejected, such as doctor naming the variable to fix, uses this rather than
// restating the rule.
func ParseIntValue(raw string) (value int, ok bool) {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// BoolValue parses a config boolean from raw using the guards whitelist
// (1/true/yes/on => true, 0/false/no/off => false). Empty returns def; an
// unrecognised value is reported via logger (when non-nil) and returns def.
// key is used only in the diagnostic message.
func BoolValue(logger *log.Logger, key, raw string, def bool) bool {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		if logger != nil {
			logger.Printf("config: invalid %s=%q; using %v", key, raw, def)
		}
		return def
	}
}
