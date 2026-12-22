package agento11y

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests pin the helper API credential boundary.
//
// Conversation ratings, experiment calls, and hook evaluation post to
// Config.API.Endpoint and attach the generation-export Authorization header.
// The API endpoint defaults to http://localhost:8080, and AGENTO11Y_ENDPOINT
// updates only the generation-export endpoint. With cloud auth configured and
// the API endpoint left unset, those helpers must not deliver that credential
// to a listener on the default local API.
//
// A listener that records only whether an Authorization header was present is
// enough: the header value is never stored or logged. Placeholder credentials
// below are not real tokens.
//
// CompleteExperiment is FinalizeExperiment and is not called separately.
// ExperimentURL only formats a link. experiments.Client sets API.Endpoint to
// the generation-export URL before it calls these methods. TestSuitesClient
// is a different client and requires its own control endpoint.

const (
	placeholderTenant = "placeholder-tenant"
	placeholderToken  = "placeholder-token"
	placeholderBearer = "placeholder-bearer"
)

var defaultHelperResponse = []byte(`{
	"action": "allow",
	"evaluation_id": "eval-1",
	"status": "queued",
	"experiment": {},
	"rating": {
		"rating_id": "rat-1",
		"conversation_id": "conv-1",
		"rating": "CONVERSATION_RATING_VALUE_GOOD",
		"created_at": "2026-01-01T00:00:00Z"
	},
	"summary": {
		"total_count": 1,
		"good_count": 1,
		"bad_count": 0,
		"latest_rated_at": "2026-01-01T00:00:00Z"
	}
}`)

type localAPIHit struct {
	addr          string
	method        string
	path          string
	hasAuthHeader bool
}

type localAPICapture struct {
	mu   sync.Mutex
	hits []localAPIHit
}

func (c *localAPICapture) record(addr string, r *http.Request) {
	hasAuth := false
	for name, values := range r.Header {
		if !strings.EqualFold(name, "Authorization") {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				hasAuth = true
			}
		}
	}
	c.mu.Lock()
	c.hits = append(c.hits, localAPIHit{
		addr:          addr,
		method:        r.Method,
		path:          r.URL.RequestURI(),
		hasAuthHeader: hasAuth,
	})
	c.mu.Unlock()
}

func (c *localAPICapture) snapshot() []localAPIHit {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]localAPIHit, len(c.hits))
	copy(out, c.hits)
	return out
}

// serveDefaultLocalAPI binds the addresses a client resolves for the default
// helper URL http://localhost:8080. Both families are bound when the host
// allows it, because localhost has an IPv4 and an IPv6 entry.
func serveDefaultLocalAPI(t *testing.T) *localAPICapture {
	t.Helper()
	capture := &localAPICapture{}
	bound := 0
	for _, addr := range []string{"127.0.0.1:8080", "[::1]:8080"} {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			if strings.HasPrefix(addr, "[") {
				t.Logf("skip %s: %v", addr, err)
				continue
			}
			t.Fatalf("bind default helper API %s: %v", addr, err)
		}
		bound++
		acceptedOn := ln.Addr().String()
		server := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				capture.record(acceptedOn, r)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(defaultHelperResponse)
			}),
		}
		go func() { _ = server.Serve(ln) }()
		t.Cleanup(func() { _ = server.Close() })
		waitUntilAccepts(t, addr)
	}
	if bound == 0 {
		t.Fatal("default helper API was not bound")
	}
	return capture
}

func waitUntilAccepts(t *testing.T, addr string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	var last error
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return
		}
		last = err
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s did not accept connections: %v", addr, last)
}

func isolateHelperEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if strings.HasPrefix(key, "AGENTO11Y_") || strings.HasPrefix(key, "SIGIL_") || strings.HasPrefix(key, "OTEL_") {
			t.Setenv(key, "")
		}
	}
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy", "NO_PROXY", "no_proxy"} {
		t.Setenv(key, "")
	}
}

func helperClientConfig() Config {
	failOpen := false
	return Config{
		EnableExperimentalFeatures: BoolPtr(true),
		ExperimentRetryTimeout:     2 * time.Second,
		Logger:                     log.New(io.Discard, "", 0),
		testDisableWorker:          true,
		Hooks: HooksConfig{
			Enabled:  true,
			FailOpen: &failOpen,
			Timeout:  2 * time.Second,
			Phases:   []HookPhase{HookPhasePreflight},
		},
		GenerationExport: GenerationExportConfig{
			MaxRetries:     1,
			InitialBackoff: time.Millisecond,
			MaxBackoff:     time.Millisecond,
		},
	}
}

