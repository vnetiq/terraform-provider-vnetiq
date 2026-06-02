// Package provider — unit tests for the vnetiq_reservation data source
// (PR-K).
//
// Harness: hand-rolled to mirror allocation_resource_test.go. We build a
// tfsdk.Config carrying the data-source schema, hand it to the data
// source's Read function, and assert on the resulting state + diagnostics.
// ConfigValidator tests bypass Read entirely and invoke the validator
// directly (the framework's full validate pipeline isn't pulled in here
// for the same reasons the resource tests skip terraform-plugin-testing).
//
// The httptest server serves Reservation JSON from canned handlers; the
// client constructed via configuredDataSource() routes through it.

package provider

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/vnetiq/terraform-provider-vnetiq/internal/provider/client"
)

// --- common test ids ---

const (
	dsTestOrgID    = "0e7c3a3a-1111-2222-3333-444455556666"
	dsTestResID    = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	dsTestResID2   = "11111111-2222-3333-4444-555555555555"
	dsTestPoolID   = "ccccdddd-1111-2222-3333-444455556666"
	dsTestResName  = "prod-us-east-1"
	dsTestResCIDR  = "10.0.0.0/16"
	dsTestCreated  = "2026-06-02T10:00:00Z"
	dsTestResDesc  = "production network"
	dsTestResName2 = "dup-name"
)

// --- schema introspection helpers ---

func loadDataSourceSchema(t *testing.T) dschema.Schema {
	t.Helper()
	d := NewReservationDataSource()
	resp := &datasource.SchemaResponse{}
	d.Schema(context.Background(), datasource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Schema diagnostics: %v", resp.Diagnostics)
	}
	return resp.Schema
}

// --- fixture + harness ---

type dsFixtureValues struct {
	OrganizationID tftypes.Value
	ID             tftypes.Value
	Name           tftypes.Value
	Status         tftypes.Value
	CIDR           tftypes.Value
	Description    tftypes.Value
	PoolID         tftypes.Value
	CreatedAt      tftypes.Value
}

func dsNullStr() tftypes.Value      { return tftypes.NewValue(tftypes.String, nil) }
func dsStr(s string) tftypes.Value  { return tftypes.NewValue(tftypes.String, s) }

func dsDefaultConfig() dsFixtureValues {
	return dsFixtureValues{
		OrganizationID: dsStr(dsTestOrgID),
		ID:             dsNullStr(),
		Name:           dsNullStr(),
		Status:         dsNullStr(),
		CIDR:           dsNullStr(),
		Description:    dsNullStr(),
		PoolID:         dsNullStr(),
		CreatedAt:      dsNullStr(),
	}
}

// buildDataSourceObject constructs a tftypes.Value carrying the data
// source's schema-shaped object, populated from fx. Mirrors
// buildAllocationObject for the resource tests.
func buildDataSourceObject(t *testing.T, fx dsFixtureValues) (dschema.Schema, tftypes.Value) {
	t.Helper()
	d := NewReservationDataSource()
	schemaResp := &datasource.SchemaResponse{}
	d.Schema(context.Background(), datasource.SchemaRequest{}, schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema: %v", schemaResp.Diagnostics)
	}
	objType, ok := schemaResp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatalf("schema TerraformType is not tftypes.Object: %T", schemaResp.Schema.Type().TerraformType(context.Background()))
	}
	raw := tftypes.NewValue(objType, map[string]tftypes.Value{
		"organization_id": fx.OrganizationID,
		"id":              fx.ID,
		"name":            fx.Name,
		"status":          fx.Status,
		"cidr":            fx.CIDR,
		"description":     fx.Description,
		"pool_id":         fx.PoolID,
		"created_at":      fx.CreatedAt,
	})
	return schemaResp.Schema, raw
}

