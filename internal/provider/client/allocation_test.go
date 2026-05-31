package client

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testOrgID = "0e7c3a3a-1111-2222-3333-444455556666"
	testResID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	testAllID = "12345678-1234-1234-1234-123456789012"
)

// ---- Allocate ----

func TestAllocate_Success_201(t *testing.T) {
	want := Allocation{
		ID:            testAllID,
		ReservationID: testResID,
		CIDR:          "10.0.0.0/28",
		PrefixLen:     28,
		Status:        "allocated",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method: got %s, want POST", r.Method)
		}
		wantPath := "/v1/orgs/" + testOrgID + "/reservations/" + testResID + "/allocations"
		if r.URL.Path != wantPath {
			t.Errorf("path: got %s, want %s", r.URL.Path, wantPath)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	res, err := c.Allocate(context.Background(), testOrgID, testResID, "key-1", AllocateRequest{PrefixLen: 28})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if !res.Created {
		t.Fatal("Created: got false, want true")
	}
	if res.Allocation.ID != want.ID {
		t.Fatalf("ID: got %s, want %s", res.Allocation.ID, want.ID)
	}
	if res.Allocation.CIDR != want.CIDR {
		t.Fatalf("CIDR: got %s, want %s", res.Allocation.CIDR, want.CIDR)
	}
}

func TestAllocate_IdempotentReplay_200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(Allocation{
			ID: testAllID, CIDR: "10.0.0.0/28", PrefixLen: 28, Status: "allocated",
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	res, err := c.Allocate(context.Background(), testOrgID, testResID, "key-1", AllocateRequest{PrefixLen: 28})
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if res.Created {
		t.Fatal("Created: got true, want false (idempotent replay)")
	}
	if res.Allocation.CIDR != "10.0.0.0/28" {
		t.Fatalf("CIDR: got %s", res.Allocation.CIDR)
	}
}

func TestAllocate_RequiresIdempotencyKey(t *testing.T) {
	var hit bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit = true
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.Allocate(context.Background(), testOrgID, testResID, "", AllocateRequest{PrefixLen: 28})
	if err == nil {
		t.Fatal("Allocate with empty key returned nil; want client-side error")
	}
	if hit {
		t.Fatal("server was hit; client should have failed before HTTP")
	}
}

func TestAllocate_ForwardsIdempotencyKeyHeader(t *testing.T) {
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Allocation{ID: testAllID, CIDR: "10.0.0.0/28"})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	if _, err := c.Allocate(context.Background(), testOrgID, testResID, "my-uuid-1234", AllocateRequest{PrefixLen: 28}); err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if gotKey != "my-uuid-1234" {
		t.Fatalf("Idempotency-Key: got %q, want %q", gotKey, "my-uuid-1234")
	}
}

func TestAllocate_ForwardsRequestBody(t *testing.T) {
	var gotBody AllocateRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("body unmarshal: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(Allocation{ID: testAllID, CIDR: "10.0.0.0/28"})
	}))
	defer srv.Close()

	label := "app-subnet-prod"
	req := AllocateRequest{
		PrefixLen: 28,
		Label:     &label,
		Metadata:  map[string]string{"env": "prod", "owner": "ops"},
	}
	c := newTestClient(t, srv)
	if _, err := c.Allocate(context.Background(), testOrgID, testResID, "key-1", req); err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if gotBody.PrefixLen != 28 {
		t.Fatalf("prefix_len: got %d", gotBody.PrefixLen)
	}
	if gotBody.Label == nil || *gotBody.Label != "app-subnet-prod" {
		t.Fatalf("label: got %v", gotBody.Label)
	}
	if gotBody.Metadata["env"] != "prod" {
		t.Fatalf("metadata.env: got %q", gotBody.Metadata["env"])
	}
}

func TestAllocate_NoSpace_422_PreservesLargestAvailable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":{"code":"no_space","message":"no free block","largest_available":"10.0.0.0/26"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.Allocate(context.Background(), testOrgID, testResID, "key-1", AllocateRequest{PrefixLen: 24})
	if err == nil {
		t.Fatal("Allocate returned nil; want no_space error")
	}
	if !errors.Is(err, ErrNoSpace) {
		t.Fatalf("errors.Is(err, ErrNoSpace) = false; err = %v", err)
	}
	// Extract the concrete *APIError to inspect LargestAvailable.
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("errors.As failed; err = %v", err)
	}
	if apiErr.LargestAvailable == nil {
		t.Fatal("LargestAvailable: got nil, want non-nil")
	}
	if *apiErr.LargestAvailable != "10.0.0.0/26" {
		t.Fatalf("LargestAvailable: got %q, want %q", *apiErr.LargestAvailable, "10.0.0.0/26")
	}
}

