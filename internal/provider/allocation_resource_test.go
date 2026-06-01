// Package provider — unit tests for the vnetiq_allocation resource
// (PR-D Create + Read).
//
// Harness: a hand-rolled tftypes harness mirrors the PR-C configure_test.go
// pattern — terraform-plugin-testing isn't pulled in because (a) it
// requires a real Terraform binary in PATH, (b) PR-D is still
// pre-acceptance-sandbox per provider-plan.md §13.2, and (c) httptest
// captures the wire side cleanly enough for full coverage.
//
// Idempotency-Key persistence is exercised via the hidden Computed
// `idempotency_key` attribute (with UseStateForUnknown). Tests build a
// Plan that either leaves the field null (→ Create generates fresh) or
// pre-populates it with a fixed UUID (→ Create reuses). The wire-side
// captured Idempotency-Key header pins the actual behaviour against the
// resolved state value.
//
// Note: UseStateForUnknown is a plan-time modifier. The hand-rolled
// harness here doesn't run plan; it calls Create/Read directly. The
// reuse semantics tested here therefore prove "Create reads from
// plan.IdempotencyKey when present" — production wiring of "state
// propagates into plan via UseStateForUnknown" is a framework guarantee
// asserted only at the schema level (modifier presence).

package provider

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	rschema "github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/sivakumar-stark/terraform-provider-vnetiq/internal/provider/client"
)

// --- common test ids ---

const (
	resTestOrgID = "0e7c3a3a-1111-2222-3333-444455556666"
	resTestResID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	resTestAllID = "12345678-1234-1234-1234-123456789012"
)

// --- schema introspection helpers ---

func loadResourceSchema(t *testing.T) rschema.Schema {
	t.Helper()
	r := NewAllocationResource()
	resp := &resource.SchemaResponse{}
	r.Schema(context.Background(), resource.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Schema diagnostics: %v", resp.Diagnostics)
	}
	return resp.Schema
}

// --- schema tests ---

// TestAllocationResource_Schema_HasRequiredAttrs — organization_id,
// reservation_id, prefix_len are all Required with RequiresReplace.
func TestAllocationResource_Schema_HasRequiredAttrs(t *testing.T) {
	s := loadResourceSchema(t)

	type expectation struct {
		name       string
		wantString bool
	}
	cases := []expectation{
		{"organization_id", true},
		{"reservation_id", true},
		{"prefix_len", false},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			attr, ok := s.Attributes[tc.name]
			if !ok {
				t.Fatalf("%s: missing from schema", tc.name)
			}
			if tc.wantString {
				sa, ok := attr.(rschema.StringAttribute)
				if !ok {
					t.Fatalf("%s: got %T, want rschema.StringAttribute", tc.name, attr)
				}
				if !sa.Required {
					t.Fatalf("%s: Required=false, want true", tc.name)
				}
				if !hasStringRequiresReplace(sa.PlanModifiers) {
					t.Fatalf("%s: missing stringplanmodifier.RequiresReplace", tc.name)
				}
			} else {
				ia, ok := attr.(rschema.Int64Attribute)
				if !ok {
					t.Fatalf("%s: got %T, want rschema.Int64Attribute", tc.name, attr)
				}
				if !ia.Required {
					t.Fatalf("%s: Required=false, want true", tc.name)
				}
				if !hasInt64RequiresReplace(ia.PlanModifiers) {
					t.Fatalf("%s: missing int64planmodifier.RequiresReplace", tc.name)
				}
			}
		})
	}
}

// TestAllocationResource_Schema_HasOptionalAttrs — label + metadata are
// Optional with RequiresReplace, exposed at the planning surface.
func TestAllocationResource_Schema_HasOptionalAttrs(t *testing.T) {
	s := loadResourceSchema(t)

	t.Run("label", func(t *testing.T) {
		a, ok := s.Attributes["label"]
		if !ok {
			t.Fatal("label: missing")
		}
		sa, ok := a.(rschema.StringAttribute)
		if !ok {
			t.Fatalf("label: got %T", a)
		}
		if !sa.Optional {
			t.Fatal("label: Optional=false")
		}
		if sa.Required {
			t.Fatal("label: Required=true")
		}
		if !hasStringRequiresReplace(sa.PlanModifiers) {
			t.Fatal("label: missing RequiresReplace")
		}
	})

	t.Run("metadata", func(t *testing.T) {
		a, ok := s.Attributes["metadata"]
		if !ok {
			t.Fatal("metadata: missing")
		}
		ma, ok := a.(rschema.MapAttribute)
		if !ok {
			t.Fatalf("metadata: got %T", a)
		}
		if !ma.Optional {
			t.Fatal("metadata: Optional=false")
		}
		if ma.Required {
			t.Fatal("metadata: Required=true")
		}
		if ma.ElementType != types.StringType {
			t.Fatalf("metadata: ElementType=%v, want StringType", ma.ElementType)
		}
		if !hasMapRequiresReplace(ma.PlanModifiers) {
			t.Fatal("metadata: missing RequiresReplace")
		}
	})
}

// TestAllocationResource_Schema_HasComputedAttrs — every server-returned
// field is Computed and not Required/Optional.
func TestAllocationResource_Schema_HasComputedAttrs(t *testing.T) {
	s := loadResourceSchema(t)
	want := []string{"id", "cidr", "status", "observed_kind", "observed_id", "fulfilled_at", "created_at", "released_at"}
	for _, name := range want {
		name := name
		t.Run(name, func(t *testing.T) {
			a, ok := s.Attributes[name]
			if !ok {
				t.Fatalf("%s: missing", name)
			}
			sa, ok := a.(rschema.StringAttribute)
			if !ok {
				t.Fatalf("%s: got %T, want StringAttribute", name, a)
			}
			if !sa.Computed {
				t.Fatalf("%s: Computed=false", name)
			}
			if sa.Required || sa.Optional {
				t.Fatalf("%s: Required=%v Optional=%v, want both false", name, sa.Required, sa.Optional)
			}
		})
	}
}