func exerciseHelperOperations(ctx context.Context, client *Client) {
	_, _ = client.SubmitConversationRating(ctx, "conv-1", ConversationRatingInput{
		RatingID: "rat-1",
		Rating:   ConversationRatingValueGood,
		Comment:  "placeholder comment",
	})
	_, _ = client.CreateExperiment(ctx, CreateExperimentRequest{
		Name:   "placeholder",
		Source: ExperimentSourceExternal,
	})
	_, _ = client.GetExperiment(ctx, "run-1")
	_, _ = client.FinalizeExperiment(ctx, "run-1", ExperimentStatusCompleted, CompleteExperimentOptions{})
	_, _ = client.ExportScores(ctx, []ScoreItem{{
		ScoreID:          "score-1",
		GenerationID:     "gen-1",
		EvaluatorID:      "evaluator-1",
		EvaluatorVersion: "1",
		ScoreKey:         "quality",
		Value:            NumberScoreValue(1),
	}})
	_, _ = client.UpsertTrial(ctx, "run-1", UpsertTrialRequest{
		TrialID:    "trial-1",
		TestCaseID: "case-1",
	})
	_, _ = client.UpdateTrial(ctx, "run-1", "trial-1", UpdateTrialRequest{Status: "completed"})
	_, _ = client.TriggerTrialEvaluation(ctx, "run-1", "trial-1", TriggerTrialEvaluationRequest{
		EvaluatorID: "evaluator-1",
	})
	_, _ = client.GetTrialEvaluation(ctx, "run-1", "trial-1", "eval-1")
	_, _ = client.UploadTrialArtifact(ctx, "run-1", "trial-1", TrialArtifactUpload{
		Name:    "notes",
		Kind:    "text",
		Content: []byte("placeholder"),
	})
	_, _ = client.ListExperimentScores(ctx, "run-1", 1, "")
	_, _ = client.GetExperimentReport(ctx, "run-1")
	_, _ = client.EvaluateHook(ctx, HookEvaluateRequest{Phase: HookPhasePreflight})
}

func assertNoDefaultLocalAuthorization(t *testing.T, capture *localAPICapture) {
	t.Helper()
	hits := capture.snapshot()
	t.Logf("default local API saw %d requests", len(hits))
	for _, hit := range hits {
		t.Logf("%s %s authorization=%t via %s", hit.method, hit.path, hit.hasAuthHeader, hit.addr)
		if hit.hasAuthHeader {
			t.Errorf("generation-export Authorization was delivered to the default local API on %s for %s %s", hit.addr, hit.method, hit.path)
		}
	}
}

func TestEnvCloudAuthIsNotSentToDefaultLocalHelperAPI(t *testing.T) {
	isolateHelperEnv(t)
	t.Setenv("AGENTO11Y_ENDPOINT", "https://agento11y.example.invalid")
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("AGENTO11Y_AUTH_MODE", "basic")
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", placeholderTenant)
	t.Setenv("AGENTO11Y_AUTH_TOKEN", placeholderToken)

	capture := serveDefaultLocalAPI(t)
	client := NewClient(helperClientConfig())
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exerciseHelperOperations(ctx, client)
	assertNoDefaultLocalAuthorization(t, capture)
}

func TestIPv4DefaultLocalAPIDoesNotReceiveCloudAuth(t *testing.T) {
	isolateHelperEnv(t)
	t.Setenv("AGENTO11Y_ENDPOINT", "https://agento11y.example.invalid")
	t.Setenv("AGENTO11Y_PROTOCOL", "http")
	t.Setenv("AGENTO11Y_AUTH_MODE", "basic")
	t.Setenv("AGENTO11Y_AUTH_TENANT_ID", placeholderTenant)
	t.Setenv("AGENTO11Y_AUTH_TOKEN", placeholderToken)

	ln, err := net.Listen("tcp", "127.0.0.1:8080")
	if err != nil {
		t.Fatalf("bind 127.0.0.1:8080: %v", err)
	}
	capture := &localAPICapture{}
	server := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			capture.record(ln.Addr().String(), r)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(defaultHelperResponse)
		}),
	}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })
	waitUntilAccepts(t, "127.0.0.1:8080")

	client := NewClient(helperClientConfig())
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _ = client.SubmitConversationRating(ctx, "conv-1", ConversationRatingInput{
		RatingID: "rat-1",
		Rating:   ConversationRatingValueGood,
	})
	_, _ = client.CreateExperiment(ctx, CreateExperimentRequest{
		Name:   "placeholder",
		Source: ExperimentSourceExternal,
	})
	_, _ = client.EvaluateHook(ctx, HookEvaluateRequest{Phase: HookPhasePreflight})
	assertNoDefaultLocalAuthorization(t, capture)
}

