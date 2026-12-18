package experiments

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	agento11y "github.com/grafana/agento11y/go/agento11y"
	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
)

// TestExperimentsClientExportsMediaWithoutRecognizedCredentials records a
// generation through the experiments client, which turns secret redaction on
// unless the caller disables it. A credential the same redactor removes from
// prompt text must not remain in an image URL, a data URL, or a media name
// on the generation ingest body.
func TestExperimentsClientExportsMediaWithoutRecognizedCredentials(t *testing.T) {
	secret := "glc_" + strings.Repeat("a", 32)
	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/v1/generations:export" {
			body = append([]byte(nil), payload...)
		}
		w.Header().Set("Content-Type", "application/json")
		req, err := wire.UnmarshalExportGenerationsJSON(payload)
		if err != nil || len(req.GetGenerations()) == 0 {
			_, _ = w.Write([]byte(`{"results":[{"generation_id":"gen-media","accepted":true}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"results":[{"generation_id":"` + req.GetGenerations()[0].GetId() + `","accepted":true}]}`))
	}))
	defer server.Close()

	client, err := NewClient(ClientOptions{
		Endpoint:    server.URL,
		IngestToken: "ingest-token",
	})
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	httpsURL := "https://files.example.invalid/object?access=" + secret
	dataURL := "data:image/png;base64," + secret
	err = client.Core().ExportGeneration(context.Background(), agento11y.GenerationStart{
		ID:    "gen-media",
		Model: agento11y.ModelRef{Provider: "anthropic", Name: "claude"},
	}, agento11y.Generation{
		Input: []agento11y.Message{{
			Role: agento11y.RoleUser,
			Parts: []agento11y.Part{
				{Kind: agento11y.PartKindText, Text: "user prompt " + secret},
				{Kind: agento11y.PartKindMedia, Media: &agento11y.Media{
					Kind: "image", URL: httpsURL, MIMEType: "image/png", Name: "shot-" + secret,
				}},
				{Kind: agento11y.PartKindMedia, Media: &agento11y.Media{
					Kind: "file", URL: dataURL, MIMEType: "image/png", Name: "inline-" + secret,
				}},
			},
		}},
		Output: []agento11y.Message{{
			Role: agento11y.RoleAssistant,
			Parts: []agento11y.Part{
				{Kind: agento11y.PartKindText, Text: "assistant reply " + secret},
				{Kind: agento11y.PartKindMedia, Media: &agento11y.Media{
					Kind: "image", URL: "https://cdn.example.invalid/out?sig=" + secret, MIMEType: "image/png", Name: "out-" + secret,
				}},
			},
		}},
	})
	if err != nil {
		t.Fatalf("export generation: %v", err)
	}
	if len(body) == 0 {
		t.Fatal("experiments client did not export a generation")
	}
	if strings.Contains(string(body), secret) {
		t.Fatal("experiments generation export still contains the credential from a media part")
	}
	decoded, err := wire.UnmarshalExportGenerationsJSON(body)
	if err != nil {
		t.Fatalf("decode export: %v", err)
	}
	assertExportedMediaHasNoCredential(t, decoded, secret)
}

func assertExportedMediaHasNoCredential(t *testing.T, req *agento11yv1.ExportGenerationsRequest, secret string) {
	t.Helper()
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
