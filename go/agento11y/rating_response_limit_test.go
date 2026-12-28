package agento11y

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// ratingOversizedBodyTail is how far the fixture response continues past the
// hook-evaluation cap. It is larger than net/http's connection-reuse slurp
// (maxPostHandlerReadBytes, 256KiB) so a client that stops at the hook cap is
// distinguishable from one that reads the response to EOF.
const ratingOversizedBodyTail = 2 << 20

// ratingBodyPastCapMarker is placed at offset maxHookEvaluateRespLen+1, which
// is the first byte a hook-style LimitReader(max+1) does not consume.
const ratingBodyPastCapMarker = "RATING-BODY-PAST-CAP"

// ratingBodyAcceptLimit is the most a hook-capped client may pull, including
// net/http's 256KiB connection-reuse slurp and loopback buffering. The fixture
// body continues ratingOversizedBodyTail past the cap, so a client that reads
// to EOF lands above this limit.
const ratingBodyAcceptLimit = maxHookEvaluateRespLen + (1 << 20)

// TestSubmitConversationRatingDoesNotBufferUnboundedHelperResponse is the spec
// for the helper rating client: a response body must be capped at the same
// limit as hook evaluation, and bytes past that limit must not be retained in
// memory or in the returned error.
//
// The test fails while SubmitConversationRating reads the body with io.ReadAll.
func TestSubmitConversationRatingDoesNotBufferUnboundedHelperResponse(t *testing.T) {
	t.Run("default endpoint", func(t *testing.T) {
		assertDefaultRatingEndpoint(t)
		probe, err := net.Listen("tcp", "127.0.0.1:8080")
		if err != nil {
			t.Skipf("default helper port 127.0.0.1:8080 is not available: %v", err)
		}
		_ = probe.Close()
		for _, status := range []int{http.StatusOK, http.StatusInternalServerError, http.StatusConflict} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				assertRatingResponseIsCapped(t, "127.0.0.1:8080", true, status)
			})
		}
	})

	t.Run("configured endpoint", func(t *testing.T) {
		for _, status := range []int{http.StatusOK, http.StatusBadRequest, http.StatusConflict, http.StatusInternalServerError} {
			t.Run(http.StatusText(status), func(t *testing.T) {
				assertRatingResponseIsCapped(t, "127.0.0.1:0", false, status)
			})
		}
	})
}

func assertDefaultRatingEndpoint(t *testing.T) {
	t.Helper()
	client := newUnboundedRatingClient(t, "")
	if client.config.API.Endpoint != DefaultConfig().API.Endpoint {
		t.Fatalf("API endpoint = %q, want default %q", client.config.API.Endpoint, DefaultConfig().API.Endpoint)
	}
	if client.config.API.Endpoint != "http://localhost:8080" {
		t.Fatalf("default helper API endpoint = %q, want http://localhost:8080", client.config.API.Endpoint)
	}
}

func assertRatingResponseIsCapped(t *testing.T, addr string, useDefaultEndpoint bool, status int) {
	t.Helper()

	reference, referenceErr := measureHelperBody(t, addr, status, func(baseURL string) error {
		return readHelperBodyLikeHooks(baseURL, status)
	})
	if referenceErr != nil {
		t.Fatalf("hook-capped reference read: %v", referenceErr)
	}
	if reference < maxHookEvaluateRespLen || reference > ratingBodyAcceptLimit {
		t.Fatalf("hook-capped reference wrote %d bytes, want between %d and %d", reference, maxHookEvaluateRespLen, ratingBodyAcceptLimit)
	}

	sdkWrote, err := measureHelperBody(t, addr, status, func(baseURL string) error {
		endpoint := baseURL
		if useDefaultEndpoint {
			endpoint = ""
		}
		client := newUnboundedRatingClient(t, endpoint)
		_, callErr := client.SubmitConversationRating(context.Background(), "conv-1", ConversationRatingInput{
			RatingID: "rat-1",
			Rating:   ConversationRatingValueGood,
		})
		return callErr
	})

	if err == nil {
		t.Fatal("expected an error after an oversized helper response, got a rating")
	}
	if strings.Contains(err.Error(), ratingBodyPastCapMarker) {
		t.Fatalf("error retained bytes past the hook cap (%d byte error)", len(err.Error()))
	}
	// A non-success helper status copies the response into the error today.
	// The capped body may be summarized; the tail must not be part of that copy.
	if status != http.StatusOK && len(err.Error()) > maxHookEvaluateRespLen {
		t.Fatalf("error is %d bytes, larger than the %d byte hook cap", len(err.Error()), maxHookEvaluateRespLen)
	}
	if sdkWrote > ratingBodyAcceptLimit {
		t.Fatalf("rating client accepted %d response bytes; hook cap allows %d before transport overshoot (%d byte ceiling)", sdkWrote, maxHookEvaluateRespLen, ratingBodyAcceptLimit)
	}
}

