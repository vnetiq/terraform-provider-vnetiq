package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// newTestClient returns a Client pointed at the given test server with the
// retry-loop sped up so the full suite stays under the <2s budget the plan
// mandates. baseDelay is an unexported test hook on the Client struct.
func newTestClient(t *testing.T, srv *httptest.Server) *Client {
	t.Helper()
	c, err := New(Config{
		BaseURL:  srv.URL,
		APIToken: "vniq_test_token_value",
		RetryMax: 5,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.baseDelay = time.Millisecond // override 50ms default so retries don't blow the budget
	return c
}

// ---- constructor ----

// TestClient_New_ValidatesTokenPrefix — tokens must start with "vniq_".
func TestClient_New_ValidatesTokenPrefix(t *testing.T) {
	if _, err := New(Config{BaseURL: "https://api.vnetiq.com", APIToken: "vniq_abc"}); err != nil {
		t.Fatalf("vniq_ token rejected: %v", err)
	}
	if _, err := New(Config{BaseURL: "https://api.vnetiq.com", APIToken: "not-vniq-prefix"}); err == nil {
		t.Fatal("New accepted non-vniq token; want error")
	}
	if _, err := New(Config{BaseURL: "https://api.vnetiq.com", APIToken: ""}); err == nil {
		t.Fatal("New accepted empty token; want error")
	}
}

// TestClient_New_RejectsBadURL — malformed BaseURL is rejected.
func TestClient_New_RejectsBadURL(t *testing.T) {
	if _, err := New(Config{BaseURL: "::not-a-url::", APIToken: "vniq_abc"}); err == nil {
		t.Fatal("New accepted malformed URL; want error")
	}
	// Empty BaseURL → default applied → accepted.
	if _, err := New(Config{APIToken: "vniq_abc"}); err != nil {
		t.Fatalf("empty BaseURL should default to DefaultBaseURL: %v", err)
	}
	// Non-http(s) scheme is rejected.
	if _, err := New(Config{BaseURL: "ftp://example.com", APIToken: "vniq_abc"}); err == nil {
		t.Fatal("New accepted non-http scheme; want error")
	}
}

// TestClient_New_DefaultsRetryMaxAndTimeout — zero values are filled in.
func TestClient_New_DefaultsRetryMaxAndTimeout(t *testing.T) {
	c, err := New(Config{APIToken: "vniq_abc"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.retryMax != DefaultRetryMax {
		t.Fatalf("retryMax: got %d, want %d", c.retryMax, DefaultRetryMax)
	}
	if c.httpClient.Timeout != time.Duration(DefaultTimeoutSec)*time.Second {
		t.Fatalf("httpClient.Timeout: got %v", c.httpClient.Timeout)
	}
}

// ---- header injection ----

// TestClient_Do_AddsAuthHeader — every request includes Bearer auth.
func TestClient_Do_AddsAuthHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	if _, _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	want := "Bearer vniq_test_token_value"
	if gotAuth != want {
		t.Fatalf("Authorization: got %q, want %q", gotAuth, want)
	}
}

// TestClient_Do_AddsUserAgentHeader — User-Agent matches the templated shape.
func TestClient_Do_AddsUserAgentHeader(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	if _, _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	if !strings.HasPrefix(gotUA, "terraform-provider-vnetiq/") {
		t.Fatalf("User-Agent: %q does not start with terraform-provider-vnetiq/", gotUA)
	}
	// Must contain go runtime + os bits per the template.
	for _, want := range []string{"go ", ";"} {
		if !strings.Contains(gotUA, want) {
			t.Fatalf("User-Agent: %q missing %q", gotUA, want)
		}
	}
}

// TestClient_Do_RespectsCustomUserAgent — Config.UserAgent overrides default.
func TestClient_Do_RespectsCustomUserAgent(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c, err := New(Config{BaseURL: srv.URL, APIToken: "vniq_x", UserAgent: "custom/9.9.9"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.baseDelay = time.Millisecond
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	if _, _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	if gotUA != "custom/9.9.9" {
		t.Fatalf("User-Agent: got %q, want %q", gotUA, "custom/9.9.9")
	}
}

// ---- retry policy ----

// TestClient_Do_RetriesOn429 — 429 twice then 200 → succeeds after 3 attempts.
func TestClient_Do_RetriesOn429(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	status, body, err := c.do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if status != http.StatusOK {
		t.Fatalf("status: got %d, want 200", status)
	}
	if string(body) != `{"ok":true}` {
		t.Fatalf("body: got %q", string(body))
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("attempts: got %d, want 3", got)
	}
}

// TestClient_Do_RetriesOn5xx — 500 twice then 200 → succeeds.
func TestClient_Do_RetriesOn5xx(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	if _, _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 3 {
		t.Fatalf("attempts: got %d, want 3", got)
	}
}

// TestClient_Do_NoRetryOn4xxOther — 400 → 1 attempt only.
func TestClient_Do_NoRetryOn4xxOther(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"bad_request","message":"nope"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	status, _, err := c.do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if status != http.StatusBadRequest {
		t.Fatalf("status: got %d, want 400", status)
	}
	if got := atomic.LoadInt32(&attempts); got != 1 {
		t.Fatalf("attempts: got %d, want 1 (no retry on 4xx-other)", got)
	}
}

// TestClient_Do_RespectsRetryMax — 429 forever → gives up after retry_max+1 attempts.
func TestClient_Do_RespectsRetryMax(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&attempts, 1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	c.retryMax = 3
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	status, _, err := c.do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	if status != http.StatusTooManyRequests {
		t.Fatalf("status: got %d, want 429", status)
	}
	// 1 initial attempt + retryMax retries = 4 attempts.
	if got := atomic.LoadInt32(&attempts); got != 4 {
		t.Fatalf("attempts: got %d, want 4 (1 initial + 3 retries)", got)
	}
}

// TestClient_Do_RespectsContextCancel — context cancelled during the
// backoff sleep → returns immediately with ctx.Err().
func TestClient_Do_RespectsContextCancel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	c.baseDelay = 50 * time.Millisecond // long enough for the cancel to land mid-backoff

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/v1/ping", nil)
	start := time.Now()
	_, _, err := c.do(req)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("do returned nil; want context error")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("do err: got %v, want context.Canceled", err)
	}
	// Should return well before the full retryMax * baseDelay budget.
	if elapsed > 500*time.Millisecond {
		t.Fatalf("do took %v; context cancel should have returned sooner", elapsed)
	}
}

// TestClient_Do_RetriesOnConnError — transport-level errors are retried.
// We simulate this by closing the server (next dial fails) after the first call.
func TestClient_Do_RetriesOnConnError(t *testing.T) {
	// Use a closed listener: dial fails immediately, every attempt.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close()

	c, err := New(Config{BaseURL: srv.URL, APIToken: "vniq_x", RetryMax: 2})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.baseDelay = time.Millisecond

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	if _, _, err := c.do(req); err == nil {
		t.Fatal("do returned nil; want connection error after retries exhausted")
	}
}

// TestClient_Do_RetryReplaysBody — POST body must reach the server on the
// winning retry attempt, not be emptied by an io.Reader being drained on the
// first attempt.
func TestClient_Do_RetryReplaysBody(t *testing.T) {
	var attempts int32
	var gotBodyOnWin []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		b, _ := io.ReadAll(r.Body)
		if n < 2 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		gotBodyOnWin = b
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	payload := `{"prefix_len":28}`
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/v1/x", strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	if _, _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	if got := atomic.LoadInt32(&attempts); got != 2 {
		t.Fatalf("attempts: got %d, want 2", got)
	}
	if string(gotBodyOnWin) != payload {
		t.Fatalf("winning attempt body: got %q, want %q", string(gotBodyOnWin), payload)
	}
}

// ---- regression smoke ----

// TestClient_Do_UnauthorizedEnvelopeMapsToSentinel — 401 with envelope code
// "unauthenticated" maps cleanly to ErrUnauthorized via errors.Is.
func TestClient_Do_UnauthorizedEnvelopeMapsToSentinel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"invalid or missing token"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	// Drive through a real Allocate so we exercise the end-to-end mapping.
	_, err := c.Allocate(context.Background(), "org-x", "res-x", "key-1", AllocateRequest{PrefixLen: 28})
	if err == nil {
		t.Fatal("Allocate returned nil; want unauthorized")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("errors.Is(err, ErrUnauthorized) = false; err = %v", err)
	}
}

// TestClient_Do_UnauthorizedBareBodyMapsToSentinel — 401 with NO envelope
// must still map to ErrUnauthorized (catch-all from the plan).
func TestClient_Do_UnauthorizedBareBodyMapsToSentinel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		// No body at all — stripped 401 from a fronting proxy etc.
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.Allocate(context.Background(), "org-x", "res-x", "key-1", AllocateRequest{PrefixLen: 28})
	if err == nil {
		t.Fatal("Allocate returned nil; want unauthorized")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("errors.Is(err, ErrUnauthorized) = false; err = %v", err)
	}
}