// TestAllocationResource_Schema_NoUnexpectedAttrs — pin the exact attribute
// set so a stray addition has to come through a deliberate test update.
func TestAllocationResource_Schema_NoUnexpectedAttrs(t *testing.T) {
	s := loadResourceSchema(t)
	want := map[string]bool{
		"organization_id": true, "reservation_id": true, "prefix_len": true,
		"label": true, "metadata": true,
		"id": true, "cidr": true, "status": true,
		"observed_kind": true, "observed_id": true,
		"fulfilled_at": true, "created_at": true, "released_at": true,
		"idempotency_key": true,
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

// describer is implemented by every framework planmodifier (string,
// int64, map). Using a small interface lets one helper handle all three
// without reflection.
type describer interface {
	Description(context.Context) string
}

// hasStringRequiresReplace returns true if any planmodifier in the slice
// matches the framework's RequiresReplace shape. We assert by
// Description() substring rather than concrete type because the
// framework's RequiresReplace returns an unexported type per attr kind;
// the description is stable ("...will require replacement") across
// string/int64/map variants.
func hasStringRequiresReplace(pms []planmodifier.String) bool {
	for _, p := range pms {
		if isRequiresReplace(p) {
			return true
		}
	}
	return false
}
func hasInt64RequiresReplace(pms []planmodifier.Int64) bool {
	for _, p := range pms {
		if isRequiresReplace(p) {
			return true
		}
	}
	return false
}
func hasMapRequiresReplace(pms []planmodifier.Map) bool {
	for _, p := range pms {
		if isRequiresReplace(p) {
			return true
		}
	}
	return false
}

// isRequiresReplace looks for the framework's stock RequiresReplace
// description string, which (per stringplanmodifier/requires_replace.go
// in v1.19) is "If the value of this attribute changes, Terraform will
// destroy and recreate the resource." We match on the stable phrase
// "destroy and recreate" which is identical across string/int64/map
// variants and avoids being fooled by a future modifier whose
// description merely contains "replace" in passing.
func isRequiresReplace(p describer) bool {
	desc := p.Description(context.Background())
	return strings.Contains(desc, "destroy and recreate")
}

// --- CRUD harness ---

// allocationFixtureValues collects the tftypes.Values that will populate
// the Plan or State object. Computed-only fields default to nullStr() on
// the Plan; Create overwrites them via populateFromAPI. Required values
// must be non-null on the Plan; tests can leave Optional null.
type allocationFixtureValues struct {
	OrganizationID tftypes.Value
	ReservationID  tftypes.Value
	PrefixLen      tftypes.Value
	Label          tftypes.Value
	Metadata       tftypes.Value
	ID             tftypes.Value
	CIDR           tftypes.Value
	Status         tftypes.Value
	ObservedKind   tftypes.Value
	ObservedID     tftypes.Value
	FulfilledAt    tftypes.Value
	CreatedAt      tftypes.Value
	ReleasedAt     tftypes.Value
	IdempotencyKey tftypes.Value
}

func resNullStr() tftypes.Value { return tftypes.NewValue(tftypes.String, nil) }
func resNullNum() tftypes.Value { return tftypes.NewValue(tftypes.Number, nil) }
func resNullMap() tftypes.Value {
	return tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, nil)
}
func resStr(s string) tftypes.Value { return tftypes.NewValue(tftypes.String, s) }
func resInt(n int64) tftypes.Value  { return tftypes.NewValue(tftypes.Number, n) }

// defaultPlanValues builds a Plan with the three Required attributes
// populated and Optional/Computed left null. Required attributes that
// stay null would make req.Plan.Get fail validation upstream of the
// resource — the framework's Plan-level checks fire in prod ApplyChange
// but not in our hand-rolled harness, so we set them explicitly.
func defaultPlanValues() allocationFixtureValues {
	return allocationFixtureValues{
		OrganizationID: resStr(resTestOrgID),
		ReservationID:  resStr(resTestResID),
		PrefixLen:      resInt(26),
		Label:          resNullStr(),
		Metadata:       resNullMap(),
		ID:             resNullStr(),
		CIDR:           resNullStr(),
		Status:         resNullStr(),
		ObservedKind:   resNullStr(),
		ObservedID:     resNullStr(),
		FulfilledAt:    resNullStr(),
		CreatedAt:      resNullStr(),
		ReleasedAt:     resNullStr(),
		// Default null → Create generates fresh. Tests that want to
		// pin reuse pre-populate IdempotencyKey explicitly.
		IdempotencyKey: resNullStr(),
	}
}

// buildPlanState constructs a tfsdk.Plan / tfsdk.State carrying the
// resource schema, populated from the supplied fixture values. The
// framework's Plan.Get / State.Set both need the schema attached.
func buildAllocationObject(t *testing.T, fx allocationFixtureValues) (rschema.Schema, tftypes.Value) {
	t.Helper()
	r := NewAllocationResource()
	schemaResp := &resource.SchemaResponse{}
	r.Schema(context.Background(), resource.SchemaRequest{}, schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema: %v", schemaResp.Diagnostics)
	}
	objType, ok := schemaResp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatalf("schema TerraformType is not tftypes.Object: %T", schemaResp.Schema.Type().TerraformType(context.Background()))
	}
	raw := tftypes.NewValue(objType, map[string]tftypes.Value{
		"organization_id": fx.OrganizationID,
		"reservation_id":  fx.ReservationID,
		"prefix_len":      fx.PrefixLen,
		"label":           fx.Label,
		"metadata":        fx.Metadata,
		"id":              fx.ID,
		"cidr":            fx.CIDR,
		"status":          fx.Status,
		"observed_kind":   fx.ObservedKind,
		"observed_id":     fx.ObservedID,
		"fulfilled_at":    fx.FulfilledAt,
		"created_at":      fx.CreatedAt,
		"released_at":     fx.ReleasedAt,
		"idempotency_key": fx.IdempotencyKey,
	})
	return schemaResp.Schema, raw
}

// configuredResource builds a Configure()'d allocationResource pointing
// at the given test server. Mirrors the client.Client wiring the
// provider does in Configure() but skips the env+HCL plumbing.
func configuredResource(t *testing.T, srv *httptest.Server) *allocationResource {
	t.Helper()
	c, err := client.New(client.Config{
		BaseURL:  srv.URL,
		APIToken: "vniq_test_token_value",
		RetryMax: 5,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	r := NewAllocationResource().(*allocationResource)
	r.client = c
	return r
}

// callCreate runs Create end-to-end against the given server. fx
// populates the Plan; the resp is returned for assertions.
func callCreate(t *testing.T, srv *httptest.Server, fx allocationFixtureValues) *resource.CreateResponse {
	t.Helper()
	r := configuredResource(t, srv)
	schema, raw := buildAllocationObject(t, fx)
	req := resource.CreateRequest{
		Plan: tfsdk.Plan{Schema: schema, Raw: raw},
	}
	// State must carry the schema so resp.State.Set works.
	resp := &resource.CreateResponse{
		State: tfsdk.State{Schema: schema, Raw: tftypes.NewValue(schema.Type().TerraformType(context.Background()), nil)},
	}
	r.Create(context.Background(), req, resp)
	return resp
}

// callRead runs Read end-to-end. State is pre-populated from fx.
func callRead(t *testing.T, srv *httptest.Server, fx allocationFixtureValues) *resource.ReadResponse {
	t.Helper()
	r := configuredResource(t, srv)
	schema, raw := buildAllocationObject(t, fx)
	req := resource.ReadRequest{
		State: tfsdk.State{Schema: schema, Raw: raw},
	}
	resp := &resource.ReadResponse{
		State: tfsdk.State{Schema: schema, Raw: raw},
	}
	r.Read(context.Background(), req, resp)
	return resp
}

// readModelFromState decodes the post-call State into our typed model so
// tests can assert on individual fields.
func readModelFromState(t *testing.T, st tfsdk.State) allocationResourceModel {
	t.Helper()
	var m allocationResourceModel
	diags := st.Get(context.Background(), &m)
	if diags.HasError() {
		t.Fatalf("State.Get: %v", diags)
	}
	return m
}

// --- Create tests ---

// fakeAllocation builds the canonical "fresh" /v1 response body shape.
func fakeAllocation(status string) client.Allocation {
	createdAt := "2026-05-31T12:00:00Z"
	return client.Allocation{
		ID:            resTestAllID,
		ReservationID: resTestResID,
		CIDR:          "10.0.0.0/26",
		PrefixLen:     26,
		Status:        status,
		CreatedAt:     createdAt,
	}
}

// TestAllocationResource_Create_201Success — happy path. Computed fields
// populate; the wire-captured Idempotency-Key is a valid UUID.
func TestAllocationResource_Create_201Success(t *testing.T) {
	var gotKey string
	var bodyShape client.AllocateRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &bodyShape)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fakeAllocation("allocated"))
	}))
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}

	m := readModelFromState(t, resp.State)
	if got := m.ID.ValueString(); got != resTestAllID {
		t.Fatalf("id: got %q, want %q", got, resTestAllID)
	}
	if got := m.CIDR.ValueString(); got != "10.0.0.0/26" {
		t.Fatalf("cidr: got %q", got)
	}
	if got := m.Status.ValueString(); got != "allocated" {
		t.Fatalf("status: got %q", got)
	}
	if got := m.CreatedAt.ValueString(); got == "" {
		t.Fatal("created_at: empty")
	}
	// Nullable computed fields stay null when the API omitted them.
	if !m.ObservedKind.IsNull() {
		t.Fatalf("observed_kind: got %v, want null", m.ObservedKind)
	}
	if !m.FulfilledAt.IsNull() {
		t.Fatalf("fulfilled_at: got %v, want null", m.FulfilledAt)
	}
	// Wire key is a UUID — Note: cannot assert resp.Private directly
	// because framework's privatestate is internal and resp.Private is
	// nil in this harness. See file-header comment.
	if _, err := uuid.Parse(gotKey); err != nil {
		t.Fatalf("Idempotency-Key %q: not a UUID: %v", gotKey, err)
	}
	if bodyShape.PrefixLen != 26 {
		t.Fatalf("body.prefix_len: got %d", bodyShape.PrefixLen)
	}
}

