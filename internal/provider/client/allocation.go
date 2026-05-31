package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Allocation mirrors the wire shape returned by /v1 allocation endpoints.
// Optional/nullable fields are pointers so json's zero/omitempty rules
// don't lose the present-but-empty distinction.
type Allocation struct {
	ID            string            `json:"id"`
	ReservationID string            `json:"reservation_id"`
	CIDR          string            `json:"cidr"`
	PrefixLen     int               `json:"prefix_len"`
	Status        string            `json:"status"`
	Label         *string           `json:"label,omitempty"`
	Metadata      map[string]string `json:"metadata,omitempty"`
	CreatedAt     string            `json:"created_at,omitempty"`
	FulfilledAt   *string           `json:"fulfilled_at,omitempty"`
	ObservedKind  *string           `json:"observed_kind,omitempty"`
	ObservedID    *string           `json:"observed_id,omitempty"`
	ReleasedAt    *string           `json:"released_at,omitempty"`
}

// AllocateRequest is the body for POST /v1/.../allocations.
type AllocateRequest struct {
	PrefixLen int               `json:"prefix_len"`
	Label     *string           `json:"label,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// AllocateResult wraps the response so callers can distinguish a fresh
// allocation (201) from an idempotent replay (200). Both carry the same
// Allocation payload; only the Created bit differs.
type AllocateResult struct {
	Allocation Allocation
	Created    bool
}

// Allocate calls POST /v1/orgs/{org}/reservations/{rid}/allocations.
//
// idempotencyKey must be non-empty — the provider resource (PR-D)
// generates and persists it; the client only forwards. An empty key is
// a client-side error (no HTTP call); a server-rejected key surfaces
// as ErrIdempotencyKeyRequired / ErrIdempotencyKeyInvalid /
// ErrIdempotencyKeyReleased.
func (c *Client) Allocate(ctx context.Context, orgID, reservationID, idempotencyKey string, req AllocateRequest) (*AllocateResult, error) {
	if idempotencyKey == "" {
		return nil, fmt.Errorf("client: Idempotency-Key is required")
	}

	body, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("client: marshal allocate request: %w", err)
	}

	endpoint := c.endpointf("/v1/orgs/%s/reservations/%s/allocations", orgID, reservationID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("client: build allocate request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Idempotency-Key", idempotencyKey)

	status, respBody, err := c.do(httpReq)
	if err != nil {
		return nil, err
	}

	switch status {
	case http.StatusCreated:
		var alloc Allocation
		if err := json.Unmarshal(respBody, &alloc); err != nil {
			return nil, fmt.Errorf("client: decode allocation: %w (body=%s)", err, string(respBody))
		}
		return &AllocateResult{Allocation: alloc, Created: true}, nil
	case http.StatusOK:
		var alloc Allocation
		if err := json.Unmarshal(respBody, &alloc); err != nil {
			return nil, fmt.Errorf("client: decode allocation: %w (body=%s)", err, string(respBody))
		}
		return &AllocateResult{Allocation: alloc, Created: false}, nil
	default:
		return nil, mapStatusErr(status, respBody)
	}
}

// GetAllocation calls GET /v1/orgs/{org}/allocations/{aid}.
//
// 200 → *Allocation. 404 → ErrAllocationNotFound. Other non-2xx surfaces
// the typed *APIError parsed from the envelope.
func (c *Client) GetAllocation(ctx context.Context, orgID, allocationID string) (*Allocation, error) {
	endpoint := c.endpointf("/v1/orgs/%s/allocations/%s", orgID, allocationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("client: build get request: %w", err)
	}

	status, body, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		var alloc Allocation
		if err := json.Unmarshal(body, &alloc); err != nil {
			return nil, fmt.Errorf("client: decode allocation: %w (body=%s)", err, string(body))
		}
		return &alloc, nil
	}
	return nil, mapStatusErr(status, body)
}

// ReleaseAllocation calls DELETE /v1/orgs/{org}/allocations/{aid}?force=…
//
// 204 → nil (success). 404 with code allocation_not_found → returns
// ErrAllocationNotFound; the caller (provider resource) decides whether
// to treat the 404 as idempotent destroy. 409 fulfilled_requires_manual
// → ErrFulfilledRequiresManual. Other non-2xx returns the typed
// *APIError parsed from the envelope.
func (c *Client) ReleaseAllocation(ctx context.Context, orgID, allocationID string, force bool) error {
	endpoint := c.endpointf("/v1/orgs/%s/allocations/%s", orgID, allocationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return fmt.Errorf("client: build release request: %w", err)
	}
	if force {
		q := req.URL.Query()
		q.Set("force", "true")
		req.URL.RawQuery = q.Encode()
	}

	status, body, err := c.do(req)
	if err != nil {
		return err
	}
	if status == http.StatusNoContent {
		return nil
	}
	return mapStatusErr(status, body)
}

// endpointf builds an absolute URL from the client's base URL and a
// printf-style path. fmt.Sprintf is sufficient here because every caller
// supplies UUIDs that don't need URL-escaping; if that changes (e.g.
// labels in path), switch to url.PathEscape.
func (c *Client) endpointf(format string, args ...any) string {
	rel := fmt.Sprintf(format, args...)
	// base.JoinPath would be cleanest, but base may carry an empty path
	// and we want the absolute form on the wire. Sprintf is simpler.
	return c.base.String() + rel
}

// mapStatusErr turns a non-2xx (status, body) into a typed *APIError.
//
// Two reconciliations live here, both deliberate:
//
//  1. A bare/empty 401 body is mapped to ErrUnauthorized — the plan
//     requires this be the catch-all when the envelope is absent (e.g.
//     a fronting proxy stripped the body). parseEnvelope would return
//     Code="unknown" in that case, which won't match the sentinel.
//
//  2. status alone isn't enough to discriminate codes the API documents
//     at the same HTTP status (e.g. 409 reservation_closed vs 409
//     idempotency_key_released); we surface whatever code the envelope
//     carries.
func mapStatusErr(status int, body []byte) error {
	apiErr := parseEnvelope(status, body)
	if status == http.StatusUnauthorized && apiErr.Code == "unknown" {
		apiErr.Code = ErrUnauthorized.Code
		if apiErr.Message == "" {
			apiErr.Message = "unauthorized"
		}
	}
	return apiErr
}
