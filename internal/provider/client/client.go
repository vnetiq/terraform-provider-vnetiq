package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Defaults exported so callers can reason about the retry budget without
// importing internal constants. Changing these is a breaking change.
const (
	DefaultBaseURL    = "https://api.vnetiq.com"
	DefaultRetryMax   = 5
	DefaultTimeoutSec = 30

	// userAgentTemplate is filled with (providerVersion, goVersion, GOOS).
	userAgentTemplate = "terraform-provider-vnetiq/%s (go %s; %s)"

	// defaultBaseDelay is the first backoff step. Tests override this
	// via the unexported baseDelay field on Client to keep the suite
	// inside its <2s budget.
	defaultBaseDelay = 50 * time.Millisecond

	// defaultMaxRetryAfter caps how long do() will honor a 429
	// Retry-After header. A misbehaving server returning
	// "Retry-After: 86400" must not stall the provider for a day; we
	// clamp at 30s. Tests override this via the unexported
	// maxRetryAfter field so the cap-clamp case stays fast.
	defaultMaxRetryAfter = 30 * time.Second
)

// providerVersion is the User-Agent version segment. Declared as a var
// (not const) so GoReleaser can override it at link time via:
//
//	-X github.com/sivakumar-stark/terraform-provider-vnetiq/internal/provider/client.providerVersion={{.Version}}
//
// Defaults to "dev" so the UA is always non-empty when the binary is
// built without ldflags (go run / go test / local dev).
var providerVersion = "dev"

// Config is the public surface for constructing a Client. Empty values
// fall back to package defaults; APIToken is mandatory.
type Config struct {
	// BaseURL is the API root (e.g. https://api.vnetiq.com). Defaults to
	// DefaultBaseURL when empty. Must be http or https.
	BaseURL string

	// APIToken is the bearer token. Must start with "vniq_" — the public
	// /v1 surface rejects anything else with 401 (see vnet-iq
	// internal/auth/token.go), so we fail fast at construction.
	APIToken string

	// RetryMax is the maximum number of retries for 429/5xx and
	// connection errors. Defaults to DefaultRetryMax. Initial attempt
	// is not counted (so RetryMax=3 → up to 4 total attempts).
	RetryMax int

	// TimeoutSec is the per-request HTTP timeout, applied to the
	// underlying *http.Client. Defaults to DefaultTimeoutSec.
	TimeoutSec int

	// Logger receives slog events for every retry attempt. Defaults to
	// slog.Default().
	Logger *slog.Logger

	// UserAgent overrides the default templated UA. Useful for tests
	// and integrators who want to identify themselves explicitly.
	UserAgent string
}

// Client is a thin HTTP wrapper over the /v1 allocation surface.
//
// The exported method surface is in allocation.go (Allocate /
// GetAllocation / ReleaseAllocation). do() and the retry loop are
// unexported and shared by all three.
type Client struct {
	base       *url.URL
	token      string
	httpClient *http.Client
	retryMax   int
	logger     *slog.Logger
	userAgent  string

	// baseDelay is the initial backoff duration; test-only override.
	// Set to defaultBaseDelay in New(). Doubles per attempt.
	baseDelay time.Duration

	// maxRetryAfter caps a server-supplied Retry-After value. Test-only
	// override; set to defaultMaxRetryAfter in New().
	maxRetryAfter time.Duration
}

