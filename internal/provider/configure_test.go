package provider

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"github.com/sivakumar-stark/terraform-provider-vnetiq/internal/provider/client"
)

// ---------- harness ----------
//
// Why a hand-rolled harness instead of terraform-plugin-testing /
// resource.UnitTest:
//   - Configure can be exercised by constructing a provider.ConfigureRequest
//     directly; we avoid pulling in a multi-dep harness for a unit test.
//   - resource.UnitTest expects at least one registered resource (PR-D's
//     surface) and a real Terraform binary in PATH. PR-C ships no
//     resource yet, and CI Windows runners can't be relied on for
//     terraform-exec.
//
// The framework requires every attribute in the schema's object type to
// be present in the constructed tftypes.Value, even when the value is
// null. mustObject below enforces that explicitly.

// mustConfig builds a tfsdk.Config matching the provider schema, with
// each attribute either null (when fs.<name>.set == false) or set to
// the supplied tftypes value. Omitting an attribute from the object
// would crash inside tftypes.NewValue.
type fixtureCfg struct {
	apiURL                tftypes.Value
	apiToken              tftypes.Value
	retryMax              tftypes.Value
	timeoutS              tftypes.Value
	allowFulfilledRelease tftypes.Value
}

func nullStr() tftypes.Value  { return tftypes.NewValue(tftypes.String, nil) }
func nullNum() tftypes.Value  { return tftypes.NewValue(tftypes.Number, nil) }
func nullBool() tftypes.Value { return tftypes.NewValue(tftypes.Bool, nil) }
func strV(s string) tftypes.Value {
	return tftypes.NewValue(tftypes.String, s)
}
func numV(n int64) tftypes.Value {
	return tftypes.NewValue(tftypes.Number, n)
}
func boolV(b bool) tftypes.Value {
	return tftypes.NewValue(tftypes.Bool, b)
}

func defaultFixture() fixtureCfg {
	return fixtureCfg{
		apiURL:                nullStr(),
		apiToken:              nullStr(),
		retryMax:              nullNum(),
		timeoutS:              nullNum(),
		allowFulfilledRelease: nullBool(),
	}
}

// callConfigure runs the provider's Schema then Configure end-to-end with
// the given fixture. Returns the response so each test can inspect
// diagnostics + ResourceData.
func callConfigure(t *testing.T, fx fixtureCfg) *provider.ConfigureResponse {
	t.Helper()
	ctx := context.Background()
	p := New()

	schemaResp := &provider.SchemaResponse{}
	p.Schema(ctx, provider.SchemaRequest{}, schemaResp)
	if schemaResp.Diagnostics.HasError() {
		t.Fatalf("Schema diagnostics: %v", schemaResp.Diagnostics)
	}

	objType, ok := schemaResp.Schema.Type().TerraformType(ctx).(tftypes.Object)
	if !ok {
		t.Fatalf("schema TerraformType is not tftypes.Object: %T", schemaResp.Schema.Type().TerraformType(ctx))
	}

	// Guard against inline literal `fixtureCfg{...}` constructions that
	// predate PR-E and omit allowFulfilledRelease — a zero tftypes.Value
	// (Type()==nil) would panic inside tftypes.NewValue. Treat the
	// zero value as null-Bool so legacy literals stay valid.
	if fx.allowFulfilledRelease.Type() == nil {
		fx.allowFulfilledRelease = nullBool()
	}

	raw := tftypes.NewValue(objType, map[string]tftypes.Value{
		"api_url":                 fx.apiURL,
		"api_token":               fx.apiToken,
		"retry_max":               fx.retryMax,
		"timeout_s":               fx.timeoutS,
		"allow_fulfilled_release": fx.allowFulfilledRelease,
	})

	req := provider.ConfigureRequest{
		Config: tfsdk.Config{Schema: schemaResp.Schema, Raw: raw},
	}
	resp := &provider.ConfigureResponse{}
	p.Configure(ctx, req, resp)
	return resp
}

// clearEnv neutralizes VNETIQ_* env vars so an ambient CI/dev env can't
// flip a "no env" assertion. t.Setenv("","") restores at test end via
// the testing harness; we use it everywhere in this file.
func clearEnv(t *testing.T) {
	t.Helper()
	t.Setenv(envAPIURL, "")
	t.Setenv(envAPIToken, "")
}