// configuredDataSource builds a Configure()'d reservationDataSource
// pointing at the supplied httptest server.
func configuredDataSource(t *testing.T, srv *httptest.Server) *reservationDataSource {
	t.Helper()
	c, err := client.New(client.Config{
		BaseURL:  srv.URL,
		APIToken: "vniq_test_token_value",
		RetryMax: 5,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	d := NewReservationDataSource().(*reservationDataSource)
	d.client = c
	return d
}

// callRead runs the data source Read end-to-end. The fx populates Config;
// the resp is returned for assertions.
func callDataSourceRead(t *testing.T, srv *httptest.Server, fx dsFixtureValues) *datasource.ReadResponse {
	t.Helper()
	d := configuredDataSource(t, srv)
	schema, raw := buildDataSourceObject(t, fx)
	req := datasource.ReadRequest{
		Config: tfsdk.Config{Schema: schema, Raw: raw},
	}
	resp := &datasource.ReadResponse{
		State: tfsdk.State{Schema: schema, Raw: tftypes.NewValue(schema.Type().TerraformType(context.Background()), nil)},
	}
	d.Read(context.Background(), req, resp)
	return resp
}

// readDataSourceModel decodes the post-call state into the typed model.
func readDataSourceModel(t *testing.T, st tfsdk.State) reservationDataSourceModel {
	t.Helper()
	var m reservationDataSourceModel
	diags := st.Get(context.Background(), &m)
	if diags.HasError() {
		t.Fatalf("State.Get: %v", diags)
	}
	return m
}

// fakeReservation builds a canonical Reservation wire-shape value.
func fakeReservation(id, name, status, cidr string) client.Reservation {
	desc := dsTestResDesc
	pool := dsTestPoolID
	return client.Reservation{
		ID:          id,
		OrgID:       dsTestOrgID,
		PoolID:      &pool,
		CIDR:        cidr,
		Name:        name,
		Description: desc,
		Status:      status,
		CreatedAt:   dsTestCreated,
	}
}

// errorEnvelope writes a /v1 error envelope at the requested status/code.
func errorEnvelope(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"code": code, "message": message},
	})
}

// assertNoErrorPath asserts there is exactly one error diagnostic and it
// has no attribute path (pathless AddError, not AddAttributeError).
func assertDSNoPath(t *testing.T, diags diag.Diagnostics, wantSummarySub, wantDetailSub string) {
	t.Helper()
	errs := diags.Errors()
	if len(errs) != 1 {
		t.Fatalf("expected exactly 1 error diagnostic; got %d: %v", len(errs), errs)
	}
	d := errs[0]
	if wp, ok := d.(diag.DiagnosticWithPath); ok {
		t.Fatalf("expected pathless Error diagnostic; got AttributeError on path %s (summary=%q)", wp.Path(), d.Summary())
	}
	if wantSummarySub != "" && !strings.Contains(d.Summary(), wantSummarySub) {
		t.Fatalf("summary does not contain %q; got %q", wantSummarySub, d.Summary())
	}
	if wantDetailSub != "" && !strings.Contains(d.Detail(), wantDetailSub) {
		t.Fatalf("detail does not contain %q; got %q", wantDetailSub, d.Detail())
	}
}

// --- schema tests ---

func TestDataSource_Schema_HasExpectedAttrs(t *testing.T) {
	s := loadDataSourceSchema(t)
	want := map[string]bool{
		"organization_id": true,
		"id":              true,
		"name":            true,
		"status":          true,
		"cidr":            true,
		"description":     true,
		"pool_id":         true,
		"created_at":      true,
	}
	for name := range s.Attributes {
		if !want[name] {
			t.Fatalf("unexpected attribute in schema: %q", name)
		}
		delete(want, name)
	}
	if len(want) > 0 {
		missing := make([]string, 0, len(want))
		for k := range want {
			missing = append(missing, k)
		}
		t.Fatalf("schema missing attributes: %v", missing)
	}
}

func TestDataSource_Metadata(t *testing.T) {
	d := NewReservationDataSource()
	resp := &datasource.MetadataResponse{}
	d.Metadata(context.Background(), datasource.MetadataRequest{ProviderTypeName: "vnetiq"}, resp)
	if resp.TypeName != "vnetiq_reservation" {
		t.Fatalf("TypeName: got %q, want %q", resp.TypeName, "vnetiq_reservation")
	}
}

// --- ById success: also covers the "id ignores status filter" rule ---