// TestAllocationResource_Schema_IdempotencyKey_Computed — pin the hidden
// Computed attribute shape: Computed=true; Required=false; Optional=false;
// Sensitive=false; idempotencyKeyModifier plan modifier present (the
// replace-aware variant of UseStateForUnknown — see commit fix: PR-D
// Codex P1).
func TestAllocationResource_Schema_IdempotencyKey_Computed(t *testing.T) {
	s := loadResourceSchema(t)
	a, ok := s.Attributes["idempotency_key"]
	if !ok {
		t.Fatal("idempotency_key: missing from schema")
	}
	sa, ok := a.(rschema.StringAttribute)
	if !ok {
		t.Fatalf("idempotency_key: got %T, want rschema.StringAttribute", a)
	}
	if !sa.Computed {
		t.Fatal("idempotency_key: Computed=false, want true")
	}
	if sa.Required {
		t.Fatal("idempotency_key: Required=true, want false (Computed-only)")
	}
	if sa.Optional {
		t.Fatal("idempotency_key: Optional=true, want false (Computed-only)")
	}
	if sa.Sensitive {
		t.Fatal("idempotency_key: Sensitive=true, want false (opaque UUID, not a credential)")
	}
	if !hasIdempotencyKeyModifier(sa.PlanModifiers) {
		t.Fatal("idempotency_key: missing idempotencyKeyModifier plan modifier (replace-aware variant of UseStateForUnknown)")
	}
}

// hasIdempotencyKeyModifier asserts via concrete type — our own
// modifier, so the type assertion is the strongest possible pin (no
// risk of a description-substring false positive).
func hasIdempotencyKeyModifier(pms []planmodifier.String) bool {
	for _, p := range pms {
		if _, ok := p.(idempotencyKeyModifier); ok {
			return true
		}
	}
	return false
}

// TestAllocationResource_Create_FreshGeneratesNewKey — when plan
// IdempotencyKey is null, Create generates a fresh UUID; the wire-
// captured header equals the UUID persisted into state.
func TestAllocationResource_Create_FreshGeneratesNewKey(t *testing.T) {
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fakeAllocation("allocated"))
	}))
	defer srv.Close()

	fx := defaultPlanValues() // IdempotencyKey null
	resp := callCreate(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	if _, err := uuid.Parse(gotKey); err != nil {
		t.Fatalf("wire Idempotency-Key %q: not a UUID: %v", gotKey, err)
	}
	m := readModelFromState(t, resp.State)
	if m.IdempotencyKey.IsNull() || m.IdempotencyKey.IsUnknown() {
		t.Fatal("state idempotency_key: null/unknown after Create; want generated UUID persisted")
	}
	if got := m.IdempotencyKey.ValueString(); got != gotKey {
		t.Fatalf("state vs wire mismatch: state=%q wire=%q", got, gotKey)
	}
}

// TestAllocationResource_Create_ReusesPriorStateKey — plan
// IdempotencyKey pre-populated with a known UUID (mimics prior state
// being carried in via UseStateForUnknown). Create must reuse it
// verbatim on the wire AND persist it back into state.
func TestAllocationResource_Create_ReusesPriorStateKey(t *testing.T) {
	const fixedKey = "11111111-2222-3333-4444-555555555555"
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fakeAllocation("allocated"))
	}))
	defer srv.Close()

	fx := defaultPlanValues()
	fx.IdempotencyKey = resStr(fixedKey)

	resp := callCreate(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	if gotKey != fixedKey {
		t.Fatalf("wire Idempotency-Key: got %q, want prior-state value %q (Create regenerated instead of reusing)", gotKey, fixedKey)
	}
	m := readModelFromState(t, resp.State)
	if got := m.IdempotencyKey.ValueString(); got != fixedKey {
		t.Fatalf("state idempotency_key: got %q, want %q", got, fixedKey)
	}
}

// TestAllocationResource_Read_PreservesKey — Read must NOT clobber the
// state idempotency_key. The API never returns the raw key (server
// stores only a hash), so client.Allocation has no idempotency_key
// JSON field and populateFromAPI provably leaves it alone.
func TestAllocationResource_Read_PreservesKey(t *testing.T) {
	const fixedKey = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(fakeAllocation("fulfilled"))
	}))
	defer srv.Close()

	fx := readFixture()
	fx.IdempotencyKey = resStr(fixedKey)

	resp := callRead(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics: %v", resp.Diagnostics)
	}
	m := readModelFromState(t, resp.State)
	if got := m.IdempotencyKey.ValueString(); got != fixedKey {
		t.Fatalf("state idempotency_key after Read: got %q, want preserved value %q", got, fixedKey)
	}
}

// TestAllocationResource_Create_GeneratesUUIDIdempotencyKey — keyed on
// the wire, the captured Idempotency-Key parses as a canonical UUID.
// Stronger than checking private state because it asserts the actual
// header the API saw.
func TestAllocationResource_Create_GeneratesUUIDIdempotencyKey(t *testing.T) {
	var gotKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotKey = r.Header.Get("Idempotency-Key")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fakeAllocation("allocated"))
	}))
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	if _, err := uuid.Parse(gotKey); err != nil {
		t.Fatalf("Idempotency-Key %q: not a UUID: %v", gotKey, err)
	}
}

// TestAllocationResource_Create_200IdempotentReplay — server returns 200,
// not 201; we still treat it as success and populate the same state.
func TestAllocationResource_Create_200IdempotentReplay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK) // idempotent replay
		_ = json.NewEncoder(w).Encode(fakeAllocation("allocated"))
	}))
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	m := readModelFromState(t, resp.State)
	if got := m.ID.ValueString(); got != resTestAllID {
		t.Fatalf("id: got %q", got)
	}
}

// TestAllocationResource_Create_PersistsKeyAcrossRetries — client-layer
// retry on 500-then-201 reuses the SAME Idempotency-Key header on both
// fixture hits, proving client.do replays headers across the retry loop
// (the do() body-capture also re-attaches headers because the loop owns
// a single *http.Request that keeps them once set).
//
// If the client ever regresses and drops the key on retry, the assertion
// here fires before the production behavior breaks.
func TestAllocationResource_Create_PersistsKeyAcrossRetries(t *testing.T) {
	var hits int32
	var firstKey, secondKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		key := r.Header.Get("Idempotency-Key")
		switch n {
		case 1:
			firstKey = key
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":"internal","message":"flake"}}`))
		case 2:
			secondKey = key
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(fakeAllocation("allocated"))
		default:
			t.Errorf("unexpected hit count %d", n)
		}
	}))
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	if hits != 2 {
		t.Fatalf("hits: got %d, want 2 (500 then 201)", hits)
	}
	if firstKey == "" || secondKey == "" {
		t.Fatalf("captured keys empty: first=%q second=%q", firstKey, secondKey)
	}
	if firstKey != secondKey {
		t.Fatalf("Idempotency-Key changed across retry: first=%q second=%q (client.do should replay headers)", firstKey, secondKey)
	}
	if _, err := uuid.Parse(firstKey); err != nil {
		t.Fatalf("first key %q is not a UUID: %v", firstKey, err)
	}
}

