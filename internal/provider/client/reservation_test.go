package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// PR-J test coverage for the Reservation read surface. Mirrors
// allocation_test.go's style: each test stands up an httptest.NewServer,
// the client routes through the shared do() retry loop, and assertions
// cover both wire-decode and the sentinel error matrix.
//
// Constants testOrgID / testResID are declared in allocation_test.go and
// reused here (same package).

const testRes2ID = "bbbbbbbb-cccc-dddd-eeee-ffffffffffff"

// ---- GetReservation ----

func TestGetReservation_Success_200(t *testing.T) {
	desc := "production network"
	pool := "pool-east"
	want := Reservation{
		ID:          testResID,
		OrgID:       testOrgID,
		PoolID:      &pool,
		CIDR:        "10.0.0.0/16",
		Name:        "prod-us-east-1",
		Description: desc,
		Status:      "active",
		CreatedAt:   "2026-06-02T10:00:00Z",
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method: got %s, want GET", r.Method)
		}
		wantPath := "/v1/orgs/" + testOrgID + "/reservations/" + testResID
		if r.URL.Path != wantPath {
			t.Errorf("path: got %s, want %s", r.URL.Path, wantPath)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	got, err := c.GetReservation(context.Background(), testOrgID, testResID)
	if err != nil {
		t.Fatalf("GetReservation: %v", err)
	}
	if got.ID != want.ID {
		t.Fatalf("ID: got %s, want %s", got.ID, want.ID)
	}
	if got.CIDR != want.CIDR {
		t.Fatalf("CIDR: got %s, want %s", got.CIDR, want.CIDR)
	}
	if got.Name != want.Name {
		t.Fatalf("Name: got %s, want %s", got.Name, want.Name)
	}
	if got.Status != want.Status {
		t.Fatalf("Status: got %s, want %s", got.Status, want.Status)
	}
	if got.Description != want.Description {
		t.Fatalf("Description: got %s, want %s", got.Description, want.Description)
	}
	if got.PoolID == nil || *got.PoolID != pool {
		t.Fatalf("PoolID: got %v, want %s", got.PoolID, pool)
	}
	if got.CreatedAt != want.CreatedAt {
		t.Fatalf("CreatedAt: got %s, want %s", got.CreatedAt, want.CreatedAt)
	}
}

func TestGetReservation_NotFound_404(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":"reservation_not_found","message":"reservation not found"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.GetReservation(context.Background(), testOrgID, testResID)
	if err == nil {
		t.Fatal("GetReservation returned nil; want not_found")
	}
	if !errors.Is(err, ErrReservationNotFound) {
		t.Fatalf("errors.Is(err, ErrReservationNotFound) = false; err = %v", err)
	}
}

// TestGetReservation_Unauthorized_401_NoBody — bare 401 with no envelope must
// still resolve to ErrUnauthorized via mapStatusErr's catch-all (matches the
// GetAllocation behaviour; a fronting proxy could strip the body).
func TestGetReservation_Unauthorized_401_NoBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.GetReservation(context.Background(), testOrgID, testResID)
	if err == nil {
		t.Fatal("GetReservation returned nil; want unauthorized")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("errors.Is(err, ErrUnauthorized) = false; err = %v", err)
	}
}

func TestGetReservation_InsufficientScope_403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_scope","message":"missing reservations:read"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.GetReservation(context.Background(), testOrgID, testResID)
	if err == nil {
		t.Fatal("GetReservation returned nil; want insufficient_scope")
	}
	if !errors.Is(err, ErrInsufficientScope) {
		t.Fatalf("errors.Is(err, ErrInsufficientScope) = false; err = %v", err)
	}
}

func TestGetReservation_TokenOrgMismatch_403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"token_org_mismatch","message":"token does not belong to this org"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.GetReservation(context.Background(), testOrgID, testResID)
	if err == nil {
		t.Fatal("GetReservation returned nil; want token_org_mismatch")
	}
	if !errors.Is(err, ErrTokenOrgMismatch) {
		t.Fatalf("errors.Is(err, ErrTokenOrgMismatch) = false; err = %v", err)
	}
}

// ---- ListReservations ----

func TestListReservations_Success_200(t *testing.T) {
	want := []Reservation{
		{ID: testResID, OrgID: testOrgID, CIDR: "10.0.0.0/16", Name: "prod-us-east-1", Status: "active"},
		{ID: testRes2ID, OrgID: testOrgID, CIDR: "10.1.0.0/16", Name: "staging-us-east-1", Status: "active"},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method: got %s, want GET", r.Method)
		}
		wantPath := "/v1/orgs/" + testOrgID + "/reservations"
		if r.URL.Path != wantPath {
			t.Errorf("path: got %s, want %s", r.URL.Path, wantPath)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	got, err := c.ListReservations(context.Background(), testOrgID)
	if err != nil {
		t.Fatalf("ListReservations: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("len: got %d, want 2", len(got))
	}
	if got[0].Name != "prod-us-east-1" || got[1].Name != "staging-us-east-1" {
		t.Fatalf("order/Names: got %s, %s", got[0].Name, got[1].Name)
	}
	if got[0].CIDR != "10.0.0.0/16" {
		t.Fatalf("CIDR[0]: got %s", got[0].CIDR)
	}
}

// TestListReservations_Empty_200 — server returns "[]" (which encoding/json
// decodes to a nil slice). The data source filter loop in PR-K iterates the
// result; nil iterates fine but treating "no reservations" as a non-error
// distinct from a network failure is clearer with a non-nil empty slice.
func TestListReservations_Empty_200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	got, err := c.ListReservations(context.Background(), testOrgID)
	if err != nil {
		t.Fatalf("ListReservations: %v", err)
	}
	if got == nil {
		t.Fatal("ListReservations returned nil slice on empty body; want non-nil empty slice")
	}
	if len(got) != 0 {
		t.Fatalf("len: got %d, want 0", len(got))
	}
}

func TestListReservations_Unauthorized_401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthenticated","message":"bad token"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.ListReservations(context.Background(), testOrgID)
	if err == nil {
		t.Fatal("ListReservations returned nil; want unauthorized")
	}
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("errors.Is(err, ErrUnauthorized) = false; err = %v", err)
	}
}

func TestListReservations_InsufficientScope_403(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":"insufficient_scope","message":"missing reservations:read"}}`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	_, err := c.ListReservations(context.Background(), testOrgID)
	if err == nil {
		t.Fatal("ListReservations returned nil; want insufficient_scope")
	}
	if !errors.Is(err, ErrInsufficientScope) {
		t.Fatalf("errors.Is(err, ErrInsufficientScope) = false; err = %v", err)
	}
}

// TestListReservations_Retries_5xx_ThenSuccess proves ListReservations
// flows through the shared do() retry loop — one transient 503 followed by
// a clean 200 must produce two attempts and the decoded slice.
func TestListReservations_Retries_5xx_ThenSuccess(t *testing.T) {
	var attempts int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&attempts, 1)
		if n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[{"id":"` + testResID + `","organization_id":"` + testOrgID + `","cidr":"10.0.0.0/16","name":"prod","status":"active"}]`))
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	got, err := c.ListReservations(context.Background(), testOrgID)
	if err != nil {
		t.Fatalf("ListReservations: %v", err)
	}
	if a := atomic.LoadInt32(&attempts); a != 2 {
		t.Fatalf("attempts: got %d, want 2", a)
	}
	if len(got) != 1 || got[0].Name != "prod" {
		t.Fatalf("payload: got %+v", got)
	}
}
