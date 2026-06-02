package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// Reservation mirrors the wire shape returned by the /v1 reservation read
// endpoints. CreatedAt is a string (not time.Time) so the client never has
// to parse — the Terraform schema treats it as opaque, matching how
// Allocation.CreatedAt is handled in allocation.go.
type Reservation struct {
	ID          string  `json:"id"`
	OrgID       string  `json:"organization_id"`
	PoolID      *string `json:"pool_id,omitempty"`
	CIDR        string  `json:"cidr"`
	Name        string  `json:"name"`
	Description string  `json:"description,omitempty"`
	Status      string  `json:"status"` // "active" | "closed"
	CreatedAt   string  `json:"created_at,omitempty"`
}

// GetReservation calls GET /v1/orgs/{org}/reservations/{rid}.
//
// 200 → *Reservation. 404 reservation_not_found → ErrReservationNotFound.
// Other non-2xx surfaces the typed *APIError parsed from the envelope; a
// bare 401 with no body resolves to ErrUnauthorized via mapStatusErr's
// catch-all, matching GetAllocation.
func (c *Client) GetReservation(ctx context.Context, orgID, reservationID string) (*Reservation, error) {
	endpoint := c.endpointf("/v1/orgs/%s/reservations/%s", orgID, reservationID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("client: build get reservation request: %w", err)
	}

	status, body, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		var res Reservation
		if err := json.Unmarshal(body, &res); err != nil {
			return nil, fmt.Errorf("client: decode reservation: %w (body=%s)", err, string(body))
		}
		return &res, nil
	}
	return nil, mapStatusErr(status, body)
}

// ListReservations calls GET /v1/orgs/{org}/reservations.
//
// Returns the full list (no pagination on the wire today). The PR-K
// data source filters by name + status in Go; surfacing the slice
// unfiltered keeps this method's contract narrow.
//
// On an empty body ("[]") the method returns a non-nil empty slice so
// downstream "no reservations" paths don't have to special-case nil.
func (c *Client) ListReservations(ctx context.Context, orgID string) ([]Reservation, error) {
	endpoint := c.endpointf("/v1/orgs/%s/reservations", orgID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("client: build list reservations request: %w", err)
	}

	status, body, err := c.do(req)
	if err != nil {
		return nil, err
	}
	if status == http.StatusOK {
		var out []Reservation
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("client: decode reservations: %w (body=%s)", err, string(body))
		}
		if out == nil {
			out = []Reservation{}
		}
		return out, nil
	}
	return nil, mapStatusErr(status, body)
}
