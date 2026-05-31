// Package provider implements the VNet IQ Terraform provider.
//
// PR-C declares the provider schema (api_url, api_token, retry_max,
// timeout_s) and wires Configure() to resolve HCL > env > defaults,
// validate the api_token's "vniq_" prefix, construct the PR-B
// *client.Client, and expose it to downstream resources/datasources.
//
// Locked design decisions (founder, 2026-05-31):
//   - No Configure-time HTTP probe. Bad/expired/revoked tokens fail at
//     first Create/Read/Delete via client.ErrUnauthorized.
//   - organization_id stays per-resource (no provider-level org).
//   - HCL wins over env, matching HashiCorp's AWS / GCP provider
//     convention (see internal/auth handling in those repos).
package provider

import (
	"context"
	"os"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/sivakumar-stark/terraform-provider-vnetiq/internal/provider/client"
)

// Environment variable names used as fallbacks when the corresponding
// HCL attribute is null/empty. HCL > env > built-in default.
const (
	envAPIURL   = "VNETIQ_API_URL"
	envAPIToken = "VNETIQ_API_TOKEN"
)

func New() provider.Provider { return &vnetiqProvider{} }

type vnetiqProvider struct{}

// vnetiqProviderModel mirrors the schema for typed Config.Get decoding.
// All fields are framework types because the schema marks every
// attribute Optional — Terraform sends null when a block leaves it out,
// and we resolve fall-backs explicitly in Configure.
type vnetiqProviderModel struct {
	APIURL   types.String `tfsdk:"api_url"`
	APIToken types.String `tfsdk:"api_token"`
	RetryMax types.Int64  `tfsdk:"retry_max"`
	TimeoutS types.Int64  `tfsdk:"timeout_s"`
}

func (p *vnetiqProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "vnetiq"
}

func (p *vnetiqProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Attributes: map[string]schema.Attribute{
			"api_url": schema.StringAttribute{
				Optional:    true,
				Description: "Base URL of the VNet IQ API (defaults to https://api.vnetiq.com). Can also be set via the `VNETIQ_API_URL` environment variable.",
			},
			"api_token": schema.StringAttribute{
				Optional:    true,
				Sensitive:   true,
				Description: "Bearer token for the VNet IQ API. Must start with `vniq_`. Can also be set via the `VNETIQ_API_TOKEN` environment variable. **Required** — Configure fails if neither HCL nor env supplies it.",
			},
			"retry_max": schema.Int64Attribute{
				Optional:    true,
				Description: "Maximum retries on 429 / 5xx responses. Defaults to 5.",
			},
			"timeout_s": schema.Int64Attribute{
				Optional:    true,
				Description: "Per-request HTTP timeout in seconds. Defaults to 30.",
			},
		},
	}
}

// Configure resolves HCL > env > built-in defaults, performs shape-only
// validation on the resulting api_token (must start with "vniq_") and
// api_url (parsed by client.New), and constructs a single shared
// *client.Client exposed to resources/datasources.
//
// No HTTP probe is performed here — founder-locked. Bad/expired/revoked
// tokens surface as client.ErrUnauthorized at first Create/Read/Delete.
func (p *vnetiqProvider) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var data vnetiqProviderModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// api_url: HCL > env > client.DefaultBaseURL. Empty string from HCL
	// is treated as unset because Terraform sends "" for an attribute
	// that's omitted but typed as String; symmetrical with env.
	apiURL := strings.TrimSpace(data.APIURL.ValueString())
	if apiURL == "" {
		apiURL = strings.TrimSpace(os.Getenv(envAPIURL))
	}
	if apiURL == "" {
		apiURL = client.DefaultBaseURL
	}

	// api_token: HCL > env. No default — Configure must error out if
	// neither source supplies a non-empty value.
	apiToken := strings.TrimSpace(data.APIToken.ValueString())
	if apiToken == "" {
		apiToken = strings.TrimSpace(os.Getenv(envAPIToken))
	}
	if apiToken == "" {
		resp.Diagnostics.AddAttributeError(
			path.Root("api_token"),
			"Missing API token",
			"Set the api_token attribute in the provider block, or the "+envAPIToken+" environment variable.",
		)
		return
	}
	if !strings.HasPrefix(apiToken, "vniq_") {
		resp.Diagnostics.AddAttributeError(
			path.Root("api_token"),
			"Invalid API token format",
			"VNet IQ API tokens must start with the prefix \"vniq_\".",
		)
		return
	}

	// retry_max / timeout_s: null/unknown → defaults; framework types
	// surface absence explicitly so we don't conflate "0" with "unset".
	retryMax := client.DefaultRetryMax
	if !data.RetryMax.IsNull() && !data.RetryMax.IsUnknown() {
		retryMax = int(data.RetryMax.ValueInt64())
	}
	timeoutS := client.DefaultTimeoutSec
	if !data.TimeoutS.IsNull() && !data.TimeoutS.IsUnknown() {
		timeoutS = int(data.TimeoutS.ValueInt64())
	}

	c, err := client.New(client.Config{
		BaseURL:    apiURL,
		APIToken:   apiToken,
		RetryMax:   retryMax,
		TimeoutSec: timeoutS,
	})
	if err != nil {
		resp.Diagnostics.AddError(
			"Failed to construct VNet IQ API client",
			err.Error(),
		)
		return
	}

	resp.ResourceData = c
	resp.DataSourceData = c
}

func (p *vnetiqProvider) Resources(_ context.Context) []func() resource.Resource       { return nil }
func (p *vnetiqProvider) DataSources(_ context.Context) []func() datasource.DataSource { return nil }