func newUnboundedRatingClient(t *testing.T, apiEndpoint string) *Client {
	t.Helper()
	client := NewClient(Config{
		GenerationExport: GenerationExportConfig{
			Protocol: GenerationExportProtocolNone,
			Insecure: new(true),
		},
		API:                    APIConfig{Endpoint: apiEndpoint},
		testGenerationExporter: newNoopGenerationExporter(nil),
		testDisableWorker:      true,
	})
	t.Cleanup(func() {
		_ = client.Shutdown(context.Background())
	})
	return client
}

// readHelperBodyLikeHooks performs the same capped read as EvaluateHook.
func readHelperBodyLikeHooks(baseURL string, status int) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+"/api/v1/conversations/conv-1/ratings", strings.NewReader(`{}`))
	if err != nil {
		return err
	}
	httpClient := &http.Client{Timeout: 10 * time.Second}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxHookEvaluateRespLen)+1))
	if err != nil {
		return err
	}
	// Matching EvaluateHook: a body past the cap is a completed capped read,
	// not a failure of this reference client.
	if len(body) > maxHookEvaluateRespLen {
		return nil
	}
	if resp.StatusCode != status {
		return errors.New("unexpected reference status")
	}
	return nil
}

func measureHelperBody(t *testing.T, addr string, status int, do func(baseURL string) error) (int, error) {
	t.Helper()

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("listen %s: %v", addr, err)
	}
	ln = smallWriteListener{Listener: ln}

	var gotPath string
	wrote := make(chan int, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		n := writeOversizedRatingBody(w, status)
		wrote <- n
	})
	server := &http.Server{Handler: handler}
	serveDone := make(chan struct{})
	go func() {
		_ = server.Serve(ln)
		close(serveDone)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		<-serveDone
	}()

	baseURL := "http://" + ln.Addr().String()
	callErr := do(baseURL)

	var n int
	select {
	case n = <-wrote:
	case <-time.After(15 * time.Second):
		t.Fatal("helper did not finish writing the rating response")
	}
	if !strings.HasPrefix(gotPath, "/api/v1/conversations/") || !strings.HasSuffix(gotPath, "/ratings") {
		t.Fatalf("rating request path = %q", gotPath)
	}
	return n, callErr
}

type smallWriteListener struct {
	net.Listener
}

func (l smallWriteListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tcp, ok := conn.(*net.TCPConn); ok {
		_ = tcp.SetWriteBuffer(4 << 10)
	}
	return conn, nil
}

func writeOversizedRatingBody(w http.ResponseWriter, status int) int {
	markerAt := maxHookEvaluateRespLen + 1
	total := markerAt + len(ratingBodyPastCapMarker) + ratingOversizedBodyTail
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	flusher, _ := w.(http.Flusher)

	written := 0
	buf := make([]byte, 32<<10)
	for written < total {
		n := total - written
		if n > len(buf) {
			n = len(buf)
		}
		chunk := buf[:n]
		for i := range chunk {
			abs := written + i
			switch {
			case abs >= markerAt && abs < markerAt+len(ratingBodyPastCapMarker):
				chunk[i] = ratingBodyPastCapMarker[abs-markerAt]
			case abs < maxHookEvaluateRespLen:
				chunk[i] = 'A'
			default:
				chunk[i] = 'C'
			}
		}
		nw, err := w.Write(chunk)
		written += nw
		if flusher != nil {
			flusher.Flush()
		}
		if err != nil {
			return written
		}
	}
	return written
}