// ---------- happy paths ----------

// extractProviderData unwraps the *providerData carried on
// ResourceData. PR-E wrapped the previously-direct *client.Client so
// resources can read provider-level toggles (allow_fulfilled_release).
// Tests that only care about the client unwrap once here; tests that
// also assert on toggle values use the returned *providerData directly.
func extractProviderData(t *testing.T, resp *provider.ConfigureResponse) *providerData {
	t.Helper()
	pd, ok := resp.ResourceData.(*providerData)
	if !ok || pd == nil {
		t.Fatalf("ResourceData: got %T (%v); want non-nil *providerData", resp.ResourceData, resp.ResourceData)
	}
	if pd.Client == nil {
		t.Fatalf("ResourceData.Client: nil; want non-nil *client.Client")
	}
	// DataSourceData must mirror ResourceData (same *providerData) so
	// future data sources share the connection pool + toggle values.
	if resp.DataSourceData != resp.ResourceData {
		t.Fatal("DataSourceData != ResourceData (must be same *providerData)")
	}
	return pd
}

// extractClient is a thin convenience over extractProviderData for the
// many tests that only inspect the *client.Client. Pre-PR-E those tests
// type-asserted directly on resp.ResourceData; this helper preserves the
// single-line ergonomics.
func extractClient(t *testing.T, resp *provider.ConfigureResponse) *client.Client {
	t.Helper()
	return extractProviderData(t, resp).Client
}

func TestConfigure_HCLOnly(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   strV("https://example.com"),
		apiToken: strV("vniq_test_xxx"),
		retryMax: nullNum(),
		timeoutS: nullNum(),
	})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	if got := c.BaseURL(); got != "https://example.com" {
		t.Fatalf("BaseURL: got %q, want %q", got, "https://example.com")
	}
}

func TestConfigure_EnvFallback_TokenOnly(t *testing.T) {
	clearEnv(t)
	t.Setenv(envAPIToken, "vniq_env_xxx")
	resp := callConfigure(t, defaultFixture())
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	// No api_url anywhere → default applies.
	if got := c.BaseURL(); got != client.DefaultBaseURL {
		t.Fatalf("BaseURL: got %q, want default %q", got, client.DefaultBaseURL)
	}
}

func TestConfigure_EnvFallback_URLOnly(t *testing.T) {
	clearEnv(t)
	t.Setenv(envAPIURL, "https://envurl.example.com")
	fx := defaultFixture()
	fx.apiToken = strV("vniq_hcl_xxx")
	resp := callConfigure(t, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	if got := c.BaseURL(); got != "https://envurl.example.com" {
		t.Fatalf("BaseURL: got %q, want env value", got)
	}
}

// TestConfigure_HCLOverridesEnv — HCL token must win over env. We assert
// via the actual wire path: an httptest server captures the
// Authorization header from a real Allocate call. Don't expose the
// token via a getter; let the wire prove it.
func TestConfigure_HCLOverridesEnv(t *testing.T) {
	clearEnv(t)
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		// Drain body to keep the connection clean; response shape
		// doesn't matter — we only need the header capture.
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	t.Setenv(envAPIToken, "vniq_env_loses")

	resp := callConfigure(t, fixtureCfg{
		apiURL:   strV(srv.URL),
		apiToken: strV("vniq_hcl_wins"),
		retryMax: nullNum(),
		timeoutS: nullNum(),
	})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	// ReleaseAllocation: small footprint, no request-body shape required
	// from the server's perspective. We just need the Authorization
	// header to land on the wire.
	_ = c.ReleaseAllocation(context.Background(), "00000000-0000-0000-0000-000000000000", "00000000-0000-0000-0000-000000000000", false)
	want := "Bearer vniq_hcl_wins"
	if gotAuth != want {
		t.Fatalf("Authorization: got %q, want %q (HCL must win over env)", gotAuth, want)
	}
}

// ---------- negative paths ----------

func TestConfigure_MissingToken_NoEnv_NoHCL(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, defaultFixture())
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error for missing token; got none")
	}
	if resp.ResourceData != nil {
		t.Fatalf("ResourceData: got %v; want nil on error", resp.ResourceData)
	}
	errs := resp.Diagnostics.Errors()
	if n := len(errs); n != 1 {
		t.Fatalf("error diagnostics: got %d, want 1 (%v)", n, errs)
	}
	if !strings.Contains(errs[0].Summary(), "Missing API token") {
		t.Fatalf("error summary: got %q, want substring 'Missing API token'", errs[0].Summary())
	}
}

