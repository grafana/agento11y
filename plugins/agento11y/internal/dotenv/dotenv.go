// Package dotenv loads KEY=value pairs from the launcher config file
// (see FilePath) and writes them into the process environment where the OS
// env is empty.
//
// This lets hooks pick up branded credentials when the agent runs them under
// a stripped environment (e.g. Cursor's hook runtime, Codex's headless mode).
package dotenv

import (
	"bufio"
	"io"
	"log"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/grafana/agento11y/plugins/agento11y/internal/envconfig"
	"github.com/grafana/agento11y/plugins/agento11y/internal/xdg"
)

const (
	// appName is the preferred config directory name.
	appName = "agento11y"
	// legacyAppName is the pre-rename config directory, still read during
	// the transition so existing installs keep working. Old binaries only
	// know this path, so the file is never moved or copied.
	legacyAppName = "sigil"
)

// FilePath returns the dotenv config path:
// $XDG_CONFIG_HOME/agento11y/config.env if that file exists, otherwise the
// legacy $XDG_CONFIG_HOME/sigil/config.env if that exists, otherwise the new
// path (with the usual xdg config-root fallbacks). Preferring the new path
// when both exist mirrors the AGENTO11Y_* > SIGIL_* env precedence. Writers
// (login, the local settings server) use the same resolution so reads and
// writes stay on one file.
func FilePath() string {
	preferred := xdg.ConfigFilePath(appName, "config.env")
	if _, err := os.Stat(preferred); err == nil {
		return preferred
	}
	legacy := xdg.ConfigFilePath(legacyAppName, "config.env")
	if _, err := os.Stat(legacy); err == nil {
		return legacy
	}
	return preferred
}

// HasCredentials reports whether the branded credentials are populated in the
// OS env under either spelling. Call after ApplyEnv so dotenv-supplied values
// are visible.
func HasCredentials() bool {
	return envconfig.Getenv("ENDPOINT") != "" &&
		envconfig.Getenv("AUTH_TENANT_ID") != "" &&
		envconfig.Getenv("AUTH_TOKEN") != ""
}

// HasExportCredentials reports whether generation export has the credentials
// for its selected auth mode: an endpoint and tenant, plus a token unless the
// mode is tenant or none (or unset). Every agent shares this rule.
func HasExportCredentials() bool {
	return envconfig.Getenv("ENDPOINT") != "" && envconfig.Getenv("AUTH_TENANT_ID") != "" &&
		(envconfig.Getenv("AUTH_TOKEN") != "" || AllowsTenantOnlyAuthMode(envconfig.Getenv("AUTH_MODE")))
}

// AllowsTenantOnlyAuthMode reports whether the auth mode can export without a
// token.
func AllowsTenantOnlyAuthMode(mode string) bool {
	mode = strings.TrimSpace(mode)
	return mode == "" || strings.EqualFold(mode, "tenant") || strings.EqualFold(mode, "none")
}

// ApplyEnv loads the dotenv file (see FilePath) and merges it into the
// process environment by the rules of Resolve. Returns the parsed dotenv map
// for callers that need to introspect (tests).
func ApplyEnv(logger *log.Logger) map[string]string {
	fileEnv := LoadDotenv(FilePath(), logger)
	for k, v := range Resolve(os.Environ(), fileEnv) {
		if os.Getenv(k) != v {
			_ = os.Setenv(k, v)
		}
	}
	return fileEnv
}

// Resolve returns the environment that merging file into environ leaves,
// without changing the process environment. environ holds KEY=value entries,
// as os.Environ returns them, and file is a parsed dotenv map. Supported alias
// families resolve source-first, spelling-second:
//
//	shell AGENTO11Y_* > shell SIGIL_* > file AGENTO11Y_* > file SIGIL_*
//
// so a shell export always beats a config.env entry even across spellings.
// The winning value is materialized under BOTH names so downstream readers and
// child processes (including old binaries that only read SIGIL_*) observe one
// consistent value. Blank or whitespace-only values count as unset at every
// step. Keys outside the alias registry keep the old exact-key semantics:
// the file value is applied only where the OS env is empty.
//
// On Windows, keys from both sources are upper-cased, because variable names
// there do not depend on case.
func Resolve(environ []string, file map[string]string) map[string]string {
	return resolve(environ, file, runtime.GOOS == "windows")
}

func resolve(environ []string, file map[string]string, foldCase bool) map[string]string {
	if foldCase {
		file = upperKeys(file)
	}
	out := make(map[string]string, len(environ)+len(file))
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		if foldCase {
			k = strings.ToUpper(k)
		}
		// os.Getenv returns the first entry for a key that appears twice.
		if _, seen := out[k]; !seen {
			out[k] = v
		}
	}

	aliasKeys := map[string]bool{}
	for _, suffix := range envconfig.AliasSuffixes {
		preferred := envconfig.PreferredKey(suffix)
		legacy := envconfig.LegacyKey(suffix)
		aliasKeys[preferred] = true
		aliasKeys[legacy] = true

		for _, candidate := range []string{
			strings.TrimSpace(out[preferred]),
			strings.TrimSpace(out[legacy]),
			strings.TrimSpace(file[preferred]),
			strings.TrimSpace(file[legacy]),
		} {
			if candidate != "" {
				out[preferred], out[legacy] = candidate, candidate
				break
			}
		}
	}

	for k, v := range file {
		if aliasKeys[k] || strings.TrimSpace(out[k]) != "" {
			continue
		}
		out[k] = v
	}
	return out
}

