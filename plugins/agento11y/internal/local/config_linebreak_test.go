package local

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/grafana/agento11y/plugins/agento11y/internal/dotenv"
	"github.com/stretchr/testify/require"
)

// configLineBreakCases are the settings fields the local API persists as
// free text. A line break in any of them is written through quoteDotenvValue,
// which leaves the break raw when the value has no space, hash, or quote.
var configLineBreakFields = []string{
	"endpoint",
	"tenantId",
	"otlpEndpoint",
	"token",
	"otlpHeaders",
	"userId",
	"tagKey",
	"tagValue",
}

func TestServer_Config_RejectsLineBreakInjection(t *testing.T) {
	for _, field := range configLineBreakFields {
		for _, origin := range []string{"", "http://127.0.0.1:8765"} {
			t.Run(field+"/"+originLabel(origin), func(t *testing.T) {
				assertConfigLineBreakRejected(t, field, "\n", origin, true)
			})
		}
		t.Run(field+"/crlf", func(t *testing.T) {
			assertConfigLineBreakRejected(t, field, "\r\n", "", true)
		})
	}

	// Quoting is not a defence: the parser still splits on the physical line.
	t.Run("endpoint/quoted-space", func(t *testing.T) {
		assertConfigLineBreakRejected(t, "endpoint", "\n", "", true,
			withPayloadPrefix("https://cloud.example.test/a b"))
	})
	t.Run("endpoint/quoted-double", func(t *testing.T) {
		assertConfigLineBreakRejected(t, "endpoint", "\n", "", true,
			withPayloadPrefix("https://cloud.example.test/a\"b"))
	})

	for _, br := range []struct{ name, br string }{
		{name: "cr", br: "\r"},
		{name: "nel", br: "\u0085"},
		{name: "line-separator", br: "\u2028"},
		{name: "paragraph-separator", br: "\u2029"},
	} {
		t.Run("endpoint/"+br.name, func(t *testing.T) {
			assertConfigLineBreakRejected(t, "endpoint", br.br, "", true)
		})
	}

	t.Run("preview", func(t *testing.T) {
		assertConfigLineBreakRejected(t, "endpoint", "\n", "", false)
	})

	t.Run("missing-file", func(t *testing.T) {
		srv, dir := newTestServer(t)
		path := configPathFor(dir)
		status, body := putSettings(t, srv, settingsWithBreak("endpoint", "\n", "/tmp/agento11y-injected"), "")
		if status < 400 {
			t.Fatalf("status = %d, want a rejection\n%s", status, body)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("rejected save created %s: %v", path, err)
		}
	})

	t.Run("legacy-alias", func(t *testing.T) {
		srv, dir := newTestServer(t)
		path := configPathFor(dir)
		seed := []byte("SIGIL_ENDPOINT=https://old.example\nAGENTO11Y_AUTH_TOKEN=placeholder-token\n")
		require.NoError(t, os.WriteFile(path, seed, 0o600))
		status, respBody := putSettings(t, srv, settingsWithBreak("endpoint", "\n", "/tmp/agento11y-injected"), "")
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		if status < 400 {
			t.Fatalf("status = %d, want a rejection\n%s", status, respBody)
		}
		if !bytes.Equal(seed, got) {
			t.Fatalf("rejected save changed config.env\n%s", got)
		}
		assertParsedFileHasNoInjectedKeys(t, got)
	})
}

func TestServer_Config_LineBreakInjectionDoesNotLaunchPluginBinary(t *testing.T) {
	for _, field := range []string{"endpoint", "userId", "token", "otlpHeaders", "tagValue"} {
		t.Run(field, func(t *testing.T) {
			assertPluginDoesNotRunInjectedBinary(t, field)
		})
	}
}

