package agento11y

import (
	"encoding/json"
	"strings"
	"testing"
)

func placeholderToken() string {
	// Obvious placeholder. It matches the tier-1 grafana cloud token pattern.
	return "glc_" + strings.Repeat("a", 24)
}

func escapeTokenInJSON(jsonText, token string) string {
	text := jsonText
	start := 0
	for start < len(text) {
		at := strings.Index(text[start:], token)
		if at < 0 {
			break
		}
		at += start
		text = text[:at] + `\u` + hexCodeUnit(text[at]) + text[at+1:]
		start = at + 6
	}
	return text
}

func hexCodeUnit(b byte) string {
	const digits = "0123456789abcdef"
	return string([]byte{'0', '0', digits[b>>4], digits[b&0x0f]})
}

func toolPayload(token string) any {
	return map[string]any{
		"note":  token,
		"extra": []any{token},
		"nested": map[string]any{
			"value": "prefix " + token + " suffix",
		},
	}
}

func escapedToolJSON(t *testing.T, token string) (compact, spaced string) {
	t.Helper()
	raw, err := json.Marshal(toolPayload(token))
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	spacedRaw, err := json.MarshalIndent(toolPayload(token), "", "  ")
	if err != nil {
		t.Fatalf("marshal spaced payload: %v", err)
	}
	compact = escapeTokenInJSON(string(raw), token)
	spaced = escapeTokenInJSON(string(spacedRaw), token)
	var decoded any
	if err := json.Unmarshal([]byte(compact), &decoded); err != nil {
		t.Fatalf("compact fixture is not JSON: %v", err)
	}
	if err := json.Unmarshal([]byte(spaced), &decoded); err != nil {
		t.Fatalf("spaced fixture is not JSON: %v", err)
	}
	if strings.Contains(compact, token) || strings.Contains(spaced, token) {
		t.Fatal("fixture still contains the placeholder in raw JSON")
	}
	return compact, spaced
}

func decodedStrings(value any, found *[]string) {
	switch typed := value.(type) {
	case string:
		*found = append(*found, typed)
	case []any:
		for _, entry := range typed {
			decodedStrings(entry, found)
		}
	case map[string]any:
		for _, entry := range typed {
			decodedStrings(entry, found)
		}
	}
}

func assertParsedJSONOmitsToken(t *testing.T, raw []byte, token string) {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("expected JSON payload, got empty")
	}
	var parsed any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("exported payload is not JSON: %v\n%s", err, raw)
	}
	var found []string
	decodedStrings(parsed, &found)
	for _, decoded := range found {
		if strings.Contains(decoded, token) {
			t.Fatalf("parsed JSON recovered the placeholder: %q", decoded)
		}
	}
	if !strings.Contains(string(raw), "[REDACTED:") {
		t.Fatalf("exported JSON has no redaction marker: %s", raw)
	}
}