func TestGenerationExportBearerIsNotSentToDefaultLocalHelperAPI(t *testing.T) {
	isolateHelperEnv(t)
	capture := serveDefaultLocalAPI(t)

	cfg := helperClientConfig()
	cfg.GenerationExport.Protocol = GenerationExportProtocolHTTP
	cfg.GenerationExport.Endpoint = "https://agento11y.example.invalid"
	cfg.GenerationExport.Auth = AuthConfig{
		Mode:        ExportAuthModeBearer,
		BearerToken: placeholderBearer,
	}
	client := NewClient(cfg)
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	exerciseHelperOperations(ctx, client)
	assertNoDefaultLocalAuthorization(t, capture)
}

func TestAuthTokenWithoutModeDoesNotAuthorizeDefaultLocalHelperAPI(t *testing.T) {
	isolateHelperEnv(t)
	t.Setenv("AGENTO11Y_ENDPOINT", "https://agento11y.example.invalid")
	t.Setenv("AGENTO11Y_AUTH_TOKEN", placeholderToken)

	capture := serveDefaultLocalAPI(t)
	client := NewClient(helperClientConfig())
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, _ = client.SubmitConversationRating(ctx, "conv-1", ConversationRatingInput{
		RatingID: "rat-1",
		Rating:   ConversationRatingValueGood,
	})

	hits := capture.snapshot()
	if len(hits) == 0 {
		t.Fatal("rating helper did not reach the default local API")
	}
	for _, hit := range hits {
		if hit.hasAuthHeader {
			t.Errorf("Authorization was delivered to the default local API on %s for %s %s", hit.addr, hit.method, hit.path)
		}
	}
}

func TestAuthModeNoneMayUseDefaultLocalHelperAPI(t *testing.T) {
	isolateHelperEnv(t)
	t.Setenv("AGENTO11Y_AUTH_MODE", "none")

	capture := serveDefaultLocalAPI(t)
	client := NewClient(helperClientConfig())
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	_, err := client.SubmitConversationRating(ctx, "conv-1", ConversationRatingInput{
		RatingID: "rat-1",
		Rating:   ConversationRatingValueGood,
	})
	if err != nil {
		t.Fatalf("auth mode none rating: %v", err)
	}
	hits := capture.snapshot()
	if len(hits) == 0 {
		t.Fatal("auth mode none did not reach the default local helper API")
	}
	for _, hit := range hits {
		if hit.hasAuthHeader {
			t.Errorf("Authorization was delivered to the default local API on %s for %s %s", hit.addr, hit.method, hit.path)
		}
	}
}

func TestExplicitAPIEndpointReceivesGenerationExportAuthorization(t *testing.T) {
	isolateHelperEnv(t)

	var sawAuth bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(r.Header.Get("Authorization")) != "" {
			sawAuth = true
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(defaultHelperResponse)
	}))
	t.Cleanup(server.Close)

	cfg := helperClientConfig()
	cfg.API.Endpoint = server.URL
	cfg.GenerationExport.Protocol = GenerationExportProtocolNone
	cfg.GenerationExport.Auth = AuthConfig{
		Mode:        ExportAuthModeBearer,
		BearerToken: placeholderBearer,
	}
	client := NewClient(cfg)
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := client.SubmitConversationRating(ctx, "conv-1", ConversationRatingInput{
		RatingID: "rat-1",
		Rating:   ConversationRatingValueGood,
	}); err != nil {
		t.Fatalf("explicit API rating: %v", err)
	}
	if !sawAuth {
		t.Fatal("explicit API endpoint did not receive generation-export Authorization")
	}
}