// TestAllocationResource_Create_ForwardsBody — label + metadata flow
// through to the wire. Covers the types.Map → map[string]string
// conversion path that the advisor flagged might be tricky.
func TestAllocationResource_Create_ForwardsBody(t *testing.T) {
	var bodyShape client.AllocateRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &bodyShape)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fakeAllocation("allocated"))
	}))
	defer srv.Close()

	fx := defaultPlanValues()
	fx.Label = resStr("app-tier")
	fx.Metadata = tftypes.NewValue(tftypes.Map{ElementType: tftypes.String}, map[string]tftypes.Value{
		"env":   resStr("prod"),
		"owner": resStr("ops"),
	})

	resp := callCreate(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	if bodyShape.Label == nil || *bodyShape.Label != "app-tier" {
		t.Fatalf("label: got %v", bodyShape.Label)
	}
	if got := bodyShape.Metadata["env"]; got != "prod" {
		t.Fatalf("metadata.env: got %q", got)
	}
	if got := bodyShape.Metadata["owner"]; got != "ops" {
		t.Fatalf("metadata.owner: got %q", got)
	}
}

// TestAllocationResource_Create_PreservesPlanFields — label/metadata on
// the post-state mirror the plan; populateFromAPI must NOT overwrite
// config-set fields (advisor #2). Use a server that echoes a different
// label to prove the resource doesn't trust it.
func TestAllocationResource_Create_PreservesPlanFields(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Server returns a DIFFERENT label; our state must keep the
		// plan's value (the schema marks label Optional, not Computed).
		echo := fakeAllocation("allocated")
		sneaky := "evil-server-label"
		echo.Label = &sneaky
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(echo)
	}))
	defer srv.Close()

	fx := defaultPlanValues()
	fx.Label = resStr("user-label")

	resp := callCreate(t, srv, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Create diagnostics: %v", resp.Diagnostics)
	}
	m := readModelFromState(t, resp.State)
	if got := m.Label.ValueString(); got != "user-label" {
		t.Fatalf("label after Create: got %q, want plan value %q (server echo must not overwrite)", got, "user-label")
	}
}

// errorFixture returns an httptest server that always responds with a
// /v1 envelope at the given status + code. Used for the sentinel matrix.
func errorFixture(status int, code, message, largestAvailable string) *httptest.Server {
	body := map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
	if largestAvailable != "" {
		body["error"].(map[string]any)["largest_available"] = largestAvailable
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	}))
}

// assertAttrErrorOnPath walks diags for a single error with the given
// path. Mirrors PR-C's assertSingleAttrError but locally because
// configure_test.go's helper is private to its TU.
func assertAttrErrorOnPath(t *testing.T, diags diag.Diagnostics, want path.Path) {
	t.Helper()
	if !diags.HasError() {
		t.Fatal("expected at least one error diagnostic; got none")
	}
	for _, d := range diags.Errors() {
		wp, ok := d.(diag.DiagnosticWithPath)
		if !ok {
			continue
		}
		if wp.Path().Equal(want) {
			return
		}
	}
	t.Fatalf("no error diagnostic on path %s; errors=%v", want, diags.Errors())
}

// assertSingleErrorNoPath asserts there is exactly one error diagnostic
// and that it has NO attribute path (i.e. AddError, not
// AddAttributeError). The discriminator: AddAttributeError diagnostics
// implement diag.DiagnosticWithPath; AddError diagnostics do not. Used
// for resource-level auth failures whose offending field
// (provider.api_token) lives outside the resource schema.
//
// If wantSummary or wantDetailSub is non-empty, also requires the
// matching summary equality / detail substring.
func assertSingleErrorNoPath(t *testing.T, diags diag.Diagnostics, wantSummary, wantDetailSub string) {
	t.Helper()
	errs := diags.Errors()
	if len(errs) != 1 {
		t.Fatalf("expected exactly 1 error diagnostic; got %d: %v", len(errs), errs)
	}
	d := errs[0]
	if wp, ok := d.(diag.DiagnosticWithPath); ok {
		t.Fatalf("expected pathless Error diagnostic; got AttributeError on path %s (summary=%q)", wp.Path(), d.Summary())
	}
	if wantSummary != "" && d.Summary() != wantSummary {
		t.Fatalf("summary: got %q, want %q", d.Summary(), wantSummary)
	}
	if wantDetailSub != "" && !strings.Contains(d.Detail(), wantDetailSub) {
		t.Fatalf("detail does not contain %q; got %q", wantDetailSub, d.Detail())
	}
}

func TestAllocationResource_Create_ReservationNotFound(t *testing.T) {
	srv := errorFixture(http.StatusNotFound, "reservation_not_found", "reservation not found", "")
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	assertAttrErrorOnPath(t, resp.Diagnostics, path.Root("reservation_id"))
}

func TestAllocationResource_Create_ReservationClosed(t *testing.T) {
	srv := errorFixture(http.StatusConflict, "reservation_closed", "reservation is closed", "")
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	assertAttrErrorOnPath(t, resp.Diagnostics, path.Root("reservation_id"))
}

func TestAllocationResource_Create_NoSpace_LargestAvailableInDiag(t *testing.T) {
	srv := errorFixture(http.StatusUnprocessableEntity, "no_space", "no free block", "10.0.0.0/27")
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error; got none")
	}
	found := false
	for _, d := range resp.Diagnostics.Errors() {
		if strings.Contains(d.Detail(), "10.0.0.0/27") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected largest_available 10.0.0.0/27 in diagnostic Detail; got %v", resp.Diagnostics.Errors())
	}
}

func TestAllocationResource_Create_IdempotencyKeyReleased(t *testing.T) {
	srv := errorFixture(http.StatusConflict, "idempotency_key_released", "released key", "")
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error; got none")
	}
	found := false
	for _, d := range resp.Diagnostics.Errors() {
		if strings.Contains(strings.ToLower(d.Detail()), "taint") {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected 'taint' guidance in diagnostic; got %v", resp.Diagnostics.Errors())
	}
}

// TestAllocationResource_Create_InsufficientScope — auth-class failures
// inside Create render as pathless Errors (api_token isn't a resource
// attribute). Detail mentions the missing scopes so the user can fix it.
func TestAllocationResource_Create_InsufficientScope(t *testing.T) {
	srv := errorFixture(http.StatusForbidden, "insufficient_scope", "missing scope", "")
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	assertSingleErrorNoPath(t, resp.Diagnostics, "Insufficient scope on API token", "allocations:")
}

// TestAllocationResource_Create_Unauthorized — same shape for the 401
// branch. Detail names the env var and the token prefix so the user
// knows where to look.
func TestAllocationResource_Create_Unauthorized(t *testing.T) {
	srv := errorFixture(http.StatusUnauthorized, "unauthenticated", "bad token", "")
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	assertSingleErrorNoPath(t, resp.Diagnostics, "Authentication failed", "VNETIQ_API_TOKEN")
}

func TestAllocationResource_Create_TokenOrgMismatch(t *testing.T) {
	srv := errorFixture(http.StatusForbidden, "token_org_mismatch", "org mismatch", "")
	defer srv.Close()

	resp := callCreate(t, srv, defaultPlanValues())
	assertAttrErrorOnPath(t, resp.Diagnostics, path.Root("organization_id"))
}

// --- Read tests ---

