package agento11y

import (
	"context"
	"strings"
	"testing"
	"time"

	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"go.opentelemetry.io/otel/attribute"
)

// mediaCredentialPlaceholder is an obvious fake. It matches a tier-1 pattern
// the generation sanitizer already removes from prompt text and tool results.
func mediaCredentialPlaceholder() string {
	return "glc_" + strings.Repeat("a", 32)
}

func generationWithMediaCredential(secret string) Generation {
	httpsURL := "https://files.example.invalid/object?access=" + secret
	dataURL := "data:image/png;base64," + secret
	return Generation{
		Input: []Message{{
			Role: RoleUser,
			Parts: []Part{
				{Kind: PartKindText, Text: "user prompt " + secret},
				{Kind: PartKindMedia, Media: &Media{
					Kind:     "image",
					URL:      httpsURL,
					MIMEType: "image/png",
					Name:     "shot-" + secret,
				}},
				{Kind: PartKindMedia, Media: &Media{
					Kind:     "file",
					URL:      dataURL,
					MIMEType: "image/png",
					Name:     "inline-" + secret,
				}},
			},
		}},
		Output: []Message{{
			Role: RoleAssistant,
			Parts: []Part{
				{Kind: PartKindText, Text: "assistant reply " + secret},
				{Kind: PartKindMedia, Media: &Media{
					Kind:     "image",
					URL:      "https://cdn.example.invalid/out?sig=" + secret,
					MIMEType: "image/png",
					Name:     "out-" + secret,
				}},
			},
		}},
	}
}

func secretRedactionConfig() Config {
	return Config{
		GenerationSanitizer: NewSecretRedactionSanitizer(SecretRedactionOptions{
			RedactInputMessages: new(true),
		}),
	}
}

func TestSecretRedactionDropsMediaCredentialsOnProtobufExport(t *testing.T) {
	secret := mediaCredentialPlaceholder()
	exporter := &capturingGenerationExporter{}
	cfg := secretRedactionConfig()
	cfg.testGenerationExporter = exporter
	client, _, _ := newTestClient(t, cfg)

	_, rec := client.StartGeneration(context.Background(), GenerationStart{
		Model: ModelRef{Provider: "anthropic", Name: "claude"},
	})
	rec.SetResult(generationWithMediaCredential(secret), nil)
	rec.End()
	if err := rec.Err(); err != nil {
		t.Fatalf("recorder: %v", err)
	}
	flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Flush(flushCtx); err != nil {
		t.Fatalf("flush: %v", err)
	}

	requests := exporter.generationRequests()
	if len(requests) != 1 || len(requests[0].GetGenerations()) != 1 {
		t.Fatalf("exported %d generation requests", len(requests))
	}
	payload, err := wire.MarshalExportGenerationsJSON(requests[0])
	if err != nil {
		t.Fatalf("marshal export: %v", err)
	}
	assertMediaExportHasNoCredential(t, requests[0], string(payload), secret)
}

func TestSecretRedactionDropsMediaCredentialsOnOTelExport(t *testing.T) {
	secret := mediaCredentialPlaceholder()
	client, recorder, _ := newOTelTestClient(t, func(cfg *Config) {
		// Ship with the client's default capture mode, which still records
		// generation content. The helper otherwise forces full capture.
		cfg.ContentCapture = ContentCaptureModeDefault
		cfg.GenerationSanitizer = NewSecretRedactionSanitizer(SecretRedactionOptions{
			RedactInputMessages: new(true),
		})
	})
	recordOTelGeneration(t, client, generationWithMediaCredential(secret))

	span := onlySpan(t, recorder)
	attrs := spanAttributeMapOf(span)
	input := attrs["gen_ai.input.messages"].AsString()
	output := attrs["gen_ai.output.messages"].AsString()
	if input == "" || output == "" {
		t.Fatal("otel export omitted generation message content")
	}
	combined := input + "\n" + output + "\n" + spanAttributeText(attrs)
	if strings.Contains(combined, secret) {
		t.Fatal("otel generation span still contains the credential from a media part")
	}
}

func (e *capturingGenerationExporter) generationRequests() []*agento11yv1.ExportGenerationsRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]*agento11yv1.ExportGenerationsRequest, len(e.requests))
	copy(out, e.requests)
	return out
}

func assertMediaExportHasNoCredential(t *testing.T, req *agento11yv1.ExportGenerationsRequest, payload, secret string) {
	t.Helper()
	if strings.Contains(payload, secret) {
		t.Fatal("protobuf generation payload still contains the credential from a media part")
	}
	var media int
	for _, generation := range req.GetGenerations() {
		messages := append(generation.GetInput(), generation.GetOutput()...)
		for _, message := range messages {
			for _, part := range message.GetParts() {
				mediaPart := part.GetMedia()
				if mediaPart == nil {
					continue
				}
				media++
				if strings.TrimSpace(mediaPart.GetUrl()) == "" {
					t.Fatal("exported media part lost its URL")
				}
				if strings.Contains(mediaPart.GetUrl(), secret) || strings.Contains(mediaPart.GetName(), secret) {
					t.Fatal("exported media part still contains the credential")
				}
			}
		}
	}
	if media != 3 {
		t.Fatalf("exported %d media parts, want 3", media)
	}
}

func spanAttributeText(attrs map[string]attribute.Value) string {
	var b strings.Builder
	for _, value := range attrs {
		b.WriteString(value.Emit())
		b.WriteByte('\n')
	}
	return b.String()
}