func TestAllocate_ErrorCodeMatrix(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		code     string
		sentinel *APIError
	}{
		{"idempotency_key_required", 400, "idempotency_key_required", ErrIdempotencyKeyRequired},
		{"idempotency_key_invalid", 400, "idempotency_key_invalid", ErrIdempotencyKeyInvalid},
		{"idempotency_key_released", 409, "idempotency_key_released", ErrIdempotencyKeyReleased},
		{"reservation_not_found", 404, "reservation_not_found", ErrReservationNotFound},
		{"reservation_closed", 409, "reservation_closed", ErrReservationClosed},
		{"no_space", 422, "no_space", ErrNoSpace},
		{"insufficient_scope", 403, "insufficient_scope", ErrInsufficientScope},
		{"token_org_mismatch", 403, "token_org_mismatch", ErrTokenOrgMismatch},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				body := `{"error":{"code":"` + tc.code + `","message":"err"}}`
				_, _ = w.Write([]byte(body))
			}))
			defer srv.Close()

			c := newTestClient(t, srv)
			_, err := c.Allocate(context.Background(), testOrgID, testResID, "key-1", AllocateRequest{PrefixLen: 28})
			if err == nil {
				t.Fatal("Allocate returned nil; want error")
			}
			if !errors.Is(err, tc.sentinel) {
				t.Fatalf("errors.Is(err, %s) = false; err = %v", tc.code, err)
			}
		})
	}
}

// ---- GetAllocation ----

func TestGetAllocation_Success_200(t *testing.T) {
	want := Allocation{
		ID:            testAllID,
		ReservationID: testResID,
		CIDR:          "10.0.0.0/28",
		PrefixLen:     28,
		Status:        "allocated",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method: got %s, want GET", r.Method)
		}
		wantPath := "/v1/orgs/" + testOrgID + "/allocations/" + testAllID
		if r.URL.Path != wantPath {
			t.Errorf("path: got %s, want %s", r.URL.Path, wantPath)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	got, err := c.GetAllocation(context.Background(), testOrgID, testAllID)
	if err != nil {
		t.Fatalf("GetAllocation: %v", err)
	}
	if got.ID != want.ID || got.CIDR != want.CIDR {
		t.Fatalf("Allocation: got %+v, want %+v", got, want)
	}
}

func TestGetAllocation_NotFound_404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"allocation_not_found","message":"allocation not found"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.GetAllocation(context.Background(), testOrgID, testAllID)
	if err == nil {
		t.Fatal("GetAllocation returned nil; want not_found")
	}
	if !errors.Is(err, ErrAllocationNotFound) {
		t.Fatalf("errors.Is(err, ErrAllocationNotFound) = false; err = %v", err)
	}
}

// ---- ReleaseAllocation ----

func TestReleaseAllocation_Success_204(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			t.Errorf("method: got %s, want DELETE", r.Method)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	if err := c.ReleaseAllocation(context.Background(), testOrgID, testAllID, false); err != nil {
		t.Fatalf("ReleaseAllocation: %v", err)
	}
}

func TestReleaseAllocation_NotFound_404Idempotent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"allocation_not_found","message":"allocation not found"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	err := c.ReleaseAllocation(context.Background(), testOrgID, testAllID, false)
	if err == nil {
		t.Fatal("ReleaseAllocation returned nil; the client surfaces 404 as a sentinel (caller decides idempotency)")
	}
	if !errors.Is(err, ErrAllocationNotFound) {
		t.Fatalf("errors.Is(err, ErrAllocationNotFound) = false; err = %v", err)
	}
}

func TestReleaseAllocation_FulfilledNoForce_409(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"code":"fulfilled_requires_manual","message":"force required"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	err := c.ReleaseAllocation(context.Background(), testOrgID, testAllID, false)
	if err == nil {
		t.Fatal("ReleaseAllocation returned nil; want fulfilled_requires_manual")
	}
	if !errors.Is(err, ErrFulfilledRequiresManual) {
		t.Fatalf("errors.Is(err, ErrFulfilledRequiresManual) = false; err = %v", err)
	}
}

func TestReleaseAllocation_ForwardsForceQuery(t *testing.T) {
	cases := []struct {
		name      string
		force     bool
		wantQuery string
	}{
		{"force=true", true, "true"},
		{"force=false", false, ""},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var gotForce string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotForce = r.URL.Query().Get("force")
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()

			c := newTestClient(t, srv)
			if err := c.ReleaseAllocation(context.Background(), testOrgID, testAllID, tc.force); err != nil {
				t.Fatalf("ReleaseAllocation: %v", err)
			}
			if gotForce != tc.wantQuery {
				t.Fatalf("force query: got %q, want %q", gotForce, tc.wantQuery)
			}
			if tc.force {
				// Sanity: when force=true, the raw query should literally
				// include the param.
				// (We can't see the URL from this side, but gotForce==tc.wantQuery
				// is the meaningful assertion.)
				_ = strings.TrimSpace
			}
		})
	}
}