// New constructs a Client from the given Config. Fails if the token is
// empty / not "vniq_"-prefixed, or the URL is unparseable / non-http(s).
func New(cfg Config) (*Client, error) {
	if cfg.APIToken == "" {
		return nil, fmt.Errorf("client: APIToken is required")
	}
	if !strings.HasPrefix(cfg.APIToken, "vniq_") {
		return nil, fmt.Errorf("client: APIToken must start with %q", "vniq_")
	}

	rawURL := cfg.BaseURL
	if rawURL == "" {
		rawURL = DefaultBaseURL
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("client: BaseURL parse: %w", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, fmt.Errorf("client: BaseURL scheme must be http or https, got %q", parsed.Scheme)
	}
	if parsed.Host == "" {
		return nil, fmt.Errorf("client: BaseURL host is empty")
	}
	// Strip trailing slashes once at construction so endpointf's
	// c.base.String() + "/v1/..." concat in allocation.go never produces
	// "//v1/..." at the wire. Single point of normalization keeps the
	// downstream call-site surface unchanged.
	parsed.Path = strings.TrimRight(parsed.Path, "/")
	if parsed.RawPath != "" {
		parsed.RawPath = strings.TrimRight(parsed.RawPath, "/")
	}

	retryMax := cfg.RetryMax
	if retryMax <= 0 {
		retryMax = DefaultRetryMax
	}
	timeoutSec := cfg.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = DefaultTimeoutSec
	}
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	ua := cfg.UserAgent
	if ua == "" {
		// runtime.Version() already prefixes "go" (e.g. "go1.25.0"); strip
		// it so the template's literal "go " doesn't render "go go1.25.0".
		goVer := strings.TrimPrefix(runtime.Version(), "go")
		ua = fmt.Sprintf(userAgentTemplate, providerVersion, goVer, runtime.GOOS)
	}

	return &Client{
		base:          parsed,
		token:         cfg.APIToken,
		httpClient:    &http.Client{Timeout: time.Duration(timeoutSec) * time.Second},
		retryMax:      retryMax,
		logger:        logger,
		userAgent:     ua,
		baseDelay:     defaultBaseDelay,
		maxRetryAfter: defaultMaxRetryAfter,
	}, nil
}

// do executes req with auth/UA injected, retrying on 429, 5xx, and
// transport errors up to retryMax with exponential backoff. Returns the
// final HTTP status and response body bytes — the caller maps status to
// a typed *APIError via parseEnvelope when it is non-2xx.
//
// Why return status (not just (body, error)): the 201/200 distinction
// for Allocate (create vs idempotent replay) needs the wire status. A
// pure error-or-body signature collapses that.
//
// Body replay: req.Body is captured once and reset on each retry so the
// winning attempt sees the full payload. Without this, the first retry
// reads zero bytes from a drained Reader and the server sees an empty
// body. We set req.GetBody too so the stdlib's own redirect-handling can
// also replay if needed.
func (c *Client) do(req *http.Request) (int, []byte, error) {
	ctx := req.Context()

	// Inject auth + UA once. These are stable per-Client so do() owns
	// them rather than duplicating across Allocate/Get/Release.
	req.Header.Set("Authorization", "Bearer "+c.token)
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", c.userAgent)
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}

	// Capture body for replay across retries.
	var rawBody []byte
	if req.Body != nil {
		b, err := io.ReadAll(req.Body)
		if err != nil {
			return 0, nil, fmt.Errorf("client: read request body: %w", err)
		}
		_ = req.Body.Close()
		rawBody = b
		req.Body = io.NopCloser(bytes.NewReader(rawBody))
		req.ContentLength = int64(len(rawBody))
		req.GetBody = func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(rawBody)), nil
		}
	}

	var lastStatus int
	var lastBody []byte
	var lastErr error

	maxAttempts := c.retryMax + 1
	for attempt := 0; attempt < maxAttempts; attempt++ {
		// Replay body on every attempt (including the first; cheap and
		// uniform).
		if rawBody != nil {
			req.Body = io.NopCloser(bytes.NewReader(rawBody))
			req.ContentLength = int64(len(rawBody))
		}

		resp, err := c.httpClient.Do(req)
		if err != nil {
			lastErr = err
			c.logger.LogAttrs(ctx, slog.LevelWarn, "vnetiq: transport error",
				slog.Int("attempt", attempt+1),
				slog.Int("max_attempts", maxAttempts),
				slog.String("err", err.Error()),
			)
			if !c.shouldRetryErr(ctx, err) || attempt == maxAttempts-1 {
				return 0, nil, err
			}
			if waitErr := c.backoff(ctx, attempt); waitErr != nil {
				return 0, nil, waitErr
			}
			continue
		}

		// Capture Retry-After before closing the body. Header is on the
		// Response struct, so it's still readable after Close(), but we
		// grab it up-front to keep the 429 branch below tight.
		serverDelay := retryAfterDelay(resp, c.maxRetryAfter)

		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			c.logger.LogAttrs(ctx, slog.LevelWarn, "vnetiq: response read error",
				slog.Int("attempt", attempt+1),
				slog.String("err", readErr.Error()),
			)
			if attempt == maxAttempts-1 {
				return resp.StatusCode, nil, readErr
			}
			if waitErr := c.backoff(ctx, attempt); waitErr != nil {
				return 0, nil, waitErr
			}
			continue
		}

		lastStatus = resp.StatusCode
		lastBody = body

		if !shouldRetryStatus(resp.StatusCode) {
			return resp.StatusCode, body, nil
		}

		c.logger.LogAttrs(ctx, slog.LevelWarn, "vnetiq: retryable status",
			slog.Int("attempt", attempt+1),
			slog.Int("max_attempts", maxAttempts),
			slog.Int("status", resp.StatusCode),
		)
		if attempt == maxAttempts-1 {
			// Return the last response so the caller can surface the
			// envelope to the user even though we exhausted retries.
			return resp.StatusCode, body, nil
		}

		// Retry-After is honored ONLY on 429 — the /v1 limiter (PR6 of
		// the API repo) sets it there. 5xx and connection errors keep
		// the exponential schedule unchanged. Missing/invalid/zero
		// Retry-After falls back to exponential too.
		if resp.StatusCode == http.StatusTooManyRequests && serverDelay > 0 {
			if waitErr := c.sleep(ctx, serverDelay); waitErr != nil {
				return 0, nil, waitErr
			}
			continue
		}
		if waitErr := c.backoff(ctx, attempt); waitErr != nil {
			return 0, nil, waitErr
		}
	}

	// Defensive fall-through — loop above always returns. If somehow
	// reached, surface whatever state we have.
	if lastErr != nil {
		return 0, nil, lastErr
	}
	return lastStatus, lastBody, nil
}