// upperKeys returns file with upper-case keys. When two keys differ only in
// case, the first in sorted order wins, which is the upper-case spelling when
// the file has it. So the result does not depend on map order.
func upperKeys(file map[string]string) map[string]string {
	out := make(map[string]string, len(file))
	for _, k := range slices.Sorted(maps.Keys(file)) {
		u := strings.ToUpper(k)
		if _, taken := out[u]; !taken {
			out[u] = file[k]
		}
	}
	return out
}

// LoadDotenv parses the file at path, ignoring read errors: a missing,
// unopenable, or partly unreadable file yields whatever could be parsed (often
// nothing). Callers that must distinguish "no file" from "could not read the
// file" want ReadDotenv instead.
func LoadDotenv(path string, logger *log.Logger) map[string]string {
	out, _ := ReadDotenv(path, logger)
	return out
}

// ReadDotenv parses the file at path and reports read failures. A missing file
// returns an empty map and a nil error; an open or scan failure returns the
// pairs parsed so far and the error (also logged). Only keys matching
// AllowedDotenvKey are honoured — defense-in-depth so a stray entry can't
// override unrelated process state.
//
// See ParseDotenv for the accepted format.
func ReadDotenv(path string, logger *log.Logger) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]string{}, nil
		}
		if logger != nil {
			logger.Printf("dotenv: read %s: %v", path, err)
		}
		return map[string]string{}, err
	}
	defer func() { _ = f.Close() }()

	out, err := ParseDotenv(f)
	if err != nil && logger != nil {
		logger.Printf("dotenv: scan %s: %v", path, err)
	}
	return out, err
}

// ParseDotenv parses dotenv content from r under the same rules ReadDotenv
// applies to a file: only keys matching AllowedDotenvKey are returned, and a
// read failure returns the pairs parsed so far together with the error.
// `agento11y login` uses it for a pasted credentials block.
//
// Format:
//   - `KEY=value` one pair per line
//   - `# comment` lines and a trailing ` # comment` (after a space or tab) on
//     unquoted values
//   - optional single- or double-quoted values
//   - optional leading `export ` prefix (any blank after export)
//   - an optional UTF-8 byte order mark at the start
func ParseDotenv(r io.Reader) (map[string]string, error) {
	out := map[string]string{}
	scanner := bufio.NewScanner(r)
	for n := 0; scanner.Scan(); n++ {
		text := scanner.Text()
		if n == 0 {
			// Windows Notepad starts a UTF-8 file with a byte order mark.
			text = strings.TrimPrefix(text, "\ufeff")
		}
		line := strings.TrimSpace(text)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// The shell takes any blank after export, a tab included.
		if rest, ok := strings.CutPrefix(line, "export"); ok && strings.TrimLeftFunc(rest, unicode.IsSpace) != rest {
			line = strings.TrimSpace(rest)
		}
		key, rest, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(key)
		if !ok || key == "" || !AllowedDotenvKey(key) {
			continue
		}
		value := parseDotenvValue(strings.TrimSpace(rest))
		if value != "" {
			out[key] = value
		}
	}
	if err := scanner.Err(); err != nil {
		return out, err
	}
	return out, nil
}

// AllowedDotenvKey limits which keys the dotenv loader will copy into the
// process environment. AGENTO11Y_*, SIGIL_*, and a small set of OTEL_* vars
// are recognised. OTEL_EXPORTER_OTLP_PROTOCOL is left out because the launcher
// only speaks HTTP (see internal/emit).
func AllowedDotenvKey(key string) bool {
	if strings.HasPrefix(key, "AGENTO11Y_") || strings.HasPrefix(key, "SIGIL_") {
		return true
	}
	switch key {
	case "OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_HEADERS",
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_SERVICE_NAME":
		return true
	default:
		return false
	}
}

// parseDotenvValue strips surrounding quotes (if both ends match) and a
// trailing ` # comment` (after a space or tab) from an unquoted value. Quoted
// values keep their inner whitespace and any `#` characters verbatim —
// including on a quoted value followed by an inline comment like
// `KEY="x" # comment`.
func parseDotenvValue(v string) string {
	if len(v) >= 2 {
		first := v[0]
		if first == '"' || first == '\'' {
			if end := strings.IndexByte(v[1:], first); end >= 0 {
				return v[1 : 1+end]
			}
		}
	}
	// A tab before the comment counts as a space; both are one byte, so the
	// index holds for v.
	if hashIdx := strings.Index(strings.ReplaceAll(v, "\t", " "), " #"); hashIdx >= 0 {
		v = strings.TrimRight(v[:hashIdx], " \t")
	}
	return v
}
