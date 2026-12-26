package experiments

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	agento11y "github.com/grafana/agento11y/go/agento11y"
)

// Recognized-secret fixtures. These are obvious placeholders, not credentials.
// The product's own scanner must treat them as secrets; the upload tests then
// require that same material to be gone from every artifact body that is posted.
const (
	privateKeyMarker = "PLACEHOLDER-NOT-A-PRIVATE-KEY" // trufflehog:ignore
	envSecretMarker  = "PLACEHOLDER-NOT-AN-ENV-SECRET" // trufflehog:ignore
)

func privateKeyFixture() string {
	return "-----BEGIN PRIVATE KEY-----\n" + privateKeyMarker + "\n-----END PRIVATE KEY-----\n"
}

func envSecretFixture() string {
	return "API_KEY=" + envSecretMarker + "\n"
}

func TestNonTextArtifactsDoNotUploadRecognizedSecrets(t *testing.T) {
	privateKey := privateKeyFixture()
	envFile := envSecretFixture()
	for _, fixture := range []string{privateKey, envFile} {
		if strings.Contains(agento11y.RedactSecretText(fixture), privateKeyMarker) ||
			strings.Contains(agento11y.RedactSecretText(fixture), envSecretMarker) {
			t.Fatal("fixture is not removed by the secret scanner")
		}
	}

	var mu sync.Mutex
	var uploads [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if !strings.Contains(r.URL.Path, "/artifacts:upload") {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		mu.Lock()
		uploads = append(uploads, append([]byte(nil), raw...))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"artifact_id":"artifact","name":"upload","kind":"binary"}`))
	}))
	defer server.Close()

	// Default client: RedactSecrets is left unset, which turns secret redaction on.
	client, err := NewClient(ClientOptions{Endpoint: server.URL, IngestToken: "token"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Shutdown(context.Background()) }()
	trial, err := NewTrial(client, TrialRef{ExperimentID: "run", TestCaseID: "case"})
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	pemPath := filepath.Join(dir, "material.pem")
	envPath := filepath.Join(dir, "material.env")
	unknownPath := filepath.Join(dir, "material.nottext")
	if err := os.WriteFile(pemPath, []byte(privateKey), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte(envFile), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unknownPath, []byte(privateKey+envFile), 0o600); err != nil {
		t.Fatal(err)
	}

	assertUpload := func(t *testing.T, name string, call func() error) {
		t.Helper()
		mu.Lock()
		before := len(uploads)
		mu.Unlock()
		err := call()
		mu.Lock()
		posted := append([][]byte(nil), uploads[before:]...)
		mu.Unlock()
		for _, body := range posted {
			if bytes.Contains(body, []byte(privateKeyMarker)) || bytes.Contains(body, []byte(envSecretMarker)) {
				t.Fatalf("artifact %q upload retained a recognized secret", name)
			}
		}
		if err == nil && len(posted) == 0 {
			t.Fatalf("artifact %q was accepted without an upload request", name)
		}
	}

	t.Run("content private key without kind or mime", func(t *testing.T) {
		assertUpload(t, "inline-private-key", func() error {
			_, err := trial.Artifact(context.Background(), ArtifactOptions{
				Name: "inline-private-key", Content: []byte(privateKey),
			})
			return err
		})
	})
	t.Run("content dotenv without kind or mime", func(t *testing.T) {
		assertUpload(t, "inline-dotenv", func() error {
			_, err := trial.Artifact(context.Background(), ArtifactOptions{
				Name: "inline-dotenv", Content: []byte(envFile),
			})
			return err
		})
	})
	t.Run("path to pem file", func(t *testing.T) {
		assertUpload(t, "pem-file", func() error {
			_, err := trial.Artifact(context.Background(), ArtifactOptions{Name: "pem-file", Path: pemPath})
			return err
		})
	})
	t.Run("path to env file", func(t *testing.T) {
		assertUpload(t, "env-file", func() error {
			_, err := trial.Artifact(context.Background(), ArtifactOptions{Name: "env-file", Path: envPath})
			return err
		})
	})
	t.Run("path to unrecognized extension", func(t *testing.T) {
		assertUpload(t, "unknown-file", func() error {
			_, err := trial.Artifact(context.Background(), ArtifactOptions{Name: "unknown-file", Path: unknownPath})
			return err
		})
	})
	t.Run("explicit binary upload", func(t *testing.T) {
		assertUpload(t, "explicit-binary", func() error {
			_, err := client.UploadArtifact(context.Background(), "run", trial.TrialID, agento11y.TrialArtifactUpload{
				Name: "explicit-binary", Kind: "binary", MIME: "application/octet-stream",
				Content: []byte(privateKey + envFile),
			})
			return err
		})
	})
	t.Run("text artifact of the same secrets", func(t *testing.T) {
		assertUpload(t, "text-control", func() error {
			_, err := trial.Artifact(context.Background(), ArtifactOptions{
				Name: "text-control", Text: privateKey + envFile,
			})
			return err
		})
	})
}
