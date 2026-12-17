package local

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHealthz_AnswersChallenges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		key       string
		challenge string
		wantProof bool
	}{
		{name: "signs a challenge", key: "key", challenge: "abc", wantProof: true},
		{name: "omits the proof without a challenge", key: "key"},
		{name: "omits the proof without a key", challenge: "abc"},
		{name: "refuses an oversized challenge", key: "key", challenge: strings.Repeat("a", maxHealthChallenge+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			s.healthKey = tc.key
			target := "/healthz"
			if tc.challenge != "" {
				target += "?" + url.Values{healthChallengeParam: {tc.challenge}}.Encode()
			}
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, newLocalRequest(http.MethodGet, target, nil))
			require.Equal(t, http.StatusOK, rr.Code)

			var health map[string]any
			require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &health))
			assert.Equal(t, "ok", health["status"])
			if tc.wantProof {
				assert.Equal(t, healthProof(tc.key, tc.challenge), health["proof"])
			} else {
				assert.NotContains(t, health, "proof")
			}
		})
	}
}

// TestEndpointAlive_HealthKey covers what endpointAlive accepts on the port a
// status file records. A record with a health key needs the proof of a fresh
// challenge, so another process that took the port after the receiver exited
// does not pass for it, whatever it answers.
func TestEndpointAlive_HealthKey(t *testing.T) {
	const key = "recorded-key"
	for _, tc := range []struct {
		name   string
		key    string
		status int
		proof  func(challenge string) string
		want   bool
	}{
		{name: "accepts any 200 for a record without a key", status: http.StatusOK, want: true},
		{name: "accepts the proof of the challenge", key: key, status: http.StatusOK, proof: func(c string) string { return healthProof(key, c) }, want: true},
		{name: "refuses a 200 without a proof", key: key, status: http.StatusOK},
		{name: "refuses a proof under another key", key: key, status: http.StatusOK, proof: func(c string) string { return healthProof("other-key", c) }},
		{name: "refuses a replayed proof", key: key, status: http.StatusOK, proof: func(string) string { return healthProof(key, "earlier-challenge") }},
		{name: "refuses a proof with a status other than 200", key: key, status: http.StatusServiceUnavailable, proof: func(c string) string { return healthProof(key, c) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := map[string]any{"status": "ok"}
				if tc.proof != nil {
					body["proof"] = tc.proof(r.URL.Query().Get(healthChallengeParam))
				}
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(body)
			}))
			t.Cleanup(ts.Close)

			assert.Equal(t, tc.want, endpointAlive(Status{Endpoint: ts.URL, HealthKey: tc.key}))
		})
	}
}

// TestStartServer_RecordsAHealthKey checks the round trip through a real
// receiver: it records a key, answers challenges with it, and does not pass
// for a record that holds another key.
func TestStartServer_RecordsAHealthKey(t *testing.T) {
	dir := t.TempDir()
	startTestServer(t, dir)

	status, err := LoadStatus(dir)
	require.NoError(t, err)
	require.NotNil(t, status)
	require.NotEmpty(t, status.HealthKey)

	running, err := IsRunning(dir)
	require.NoError(t, err)
	require.NotNil(t, running)
	assert.Equal(t, *status, *running)

	other := *status
	other.HealthKey = newHealthKey()
	assert.False(t, endpointAlive(other))
}