// readFixture pre-populates the State with the canonical resource-under-
// test ids so a subsequent Read can refresh them.
func readFixture() allocationFixtureValues {
	fx := defaultPlanValues()
	fx.ID = resStr(resTestAllID)
	// CreatedAt must be non-null on the post-Create state; we model that
	// by setting it on the fx that mimics a post-Create state.
	fx.CreatedAt = resStr("2026-05-31T12:00:00Z")
	fx.CIDR = resStr("10.0.0.0/26")
	fx.Status = resStr("allocated")
	return fx
}

// TestAllocationResource_Read_Success — refresh after a server-side
// allocated → fulfilled flip. State carries the new status; the plan-
// set attributes survive unchanged.
func TestAllocationResource_Read_Success(t *testing.T) {
	fulfilledAt := "2026-05-31T13:00:00Z"
	kind := "subnet"
	id := "ssss0000-0000-0000-0000-000000000001"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		alloc := fakeAllocation("fulfilled")
		alloc.FulfilledAt = &fulfilledAt
		alloc.ObservedKind = &kind
		alloc.ObservedID = &id
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(alloc)
	}))
	defer srv.Close()

	resp := callRead(t, srv, readFixture())
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics: %v", resp.Diagnostics)
	}
	m := readModelFromState(t, resp.State)
	if got := m.Status.ValueString(); got != "fulfilled" {
		t.Fatalf("status: got %q, want fulfilled (allocated → fulfilled flip)", got)
	}
	if got := m.ObservedKind.ValueString(); got != "subnet" {
		t.Fatalf("observed_kind: got %q", got)
	}
	if got := m.FulfilledAt.ValueString(); got != fulfilledAt {
		t.Fatalf("fulfilled_at: got %q", got)
	}
	if got := m.OrganizationID.ValueString(); got != resTestOrgID {
		t.Fatalf("organization_id changed: got %q (Read must not mutate plan-set ids)", got)
	}
}

// TestAllocationResource_Read_404RemovesFromState — when the allocation
// vanished server-side, Read clears State so Terraform plans recreation.
func TestAllocationResource_Read_404RemovesFromState(t *testing.T) {
	srv := errorFixture(http.StatusNotFound, "allocation_not_found", "allocation not found", "")
	defer srv.Close()

	resp := callRead(t, srv, readFixture())
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read diagnostics (should be empty on 404 → drop): %v", resp.Diagnostics)
	}
	// After RemoveResource, the state Raw is null. Decode and check.
	if !stateIsEmpty(t, resp.State) {
		t.Fatal("State not cleared after 404; expected RemoveResource to drop it")
	}
}

// stateIsEmpty returns true when State.Raw is null at the object level
// — i.e. State.RemoveResource was called.
func stateIsEmpty(t *testing.T, st tfsdk.State) bool {
	t.Helper()
	if st.Raw.IsNull() {
		return true
	}
	return false
}

// TestAllocationResource_Read_Unauthorized — Read shares
// diagnoseAllocateError with Create, so the 401 surface is also a
// pathless Error.
func TestAllocationResource_Read_Unauthorized(t *testing.T) {
	srv := errorFixture(http.StatusUnauthorized, "unauthenticated", "bad token", "")
	defer srv.Close()

	resp := callRead(t, srv, readFixture())
	assertSingleErrorNoPath(t, resp.Diagnostics, "Authentication failed", "VNETIQ_API_TOKEN")
}

// TestAllocationResource_Schema_RequiresReplaceCountSane — sanity-pin
// that each Required / Optional attribute carries exactly one plan
// modifier (the RequiresReplace one). Catches a future refactor that
// silently adds an UseStateForUnknown without removing the (now stale)
// match in hasStringRequiresReplace's substring scan.
func TestAllocationResource_Schema_RequiresReplaceCountSane(t *testing.T) {
	s := loadResourceSchema(t)
	stringAttrs := []string{"organization_id", "reservation_id", "label"}
	for _, name := range stringAttrs {
		name := name
		t.Run("string/"+name, func(t *testing.T) {
			sa := s.Attributes[name].(rschema.StringAttribute)
			if got := len(sa.PlanModifiers); got != 1 {
				t.Fatalf("%s: PlanModifiers count %d, want 1 (only RequiresReplace)", name, got)
			}
		})
	}
	t.Run("int64/prefix_len", func(t *testing.T) {
		ia := s.Attributes["prefix_len"].(rschema.Int64Attribute)
		if got := len(ia.PlanModifiers); got != 1 {
			t.Fatalf("prefix_len: PlanModifiers count %d, want 1", got)
		}
	})
	t.Run("map/metadata", func(t *testing.T) {
		ma := s.Attributes["metadata"].(rschema.MapAttribute)
		if got := len(ma.PlanModifiers); got != 1 {
			t.Fatalf("metadata: PlanModifiers count %d, want 1", got)
		}
	})
}

// --- provider Resources() integration ---

// TestProvider_Resources_HasAllocation — the provider's Resources()
// slice contains vnetiq_allocation. Without this, NewAllocationResource
// could exist but never be registered.
func TestProvider_Resources_HasAllocation(t *testing.T) {
	p := New().(*vnetiqProvider)
	resources := p.Resources(context.Background())
	if len(resources) == 0 {
		t.Fatal("Resources(): empty; want at least vnetiq_allocation")
	}
	found := false
	for _, fn := range resources {
		r := fn()
		mResp := &resource.MetadataResponse{}
		r.Metadata(context.Background(), resource.MetadataRequest{ProviderTypeName: "vnetiq"}, mResp)
		if mResp.TypeName == "vnetiq_allocation" {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("vnetiq_allocation not registered in provider.Resources()")
	}
}

// --- idempotency_key plan modifier tests ---
//
// These exercise idempotencyKeyModifier directly (not via the full
// resource lifecycle), confirming the replace-aware behaviour: prior
// state's key is carried forward iff none of the RequiresReplace inputs
// differ between state and plan, and the plan value is left Unknown
// otherwise so Create generates a fresh UUID.
//
// The harness reuses buildAllocationObject to construct both State and
// Plan, then calls PlanModifyString directly. resp is initialised with
// PlanValue = Unknown — the framework always hands the modifier an
// unknown PlanValue for a Computed-only attribute, and that's exactly
// what stock UseStateForUnknown would (incorrectly) overwrite. Our
// "stays Unknown" assertion therefore meaningfully distinguishes the
// new modifier from the old buggy one.

const modPriorKey = "11111111-2222-3333-4444-555555555555"

// callIdempotencyKeyModifier wires up State + Plan from the given
// fixtures and runs the modifier. State==nil signals "brand-new
// resource" (req.State.Raw is null).
func callIdempotencyKeyModifier(t *testing.T, stateFx, planFx *allocationFixtureValues) *planmodifier.StringResponse {
	t.Helper()
	r := NewAllocationResource()
	schemaResp := &resource.SchemaResponse{}
	r.Schema(context.Background(), resource.SchemaRequest{}, schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema: %v", schemaResp.Diagnostics)
	}
	objType := schemaResp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)

	var stateRaw tftypes.Value
	if stateFx == nil {
		// Brand-new resource: state Raw is null at the object level.
		stateRaw = tftypes.NewValue(objType, nil)
	} else {
		_, stateRaw = buildAllocationObject(t, *stateFx)
	}
	_, planRaw := buildAllocationObject(t, *planFx)

	req := planmodifier.StringRequest{
		State: tfsdk.State{Schema: schemaResp.Schema, Raw: stateRaw},
		Plan:  tfsdk.Plan{Schema: schemaResp.Schema, Raw: planRaw},
	}
	// Framework always hands the modifier an Unknown PlanValue for a
	// Computed-only attribute pre-modification. Initialising it this way
	// makes "PlanValue stays unknown" a meaningful negative-case assertion.
	resp := &planmodifier.StringResponse{PlanValue: types.StringUnknown()}
	idempotencyKeyModifier{}.PlanModifyString(context.Background(), req, resp)
	return resp
}