func TestDataSource_ById_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantPath := "/v1/orgs/" + dsTestOrgID + "/reservations/" + dsTestResID
		if r.URL.Path != wantPath {
			t.Errorf("path: got %s, want %s", r.URL.Path, wantPath)
		}
		if r.Method != http.MethodGet {
			t.Errorf("method: got %s, want GET", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(fakeReservation(dsTestResID, dsTestResName, "active", dsTestResCIDR))
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.ID = dsStr(dsTestResID)

	resp := callDataSourceRead(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics: %v", resp.Diagnostics)
	}
	m := readDataSourceModel(t, resp.State)
	if got := m.ID.ValueString(); got != dsTestResID {
		t.Fatalf("id: got %q, want %q", got, dsTestResID)
	}
	if got := m.Name.ValueString(); got != dsTestResName {
		t.Fatalf("name: got %q", got)
	}
	if got := m.CIDR.ValueString(); got != dsTestResCIDR {
		t.Fatalf("cidr: got %q", got)
	}
	if got := m.Status.ValueString(); got != "active" {
		t.Fatalf("status: got %q", got)
	}
	if got := m.Description.ValueString(); got != dsTestResDesc {
		t.Fatalf("description: got %q", got)
	}
	if got := m.PoolID.ValueString(); got != dsTestPoolID {
		t.Fatalf("pool_id: got %q", got)
	}
	if got := m.CreatedAt.ValueString(); got != dsTestCreated {
		t.Fatalf("created_at: got %q", got)
	}
}

// TestDataSource_ById_IgnoresStatusFilter — id lookup against a closed
// reservation succeeds and surfaces status="closed" in state, even when
// the user set status="active". The plan locks "we don't filter the
// GetReservation response by status."
func TestDataSource_ById_IgnoresStatusFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(fakeReservation(dsTestResID, dsTestResName, "closed", dsTestResCIDR))
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.ID = dsStr(dsTestResID)
	fx.Status = dsStr("active") // deliberately conflicts with the wire status

	resp := callDataSourceRead(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics: %v", resp.Diagnostics)
	}
	m := readDataSourceModel(t, resp.State)
	if got := m.Status.ValueString(); got != "closed" {
		t.Fatalf("status: got %q, want %q (id lookup ignores status filter)", got, "closed")
	}
}

func TestDataSource_ById_NotFound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errorEnvelope(w, http.StatusNotFound, "reservation_not_found", "reservation not found")
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.ID = dsStr(dsTestResID)

	resp := callDataSourceRead(t, srv, fx)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error on 404; got none")
	}
	found := false
	for _, d := range resp.Diagnostics.Errors() {
		if strings.Contains(d.Summary(), "Reservation not found") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected 'Reservation not found' diagnostic; got %v", resp.Diagnostics.Errors())
	}
}

// --- ByName success paths ---

func TestDataSource_ByName_Success_DefaultStatusActive(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantPath := "/v1/orgs/" + dsTestOrgID + "/reservations"
		if r.URL.Path != wantPath {
			t.Errorf("path: got %s, want %s", r.URL.Path, wantPath)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]client.Reservation{
			fakeReservation(dsTestResID, dsTestResName, "active", dsTestResCIDR),
			fakeReservation(dsTestResID2, dsTestResName, "closed", "10.1.0.0/16"),
		})
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.Name = dsStr(dsTestResName)
	// status omitted → defaults to "active"

	resp := callDataSourceRead(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics: %v", resp.Diagnostics)
	}
	m := readDataSourceModel(t, resp.State)
	if got := m.ID.ValueString(); got != dsTestResID {
		t.Fatalf("id: got %q, want active match %q", got, dsTestResID)
	}
	if got := m.Status.ValueString(); got != "active" {
		t.Fatalf("status: got %q, want %q", got, "active")
	}
}

