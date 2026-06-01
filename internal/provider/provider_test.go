package provider

import (
	"context"
	"sort"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
	pschema "github.com/hashicorp/terraform-plugin-framework/provider/schema"
)

// TestProvider_ImplementsInterface compile-checks that vnetiqProvider
// satisfies provider.Provider. Adds confidence that the framework version
// upgrades don't silently break the contract.
func TestProvider_ImplementsInterface(t *testing.T) {
	var _ provider.Provider = (*vnetiqProvider)(nil)
	p := New()
	meta := provider.MetadataRequest{}
	resp := &provider.MetadataResponse{}
	p.Metadata(context.Background(), meta, resp)
	if resp.TypeName != "vnetiq" {
		t.Fatalf("TypeName: got %q, want %q", resp.TypeName, "vnetiq")
	}
}

// loadSchema invokes Schema() and returns the resulting schema.Schema.
// All schema-introspection tests share this so the framework round-trip
// is exercised once.
func loadSchema(t *testing.T) pschema.Schema {
	t.Helper()
	p := New()
	resp := &provider.SchemaResponse{}
	p.Schema(context.Background(), provider.SchemaRequest{}, resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Schema diagnostics: %v", resp.Diagnostics)
	}
	return resp.Schema
}

// TestProvider_Schema_HasAPIURL — api_url exists, optional, not sensitive.
func TestProvider_Schema_HasAPIURL(t *testing.T) {
	s := loadSchema(t)
	attr, ok := s.Attributes["api_url"]
	if !ok {
		t.Fatal("api_url attribute missing")
	}
	sa, ok := attr.(pschema.StringAttribute)
	if !ok {
		t.Fatalf("api_url: got %T, want pschema.StringAttribute", attr)
	}
	if sa.Required {
		t.Fatal("api_url: Required=true; want false (env fallback + default)")
	}
	if !sa.Optional {
		t.Fatal("api_url: Optional=false; want true")
	}
	if sa.Sensitive {
		t.Fatal("api_url: Sensitive=true; want false")
	}
	if sa.Description == "" {
		t.Fatal("api_url: empty Description")
	}
}

// TestProvider_Schema_HasAPIToken — api_token exists, optional (env fallback),
// SENSITIVE.
func TestProvider_Schema_HasAPIToken(t *testing.T) {
	s := loadSchema(t)
	attr, ok := s.Attributes["api_token"]
	if !ok {
		t.Fatal("api_token attribute missing")
	}
	sa, ok := attr.(pschema.StringAttribute)
	if !ok {
		t.Fatalf("api_token: got %T, want pschema.StringAttribute", attr)
	}
	if sa.Required {
		t.Fatal("api_token: Required=true; want false (env fallback)")
	}
	if !sa.Optional {
		t.Fatal("api_token: Optional=false; want true")
	}
	if !sa.Sensitive {
		t.Fatal("api_token: Sensitive=false; want true (secret)")
	}
	if sa.Description == "" {
		t.Fatal("api_token: empty Description")
	}
}

// TestProvider_Schema_HasRetryMax — retry_max exists, optional, int64.
func TestProvider_Schema_HasRetryMax(t *testing.T) {
	s := loadSchema(t)
	attr, ok := s.Attributes["retry_max"]
	if !ok {
		t.Fatal("retry_max attribute missing")
	}
	ia, ok := attr.(pschema.Int64Attribute)
	if !ok {
		t.Fatalf("retry_max: got %T, want pschema.Int64Attribute", attr)
	}
	if ia.Required {
		t.Fatal("retry_max: Required=true; want false")
	}
	if !ia.Optional {
		t.Fatal("retry_max: Optional=false; want true")
	}
	if ia.Description == "" {
		t.Fatal("retry_max: empty Description")
	}
}

// TestProvider_Schema_HasTimeoutS — timeout_s exists, optional, int64.
func TestProvider_Schema_HasTimeoutS(t *testing.T) {
	s := loadSchema(t)
	attr, ok := s.Attributes["timeout_s"]
	if !ok {
		t.Fatal("timeout_s attribute missing")
	}
	ia, ok := attr.(pschema.Int64Attribute)
	if !ok {
		t.Fatalf("timeout_s: got %T, want pschema.Int64Attribute", attr)
	}
	if ia.Required {
		t.Fatal("timeout_s: Required=true; want false")
	}
	if !ia.Optional {
		t.Fatal("timeout_s: Optional=false; want true")
	}
	if ia.Description == "" {
		t.Fatal("timeout_s: empty Description")
	}
}

// TestProvider_Schema_HasAllowFulfilledRelease — allow_fulfilled_release
// exists (PR-E), optional, Bool, not Sensitive.
func TestProvider_Schema_HasAllowFulfilledRelease(t *testing.T) {
	s := loadSchema(t)
	attr, ok := s.Attributes["allow_fulfilled_release"]
	if !ok {
		t.Fatal("allow_fulfilled_release attribute missing")
	}
	ba, ok := attr.(pschema.BoolAttribute)
	if !ok {
		t.Fatalf("allow_fulfilled_release: got %T, want pschema.BoolAttribute", attr)
	}
	if ba.Required {
		t.Fatal("allow_fulfilled_release: Required=true; want false")
	}
	if !ba.Optional {
		t.Fatal("allow_fulfilled_release: Optional=false; want true")
	}
	if ba.Sensitive {
		t.Fatal("allow_fulfilled_release: Sensitive=true; want false")
	}
	if ba.Description == "" {
		t.Fatal("allow_fulfilled_release: empty Description")
	}
}

// TestProvider_Schema_NoUnexpectedAttributes — the attribute set is exactly
// the five named; any new addition must update this test deliberately so a
// stray attribute (e.g. accidental org-id leak) is caught.
func TestProvider_Schema_NoUnexpectedAttributes(t *testing.T) {
	s := loadSchema(t)
	want := []string{"api_url", "api_token", "retry_max", "timeout_s", "allow_fulfilled_release"}
	got := make([]string, 0, len(s.Attributes))
	for k := range s.Attributes {
		got = append(got, k)
	}
	sort.Strings(got)
	sort.Strings(want)
	if len(got) != len(want) {
		t.Fatalf("attributes: got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("attributes: got %v, want %v", got, want)
		}
	}
}
