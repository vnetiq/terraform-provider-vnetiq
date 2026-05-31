package client

import "time"

// Test/observability accessors. Added as a small drive-by for PR-C so the
// provider's Configure tests can assert on retry/timeout/baseURL without
// reaching into unexported fields from a downstream package.
//
// Intentionally read-only: there is no setter surface. Construction-time
// Config remains the only mutator.

// BaseURL returns the canonical base URL string (with trailing slashes
// already stripped by New). Useful for downstream tests that need to
// confirm env-var resolution landed where they expected.
func (c *Client) BaseURL() string {
	if c == nil || c.base == nil {
		return ""
	}
	return c.base.String()
}

// RetryMax returns the configured maximum retry count for 429/5xx and
// transport errors. The initial attempt is not counted.
func (c *Client) RetryMax() int {
	if c == nil {
		return 0
	}
	return c.retryMax
}

// Timeout returns the per-request HTTP timeout applied to the underlying
// *http.Client. Zero when the Client is nil (defensive).
func (c *Client) Timeout() time.Duration {
	if c == nil || c.httpClient == nil {
		return 0
	}
	return c.httpClient.Timeout
}