func TestDataSource_ByName_ExplicitStatusClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]client.Reservation{
			fakeReservation(dsTestResID, dsTestResName, "active", dsTestResCIDR),
			fakeReservation(dsTestResID2, dsTestResName, "closed", "10.1.0.0/16"),
		})
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.Name = dsStr(dsTestResName)
	fx.Status = dsStr("closed")

	resp := callDataSourceRead(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics: %v", resp.Diagnostics)
	}
	m := readDataSourceModel(t, resp.State)
	if got := m.ID.ValueString(); got != dsTestResID2 {
		t.Fatalf("id: got %q, want closed match %q", got, dsTestResID2)
	}
	if got := m.Status.ValueString(); got != "closed" {
		t.Fatalf("status: got %q, want %q", got, "closed")
	}
}

func TestDataSource_ByName_ZeroMatches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		// Returns only a "closed" with the same name; default status="active"
		// → zero matches.
		_ = json.NewEncoder(w).Encode([]client.Reservation{
			fakeReservation(dsTestResID2, dsTestResName, "closed", "10.1.0.0/16"),
		})
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.Name = dsStr(dsTestResName)

	resp := callDataSourceRead(t, srv, fx)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error on zero matches; got none")
	}
	found := false
	for _, d := range resp.Diagnostics.Errors() {
		det := d.Detail() + " " + d.Summary()
		if strings.Contains(det, dsTestResName) && strings.Contains(det, "active") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected diagnostic mentioning name+%q and status=%q; got %v", dsTestResName, "active", resp.Diagnostics.Errors())
	}
}

func TestDataSource_ByName_MultipleActiveMatches(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode([]client.Reservation{
			fakeReservation(dsTestResID, dsTestResName2, "active", dsTestResCIDR),
			fakeReservation(dsTestResID2, dsTestResName2, "active", "10.1.0.0/16"),
		})
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.Name = dsStr(dsTestResName2)

	resp := callDataSourceRead(t, srv, fx)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error on multiple matches; got none")
	}
	found := false
	for _, d := range resp.Diagnostics.Errors() {
		det := d.Detail() + " " + d.Summary()
		// Detail should name the count (2) and suggest id lookup.
		if strings.Contains(det, "2") && strings.Contains(strings.ToLower(det), "id") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected diagnostic with count + id-lookup hint; got %v", resp.Diagnostics.Errors())
	}
}

// --- ConfigValidator tests ---

// runConfigValidators invokes every ConfigValidator the data source
// declares against the provided Config raw. Mirrors the framework's
// validate-config pipeline at the validator-call layer.
func runConfigValidators(t *testing.T, fx dsFixtureValues) diag.Diagnostics {
	t.Helper()
	d := NewReservationDataSource().(*reservationDataSource)
	schema, raw := buildDataSourceObject(t, fx)
	req := datasource.ValidateConfigRequest{
		Config: tfsdk.Config{Schema: schema, Raw: raw},
	}
	var all diag.Diagnostics
	for _, v := range d.ConfigValidators(context.Background()) {
		resp := &datasource.ValidateConfigResponse{}
		v.ValidateDataSource(context.Background(), req, resp)
		all.Append(resp.Diagnostics...)
	}
	return all
}

func TestDataSource_ConfigValidator_NeitherIdNorName(t *testing.T) {
	fx := dsDefaultConfig() // id+name both null
	diags := runConfigValidators(t, fx)
	if !diags.HasError() {
		t.Fatal("expected diagnostics; got none (ExactlyOneOf should reject neither set)")
	}
	// Neither-set surfaces as a pathless ErrorDiagnostic ("Missing
	// Attribute Configuration"). If both were set we'd get an
	// AttributeErrorDiagnostic instead — assert specifically pathless
	// here to keep the two cases distinguishable in regression.
	got := false
	for _, e := range diags.Errors() {
		if _, isAttr := e.(diag.DiagnosticWithPath); isAttr {
			continue
		}
		if strings.Contains(e.Summary(), "Missing Attribute Configuration") {
			got = true
			break
		}
	}
	if !got {
		t.Fatalf("expected pathless 'Missing Attribute Configuration'; got %v", diags.Errors())
	}
}