func TestConfigure_InvalidTokenPrefix(t *testing.T) {
	clearEnv(t)
	fx := defaultFixture()
	fx.apiToken = strV("not-vniq-prefix")
	resp := callConfigure(t, fx)
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error for invalid token prefix; got none")
	}
	if resp.ResourceData != nil {
		t.Fatalf("ResourceData: got %v; want nil on error", resp.ResourceData)
	}
	errs := resp.Diagnostics.Errors()
	if n := len(errs); n != 1 {
		t.Fatalf("error diagnostics: got %d, want 1 (%v)", n, errs)
	}
	if !strings.Contains(errs[0].Summary(), "Invalid API token format") {
		t.Fatalf("error summary: got %q, want substring 'Invalid API token format'", errs[0].Summary())
	}
}

func TestConfigure_InvalidURL(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   strV("not a url"),
		apiToken: strV("vniq_test_xxx"),
		retryMax: nullNum(),
		timeoutS: nullNum(),
	})
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error for invalid URL; got none")
	}
	if resp.ResourceData != nil {
		t.Fatalf("ResourceData: got %v; want nil on error", resp.ResourceData)
	}
	errs := resp.Diagnostics.Errors()
	if n := len(errs); n != 1 {
		t.Fatalf("error diagnostics: got %d, want 1 (%v)", n, errs)
	}
	if !strings.Contains(errs[0].Summary(), "Failed to construct VNet IQ API client") {
		t.Fatalf("error summary: got %q, want client.New failure", errs[0].Summary())
	}
}

// ---------- retry_max / timeout_s defaults + overrides ----------

func TestConfigure_RetryMax_Default(t *testing.T) {
	clearEnv(t)
	fx := defaultFixture()
	fx.apiToken = strV("vniq_test_xxx")
	resp := callConfigure(t, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	if got, want := c.RetryMax(), client.DefaultRetryMax; got != want {
		t.Fatalf("RetryMax: got %d, want default %d", got, want)
	}
}

func TestConfigure_TimeoutS_Default(t *testing.T) {
	clearEnv(t)
	fx := defaultFixture()
	fx.apiToken = strV("vniq_test_xxx")
	resp := callConfigure(t, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	want := time.Duration(client.DefaultTimeoutSec) * time.Second
	if got := c.Timeout(); got != want {
		t.Fatalf("Timeout: got %v, want default %v", got, want)
	}
}

func TestConfigure_RetryMax_HCLOverride(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   nullStr(),
		apiToken: strV("vniq_test_xxx"),
		retryMax: numV(10),
		timeoutS: nullNum(),
	})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	if got := c.RetryMax(); got != 10 {
		t.Fatalf("RetryMax: got %d, want 10", got)
	}
}

func TestConfigure_TimeoutS_HCLOverride(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   nullStr(),
		apiToken: strV("vniq_test_xxx"),
		retryMax: nullNum(),
		timeoutS: numV(7),
	})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	c := extractClient(t, resp)
	if got, want := c.Timeout(), 7*time.Second; got != want {
		t.Fatalf("Timeout: got %v, want %v", got, want)
	}
}

// ---------- allow_fulfilled_release (PR-E) ----------
//
// The flag is Optional Bool with no default — unset/null/false all
// resolve to false on the *providerData wrapper Configure builds. Only
// an explicit `true` flips Delete's force argument. assertSingleAttrError
// (used elsewhere) doesn't help here because there's no error path —
// these are pure ResourceData inspections.

// TestConfigure_AllowFulfilledRelease_Default — HCL unset → false on
// the propagated *providerData.
func TestConfigure_AllowFulfilledRelease_Default(t *testing.T) {
	clearEnv(t)
	fx := defaultFixture()
	fx.apiToken = strV("vniq_test_xxx")
	resp := callConfigure(t, fx)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	pd := extractProviderData(t, resp)
	if pd.AllowFulfilledRelease {
		t.Fatalf("AllowFulfilledRelease: got true, want false (default when HCL unset)")
	}
}

