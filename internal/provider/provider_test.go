package provider

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/provider"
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