func TestDataSource_ConfigValidator_BothIdAndName(t *testing.T) {
	fx := dsDefaultConfig()
	fx.ID = dsStr(dsTestResID)
	fx.Name = dsStr(dsTestResName)
	diags := runConfigValidators(t, fx)
	if !diags.HasError() {
		t.Fatal("expected diagnostics; got none (ExactlyOneOf should reject both set)")
	}
	// Both-set surfaces as AttributeErrorDiagnostic on the first matched
	// path ("Invalid Attribute Combination").
	got := false
	for _, e := range diags.Errors() {
		if _, isAttr := e.(diag.DiagnosticWithPath); !isAttr {
			continue
		}
		if strings.Contains(e.Summary(), "Invalid Attribute Combination") {
			got = true
			break
		}
	}
	if !got {
		t.Fatalf("expected path-scoped 'Invalid Attribute Combination'; got %v", diags.Errors())
	}
}

// runAttributeValidators invokes attribute-level validators for a single
// attribute path. Mirrors how the framework feeds each attr-validator.
func runAttributeValidators(t *testing.T, attrName, raw string) diag.Diagnostics {
	t.Helper()
	s := loadDataSourceSchema(t)
	a, ok := s.Attributes[attrName]
	if !ok {
		t.Fatalf("schema missing %q", attrName)
	}
	sa, ok := a.(dschema.StringAttribute)
	if !ok {
		t.Fatalf("%s: not a StringAttribute (got %T)", attrName, a)
	}
	var all diag.Diagnostics
	for _, v := range sa.Validators {
		req := validator.StringRequest{
			ConfigValue: types.StringValue(raw),
			Path:        path.Root(attrName),
		}
		resp := &validator.StringResponse{}
		v.ValidateString(context.Background(), req, resp)
		all.Append(resp.Diagnostics...)
	}
	return all
}

func TestDataSource_ConfigValidator_BadOrgUUID(t *testing.T) {
	diags := runAttributeValidators(t, "organization_id", "not-a-uuid")
	if !diags.HasError() {
		t.Fatal("expected diagnostics for bad UUID on organization_id; got none")
	}
}

func TestDataSource_ConfigValidator_BadIdUUID(t *testing.T) {
	diags := runAttributeValidators(t, "id", "not-a-uuid")
	if !diags.HasError() {
		t.Fatal("expected diagnostics for bad UUID on id; got none")
	}
}

func TestDataSource_ConfigValidator_StatusInvalidValue(t *testing.T) {
	diags := runAttributeValidators(t, "status", "draft")
	if !diags.HasError() {
		t.Fatal("expected diagnostics for invalid status value; got none")
	}
}

// TestDataSource_ConfigValidator_StatusAccepts pins both legal values
// through the same validator harness for symmetry.
func TestDataSource_ConfigValidator_StatusAccepts(t *testing.T) {
	for _, v := range []string{"active", "closed"} {
		diags := runAttributeValidators(t, "status", v)
		if diags.HasError() {
			t.Fatalf("status=%q rejected by validator: %v", v, diags.Errors())
		}
	}
}

// --- Defer-on-unknown ---

// TestDataSource_Read_DefersOnUnknownInput — Read must not error or hit
// the API when a lookup input is Unknown (the common case of an HCL
// reference to a Computed attribute that resolves at apply time).
// ExactlyOneOf treats the attribute as configured even when Unknown, so
// the defensive "neither set" branch would otherwise fire. Cover all four
// inputs: organization_id, id, name, status.
func TestDataSource_Read_DefersOnUnknownInput(t *testing.T) {
	unknownStr := tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	cases := []struct {
		name string
		mut  func(*dsFixtureValues)
	}{
		{"organization_id unknown", func(f *dsFixtureValues) {
			f.OrganizationID = unknownStr
			f.ID = dsStr(dsTestResID)
		}},
		{"id unknown", func(f *dsFixtureValues) {
			f.ID = unknownStr
		}},
		{"name unknown", func(f *dsFixtureValues) {
			f.Name = unknownStr
		}},
		{"name set, status unknown", func(f *dsFixtureValues) {
			f.Name = dsStr(dsTestResName)
			f.Status = unknownStr
		}},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			var hit bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hit = true
				w.WriteHeader(http.StatusOK)
			}))
			defer srv.Close()

			fx := dsDefaultConfig()
			tc.mut(&fx)
			resp := callDataSourceRead(t, srv, fx)
			if resp.Diagnostics.HasError() {
				t.Fatalf("expected no diagnostics; got %v", resp.Diagnostics.Errors())
			}
			if hit {
				t.Fatal("API was called; Read should have deferred without hitting the server")
			}
		})
	}
}

