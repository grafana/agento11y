package anthropic

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	asdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/grafana/agento11y/go/agento11y"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
)

// TestMappedImageSourcesDoNotExportRecognizedCredentials maps an Anthropic
// request the way the provider adapter records it: an image URL stays a media
// URL, and image bytes become a data URL. With the same secret-redaction
// sanitizer the experiments client installs by default, neither value, nor
// the media name, may still carry a credential the redactor removes from text.
func TestMappedImageSourcesDoNotExportRecognizedCredentials(t *testing.T) {
	secret := "glc_" + strings.Repeat("a", 32)
	req := testRequest()
	req.Messages[0].Content = append(req.Messages[0].Content,
		asdk.NewBetaTextBlock("caption "+secret),
		asdk.NewBetaImageBlock(asdk.BetaURLImageSourceParam{
			URL: "https://files.example.invalid/object?access=" + secret,
		}),
		asdk.NewBetaImageBlock(asdk.BetaBase64ImageSourceParam{
			Data:      secret,
			MediaType: asdk.BetaBase64ImageSourceMediaTypeImagePNG,
		}),
	)
	resp := &asdk.BetaMessage{
		ID:         "msg_media",
		Model:      asdk.Model("claude-sonnet-4-5"),
		StopReason: asdk.BetaStopReasonEndTurn,
		Content: []asdk.BetaContentBlockUnion{
			{Type: "text", Text: "seen " + secret},
		},
	}
	generation, err := FromRequestResponse(req, resp)
	if err != nil {
		t.Fatalf("map request: %v", err)
	}

	var body []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/api/v1/generations:export" {
			body = append([]byte(nil), payload...)
		}
		w.Header().Set("Content-Type", "application/json")
		decoded, decErr := wire.UnmarshalExportGenerationsJSON(payload)
		id := "gen-image"
		if decErr == nil && len(decoded.GetGenerations()) > 0 && decoded.GetGenerations()[0].GetId() != "" {
			id = decoded.GetGenerations()[0].GetId()
		}
		_, _ = w.Write([]byte(`{"results":[{"generation_id":"` + id + `","accepted":true}]}`))
	}))
	defer server.Close()

	client := agento11y.NewClient(agento11y.Config{
		GenerationSanitizer: agento11y.NewSecretRedactionSanitizer(agento11y.SecretRedactionOptions{
			RedactInputMessages: new(true),
		}),
		GenerationExport: agento11y.GenerationExportConfig{
			Protocol: agento11y.GenerationExportProtocolHTTP,
			Endpoint: server.URL,
		},
	})
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	if err := client.ExportGeneration(context.Background(), agento11y.GenerationStart{
		ID:    "gen-image",
		Model: agento11y.ModelRef{Provider: "anthropic", Name: string(req.Model)},
	}, generation); err != nil {
		t.Fatalf("export generation: %v", err)
	}
	if len(body) == 0 {
		t.Fatal("mapped generation was not exported")
	}
	if strings.Contains(string(body), secret) {
		t.Fatal("exported anthropic generation still contains the credential from an image source")
	}
	decoded, err := wire.UnmarshalExportGenerationsJSON(body)
	if err != nil {
		t.Fatalf("decode export: %v", err)
	}
	var media int
	for _, item := range decoded.GetGenerations() {
		for _, message := range item.GetInput() {
			for _, part := range message.GetParts() {
				mediaPart := part.GetMedia()
				if mediaPart == nil {
					continue
				}
				media++
				url := mediaPart.GetUrl()
				if strings.TrimSpace(url) == "" {
					t.Fatal("exported image media part lost its URL")
				}
				if strings.Contains(url, secret) || strings.Contains(mediaPart.GetName(), secret) {
					t.Fatal("exported image media part still contains the credential")
				}
			}
		}
	}
	if media != 2 {
		t.Fatalf("exported %d image media parts, want 2", media)
	}
}
