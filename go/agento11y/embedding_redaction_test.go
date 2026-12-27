package agento11y

import (
	"context"
	"errors"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

// recognizedSecretPlaceholder matches the tier-1 grafana-cloud-token pattern
// the generation secret sanitizer removes. It is an obvious placeholder, not a credential.
func recognizedSecretPlaceholder() string {
	return "glc_" + strings.Repeat("placeholder", 2)
}

// TestEmbeddingSpanOmitsRecognizedSecrets is the spec for embedding spans when
// Config.GenerationSanitizer is the built-in secret sanitizer.
//
// A recognized secret in embedding input text or in a provider error must not
// appear on the exported span (attributes, status, or events) in any capture
// mode. Metadata-only and full-with-metadata-spans keep omitting the texts and
// the raw error. Modes that retain the strings must still drop the secret.
// The same placeholder is removed from a generation call error, so a failure
// here is the embedding recorder skipping that sanitizer.
func TestEmbeddingSpanOmitsRecognizedSecrets(t *testing.T) {
	placeholder := recognizedSecretPlaceholder()

	t.Run("generation call error", func(t *testing.T) {
		client, recorder, _ := newTestClient(t, Config{
			GenerationSanitizer: NewSecretRedactionSanitizer(SecretRedactionOptions{}),
		})
		_, rec := client.StartGeneration(context.Background(), GenerationStart{
			Model: ModelRef{Provider: "openai", Name: "gpt-5"},
		})
		rec.SetCallError(errors.New("provider rejected input: " + placeholder))
		rec.End()
		assertSpanOmitsSecret(t, onlyGenerationSpan(t, recorder.Ended()), placeholder)
	})

	cases := []struct {
		name         string
		mode         ContentCaptureMode
		viaResolver  bool
		captureInput bool
		providerErr  bool
		localInvalid bool
	}{
		{name: "default mode provider error", providerErr: true},
		{name: "no tool content provider error", mode: ContentCaptureModeNoToolContent, providerErr: true},
		{name: "full mode provider error", mode: ContentCaptureModeFull, providerErr: true},
		{name: "resolver no tool content provider error", mode: ContentCaptureModeNoToolContent, viaResolver: true, providerErr: true},
		{name: "resolver full provider error", mode: ContentCaptureModeFull, viaResolver: true, providerErr: true},
		{name: "default mode captured input", captureInput: true},
		{name: "no tool content captured input", mode: ContentCaptureModeNoToolContent, captureInput: true},
		{name: "full mode captured input", mode: ContentCaptureModeFull, captureInput: true},
		{name: "resolver full captured input", mode: ContentCaptureModeFull, viaResolver: true, captureInput: true},
		{name: "default mode error and input", captureInput: true, providerErr: true},
		{name: "full mode error input and validation", mode: ContentCaptureModeFull, captureInput: true, providerErr: true, localInvalid: true},
		{name: "metadata only", mode: ContentCaptureModeMetadataOnly, captureInput: true, providerErr: true, localInvalid: true},
		{name: "full with metadata spans", mode: ContentCaptureModeFullWithMetadataSpans, captureInput: true, providerErr: true, localInvalid: true},
		{name: "resolver metadata only", mode: ContentCaptureModeMetadataOnly, viaResolver: true, captureInput: true, providerErr: true},
		{name: "resolver full with metadata spans", mode: ContentCaptureModeFullWithMetadataSpans, viaResolver: true, captureInput: true, providerErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Config{
				GenerationSanitizer: NewSecretRedactionSanitizer(SecretRedactionOptions{}),
				EmbeddingCapture: EmbeddingCaptureConfig{
					CaptureInput:  tc.captureInput,
					MaxInputItems: 20,
					MaxTextLength: 1024,
				},
			}
			if tc.viaResolver {
				resolved := tc.mode
				cfg.ContentCaptureResolver = func(context.Context, map[string]any) ContentCaptureMode {
					return resolved
				}
			} else {
				cfg.ContentCapture = tc.mode
			}

			client, recorder, _ := newTestClient(t, cfg)
			_, rec := client.StartEmbedding(context.Background(), EmbeddingStart{
				Model:     ModelRef{Provider: "openai", Name: "text-embedding-3-small"},
				AgentName: "retrieval-worker",
			})
			if tc.providerErr {
				rec.SetCallError(errors.New("provider rejected input: " + placeholder))
			}
			result := EmbeddingResult{
				InputCount: 2,
				InputTexts: []string{
					"document chunk " + placeholder,
					"other document " + placeholder,
				},
			}
			if tc.localInvalid {
				result.InputCount = -1
			}
			rec.SetResult(result)
			rec.End()

			span := onlyEmbeddingSpan(t, recorder.Ended())
			assertSpanOmitsSecret(t, span, placeholder)
			if tc.providerErr || tc.localInvalid {
				if span.Status().Code != codes.Error {
					t.Fatalf("expected error span status, got %v", span.Status().Code)
				}
			}
		})
	}
}

func assertSpanOmitsSecret(t *testing.T, span sdktrace.ReadOnlySpan, secret string) {
	t.Helper()
	if spanContainsSecret(span, secret) {
		t.Errorf("exported span still contains the recognized secret placeholder")
	}
}

func spanContainsSecret(span sdktrace.ReadOnlySpan, secret string) bool {
	if strings.Contains(span.Name(), secret) || strings.Contains(span.Status().Description, secret) {
		return true
	}
	for _, attr := range span.Attributes() {
		if strings.Contains(attr.Value.Emit(), secret) {
			return true
		}
	}
	for _, ev := range span.Events() {
		if strings.Contains(ev.Name, secret) {
			return true
		}
		for _, attr := range ev.Attributes {
			if strings.Contains(attr.Value.Emit(), secret) {
				return true
			}
		}
	}
	return false
}