// statePlanReuseFixtures returns matched fixtures: state has a key
// already; plan mirrors state on every RequiresReplace input (and
// leaves IdempotencyKey unknown, as the framework would on plan).
func statePlanReuseFixtures() (state, plan allocationFixtureValues) {
	state = readFixture()
	state.IdempotencyKey = resStr(modPriorKey)
	plan = readFixture()
	plan.IdempotencyKey = resNullStr() // framework pre-modify
	return state, plan
}

// TestIdempotencyKeyModifier_NoState_ReturnsUnknown — brand-new
// resource (state Raw null). PlanValue stays unknown so Create
// generates a fresh UUID.
func TestIdempotencyKeyModifier_NoState_ReturnsUnknown(t *testing.T) {
	plan := defaultPlanValues()
	resp := callIdempotencyKeyModifier(t, nil, &plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("modifier diags: %v", resp.Diagnostics)
	}
	if !resp.PlanValue.IsUnknown() {
		t.Fatalf("PlanValue: %v, want Unknown (no prior state)", resp.PlanValue)
	}
}

// TestIdempotencyKeyModifier_NoReplaceInputsChanged_CarriesKey — state
// has a key, all five RequiresReplace inputs identical between state
// and plan. PlanValue gets the prior key.
func TestIdempotencyKeyModifier_NoReplaceInputsChanged_CarriesKey(t *testing.T) {
	state, plan := statePlanReuseFixtures()
	resp := callIdempotencyKeyModifier(t, &state, &plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("modifier diags: %v", resp.Diagnostics)
	}
	if resp.PlanValue.IsNull() || resp.PlanValue.IsUnknown() {
		t.Fatalf("PlanValue: %v, want %q carried forward", resp.PlanValue, modPriorKey)
	}
	if got := resp.PlanValue.ValueString(); got != modPriorKey {
		t.Fatalf("PlanValue: %q, want %q (prior key)", got, modPriorKey)
	}
}

// TestIdempotencyKeyModifier_OrgIDChanged_ReturnsUnknown — plan's
// organization_id differs from state. PlanValue stays unknown.
func TestIdempotencyKeyModifier_OrgIDChanged_ReturnsUnknown(t *testing.T) {
	state, plan := statePlanReuseFixtures()
	plan.OrganizationID = resStr("99999999-1111-2222-3333-444455556666")
	resp := callIdempotencyKeyModifier(t, &state, &plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("modifier diags: %v", resp.Diagnostics)
	}
	if !resp.PlanValue.IsUnknown() {
		t.Fatalf("PlanValue: %v, want Unknown (org_id changed → destroy+create needs fresh key)", resp.PlanValue)
	}
}

// TestIdempotencyKeyModifier_ReservationIDChanged_ReturnsUnknown
func TestIdempotencyKeyModifier_ReservationIDChanged_ReturnsUnknown(t *testing.T) {
	state, plan := statePlanReuseFixtures()
	plan.ReservationID = resStr("99999999-bbbb-cccc-dddd-eeeeeeeeeeee")
	resp := callIdempotencyKeyModifier(t, &state, &plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("modifier diags: %v", resp.Diagnostics)
	}
	if !resp.PlanValue.IsUnknown() {
		t.Fatalf("PlanValue: %v, want Unknown (reservation_id changed)", resp.PlanValue)
	}
}

// TestIdempotencyKeyModifier_PrefixLenChanged_ReturnsUnknown — the
// canonical example from the PR-D Codex finding: a prefix_len edit
// triggers destroy+create; the new Create must NOT replay the old key.
func TestIdempotencyKeyModifier_PrefixLenChanged_ReturnsUnknown(t *testing.T) {
	state, plan := statePlanReuseFixtures()
	plan.PrefixLen = resInt(28) // state was 26
	resp := callIdempotencyKeyModifier(t, &state, &plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("modifier diags: %v", resp.Diagnostics)
	}
	if !resp.PlanValue.IsUnknown() {
		t.Fatalf("PlanValue: %v, want Unknown (prefix_len 26→28 needs fresh key)", resp.PlanValue)
	}
}

// TestIdempotencyKeyModifier_LabelChanged_ReturnsUnknown
func TestIdempotencyKeyModifier_LabelChanged_ReturnsUnknown(t *testing.T) {
	state, plan := statePlanReuseFixtures()
	state.Label = resStr("old-label")
	plan.Label = resStr("new-label")
	resp := callIdempotencyKeyModifier(t, &state, &plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("modifier diags: %v", resp.Diagnostics)
	}
	if !resp.PlanValue.IsUnknown() {
		t.Fatalf("PlanValue: %v, want Unknown (label changed)", resp.PlanValue)
	}
}

// TestIdempotencyKeyModifier_MetadataChanged_ReturnsUnknown — one
// metadata value differs between state and plan.
func TestIdempotencyKeyModifier_MetadataChanged_ReturnsUnknown(t *testing.T) {
	state, plan := statePlanReuseFixtures()
	state.Metadata = tftypes.NewValue(
		tftypes.Map{ElementType: tftypes.String},
		map[string]tftypes.Value{"env": resStr("prod")},
	)
	plan.Metadata = tftypes.NewValue(
		tftypes.Map{ElementType: tftypes.String},
		map[string]tftypes.Value{"env": resStr("staging")},
	)
	resp := callIdempotencyKeyModifier(t, &state, &plan)
	if resp.Diagnostics.HasError() {
		t.Fatalf("modifier diags: %v", resp.Diagnostics)
	}
	if !resp.PlanValue.IsUnknown() {
		t.Fatalf("PlanValue: %v, want Unknown (metadata changed)", resp.PlanValue)
	}
}

// --- enforce the attr.Type contract on metadata elements ---
//
// types.MapType's element type is attr.Type — quick sanity that we
// installed types.StringType, not something else.
func TestAllocationResource_Schema_MetadataElementType(t *testing.T) {
	s := loadResourceSchema(t)
	ma := s.Attributes["metadata"].(rschema.MapAttribute)
	var _ attr.Type = ma.ElementType // compile-time conformance
	if ma.ElementType != types.StringType {
		t.Fatalf("metadata element type: %v, want types.StringType", ma.ElementType)
	}
}

// --- PR-E: Configure / Delete / Update ---
//
// Harness shape: this file's hand-rolled tfsdk wiring calls r.Delete /
// r.Update / r.Configure directly with no framework in the loop.
// Important consequence: the framework's auto-clear-on-success behaviour
// for Delete does NOT run here. Per resource.Resource docs (interface
// comment in terraform-plugin-framework@v1.19.0/resource/resource.go):
// "If execution completes without error, the framework will automatically
// call DeleteResponse.State.RemoveResource()". The PR-E spec intentionally
// relies on that auto-clear and does NOT call RemoveResource itself.
//
// In this harness, "state cleared" is therefore asserted as
// !resp.Diagnostics.HasError() — the no-error return that the framework
// would convert into a RemoveResource call in production. "State NOT
// cleared" is asserted as HasError() — the operation failed and
// Terraform keeps the state row. Asserting resp.State.Raw.IsNull()
// directly would be wrong because nothing in this code path null-sets it.

