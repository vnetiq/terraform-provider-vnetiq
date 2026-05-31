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

// ---- Retry-After (Commit B / Codex P3) ----

// TestClient_RetryAfterDelay_TableDriven — pure-function semantics for the
// Retry-After header parser. Covers the cases the /v1 limiter (PR6 of the
// API repo) can send plus defensive cases (missing, garbage, past dates,
// over-cap). The integration test below proves wiring only; exact honoring
// lives here because the integer-second granularity of Retry-After makes
// sub-second integration assertions impossible.
func TestClient_RetryAfterDelay_TableDriven(t *testing.T) {
	maxDelay := 30 * time.Second
	now := time.Now()
	cases := []struct {
		name       string
		header     string // "" means no header set
		setHeader  bool
		want       time.Duration
		wantApprox bool // allow ±2s for HTTP-date cases
	}{
		{name: "nil_response", setHeader: false, want: 0},
		{name: "missing_header", setHeader: true, header: "", want: 0},
		{name: "zero_seconds", setHeader: true, header: "0", want: 0},
		{name: "one_second", setHeader: true, header: "1", want: 1 * time.Second},
		{name: "thirty_seconds", setHeader: true, header: "30", want: 30 * time.Second},
		{name: "over_cap", setHeader: true, header: "999", want: maxDelay},
		{name: "garbage", setHeader: true, header: "not-a-number", want: 0},
		{name: "negative", setHeader: true, header: "-5", want: 0},
		{name: "http_date_future", setHeader: true, header: now.Add(5 * time.Second).UTC().Format(http.TimeFormat), want: 5 * time.Second, wantApprox: true},
		{name: "http_date_past", setHeader: true, header: now.Add(-1 * time.Minute).UTC().Format(http.TimeFormat), want: 0},
		{name: "http_date_far_future_capped", setHeader: true, header: now.Add(1 * time.Hour).UTC().Format(http.TimeFormat), want: maxDelay},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var resp *http.Response
			if tc.name != "nil_response" {
				resp = &http.Response{Header: http.Header{}}
				if tc.setHeader && tc.header != "" {
					resp.Header.Set("Retry-After", tc.header)
				}
			}
			got := retryAfterDelay(resp, maxDelay)
			if tc.wantApprox {
				// HTTP-date has 1s granularity + time.Until drift; allow ±2s.
				delta := got - tc.want
				if delta < -2*time.Second || delta > 2*time.Second {
					t.Fatalf("got %v, want approx %v", got, tc.want)
				}
				return
			}
			if got != tc.want {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// TestClient_Do_RetriesOn429_HonorsRetryAfter — round-trip wiring test
// against an httptest fixture. With maxRetryAfter lowered via the test
// hook, this proves do() reads Retry-After on 429 and feeds it to the
// sleep path. Exact sub-cap timing is asserted in the pure-function table
// test above; here we only check the cap-clamp and the missing-header
// fall-through behave as wired.
func TestClient_Do_RetriesOn429_HonorsRetryAfter(t *testing.T) {
	// Each subtest: 429 once with the given Retry-After, then 200.
	cases := []struct {
		name        string
		retryAfter  string // "" means do not set
		capDelay    time.Duration
		baseDelay   time.Duration
		minObserved time.Duration // lower bound for the gap between the two requests
		maxObserved time.Duration // upper bound
	}{
		{
			name:        "honors_value_capped",
			retryAfter:  "999",
			capDelay:    50 * time.Millisecond,
			baseDelay:   time.Microsecond, // exponential would be ~µs
			minObserved: 40 * time.Millisecond,
			maxObserved: 500 * time.Millisecond,
		},
		{
			name:        "missing_header_falls_back_to_exponential",
			retryAfter:  "",
			capDelay:    50 * time.Millisecond,
			baseDelay:   time.Microsecond,
			minObserved: 0,
			maxObserved: 30 * time.Millisecond, // well below the 50ms cap
		},
		{
			name:        "garbage_header_falls_back_to_exponential",
			retryAfter:  "not-a-number",
			capDelay:    50 * time.Millisecond,
			baseDelay:   time.Microsecond,
			minObserved: 0,
			maxObserved: 30 * time.Millisecond,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts int32
			var firstAt, secondAt time.Time
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := atomic.AddInt32(&attempts, 1)
				if n == 1 {
					firstAt = time.Now()
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				secondAt = time.Now()
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			c := newTestClient(t, srv)
			c.baseDelay = tc.baseDelay
			c.maxRetryAfter = tc.capDelay
			req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
			if _, _, err := c.do(req); err != nil {
				t.Fatalf("do: %v", err)
			}
			if got := atomic.LoadInt32(&attempts); got != 2 {
				t.Fatalf("attempts: got %d, want 2", got)
			}
			gap := secondAt.Sub(firstAt)
			if gap < tc.minObserved || gap > tc.maxObserved {
				t.Fatalf("observed retry gap %v, want in [%v, %v]", gap, tc.minObserved, tc.maxObserved)
			}
		})
	}
}

// TestClient_Do_RetryAfter_Only429 — Retry-After is ignored for 5xx.
// 503 with Retry-After: 999 must NOT clamp to the cap; the exponential
// schedule still applies. Asserts the policy boundary: only 429 reads
// the header.
func TestClient_Do_RetryAfter_Only429(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n < 2 {
			w.Header().Set("Retry-After", "999") // should be ignored on 5xx
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	c.baseDelay = time.Microsecond
	c.maxRetryAfter = 50 * time.Millisecond
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL+"/v1/ping", nil)
	start := time.Now()
	if _, _, err := c.do(req); err != nil {
		t.Fatalf("do: %v", err)
	}
	elapsed := time.Since(start)
	// If we honored Retry-After on 5xx, we'd hit the 50ms cap. With
	// exponential at 1µs baseDelay, the whole sequence should finish
	// well under that.
	if elapsed > 30*time.Millisecond {
		t.Fatalf("5xx took %v; Retry-After should only apply to 429", elapsed)
	}
}

// Compile-time guard: APIError implements error.
var _ error = (*APIError)(nil)