func TestRedactToolPayload(t *testing.T) {
	token := placeholderToken()
	escaped := `\u0067` + token[1:]
	const marker = `[REDACTED:grafana-cloud-token]`
	const field = `[REDACTED:json-secret-field]`
	quote := func(s string) string {
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	document := " {\n  " + `"\u0061pi_key" : "one\"two", "n":900719925474099312345, "n":-1.2300e+999, "same":"` + escaped + `", "same":"keep\u0020me" } `
	want := " {\n  " + `"\u0061pi_key" : "` + field + `", "n":900719925474099312345, "n":-1.2300e+999, "same":"` + marker + `", "same":"keep\u0020me" } `
	const splitPEM = `{"lines":["before -----\u0042EGIN RSA PRIVATE KEY-----","fake-body","-----END RSA PRIVATE KEY----- after"],"keep":1.20}`
	const maskedPEM = `{"lines":["before [REDACTED:private-key]","[REDACTED:private-key]","[REDACTED:private-key] after"],"keep":1.20}`
	for _, tc := range []struct {
		name, input, want string
	}{
		{"split PEM", splitPEM, maskedPEM},
		{"wrapped split PEM", quote(splitPEM), quote(maskedPEM)},
		{
			"split PEM delimiters across fields",
			`{"first":"\u002d----BEG","second":"IN PRIVATE KEY-----body-----END PRIVATE KEY---","last":"--","note":"keep"}`,
			`{"first":"[REDACTED:private-key]","second":"[REDACTED:private-key]","last":"[REDACTED:private-key]","note":"keep"}`,
		},
		{"formatted duplicate members", document, want},
		{"joined blocks", "before\n" + document + "\n" + `"` + escaped + `"`, "before\n" + want + "\n" + quote(marker)},
		{"wrapped joined blocks", quote(document + "\nafter"), quote(want + "\nafter")},
		{"string wrapper", "\t" + quote(document) + "\n", "\t" + quote(want) + "\n"},
		{"quoted scalar", `"` + escaped + `"`, quote(marker)},
		{"escaped name", `[{"` + escaped + `":[true,null,"` + escaped + `"]}]`, `[{"` + marker + `":[true,null,"` + marker + `"]}]`},
		{"duplicate secret fields", `{"Token":"one","Token":"two"}`, `{"Token":"` + field + `","Token":"` + field + `"}`},
		{"SDK key policy", `{"password":"","TOKEN":["keep"],"secret":0,"cookie":"opaque","authorization":"opaque"}`, `{"password":"","TOKEN":["keep"],"secret":0,"cookie":"opaque","authorization":"opaque"}`},
		{"text fallback", `{} trailing ` + token, `{} trailing ` + marker},
		{"decoded text", `{"line":"PASSWORD\u003dhidden"}`, `{"line":"PASSWORD=[REDACTED:env-secret-value]"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := redactToolPayload([]byte(tc.input), true)
			if string(got) != tc.want {
				t.Fatalf("got %s, want %s", got, tc.want)
			}
			if twice := redactToolPayload(got, true); string(twice) != tc.want {
				t.Fatalf("second pass changed payload: %s", twice)
			}
		})
	}
}

func TestRedactToolPayloadEmailOption(t *testing.T) {
	const input = `{"name":"alice\u0040example.org"}`
	if got := string(redactToolPayload([]byte(input), false)); got != input {
		t.Fatalf("email redaction disabled: %s", got)
	}
	if got := string(redactToolPayload([]byte(input), true)); got != `{"name":"[REDACTED:email]"}` {
		t.Fatalf("email redaction enabled: %s", got)
	}
}

func TestToolJSONProcessingFailureIsClosed(t *testing.T) {
	// json.Valid accepts malformed UTF-8, but decoding it would silently lose data.
	bad := `{"secret":"opaque","other":"` + "\xff" + `"}`
	if !json.Valid([]byte(bad)) {
		t.Fatal("fixture must pass JSON validation")
	}
	msg := Message{Parts: []Part{
		ToolCallPart(ToolCall{InputJSON: []byte(bad)}),
		ToolResultPart(ToolResult{Content: bad, ContentJSON: []byte(bad)}),
		TextPart("keep this"),
	}}
	sanitizeMessage(&msg, textModeFull, true)
	result := msg.Parts[1].ToolResult
	for _, got := range []string{string(msg.Parts[0].ToolCall.InputJSON), result.Content, string(result.ContentJSON)} {
		if got != `"[REDACTED]"` {
			t.Errorf("expected only a JSON marker, got %q", got)
		}
	}
	if msg.Parts[2].Text != "keep this" {
		t.Fatal("unaffected part was changed")
	}
}

func TestGenerationExportRedactsUnicodeEscapedToolJSON(t *testing.T) {
	token := placeholderToken()
	compact, spaced := escapedToolJSON(t, token)
	plain, err := json.Marshal(toolPayload(token))
	if err != nil {
		t.Fatalf("marshal plain payload: %v", err)
	}

	client, _, _ := newTestClient(t, Config{
		GenerationSanitizer: NewSecretRedactionSanitizer(SecretRedactionOptions{}),
	})
	_, rec := client.StartGeneration(t.Context(), GenerationStart{
		Model: ModelRef{Provider: "openai", Name: "gpt-5"},
	})
	rec.SetResult(Generation{
		Input: []Message{
			{Role: RoleAssistant, Parts: []Part{
				{Kind: PartKindToolCall, ToolCall: &ToolCall{ID: "prior", Name: "lookup", InputJSON: []byte(spaced)}},
			}},
			{Role: RoleTool, Parts: []Part{
				{Kind: PartKindToolResult, ToolResult: &ToolResult{
					ToolCallID:  "prior",
					Name:        "lookup",
					Content:     spaced,
					ContentJSON: []byte(spaced),
				}},
			}},
		},
		Output: []Message{
			{Role: RoleAssistant, Parts: []Part{
				{Kind: PartKindToolCall, ToolCall: &ToolCall{ID: "call-1", Name: "lookup", InputJSON: []byte(compact)}},
				{Kind: PartKindToolCall, ToolCall: &ToolCall{ID: "call-plain", Name: "lookup", InputJSON: plain}},
				{Kind: PartKindToolCall, ToolCall: &ToolCall{ID: "call-text", Name: "lookup", InputJSON: []byte("not json " + token)}},
			}},
			{Role: RoleTool, Parts: []Part{
				{Kind: PartKindToolResult, ToolResult: &ToolResult{
					ToolCallID:  "call-1",
					Name:        "lookup",
					Content:     compact,
					ContentJSON: []byte(compact),
				}},
			}},
		},
	}, nil)
	rec.End()
	if err := rec.Err(); err != nil {
		t.Fatalf("recorder error: %v", err)
	}

	protoGen, err := generationToProto(rec.lastGeneration)
	if err != nil {
		t.Fatalf("generation to proto: %v", err)
	}
	assertParsedJSONOmitsToken(t, protoGen.GetInput()[0].GetParts()[0].GetToolCall().GetInputJson(), token)
	assertParsedJSONOmitsToken(t, []byte(protoGen.GetInput()[1].GetParts()[0].GetToolResult().GetContent()), token)
	assertParsedJSONOmitsToken(t, protoGen.GetInput()[1].GetParts()[0].GetToolResult().GetContentJson(), token)
	assertParsedJSONOmitsToken(t, protoGen.GetOutput()[0].GetParts()[0].GetToolCall().GetInputJson(), token)
	assertParsedJSONOmitsToken(t, protoGen.GetOutput()[0].GetParts()[1].GetToolCall().GetInputJson(), token)
	fallback := string(protoGen.GetOutput()[0].GetParts()[2].GetToolCall().GetInputJson())
	if strings.Contains(fallback, token) || !strings.Contains(fallback, "[REDACTED:grafana-cloud-token]") {
		t.Fatalf("non-JSON tool arguments were not redacted: %q", fallback)
	}
	assertParsedJSONOmitsToken(t, []byte(protoGen.GetOutput()[1].GetParts()[0].GetToolResult().GetContent()), token)
	assertParsedJSONOmitsToken(t, protoGen.GetOutput()[1].GetParts()[0].GetToolResult().GetContentJson(), token)
}
