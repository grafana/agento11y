package agento11y

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agento11yv1 "github.com/grafana/agento11y/go/proto/agento11y/v1"
	"github.com/grafana/agento11y/go/proto/agento11y/wire"
	"go.opentelemetry.io/otel/trace/noop"
	"google.golang.org/protobuf/encoding/protojson"
)

// oversizedExportBody is larger than every response this client already refuses
// to buffer (hook evaluation, experiment calls, and the gRPC receive cap). A
// bounded export must reject a body of this size without retaining it.
const oversizedExportBody = 64 << 20

const exportResponseTailMarker = "EXPORT-RESPONSE-TAIL"

func TestHTTPExportAcceptsSmallResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		payload, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, "read", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", wire.ContentTypeJSON)
		switch r.URL.Path {
		case wire.GenerationExportHTTPPath:
			var request agento11yv1.ExportGenerationsRequest
			if err := protojson.Unmarshal(payload, &request); err != nil {
				http.Error(w, "decode", http.StatusBadRequest)
				return
			}
			encoded, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(acceptanceResponse(&request))
			if err != nil {
				http.Error(w, "encode", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(encoded)
		case wire.WorkflowStepExportHTTPPath:
			var request agento11yv1.ExportWorkflowStepsRequest
			if err := protojson.Unmarshal(payload, &request); err != nil {
				http.Error(w, "decode", http.StatusBadRequest)
				return
			}
			encoded, err := protojson.MarshalOptions{UseProtoNames: true}.Marshal(workflowStepAcceptanceResponse(&request))
			if err != nil {
				http.Error(w, "encode", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(encoded)
		default:
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	client := newCleartextExportClient(t, server.URL, true)
	if err := exportTestGeneration(client); err != nil {
		t.Fatalf("small generation export: %s", summarizeExportErr(err))
	}
	if err := exportTestWorkflowStep(client); err != nil {
		t.Fatalf("small workflow step export: %s", summarizeExportErr(err))
	}
}

func TestHTTPExportDoesNotRetainOversizedResponse(t *testing.T) {
	t.Run("schemeless insecure endpoint", func(t *testing.T) {
		assertOversizedExportRejected(t, func(serverURL string) (string, bool) {
			parsed, err := url.Parse(serverURL)
			if err != nil {
				t.Fatalf("parse server url: %v", err)
			}
			return parsed.Host, true
		})
	})
	t.Run("explicit http endpoint", func(t *testing.T) {
		assertOversizedExportRejected(t, func(serverURL string) (string, bool) {
			return serverURL, false
		})
	})
}

func assertOversizedExportRejected(t *testing.T, endpointFrom func(serverURL string) (endpoint string, insecure bool)) {
	t.Helper()

	statuses := []int{http.StatusOK, http.StatusInternalServerError}
	exports := []struct {
		name string
		run  func(*Client) error
	}{
		{name: "generation", run: exportTestGeneration},
		{name: "workflow step", run: exportTestWorkflowStep},
	}

	for _, status := range statuses {
		for _, export := range exports {
			t.Run(export.name+"/"+http.StatusText(status), func(t *testing.T) {
				var requests atomic.Int32
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					requests.Add(1)
					_, _ = io.Copy(io.Discard, r.Body)
					w.Header().Set("Content-Type", wire.ContentTypeJSON)
					w.WriteHeader(status)
					if err := writeOversizedExportBody(w); err != nil {
						return
					}
				}))
				t.Cleanup(server.Close)

				endpoint, insecure := endpointFrom(server.URL)
				client := newCleartextExportClient(t, endpoint, insecure)

				runtime.GC()
				var before runtime.MemStats
				runtime.ReadMemStats(&before)
				err := export.run(client)
				var after runtime.MemStats
				runtime.ReadMemStats(&after)

				if requests.Load() == 0 {
					t.Fatalf("ingest server saw no export: %s", summarizeExportErr(err))
				}
				if err == nil {
					t.Fatal("export accepted an oversized response")
				}
				// An unbounded read of this body retains more than the body itself
				// (the chunked copy plus, on an error status, the error string).
				// A cap in the same range as the client's other response limits,
				// even if that capped slice is copied into the error, stays under
				// this ceiling.
				growth := after.TotalAlloc - before.TotalAlloc
				if growth >= uint64(oversizedExportBody)+uint64(oversizedExportBody)/2 {
					t.Fatalf("export retained an unbounded response: allocated %d bytes while reading a %d byte body", growth, oversizedExportBody)
				}
				if status != http.StatusOK {
					msg := err.Error()
					if len(msg) >= oversizedExportBody || strings.Contains(msg, exportResponseTailMarker) {
						t.Fatalf("export error retained the response body (%d bytes)", len(msg))
					}
				}
			})
		}
	}
}

func newCleartextExportClient(t *testing.T, endpoint string, insecure bool) *Client {
	t.Helper()

	client := NewClient(Config{
		Tracer: noop.NewTracerProvider().Tracer("test"),
		Logger: log.New(io.Discard, "", 0),
		Now:    time.Now,
		GenerationExport: GenerationExportConfig{
			Protocol:       GenerationExportProtocolHTTP,
			Endpoint:       endpoint,
			Insecure:       new(insecure),
			BatchSize:      1,
			QueueSize:      1,
			FlushInterval:  time.Hour,
			ExportTimeout:  5 * time.Second,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     time.Millisecond,
		},
		testDisableWorker: true,
	})
	// A zero MaxRetries on Config does not override the default, and a retry
	// would repeat the same response read.
	client.config.GenerationExport.MaxRetries = 0
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Shutdown(shutdownCtx)
	})
	return client
}

func exportTestGeneration(client *Client) error {
	return client.ExportGeneration(context.Background(), GenerationStart{
		ID:    "generation-1",
		Model: ModelRef{Provider: "openai", Name: "gpt-5"},
	}, Generation{
		ID:     "generation-1",
		Input:  []Message{UserTextMessage("hello")},
		Output: []Message{AssistantTextMessage("hi")},
	})
}

func exportTestWorkflowStep(client *Client) error {
	return client.exportWorkflowStepsWithRetry(&agento11yv1.ExportWorkflowStepsRequest{
		WorkflowSteps: []*agento11yv1.WorkflowStep{{Id: "step-1"}},
	})
}

func writeOversizedExportBody(w http.ResponseWriter) error {
	buf := make([]byte, 32<<10)
	for i := range buf {
		buf[i] = 'A'
	}
	remaining := oversizedExportBody
	for remaining > 0 {
		n := len(buf)
		if n > remaining {
			n = remaining
		}
		written, err := w.Write(buf[:n])
		remaining -= written
		if err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, exportResponseTailMarker)
	return err
}

func summarizeExportErr(err error) string {
	if err == nil {
		return "nil"
	}
	msg := err.Error()
	const maxShown = 180
	if len(msg) > maxShown {
		return msg[:maxShown] + "…"
	}
	return msg
}