// TestClient_New_NormalizesTrailingSlash — user-configured BaseURLs with
// trailing slashes must not produce double-slash request URLs at the wire.
// endpointf in allocation.go concatenates c.base.String() + "/v1/..." so
// a trailing slash on the base would have produced "https://host//v1/...".
// New() now strips trailing slashes from both Path and RawPath once at
// construction so every downstream call site sees a clean base.
func TestClient_New_NormalizesTrailingSlash(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"no_trailing", "https://api.vnetiq.com", "https://api.vnetiq.com"},
		{"one_trailing", "https://api.vnetiq.com/", "https://api.vnetiq.com"},
		{"many_trailing", "https://api.vnetiq.com///", "https://api.vnetiq.com"},
		{"path_no_trailing", "https://api.vnetiq.com/prefix", "https://api.vnetiq.com/prefix"},
		{"path_one_trailing", "https://api.vnetiq.com/prefix/", "https://api.vnetiq.com/prefix"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, err := New(Config{BaseURL: tc.in, APIToken: "vniq_test_xxx"})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			if got := c.base.String(); got != tc.want {
				t.Fatalf("base url: got %q want %q", got, tc.want)
			}
		})
	}
}

// TestClient_TrailingSlashBaseURL_BuildsCleanRequestPath — round-trip proof
// that a trailing-slash BaseURL still produces single-slash /v1/... at the
// wire. Exercises the constructor's normalization through a real
// ReleaseAllocation call.
func TestClient_TrailingSlashBaseURL_BuildsCleanRequestPath(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	// BaseURL deliberately has trailing slash.
	c, err := New(Config{BaseURL: srv.URL + "/", APIToken: "vniq_test_xxx"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	c.baseDelay = time.Millisecond
	if err := c.ReleaseAllocation(context.Background(), testOrgID, testAllID, false); err != nil {
		t.Fatalf("ReleaseAllocation: %v", err)
	}
	if !strings.HasPrefix(gotPath, "/v1/") {
		t.Fatalf("request path got %q, want /v1/... prefix", gotPath)
	}
	if strings.HasPrefix(gotPath, "//") {
		t.Fatalf("request path got %q, want clean single-slash /v1/...", gotPath)
	}
}

// Compile-time guard: APIError implements error.
var _ error = (*APIError)(nil)