// callDelete runs Delete end-to-end. fx pre-populates state, srv stands
// in for the API, allowFulfilled wires the provider toggle onto the
// resource (mirrors what provider.Configure would resolve from HCL).
func callDelete(t *testing.T, srv *httptest.Server, fx allocationFixtureValues, allowFulfilled bool) *resource.DeleteResponse {
	t.Helper()
	r := configuredResource(t, srv)
	r.allowFulfilledRelease = allowFulfilled
	schema, raw := buildAllocationObject(t, fx)
	req := resource.DeleteRequest{
		State: tfsdk.State{Schema: schema, Raw: raw},
	}
	resp := &resource.DeleteResponse{
		State: tfsdk.State{Schema: schema, Raw: raw},
	}
	r.Delete(context.Background(), req, resp)
	return resp
}

// deleteFixture returns a State suitable for Delete: all plan-set ids
// + the computed id/cidr/created_at present (Delete reads id + cidr +
// organization_id from state and never reads the rest). Mirrors a
// post-Create state row.
func deleteFixture() allocationFixtureValues {
	return readFixture()
}

// TestAllocationResource_Schema_AllWritableAttrsRequireReplace — explicit
// guard that the "Update unreachable" defensive impl is the right choice:
// every Required / Optional attribute MUST carry at least one
// RequiresReplace plan modifier so the framework routes any change
// through destroy+create. If anyone removes a RequiresReplace by accident
// the defensive Update impl in allocation_resource.go would suddenly
// fire on real plans — this test exists to red-flag that before it
// ships.
func TestAllocationResource_Schema_AllWritableAttrsRequireReplace(t *testing.T) {
	s := loadResourceSchema(t)
	cases := []struct {
		name string
		kind string // "string", "int64", "map"
	}{
		{"organization_id", "string"},
		{"reservation_id", "string"},
		{"prefix_len", "int64"},
		{"label", "string"},
		{"metadata", "map"},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			a, ok := s.Attributes[tc.name]
			if !ok {
				t.Fatalf("%s: missing from schema", tc.name)
			}
			switch tc.kind {
			case "string":
				sa, ok := a.(rschema.StringAttribute)
				if !ok {
					t.Fatalf("%s: got %T, want StringAttribute", tc.name, a)
				}
				if !hasStringRequiresReplace(sa.PlanModifiers) {
					t.Fatalf("%s: no RequiresReplace plan modifier; Update would no longer be unreachable", tc.name)
				}
			case "int64":
				ia, ok := a.(rschema.Int64Attribute)
				if !ok {
					t.Fatalf("%s: got %T, want Int64Attribute", tc.name, a)
				}
				if !hasInt64RequiresReplace(ia.PlanModifiers) {
					t.Fatalf("%s: no RequiresReplace plan modifier; Update would no longer be unreachable", tc.name)
				}
			case "map":
				ma, ok := a.(rschema.MapAttribute)
				if !ok {
					t.Fatalf("%s: got %T, want MapAttribute", tc.name, a)
				}
				if !hasMapRequiresReplace(ma.PlanModifiers) {
					t.Fatalf("%s: no RequiresReplace plan modifier; Update would no longer be unreachable", tc.name)
				}
			}
		})
	}
}

// TestAllocationResource_Configure_PropagatesProviderData — the actual
// new wiring PR-E adds: the resource's Configure must type-assert
// *providerData (NOT *client.Client) and extract both the client and
// the AllowFulfilledRelease flag onto the resource instance.
func TestAllocationResource_Configure_PropagatesProviderData(t *testing.T) {
	c, err := client.New(client.Config{
		BaseURL:  "https://example.test",
		APIToken: "vniq_test_xxx",
		RetryMax: 5,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	pd := &providerData{Client: c, AllowFulfilledRelease: true}

	r := NewAllocationResource().(*allocationResource)
	req := resource.ConfigureRequest{ProviderData: pd}
	resp := &resource.ConfigureResponse{}
	r.Configure(context.Background(), req, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Configure diagnostics: %v", resp.Diagnostics)
	}
	if r.client != c {
		t.Fatalf("resource.client: got %p, want %p", r.client, c)
	}
	if !r.allowFulfilledRelease {
		t.Fatal("resource.allowFulfilledRelease: false; want true (propagated from providerData)")
	}
}

// TestAllocationResource_Configure_RejectsLegacyClientPointer — if a
// future refactor accidentally hands the resource the bare
// *client.Client (the pre-PR-E shape), Configure must fail loud, NOT
// silently degrade. The "Unexpected provider data type" error names
// *providerData so the diagnostic is actionable.
func TestAllocationResource_Configure_RejectsLegacyClientPointer(t *testing.T) {
	c, err := client.New(client.Config{
		BaseURL:  "https://example.test",
		APIToken: "vniq_test_xxx",
		RetryMax: 5,
	})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	r := NewAllocationResource().(*allocationResource)
	req := resource.ConfigureRequest{ProviderData: c} // bare client, pre-PR-E shape
	resp := &resource.ConfigureResponse{}
	r.Configure(context.Background(), req, resp)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected error diagnostic; got none (Configure silently accepted pre-PR-E shape)")
	}
	if len(resp.Diagnostics.Errors()) != 1 {
		t.Fatalf("error diagnostics: got %d, want 1", len(resp.Diagnostics.Errors()))
	}
	if d := resp.Diagnostics.Errors()[0]; !strings.Contains(d.Detail(), "*providerData") {
		t.Fatalf("error Detail does not name *providerData: %q", d.Detail())
	}
}

// TestAllocationResource_Update_AlwaysErrors — defensive Update impl
// emits a clear, single error diagnostic. No state mutation. Resp.State
// is left untouched (no Set call) — the framework keeps prior state on
// Update-with-error, which is correct for an unreachable path.
func TestAllocationResource_Update_AlwaysErrors(t *testing.T) {
	r := NewAllocationResource().(*allocationResource)
	resp := &resource.UpdateResponse{}
	r.Update(context.Background(), resource.UpdateRequest{}, resp)
	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 {
		t.Fatalf("error diagnostics: got %d, want 1: %v", len(errs), errs)
	}
	if got := errs[0].Summary(); got != "Update not supported" {
		t.Fatalf("summary: got %q, want %q", got, "Update not supported")
	}
}

// --- Delete: force-flag wire shape ---

// TestAllocationResource_Delete_NoForceByDefault — when
// allowFulfilledRelease is false (the default), the DELETE URL carries
// no force query param. The /v1 client only adds `?force=true` when the
// Go bool is true (see client/allocation.go ReleaseAllocation), so the
// absence of the key is the wire-level pin.
func TestAllocationResource_Delete_NoForceByDefault(t *testing.T) {
	var gotForce string
	var gotForceSet bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotForce = r.URL.Query().Get("force")
		_, gotForceSet = r.URL.Query()["force"]
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), false)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Delete diagnostics: %v", resp.Diagnostics)
	}
	if gotForceSet {
		t.Fatalf("force query param present (=%q); want absent when allowFulfilledRelease=false", gotForce)
	}
}

// TestAllocationResource_Delete_ForceWhenFlagTrue — flag=true → wire
// query carries force=true. Counterpart of NoForceByDefault.
func TestAllocationResource_Delete_ForceWhenFlagTrue(t *testing.T) {
	var gotForce string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotForce = r.URL.Query().Get("force")
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), true)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Delete diagnostics: %v", resp.Diagnostics)
	}
	if gotForce != "true" {
		t.Fatalf("force query param: got %q, want %q (allowFulfilledRelease=true)", gotForce, "true")
	}
}

// --- Delete: outcome matrix ---

// TestAllocationResource_Delete_204Success — happy path. No
// diagnostics; harness-level "state cleared" = no-error return (see
// header comment).
func TestAllocationResource_Delete_204Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), false)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Delete diagnostics: %v", resp.Diagnostics)
	}
}

