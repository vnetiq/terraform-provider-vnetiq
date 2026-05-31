package client

import (
	"errors"
	"fmt"
	"testing"
)

// TestParseEnvelope_Success — well-formed envelope → APIError populated
// with Code, Message, HTTPStatus, and Raw set; LargestAvailable nil.
func TestParseEnvelope_Success(t *testing.T) {
	body := []byte(`{"error":{"code":"reservation_not_found","message":"reservation not found"}}`)
	e := parseEnvelope(404, body)
	if e == nil {
		t.Fatal("parseEnvelope returned nil")
	}
	if e.Code != "reservation_not_found" {
		t.Fatalf("Code: got %q, want %q", e.Code, "reservation_not_found")
	}
	if e.Message != "reservation not found" {
		t.Fatalf("Message: got %q", e.Message)
	}
	if e.HTTPStatus != 404 {
		t.Fatalf("HTTPStatus: got %d, want 404", e.HTTPStatus)
	}
	if e.LargestAvailable != nil {
		t.Fatalf("LargestAvailable: got %v, want nil", *e.LargestAvailable)
	}
	if string(e.Raw) != string(body) {
		t.Fatalf("Raw: got %q, want %q", string(e.Raw), string(body))
	}
}

// TestParseEnvelope_WithLargestAvailable — no_space body → LargestAvailable non-nil.
func TestParseEnvelope_WithLargestAvailable(t *testing.T) {
	body := []byte(`{"error":{"code":"no_space","message":"no free block","largest_available":"10.0.0.0/26"}}`)
	e := parseEnvelope(422, body)
	if e == nil {
		t.Fatal("parseEnvelope returned nil")
	}
	if e.Code != "no_space" {
		t.Fatalf("Code: got %q", e.Code)
	}
	if e.LargestAvailable == nil {
		t.Fatal("LargestAvailable: got nil, want non-nil")
	}
	if *e.LargestAvailable != "10.0.0.0/26" {
		t.Fatalf("LargestAvailable: got %q, want %q", *e.LargestAvailable, "10.0.0.0/26")
	}
}

// TestParseEnvelope_MalformedJSON → Code="unknown", Message=raw body.
func TestParseEnvelope_MalformedJSON(t *testing.T) {
	body := []byte("not json at all")
	e := parseEnvelope(500, body)
	if e == nil {
		t.Fatal("parseEnvelope returned nil")
	}
	if e.Code != "unknown" {
		t.Fatalf("Code: got %q, want %q", e.Code, "unknown")
	}
	if e.Message != "not json at all" {
		t.Fatalf("Message: got %q", e.Message)
	}
	if e.HTTPStatus != 500 {
		t.Fatalf("HTTPStatus: got %d, want 500", e.HTTPStatus)
	}
}

// TestParseEnvelope_MissingErrorCode → Code="unknown".
func TestParseEnvelope_MissingErrorCode(t *testing.T) {
	body := []byte(`{"error":{"message":"no code"}}`)
	e := parseEnvelope(500, body)
	if e == nil {
		t.Fatal("parseEnvelope returned nil")
	}
	if e.Code != "unknown" {
		t.Fatalf("Code: got %q, want %q", e.Code, "unknown")
	}
}

// TestParseEnvelope_EmptyBody → Code="unknown" (catch-all for stripped 401s).
func TestParseEnvelope_EmptyBody(t *testing.T) {
	e := parseEnvelope(401, []byte{})
	if e == nil {
		t.Fatal("parseEnvelope returned nil")
	}
	if e.Code != "unknown" {
		t.Fatalf("Code: got %q, want %q", e.Code, "unknown")
	}
	if e.HTTPStatus != 401 {
		t.Fatalf("HTTPStatus: got %d", e.HTTPStatus)
	}
}

// TestAPIError_Is_MatchesByCode — errors.Is matches by Code field regardless
// of HTTPStatus or Message. The whole point of the sentinel pattern.
func TestAPIError_Is_MatchesByCode(t *testing.T) {
	concrete := &APIError{
		Code:       "allocation_not_found",
		Message:    "the allocation was not found",
		HTTPStatus: 404,
	}
	if !errors.Is(concrete, ErrAllocationNotFound) {
		t.Fatal("errors.Is(concrete, ErrAllocationNotFound) returned false")
	}
	// Negative: a different code must NOT match.
	if errors.Is(concrete, ErrReservationNotFound) {
		t.Fatal("errors.Is(concrete, ErrReservationNotFound) returned true; should be false")
	}
}

// TestAPIError_Is_WrappedError — fmt.Errorf("ctx: %w", err) still matches.
func TestAPIError_Is_WrappedError(t *testing.T) {
	concrete := &APIError{Code: "no_space", HTTPStatus: 422}
	wrapped := fmt.Errorf("allocate failed: %w", concrete)
	if !errors.Is(wrapped, ErrNoSpace) {
		t.Fatal("errors.Is(wrapped, ErrNoSpace) returned false")
	}
}

// TestAPIError_Is_NonAPIErrorTarget — Is returns false for unrelated targets.
func TestAPIError_Is_NonAPIErrorTarget(t *testing.T) {
	concrete := &APIError{Code: "no_space"}
	other := errors.New("unrelated")
	if errors.Is(concrete, other) {
		t.Fatal("errors.Is matched an unrelated error; want false")
	}
}

// TestAPIError_Error_NilSafe — nil receiver doesn't panic.
func TestAPIError_Error_NilSafe(t *testing.T) {
	var e *APIError
	if got := e.Error(); got != "" {
		t.Fatalf("nil receiver Error(): got %q, want empty", got)
	}
}

// TestAPIError_Error_FormatsCleanly — non-nil produces a useful string.
func TestAPIError_Error_FormatsCleanly(t *testing.T) {
	e := &APIError{Code: "no_space", Message: "no free block", HTTPStatus: 422}
	got := e.Error()
	if got == "" {
		t.Fatal("Error() empty for populated APIError")
	}
	// Stable substring checks — don't lock the exact format, but the
	// status, code, and message should all be present.
	for _, want := range []string{"422", "no_space", "no free block"} {
		if !contains(got, want) {
			t.Fatalf("Error() = %q, missing %q", got, want)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
