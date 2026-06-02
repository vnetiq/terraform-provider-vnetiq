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

	"github.com/vnetiq/terraform-provider-vnetiq/internal/provider/client"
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
	APIURL                types.String `tfsdk:"api_url"`
	APIToken              types.String `tfsdk:"api_token"`
	RetryMax              types.Int64  `tfsdk:"retry_max"`
	TimeoutS              types.Int64  `tfsdk:"timeout_s"`
	AllowFulfilledRelease types.Bool   `tfsdk:"allow_fulfilled_release"`
}

// providerData is the value the provider hands to every Resource /
// DataSource via ConfigureResponse.{Resource,DataSource}Data. It bundles
// the shared *client.Client with provider-level toggles that resources
// need (currently only AllowFulfilledRelease — see PR-E).
//
// Pre-PR-E the provider exposed *client.Client directly; PR-E wrapped it
// so vnetiq_allocation.Delete can decide whether to send `force=true` on
// release. Adding more provider-level toggles (e.g. a future "dry-run"
// flag) means adding a field here, not a new ProviderData type.
type providerData struct {
	Client                *client.Client
	AllowFulfilledRelease bool
}

func (p *vnetiqProvider) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "vnetiq"
}

func (p *vnetiqProvider) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Terraform provider for the VNet IQ public allocation API. " +
			"Atomically allocates non-overlapping child CIDRs from a parent reservation at `terraform apply`, " +
			"and releases them at `terraform destroy`. The full lifecycle (`Create` → `Read` → optional " +
			"`Delete` with `allow_fulfilled_release`) targets the `/v1` API documented at " +
			"https://github.com/sivakumar-stark/Vnet-IQ/blob/main/vnet-iq/docs/public-api/.",
		MarkdownDescription: "Terraform provider for the VNet IQ public allocation API. " +
			"Atomically allocates non-overlapping child CIDRs from a parent reservation at `terraform apply`, " +
			"and releases them at `terraform destroy`. The full lifecycle (`Create` → `Read` → optional " +
			"`Delete` with `allow_fulfilled_release`) targets the `/v1` API documented at " +
			"https://github.com/sivakumar-stark/Vnet-IQ/blob/main/vnet-iq/docs/public-api/.",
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
				Description: "Maximum retries on 429 / 5xx responses. Defaults to 5. Must be >= 1 if explicitly set.",
			},
			"timeout_s": schema.Int64Attribute{
				Optional:    true,
				Description: "Per-request HTTP timeout in seconds. Defaults to 30. Must be >= 1 if explicitly set.",
			},
			"allow_fulfilled_release": schema.BoolAttribute{
				Optional:    true,
				Description: "Permits `terraform destroy` to release allocations whose status is `fulfilled` (live cloud resources still using the CIDR). Defaults to `false` — fulfilled allocations error out unless the operator has manually destroyed the upstream cloud resource. See PR-E docs.",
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
	//
	// Codex PR-C P2: client.New treats non-positive RetryMax/TimeoutSec as
	// "use default," which is the correct internal contract but a sharp
	// edge at the HCL surface — a user who writes `retry_max = -5` or
	// `timeout_s = 0` should see a clear diagnostic, not silent
	// defaulting. We reject explicit values < 1 here so both diagnostics
	// surface together when both attributes are bad, and short-circuit
	// before client.New so ResourceData stays nil.
	retryMax := client.DefaultRetryMax
	if !data.RetryMax.IsNull() && !data.RetryMax.IsUnknown() {
		v := data.RetryMax.ValueInt64()
		if v < 1 {
			resp.Diagnostics.AddAttributeError(
				path.Root("retry_max"),
				"Invalid retry_max value",
				"retry_max must be >= 1 when explicitly set; got a non-positive value. Leave the attribute unset to use the default (5).",
			)
		} else {
			retryMax = int(v)
		}
	}
	timeoutS := client.DefaultTimeoutSec
	if !data.TimeoutS.IsNull() && !data.TimeoutS.IsUnknown() {
		v := data.TimeoutS.ValueInt64()
		if v < 1 {
			resp.Diagnostics.AddAttributeError(
				path.Root("timeout_s"),
				"Invalid timeout_s value",
				"timeout_s must be >= 1 when explicitly set; got a non-positive value. Leave the attribute unset to use the default (30).",
			)
		} else {
			timeoutS = int(v)
		}
	}
	if resp.Diagnostics.HasError() {
		return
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

	// allow_fulfilled_release: HCL value if non-null/known, else false.
	// No env-var sourcing — founder declined to expose this via env to
	// keep "force the release of a live-cloud-resource CIDR" an explicit
	// provider-block decision per Terraform module.
	allowFulfilledRelease := false
	if !data.AllowFulfilledRelease.IsNull() && !data.AllowFulfilledRelease.IsUnknown() {
		allowFulfilledRelease = data.AllowFulfilledRelease.ValueBool()
	}

	pd := &providerData{
		Client:                c,
		AllowFulfilledRelease: allowFulfilledRelease,
	}
	resp.ResourceData = pd
	resp.DataSourceData = pd
}

func (p *vnetiqProvider) Resources(_ context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		NewAllocationResource,
	}
}
func (p *vnetiqProvider) DataSources(_ context.Context) []func() datasource.DataSource {
	return []func() datasource.DataSource{
		NewReservationDataSource,
	}
}