// shouldRetryStatus encodes the policy: retry on 429 and 5xx, never on
// 4xx-other or 2xx/3xx.
func shouldRetryStatus(status int) bool {
	if status == http.StatusTooManyRequests {
		return true
	}
	return status >= 500 && status <= 599
}

// shouldRetryErr decides whether a transport error is retryable.
// Context errors (cancel/deadline) are NEVER retried — the caller said stop.
// Everything else is treated as a transient connection failure.
func (c *Client) shouldRetryErr(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	return true
}

// backoff sleeps for the attempt-th exponential interval. Returns
// ctx.Err() if the context is cancelled mid-sleep.
func (c *Client) backoff(ctx context.Context, attempt int) error {
	delay := c.baseDelay << attempt // 50ms, 100ms, 200ms, 400ms, 800ms at default
	return c.sleep(ctx, delay)
}

// sleep blocks for delay or until ctx is cancelled. Without the select,
// a long sleep (e.g. a 30s Retry-After) would defeat ctx cancellation.
func (c *Client) sleep(ctx context.Context, delay time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(delay):
		return nil
	}
}

// retryAfterDelay parses the Retry-After header on resp into a duration
// the client should sleep before its next retry. Returns 0 when the
// header is absent, malformed, non-positive, or describes a time already
// in the past. Honored values are clamped to maxDelay so a misbehaving
// server returning "Retry-After: 86400" cannot stall the provider for a
// day.
//
// Per RFC 9110 §10.2.3 the header is either a delta-seconds integer or
// an HTTP-date; both forms are accepted.
func retryAfterDelay(resp *http.Response, maxDelay time.Duration) time.Duration {
	if resp == nil {
		return 0
	}
	h := strings.TrimSpace(resp.Header.Get("Retry-After"))
	if h == "" {
		return 0
	}
	// Delta-seconds (most common; what the /v1 limiter sends).
	if n, err := strconv.Atoi(h); err == nil {
		if n <= 0 {
			return 0
		}
		d := time.Duration(n) * time.Second
		if d > maxDelay {
			return maxDelay
		}
		return d
	}
	// HTTP-date.
	if t, err := http.ParseTime(h); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return 0
		}
		if d > maxDelay {
			return maxDelay
		}
		return d
	}
	return 0
}