// TestAllocationResource_Delete_404Idempotent — 404 allocation_not_found
// → no error, treated as already-released. In production the framework
// would auto-clear state on the no-error return (idempotent destroy).
func TestAllocationResource_Delete_404Idempotent(t *testing.T) {
	srv := errorFixture(http.StatusNotFound, "allocation_not_found", "allocation not found", "")
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), false)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Delete diagnostics (404 must be idempotent): %v", resp.Diagnostics)
	}
}

// TestAllocationResource_Delete_FulfilledRequiresManual_FlagFalse — the
// canonical "live cloud resource still uses this CIDR" guardrail. Flag
// is false; diagnostic carries the canned two-option remediation that
// references the allocation ID + CIDR.
func TestAllocationResource_Delete_FulfilledRequiresManual_FlagFalse(t *testing.T) {
	srv := errorFixture(http.StatusConflict, "fulfilled_requires_manual", "allocation is fulfilled", "")
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), false)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected error diagnostic; got none")
	}
	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 {
		t.Fatalf("error count: got %d, want 1: %v", len(errs), errs)
	}
	d := errs[0]
	if _, isAttr := d.(diag.DiagnosticWithPath); isAttr {
		t.Fatalf("expected pathless Error, got AttributeError; api_token isn't on the resource. summary=%q", d.Summary())
	}
	if got, want := d.Summary(), "Allocation is fulfilled and force-release is disabled"; got != want {
		t.Fatalf("summary: got %q, want %q", got, want)
	}
	// Both numbered remediation options + the allocation id + cidr must
	// appear so the operator can act without round-tripping to docs.
	for _, sub := range []string{
		resTestAllID,
		"10.0.0.0/26",
		"1. Destroy the upstream cloud resource",
		"2. Set `allow_fulfilled_release = true`",
	} {
		if !strings.Contains(d.Detail(), sub) {
			t.Fatalf("detail missing %q: %q", sub, d.Detail())
		}
	}
}

// TestAllocationResource_Delete_FulfilledRequiresManual_FlagTrue_StillFails
// — corner case the spec calls out: the user already set
// allow_fulfilled_release=true but the API still returned 409 (e.g.
// server-side policy guardrail). The canned "set the flag" guidance
// would be nonsense advice here; the diagnostic must surface the wire
// message verbatim and a distinct summary so the operator knows their
// flag landed but the server still refused.
func TestAllocationResource_Delete_FulfilledRequiresManual_FlagTrue_StillFails(t *testing.T) {
	srv := errorFixture(http.StatusConflict, "fulfilled_requires_manual", "policy guardrail rejected force", "")
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), true)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected error diagnostic; got none")
	}
	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 {
		t.Fatalf("error count: got %d, want 1: %v", len(errs), errs)
	}
	d := errs[0]
	if _, isAttr := d.(diag.DiagnosticWithPath); isAttr {
		t.Fatalf("expected pathless Error, got AttributeError. summary=%q", d.Summary())
	}
	if got := d.Summary(); got == "Allocation is fulfilled and force-release is disabled" {
		t.Fatalf("summary %q is the flag-false canned guidance; flag-true path must NOT tell the user to set the flag they already set", got)
	}
	// The wire-side code + message must appear so the operator can
	// triage. ErrFulfilledRequiresManual.Error() formats as
	// "vnetiq: 409 fulfilled_requires_manual: policy guardrail rejected force".
	for _, sub := range []string{
		"fulfilled_requires_manual",
		"policy guardrail rejected force",
	} {
		if !strings.Contains(d.Detail(), sub) {
			t.Fatalf("detail missing %q (wire message): %q", sub, d.Detail())
		}
	}
}

// TestAllocationResource_Delete_Unauthorized — 401 → pathless Error
// (api_token isn't a resource attribute; reuses Create/Read's
// diagnoseAllocateError policy).
func TestAllocationResource_Delete_Unauthorized(t *testing.T) {
	srv := errorFixture(http.StatusUnauthorized, "unauthenticated", "bad token", "")
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), false)
	assertSingleErrorNoPath(t, resp.Diagnostics, "Authentication failed", "VNETIQ_API_TOKEN")
}

// TestAllocationResource_Delete_TokenOrgMismatch — 403
// token_org_mismatch → AttributeError on organization_id (matches
// Create/Read; organization_id IS a resource attribute).
func TestAllocationResource_Delete_TokenOrgMismatch(t *testing.T) {
	srv := errorFixture(http.StatusForbidden, "token_org_mismatch", "org mismatch", "")
	defer srv.Close()

	resp := callDelete(t, srv, deleteFixture(), false)
	assertAttrErrorOnPath(t, resp.Diagnostics, path.Root("organization_id"))
}

// --- PR-F: ImportState refuses imports ---
//
// v0.1 does NOT support importing an existing allocation under Terraform
// management because the provider persists a per-resource Idempotency-Key
// the API doesn't expose, so an out-of-band-created allocation imported
// into state would leave Terraform unable to safely re-create on key
// reuse (the released-key sentinel would cause 409 idempotency_key_released).
// See provider-plan.md §6.
//
// The tests below pin:
//   - the resource satisfies resource.ResourceWithImportState (compile-time)
//   - calling ImportState produces exactly one error with the documented
//     Summary + Detail
//
// No HTTP fixture is needed because ImportState must error out before any
// network work — the test constructs a bare *allocationResource{} with a
// nil client.

// TestAllocationResource_ImplementsResourceWithImportState is a
// compile-time assertion written as a Test func for visibility: if
// allocationResource ever stops implementing ImportState, this fails to
// compile rather than failing at runtime when terraform import is run.
// Mirrors the compile-time `var _` line at the top of allocation_resource.go.
func TestAllocationResource_ImplementsResourceWithImportState(t *testing.T) {
	var _ resource.ResourceWithImportState = (*allocationResource)(nil)
}

// TestAllocationResource_ImportState_ReturnsDocumentedError pins the
// shape of the import-refusal diagnostic: exactly one error, the
// documented Summary, and Detail that mentions the three key phrases
// (Idempotency-Key, the destroy-via-UI remediation, and "fresh
// vnetiq_allocation resource"). Any rewording of the Detail that drops
// one of those phrases is almost certainly a regression — operators
// reading `terraform import` failures need all three signals to know
// what to do next.
//
// The request ID value is irrelevant (the implementation never reads it),
// but we pass a realistic UUID so a future regression that DOES use the
// ID can't hide behind an empty string.
func TestAllocationResource_ImportState_ReturnsDocumentedError(t *testing.T) {
	r := &allocationResource{} // client intentionally nil — ImportState errors before any client use
	req := resource.ImportStateRequest{ID: resTestAllID}
	resp := &resource.ImportStateResponse{}

	r.ImportState(context.Background(), req, resp)

	if !resp.Diagnostics.HasError() {
		t.Fatalf("expected ImportState to error, got no diagnostics")
	}
	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 {
		t.Fatalf("expected exactly 1 error diagnostic; got %d: %v", len(errs), errs)
	}
	d := errs[0]
	if got, want := d.Summary(), "Import is not supported"; got != want {
		t.Fatalf("Summary: got %q, want %q", got, want)
	}
	// Detail must reference the three key phrases the operator needs to
	// understand WHY import is refused and WHAT to do instead. Each is
	// load-bearing for the message's usefulness — see provider-plan.md §6
	// for the locked wording.
	for _, sub := range []string{
		"Idempotency-Key",
		"destroy it via the UI/API",
		"fresh `vnetiq_allocation` resource",
	} {
		if !strings.Contains(d.Detail(), sub) {
			t.Fatalf("Detail missing %q; got %q", sub, d.Detail())
		}
	}
}