// TestConfigure_AllowFulfilledRelease_True — HCL `true` → true.
func TestConfigure_AllowFulfilledRelease_True(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:                nullStr(),
		apiToken:              strV("vniq_test_xxx"),
		retryMax:              nullNum(),
		timeoutS:              nullNum(),
		allowFulfilledRelease: boolV(true),
	})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	pd := extractProviderData(t, resp)
	if !pd.AllowFulfilledRelease {
		t.Fatalf("AllowFulfilledRelease: got false, want true (explicit HCL true)")
	}
}

// TestConfigure_AllowFulfilledRelease_False — HCL explicit `false` →
// false. Distinct from "unset" only on the wire shape (Bool null vs
// Bool false); the resolved provider-data field is the same either way.
func TestConfigure_AllowFulfilledRelease_False(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:                nullStr(),
		apiToken:              strV("vniq_test_xxx"),
		retryMax:              nullNum(),
		timeoutS:              nullNum(),
		allowFulfilledRelease: boolV(false),
	})
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	pd := extractProviderData(t, resp)
	if pd.AllowFulfilledRelease {
		t.Fatalf("AllowFulfilledRelease: got true, want false (explicit HCL false)")
	}
}

// ---------- explicit zero/negative retry_max / timeout_s rejection ----------
//
// Codex PR-C P2: client.New clamps non-positive RetryMax/TimeoutSec to
// defaults internally, which is the correct internal contract. At the
// provider layer, an HCL user who writes `retry_max = -5` or
// `timeout_s = 0` deserves a clear diagnostic, not silent defaulting.
// Configure now rejects explicit values < 1 with an AttributeError
// targeting the offending attribute, and short-circuits so ResourceData
// stays nil. Schema-validator path was considered but the existing
// callConfigure harness exercises Configure directly (schema validators
// fire pre-Configure, in the framework's ValidateConfig step); keeping
// the guard in Configure means no new dep and uses the same harness.

// assertSingleAttrError asserts the response carries exactly one error
// diagnostic, that the diagnostic targets attrPath, and that ResourceData
// is nil. Replaces ad-hoc Summary substring matching so the path is the
// pinned contract.
func assertSingleAttrError(t *testing.T, resp *provider.ConfigureResponse, attrPath path.Path) {
	t.Helper()
	if !resp.Diagnostics.HasError() {
		t.Fatal("expected diagnostics error; got none")
	}
	if resp.ResourceData != nil {
		t.Fatalf("ResourceData: got %v; want nil on error", resp.ResourceData)
	}
	errs := resp.Diagnostics.Errors()
	if n := len(errs); n != 1 {
		t.Fatalf("error diagnostics: got %d, want 1 (%v)", n, errs)
	}
	wp, ok := errs[0].(diag.DiagnosticWithPath)
	if !ok {
		t.Fatalf("error diagnostic does not carry a path: %T (%v)", errs[0], errs[0])
	}
	if !wp.Path().Equal(attrPath) {
		t.Fatalf("diagnostic path: got %s, want %s", wp.Path(), attrPath)
	}
}

func TestConfigure_RetryMax_Zero(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   nullStr(),
		apiToken: strV("vniq_test_xxx"),
		retryMax: numV(0),
		timeoutS: nullNum(),
	})
	assertSingleAttrError(t, resp, path.Root("retry_max"))
}

func TestConfigure_RetryMax_Negative(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   nullStr(),
		apiToken: strV("vniq_test_xxx"),
		retryMax: numV(-5),
		timeoutS: nullNum(),
	})
	assertSingleAttrError(t, resp, path.Root("retry_max"))
}

func TestConfigure_TimeoutS_Zero(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   nullStr(),
		apiToken: strV("vniq_test_xxx"),
		retryMax: nullNum(),
		timeoutS: numV(0),
	})
	assertSingleAttrError(t, resp, path.Root("timeout_s"))
}

func TestConfigure_TimeoutS_Negative(t *testing.T) {
	clearEnv(t)
	resp := callConfigure(t, fixtureCfg{
		apiURL:   nullStr(),
		apiToken: strV("vniq_test_xxx"),
		retryMax: nullNum(),
		timeoutS: numV(-30),
	})
	assertSingleAttrError(t, resp, path.Root("timeout_s"))
}
