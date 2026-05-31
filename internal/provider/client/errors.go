// Package client implements an HTTP client over the public /v1 allocation
// API. Errors are surfaced as typed *APIError values; sentinel vars enable
// errors.Is matching by Code so callers can branch on a stable code matrix
// regardless of how deeply the error is wrapped.
package client

import (
	"encoding/json"
	"fmt"
)

// APIError is the canonical error surface for non-2xx responses.
//
// HTTPStatus and Raw exist for callers that need to log the wire-level
// failure (e.g. correlate with server-side logs). LargestAvailable is
// populated only on no_space (422) per docs/public-api/design.md §6.3.
type APIError struct {
	// Code is the envelope's error.code value (e.g. "no_space"). The
	// special value "unknown" indicates the response did not parse into
	// the documented envelope shape — Raw and Message will hold the
	// original body for forensics.
	Code string

	// Message is the envelope's error.message value or, when the body
	// could not be parsed, the raw response body.
	Message string

	// HTTPStatus is the response status code that produced the error.
	HTTPStatus int

	// LargestAvailable is only set on no_space (422). It is the largest
	// prefix the reservation can currently satisfy, so a Terraform plan
	// can surface "you asked for /24 but only /26 is available".
	LargestAvailable *string

	// Raw is the response body. Useful for debugging unexpected codes.
	Raw []byte
}

// Error formats the APIError. Format kept stable enough to be useful in
// logs ("vnetiq: <status> <code>: <message>") but not load-bearing for any
// matcher — use errors.Is with a sentinel for control flow.
func (e *APIError) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("vnetiq: %d %s: %s", e.HTTPStatus, e.Code, e.Message)
}

// Is implements the errors.Is contract: a concrete *APIError matches any
// sentinel that shares the same Code field. HTTPStatus and Message are
// deliberately ignored — the wire status for "no_space" is always 422,
// but matching by code keeps callers decoupled from the exact status.
//
// This also means fmt.Errorf("ctx: %w", err) still matches the sentinel
// transparently, because errors.Is unwraps before invoking Is.
func (e *APIError) Is(target error) bool {
	t, ok := target.(*APIError)
	if !ok {
		return false
	}
	return e.Code == t.Code
}

// Sentinel values exposed for errors.Is matching. The HTTPStatus is set to
// the documented value for ergonomics (callers that want it can copy it
// when logging) but the matcher in (*APIError).Is only looks at Code.
//
// Note on naming: the wire emits "unauthenticated" for the 401 surface
// (see vnet-iq/internal/auth/token.go); the Go sentinel keeps the
// ergonomic "ErrUnauthorized" name but its Code is "unauthenticated" so
// errors.Is matches against the actual envelope.
var (
	ErrIdempotencyKeyRequired  = &APIError{Code: "idempotency_key_required", HTTPStatus: 400}
	ErrIdempotencyKeyInvalid   = &APIError{Code: "idempotency_key_invalid", HTTPStatus: 400}
	ErrIdempotencyKeyReleased  = &APIError{Code: "idempotency_key_released", HTTPStatus: 409}
	ErrReservationNotFound     = &APIError{Code: "reservation_not_found", HTTPStatus: 404}
	ErrReservationClosed       = &APIError{Code: "reservation_closed", HTTPStatus: 409}
	ErrNoSpace                 = &APIError{Code: "no_space", HTTPStatus: 422}
	ErrAllocationNotFound      = &APIError{Code: "allocation_not_found", HTTPStatus: 404}
	ErrFulfilledRequiresManual = &APIError{Code: "fulfilled_requires_manual", HTTPStatus: 409}
	ErrInsufficientScope       = &APIError{Code: "insufficient_scope", HTTPStatus: 403}
	ErrTokenOrgMismatch        = &APIError{Code: "token_org_mismatch", HTTPStatus: 403}
	// ErrUnauthorized matches the wire code "unauthenticated" (the API's
	// 401 envelope code) and is also used as the catch-all when a 401
	// arrives with no parseable body (stripped by a fronting proxy etc.).
	ErrUnauthorized = &APIError{Code: "unauthenticated", HTTPStatus: 401}
)

// parseEnvelope reads {error:{code,message,largest_available?}}. If the
// body does not parse into the documented envelope OR the code field is
// missing, returns a synthetic APIError with Code="unknown" and Message
// set to the raw body — so callers always get a typed value.
func parseEnvelope(httpStatus int, body []byte) *APIError {
	var env struct {
		Error struct {
			Code             string  `json:"code"`
			Message          string  `json:"message"`
			LargestAvailable *string `json:"largest_available,omitempty"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &env); err != nil || env.Error.Code == "" {
		return &APIError{
			Code:       "unknown",
			Message:    string(body),
			HTTPStatus: httpStatus,
			Raw:        body,
		}
	}
	return &APIError{
		Code:             env.Error.Code,
		Message:          env.Error.Message,
		HTTPStatus:       httpStatus,
		LargestAvailable: env.Error.LargestAvailable,
		Raw:              body,
	}
}
