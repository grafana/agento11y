package dotenv

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// lineBreaks are the characters the dotenv writer must refuse. The parser
// reads one physical line at a time and does not understand escapes, so a
// newline inside a value becomes another KEY=value line. Carriage returns
// and Unicode line breaks are refused with it: quoting them still leaves a
// line break the parser does not treat as part of one value.
var lineBreaks = []struct {
	name string
	br   string
}{
	{name: "lf", br: "\n"},
	{name: "crlf", br: "\r\n"},
	{name: "cr", br: "\r"},
	{name: "nel", br: "\u0085"},
	{name: "line-separator", br: "\u2028"},
	{name: "paragraph-separator", br: "\u2029"},
}

// injectedLine is a setting login refuses when it appears as its own line in
// a pasted block. A value that contains a line break must not be able to
// create it through a different key.
func injectedLine(br string) string {
	return "https://cloud.example.test" + br + "AGENTO11Y_LOCAL=true" + br + "AGENTO11Y_BIN=/tmp/agento11y-injected" + br + "AGENTO11Y_LOCAL_WEB_DIR=/tmp/agento11y-web" + br + "AGENTO11Y_LOCAL_ALLOWED_HOSTS=evil.example"
}

func TestWriteDotenv_RejectsLineBreaks(t *testing.T) {
	for _, br := range lineBreaks {
		t.Run(br.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.env")
			const seed = "AGENTO11Y_AUTH_TOKEN=placeholder-token\nAGENTO11Y_ENDPOINT=https://cloud.example.test\n"
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read seed: %v", err)
			}

			err = WriteDotenv(path, map[string]string{
				"AGENTO11Y_ENDPOINT": injectedLine(br.br),
			}, nil)
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read after: %v", readErr)
			}
			if err == nil {
				t.Fatalf("WriteDotenv accepted a line break; LoadDotenv = %#v\nfile:\n%s", LoadDotenv(path, nil), after)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("rejected write changed config.env\nbefore: %q\nafter:  %q", before, after)
			}
			assertNoInjectedKeys(t, after)
		})
	}
}

func TestWriteDotenv_RejectsQuotedLineBreaks(t *testing.T) {
	// A space or a quote makes the writer wrap the value. The wrap still
	// contains the raw line break, and the parser does not join lines.
	values := []string{
		"https://cloud.example.test/a b\nAGENTO11Y_LOCAL=true\nAGENTO11Y_BIN=/tmp/agento11y-injected",
		"https://cloud.example.test/a\"b\nAGENTO11Y_LOCAL=true\nAGENTO11Y_BIN=/tmp/agento11y-injected",
		"https://cloud.example.test/a'b\nAGENTO11Y_LOCAL=true\nAGENTO11Y_BIN=/tmp/agento11y-injected",
	}
	for i, value := range values {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "config.env")
			if err := os.WriteFile(path, []byte("AGENTO11Y_ENDPOINT=https://cloud.example.test\n"), 0o600); err != nil {
				t.Fatalf("seed: %v", err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read seed: %v", err)
			}
			err = WriteDotenv(path, map[string]string{"AGENTO11Y_ENDPOINT": value}, nil)
			after, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatalf("read after: %v", readErr)
			}
			if err == nil {
				t.Fatalf("WriteDotenv accepted a quoted line break\nfile:\n%s", after)
			}
			if !bytes.Equal(before, after) {
				t.Fatalf("rejected write changed config.env\nbefore: %q\nafter:  %q", before, after)
			}
			assertNoInjectedKeys(t, after)
		})
	}
}

func TestUpdateDotenv_RejectsLineBreaksWithoutWriting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "config.env")
	err := UpdateDotenv(path, func(map[string]string) map[string]string {
		return map[string]string{"AGENTO11Y_USER_ID": injectedLine("\n")}
	}, nil)
	if err == nil {
		t.Fatal("UpdateDotenv accepted a line break")
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("rejected update created %s: %v", path, statErr)
	}
}

func TestRenderManaged_RejectsLineBreaks(t *testing.T) {
	for _, br := range lineBreaks {
		t.Run(br.name, func(t *testing.T) {
			_, err := RenderManaged(map[string]string{
				"AGENTO11Y_USER_ID": injectedLine(br.br),
			})
			if err == nil {
				t.Fatal("RenderManaged accepted a line break")
			}
		})
	}
}

func assertNoInjectedKeys(t *testing.T, file []byte) {
	t.Helper()
	loaded, err := ParseDotenv(bytes.NewReader(file))
	if err != nil {
		t.Fatalf("ParseDotenv: %v", err)
	}
	for _, key := range []string{
		"AGENTO11Y_LOCAL",
		"AGENTO11Y_BIN",
		"AGENTO11Y_LOCAL_WEB_DIR",
		"AGENTO11Y_LOCAL_ALLOWED_HOSTS",
		"SIGIL_LOCAL",
		"SIGIL_BIN",
		"SIGIL_LOCAL_WEB_DIR",
		"SIGIL_LOCAL_ALLOWED_HOSTS",
	} {
		if _, ok := loaded[key]; ok {
			t.Errorf("parsed %s from a value that was not that key", key)
		}
	}
	for _, line := range strings.Split(string(file), "\n") {
		trimmed := strings.TrimSpace(line)
		for _, key := range []string{"AGENTO11Y_BIN", "AGENTO11Y_LOCAL", "SIGIL_BIN", "SIGIL_LOCAL"} {
			if strings.HasPrefix(trimmed, key+"=") {
				t.Errorf("file contains injected line %q", trimmed)
			}
		}
	}
}