// --- Auth failure (pathless) ---

func TestDataSource_AuthFailure_Pathless(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errorEnvelope(w, http.StatusUnauthorized, "unauthenticated", "bad token")
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.ID = dsStr(dsTestResID)

	resp := callDataSourceRead(t, srv, fx)
	assertDSNoPath(t, resp.Diagnostics, "Authentication failed", "VNETIQ_API_TOKEN")
}

// TestDataSource_InsufficientScope_Pathless — same path policy as the
// resource for the 403/insufficient_scope branch.
func TestDataSource_InsufficientScope_Pathless(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errorEnvelope(w, http.StatusForbidden, "insufficient_scope", "missing scope")
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.ID = dsStr(dsTestResID)

	resp := callDataSourceRead(t, srv, fx)
	assertDSNoPath(t, resp.Diagnostics, "Insufficient scope on API token", "reservations:")
}

// TestDataSource_TokenOrgMismatch — surfaces as AttributeError on
// organization_id (mirroring the resource's path policy for the same
// sentinel).
func TestDataSource_TokenOrgMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errorEnvelope(w, http.StatusForbidden, "token_org_mismatch", "org mismatch")
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.ID = dsStr(dsTestResID)

	resp := callDataSourceRead(t, srv, fx)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics on token_org_mismatch; got none")
	}
	target := path.Root("organization_id")
	for _, d := range resp.Diagnostics.Errors() {
		wp, ok := d.(diag.DiagnosticWithPath)
		if !ok {
			continue
		}
		if wp.Path().Equal(target) {
			return
		}
	}
	t.Fatalf("expected AttributeError on path %s; got %v", target, resp.Diagnostics.Errors())
}

// TestDataSource_ByName_AuthFailure_Pathless — list path also yields a
// pathless 401 diagnostic.
func TestDataSource_ByName_AuthFailure_Pathless(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		errorEnvelope(w, http.StatusUnauthorized, "unauthenticated", "bad token")
	}))
	defer srv.Close()

	fx := dsDefaultConfig()
	fx.Name = dsStr(dsTestResName)

	resp := callDataSourceRead(t, srv, fx)
	assertDSNoPath(t, resp.Diagnostics, "Authentication failed", "VNETIQ_API_TOKEN")
}

// --- provider DataSources() registration ---

func TestProvider_DataSources_HasReservation(t *testing.T) {
	p := New().(*vnetiqProvider)
	sources := p.DataSources(context.Background())
	if len(sources) == 0 {
		t.Fatal("DataSources(): empty; want at least vnetiq_reservation")
	}
	found := false
	for _, fn := range sources {
		d := fn()
		mResp := &datasource.MetadataResponse{}
		d.Metadata(context.Background(), datasource.MetadataRequest{ProviderTypeName: "vnetiq"}, mResp)
		if mResp.TypeName == "vnetiq_reservation" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("vnetiq_reservation not registered in provider.DataSources()")
	}
}

// --- compile-time sanity: ensure the data source declares ExactlyOneOf
// for id+name via the framework-validators datasourcevalidator (not via
// attribute flags). If a future refactor swaps to attribute-flag-based
// validation, this test stays honest by inspecting ConfigValidators.

func TestDataSource_ConfigValidators_DeclaresExactlyOneOfIdName(t *testing.T) {
	// Smoke: at least one validator is declared. The behaviour tests above
	// pin the actual semantics; this catches the regression where someone
	// removes ConfigValidators entirely.
	d := NewReservationDataSource().(*reservationDataSource)
	vs := d.ConfigValidators(context.Background())
	if len(vs) == 0 {
		t.Fatal("ConfigValidators(): empty; want ExactlyOneOf{id, name}")
	}
}

