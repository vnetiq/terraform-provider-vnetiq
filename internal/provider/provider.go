package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func New() provider.Provider { return &vnetiqProvider{} }

type vnetiqProvider struct{}

func (p *vnetiqProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "vnetiq"
}

func (p *vnetiqProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	// Real schema (api_url, api_token, retry_max, timeout_s) lands in PR-C.
	resp.Schema = schema.Schema{}
}

func (p *vnetiqProvider) Configure(_ context.Context, _ provider.ConfigureRequest, _ *provider.ConfigureResponse) {
}

func (p *vnetiqProvider) Resources(_ context.Context) []func() resource.Resource       { return nil }
func (p *vnetiqProvider) DataSources(_ context.Context) []func() datasource.DataSource { return nil }