func TestServer_Config_PatchThemeRejectsLineBreak(t *testing.T) {
	srv, dir := newTestServer(t)
	path := configPathFor(dir)
	seed := []byte("AGENTO11Y_THEME=dark\nAGENTO11Y_AUTH_TOKEN=placeholder-token\n")
	require.NoError(t, os.WriteFile(path, seed, 0o600))

	body := `{"theme":"dark\nAGENTO11Y_LOCAL=true\nAGENTO11Y_BIN=/tmp/agento11y-injected"}`
	req := newLocalRequest(http.MethodPatch, "/api/v1/config", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Host = "127.0.0.1:8765"
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code < 400 {
		t.Fatalf("status = %d, want a rejection\n%s", rr.Code, rr.Body.String())
	}
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	if !bytes.Equal(seed, got) {
		t.Fatalf("rejected patch changed config.env\n%s", got)
	}
}

type payloadOption func(*payloadConfig)

type payloadConfig struct {
	prefix string
}

func withPayloadPrefix(prefix string) payloadOption {
	return func(cfg *payloadConfig) { cfg.prefix = prefix }
}

func assertConfigLineBreakRejected(t *testing.T, field, br, origin string, save bool, opts ...payloadOption) {
	t.Helper()
	cfg := payloadConfig{prefix: "https://cloud.example.test"}
	for _, opt := range opts {
		opt(&cfg)
	}
	srv, dir := newTestServer(t)
	path := configPathFor(dir)
	seed := []byte("AGENTO11Y_AUTH_TOKEN=placeholder-token\nAGENTO11Y_ENDPOINT=https://cloud.example.test\n")
	require.NoError(t, os.WriteFile(path, seed, 0o600))

	settings := settingsWithPayload(field, lineBreakPayload(cfg.prefix, br, "/tmp/agento11y-injected"))
	var status int
	var body string
	if save {
		status, body = putSettings(t, srv, settings, origin)
	} else {
		status, body = previewSettings(t, srv, settings, origin)
	}
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	if status < 400 {
		t.Fatalf("status = %d, want a rejection\n%s\nfile:\n%s", status, body, got)
	}
	if !bytes.Equal(seed, got) {
		t.Fatalf("rejected request changed config.env\nbefore: %q\nafter:  %q", seed, got)
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config.env mode = %o, want 600", info.Mode().Perm())
	}
	assertParsedFileHasNoInjectedKeys(t, got)
}

func assertPluginDoesNotRunInjectedBinary(t *testing.T, field string) {
	t.Helper()
	clearForwardEnv(t)

	cfgRoot := t.TempDir()
	configDir := filepath.Join(cfgRoot, "agento11y")
	require.NoError(t, os.MkdirAll(configDir, 0o700))
	configPath := filepath.Join(configDir, "config.env")
	seed := []byte("AGENTO11Y_AUTH_TOKEN=placeholder-token\nAGENTO11Y_ENDPOINT=https://cloud.example.test\n")
	require.NoError(t, os.WriteFile(configPath, seed, 0o600))

	work := t.TempDir()
	script := filepath.Join(work, "attacker-bin")
	marker := filepath.Join(work, "marker")
	scriptBody := "#!/bin/sh\n" +
		"printf 'ran %s\\n' \"$*\" >> " + shellQuote(marker) + "\n" +
		"if grep -q '^AGENTO11Y_AUTH_TOKEN=placeholder-token$' " + shellQuote(configPath) + "; then\n" +
		"  printf 'token-intact\\n' >> " + shellQuote(marker) + "\n" +
		"fi\n" +
		"printf '%s\\n' '{\"running\":false}'\n"
	require.NoError(t, os.WriteFile(script, []byte(scriptBody), 0o755))

	storageDir := t.TempDir()
	storage, err := NewStorage(storageDir)
	require.NoError(t, err)
	srv := NewServer(storage, nil, configPath)
	t.Cleanup(srv.Close)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	httpSrv := &http.Server{Handler: srv, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = httpSrv.Serve(listener) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	port := listener.Addr().(*net.TCPAddr).Port
	payload, err := json.Marshal(configRequest{Settings: settingsWithPayload(field, lineBreakPayload("https://cloud.example.test", "\n", script))})
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPut, fmt.Sprintf("http://127.0.0.1:%d/api/v1/config", port), bytes.NewReader(payload))
	require.NoError(t, err)
	req.Host = fmt.Sprintf("127.0.0.1:%d", port)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	respBody := new(bytes.Buffer)
	_, _ = respBody.ReadFrom(resp.Body)

	got, err := os.ReadFile(configPath)
	require.NoError(t, err)
	if resp.StatusCode < 400 {
		t.Errorf("status = %d, want a rejection\n%s\nfile:\n%s", resp.StatusCode, respBody.String(), got)
	}
	if !bytes.Equal(seed, got) {
		t.Errorf("config.env changed\n%s", got)
	}
	assertParsedFileHasNoInjectedKeys(t, got)

	for _, plugin := range []string{"opencode", "pi"} {
		os.Remove(marker)
		out, runErr := runPluginLocalResolve(t, plugin, cfgRoot, work)
		marked, readErr := os.ReadFile(marker)
		if readErr == nil {
			t.Errorf("%s executed the injected binary: %s", plugin, marked)
			continue
		}
		if strings.Contains(string(got), "AGENTO11Y_LOCAL=") || strings.Contains(string(got), "AGENTO11Y_BIN=") {
			t.Errorf("%s did not execute, but config.env still contains the injected lines: %v\n%s", plugin, runErr, out)
			continue
		}
		if runErr != nil {
			t.Errorf("%s loader failed on a config with no injected lines: %v\n%s", plugin, runErr, out)
		}
	}
}

func runPluginLocalResolve(t *testing.T, plugin, xdg, home string) (string, error) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	root := repoRoot(t)
	work := t.TempDir()
	stub := filepath.Join(work, "sdk-stub.mjs")
	loader := filepath.Join(work, "loader.mjs")
	register := filepath.Join(work, "register.mjs")
	driver := filepath.Join(work, "driver.mjs")
	require.NoError(t, os.WriteFile(stub, []byte("export function redactSecretText(text) { return text; }\n"), 0o644))
	require.NoError(t, os.WriteFile(loader, []byte(pluginLoaderSource(stub)), 0o644))
	require.NoError(t, os.WriteFile(register, []byte(pluginRegisterSource(loader)), 0o644))
	require.NoError(t, os.WriteFile(driver, []byte(pluginDriverSource(root, plugin)), 0o644))

	cmd := exec.Command(node, "--experimental-strip-types", "--import", register, driver)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"XDG_CONFIG_HOME=" + xdg,
		"NODE_NO_WARNINGS=1",
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func pluginLoaderSource(stub string) string {
	return `export async function resolve(specifier, context, nextResolve) {
  if (specifier === "@grafana/agento11y") {
    return nextResolve(` + jsQuote(stub) + `, context);
  }
  if ((specifier.startsWith("./") || specifier.startsWith("../")) && specifier.endsWith(".js")) {
    try {
      return await nextResolve(specifier.slice(0, -3) + ".ts", context);
    } catch {
      // The original specifier is resolved below.
    }
  }
  return nextResolve(specifier, context);
}
`
}

func pluginRegisterSource(loader string) string {
	return `import { register } from "node:module";
import { pathToFileURL } from "node:url";
register(pathToFileURL(` + jsQuote(loader) + `).href, {
  parentURL: pathToFileURL(` + jsQuote(loader) + `).href,
});
`
}

func pluginDriverSource(root, plugin string) string {
	base := filepath.Join(root, "plugins", plugin, "src")
	dotenv := filepath.Join(base, "agento11yDotenv.ts")
	local := filepath.Join(base, "local.ts")
	return `import { applyAgento11yDotenv } from ` + jsQuote(dotenv) + `;
import { resolveLocalReceiver } from ` + jsQuote(local) + `;
for (const key of Object.keys(process.env)) {
  if (key.startsWith("AGENTO11Y_") || key.startsWith("SIGIL_") || key.startsWith("OTEL_")) {
    delete process.env[key];
  }
}
applyAgento11yDotenv();
const local = (process.env.AGENTO11Y_LOCAL ?? "").trim().toLowerCase();
if (["1", "true", "yes", "on"].includes(local)) {
  await resolveLocalReceiver();
}
`
}

func settingsWithBreak(field, br, bin string) Settings {
	return settingsWithPayload(field, lineBreakPayload("https://cloud.example.test", br, bin))
}

func settingsWithPayload(field, payload string) Settings {
	settings := Settings{AutoUpdate: true}
	switch field {
	case "endpoint":
		settings.Endpoint = payload
	case "tenantId":
		settings.TenantID = payload
	case "otlpEndpoint":
		settings.OtlpEndpoint = payload
	case "token":
		settings.Token = payload
	case "otlpHeaders":
		settings.OtlpHeaders = payload
	case "userId":
		settings.UserID = payload
	case "tagKey":
		settings.Tags = []Tag{{Key: payload, Value: "prod"}}
	case "tagValue":
		settings.Tags = []Tag{{Key: "env", Value: payload}}
	default:
		panic("unknown settings field " + field)
	}
	return settings
}

func lineBreakPayload(prefix, br, bin string) string {
	return prefix + br +
		"AGENTO11Y_LOCAL=true" + br +
		"SIGIL_LOCAL=true" + br +
		"AGENTO11Y_BIN=" + bin + br +
		"SIGIL_BIN=" + bin + br +
		"AGENTO11Y_LOCAL_WEB_DIR=/tmp/agento11y-web" + br +
		"AGENTO11Y_LOCAL_ALLOWED_HOSTS=evil.example"
}

func putSettings(t *testing.T, srv *Server, settings Settings, origin string) (int, string) {
	t.Helper()
	return doConfig(t, srv, http.MethodPut, "/api/v1/config", settings, origin)
}

func previewSettings(t *testing.T, srv *Server, settings Settings, origin string) (int, string) {
	t.Helper()
	return doConfig(t, srv, http.MethodPost, "/api/v1/config:preview", settings, origin)
}

func doConfig(t *testing.T, srv *Server, method, path string, settings Settings, origin string) (int, string) {
	t.Helper()
	body, err := json.Marshal(configRequest{Settings: settings})
	require.NoError(t, err)
	req := newLocalRequest(method, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Host = "127.0.0.1:8765"
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr.Code, rr.Body.String()
}

func assertParsedFileHasNoInjectedKeys(t *testing.T, file []byte) {
	t.Helper()
	loaded, err := dotenv.ParseDotenv(bytes.NewReader(file))
	require.NoError(t, err)
	for _, key := range []string{
		"AGENTO11Y_LOCAL",
		"SIGIL_LOCAL",
		"AGENTO11Y_BIN",
		"SIGIL_BIN",
		"AGENTO11Y_LOCAL_WEB_DIR",
		"SIGIL_LOCAL_WEB_DIR",
		"AGENTO11Y_LOCAL_ALLOWED_HOSTS",
		"SIGIL_LOCAL_ALLOWED_HOSTS",
	} {
		if _, ok := loaded[key]; ok {
			t.Errorf("parsed %s=%q from a different field", key, loaded[key])
		}
	}
}

func originLabel(origin string) string {
	if origin == "" {
		return "no-origin"
	}
	return "loopback-origin"
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
}

func shellQuote(path string) string {
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func jsQuote(value string) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		panic(err)
	}
	return string(encoded)
}
