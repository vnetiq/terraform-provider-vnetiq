// Package provider — vnetiq_reservation data source (PR-K).
//
// First read-only data source. Two lookup modes, mutually exclusive via
// ExactlyOneOf{id, name}:
//
//   - id   → GET /v1/orgs/{org}/reservations/{id}. The response is
//     surfaced verbatim; the optional `status` filter is IGNORED on this
//     path so a user who pins by id sees the server-side truth.
//   - name → GET /v1/orgs/{org}/reservations, then filter client-side by
//     Reservation.Name == name AND Reservation.Status == effectiveStatus.
//     effectiveStatus defaults to "active" unless the user set `status`
//     explicitly. 0 matches → "no reservation" error; >1 matches → "set
//     status= or use id" error.
//
// Diagnostic path policy mirrors allocation_resource.go:
//   - 401 / 403 insufficient_scope → pathless Error (api_token isn't a
//     data source attribute; it lives on the provider).
//   - 403 token_org_mismatch       → AttributeError on organization_id.
//   - 404 (id lookup)              → pathless Error mentioning the id.
//
// Schema notes (founder-locked, see tasks/todo.md PR-K):
//   - id and name are both Optional; ExactlyOneOf is enforced at the
//     ConfigValidator layer, not via Schema attribute flags (the
//     framework's Optional+Optional pair has no built-in exclusivity).
//   - status is Optional with stringvalidator.OneOf("active","closed").
//   - cidr / description / pool_id / created_at are Computed-only.

package provider

import (
	"context"
	"errors"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/datasourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	schemavalidator "github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/vnetiq/terraform-provider-vnetiq/internal/provider/client"
)

// reservationDataSource is the DataSource implementation. The configured
// *client.Client is stashed at Configure() time so each Read uses a
// shared client (the provider builds one in Configure and hands it to
// every data source via providerData.Client).
type reservationDataSource struct {
	client *client.Client
}

// NewReservationDataSource is the constructor passed to
// provider.DataSources(). Returns a fresh, unconfigured data source;
// Configure() fills in the client.
func NewReservationDataSource() datasource.DataSource { return &reservationDataSource{} }

// reservationDataSourceModel mirrors the schema for typed Config.Get /
// State.Set decoding. id, name, and status are user-provided inputs;
// cidr, description, pool_id, created_at are computed from the API
// response.
//
// id and name keep their Config-set value through to state — by-id lookup
// leaves name null in state and vice versa. This is the founder-locked
// shape (tasks/todo.md PR-K); most Terraform data sources mirror inputs
// into state as Computed too, but here we keep the two lookup keys
// distinct so an HCL author always knows which mode they used.
type reservationDataSourceModel struct {
	OrganizationID types.String `tfsdk:"organization_id"`
	ID             types.String `tfsdk:"id"`
	Name           types.String `tfsdk:"name"`
	Status         types.String `tfsdk:"status"`

	// Computed.
	CIDR        types.String `tfsdk:"cidr"`
	Description types.String `tfsdk:"description"`
	PoolID      types.String `tfsdk:"pool_id"`
	CreatedAt   types.String `tfsdk:"created_at"`
}

// Metadata sets the type name. Provider TypeName is "vnetiq" so this
// data source ends up as "vnetiq_reservation".
func (d *reservationDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_reservation"
}

// Schema describes the data source attribute surface. id + name are both
// Optional; ExactlyOneOf is enforced at the ConfigValidator layer because
// terraform-plugin-framework does not support attribute-flag exclusivity.
func (d *reservationDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description:         "Look up an existing VNet IQ reservation by id or by name. Use as a source for `vnetiq_allocation.reservation_id`.",
		MarkdownDescription: "Look up an existing VNet IQ reservation by `id` or by `name`. Use as a source for `vnetiq_allocation.reservation_id`. Exactly one of `id` and `name` must be set.",
		Attributes: map[string]schema.Attribute{
			"organization_id": schema.StringAttribute{
				Required:    true,
				Description: "UUID of the organization that owns the reservation. Must match the API token's org.",
				Validators: []schemavalidator.String{
					uuidValidator(),
				},
			},
			"id": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Description:         "UUID of the reservation. Mutually exclusive with `name`. When set, the `status` filter is ignored. Computed when looked up by `name`.",
				MarkdownDescription: "UUID of the reservation. Mutually exclusive with `name`. When set, the `status` filter is ignored — the API returns whatever status the reservation currently has. Computed when looked up by `name`.",
				Validators: []schemavalidator.String{
					uuidValidator(),
				},
			},
			"name": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Description:         "Human-friendly reservation name. Mutually exclusive with `id`. Combined with `status` (default \"active\") to disambiguate at lookup time. Computed when looked up by `id`.",
				MarkdownDescription: "Human-friendly reservation name. Mutually exclusive with `id`. Combined with `status` (default `\"active\"`) to disambiguate at lookup time. Computed when looked up by `id`.",
			},
			"status": schema.StringAttribute{
				Optional:            true,
				Computed:            true,
				Description:         "Filter status used when looking up by name. Defaults to \"active\". Ignored when id is set. Accepts \"active\" or \"closed\". Computed value reflects the server-side status of the matched reservation.",
				MarkdownDescription: "Filter status used when looking up by `name`. Defaults to `\"active\"`. Ignored when `id` is set. Accepts `\"active\"` or `\"closed\"`. Computed value reflects the server-side status of the matched reservation.",
				Validators: []schemavalidator.String{
					stringvalidator.OneOf("active", "closed"),
				},
			},
			"cidr": schema.StringAttribute{
				Computed:    true,
				Description: "The reservation's CIDR (e.g. 10.0.0.0/16).",
			},
			"description": schema.StringAttribute{
				Computed:    true,
				Description: "Human description stored with the reservation.",
			},
			"pool_id": schema.StringAttribute{
				Computed:    true,
				Description: "UUID of the parent pool the reservation came from; null when the reservation is not pool-backed.",
			},
			"created_at": schema.StringAttribute{
				Computed:    true,
				Description: "RFC3339 timestamp the reservation was created.",
			},
		},
	}
}

// ConfigValidators enforces ExactlyOneOf{id, name}. The framework's
// schema attribute flags don't carry exclusivity for Optional+Optional
// pairs — the validator layer is the right place.
//
// Diagnostic shapes (per
// terraform-plugin-framework-validators/internal/configvalidator/exactly_one_of.go):
//   - Both set → AttributeErrorDiagnostic on the FIRST matched path
//     ("Invalid Attribute Combination").
//   - Neither set → pathless ErrorDiagnostic
//     ("Missing Attribute Configuration").
//
// Tests pin both shapes so a regression that swaps one for the other
// fails fast.
func (d *reservationDataSource) ConfigValidators(_ context.Context) []datasource.ConfigValidator {
	return []datasource.ConfigValidator{
		datasourcevalidator.ExactlyOneOf(
			path.MatchRoot("id"),
			path.MatchRoot("name"),
		),
	}
}

// Configure receives the shared *providerData from the provider's
// ConfigureResponse.DataSourceData. Mirrors allocation_resource.go's
// Configure but ignores AllowFulfilledRelease (no Delete on a data
// source).
func (d *reservationDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return // provider not yet configured; Read will guard.
	}
	pd, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected provider data type",
			fmt.Sprintf("vnetiq_reservation expected *providerData, got %T. This is a provider bug.", req.ProviderData),
		)
		return
	}
	d.client = pd.Client
}

// Read performs the lookup and populates state.
//
//  1. Decode Config into the typed model.
//  2. Defer if any lookup input is Unknown (a Computed dependency that
//     resolves at apply time). Returning without state population lets
//     Terraform re-call Read during apply when values resolve. This
//     covers the common case `id = some_resource.x.computed_id`, which
//     passes ExactlyOneOf at validate-time (the attribute IS configured)
//     but would otherwise fall through to the defensive "neither set"
//     branch and surface a confusing "provider bug" error.
//  3. Branch on id vs name (ConfigValidator already guaranteed exactly
//     one is set; we still defensively check).
//  4. id path: GetReservation. status filter is ignored — surface the
//     server-returned status verbatim.
//  5. name path: ListReservations + filter by name + effectiveStatus.
//     effectiveStatus defaults to "active" when status is null.
//  6. populate state and Set().
func (d *reservationDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	if d.client == nil {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The vnetiq provider was not configured before Read. This is a provider bug.",
		)
		return
	}

	var cfg reservationDataSourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Defer on any Unknown lookup input. organization_id is Required; the
	// framework allows Required attributes to be Unknown when they come
	// from a Computed dependency, so we still have to handle it. status
	// is included because defaulting Unknown → "active" at plan can pick
	// a different reservation than the resolved value at apply, breaking
	// terraform plan/apply parity.
	if cfg.OrganizationID.IsUnknown() || cfg.ID.IsUnknown() || cfg.Name.IsUnknown() || cfg.Status.IsUnknown() {
		return
	}

	orgID := cfg.OrganizationID.ValueString()

	var picked *client.Reservation

	switch {
	case !cfg.ID.IsNull():
		// id lookup: GetReservation. status filter is INTENTIONALLY
		// ignored — the id pins the exact reservation regardless of its
		// current status. This is the founder-locked rule (tasks/todo.md
		// PR-K). Surface whatever status the API returns.
		res, err := d.client.GetReservation(ctx, orgID, cfg.ID.ValueString())
		if err != nil {
			diagnoseReservationLookupError(&resp.Diagnostics, err, "id", cfg.ID.ValueString(), "")
			return
		}
		picked = res

	case !cfg.Name.IsNull():
		// name lookup: ListReservations + client-side filter.
		effectiveStatus := "active"
		if !cfg.Status.IsNull() && cfg.Status.ValueString() != "" {
			effectiveStatus = cfg.Status.ValueString()
		}
		list, err := d.client.ListReservations(ctx, orgID)
		if err != nil {
			diagnoseReservationLookupError(&resp.Diagnostics, err, "name", cfg.Name.ValueString(), effectiveStatus)
			return
		}
		nameWanted := cfg.Name.ValueString()
		matches := make([]client.Reservation, 0, 1)
		for _, r := range list {
			if r.Name == nameWanted && r.Status == effectiveStatus {
				matches = append(matches, r)
			}
		}
		switch len(matches) {
		case 0:
			resp.Diagnostics.AddError(
				"No reservation found",
				fmt.Sprintf(
					"No reservation named %q with status=%q exists in organization %s. "+
						"Verify the name matches the UI exactly (the lookup is case-sensitive). "+
						"If you want a closed reservation, set status = \"closed\" on the data source.",
					nameWanted, effectiveStatus, orgID,
				),
			)
			return
		case 1:
			picked = &matches[0]
		default:
			resp.Diagnostics.AddError(
				"Multiple reservations matched",
				fmt.Sprintf(
					"%d reservations named %q with status=%q exist in organization %s; "+
						"the data source needs exactly one match. "+
						"Set status= explicitly to narrow the result, or look up by id instead.",
					len(matches), nameWanted, effectiveStatus, orgID,
				),
			)
			return
		}

	default:
		// ConfigValidator should have rejected this; defensive guard.
		resp.Diagnostics.AddError(
			"Internal: neither id nor name set",
			"vnetiq_reservation Read reached without id or name set. ConfigValidators should have prevented this; please file a provider bug.",
		)
		return
	}

	cfg.populateFromAPI(picked)
	resp.Diagnostics.Append(resp.State.Set(ctx, &cfg)...)
}

// populateFromAPI copies COMPUTED fields and the server-side id/name/
// status from the API response into the model. Unlike the resource's
// populateFromAPI we DO overwrite id, name, and status — for a data
// source these are the authoritative server values, not user inputs we
// need to preserve verbatim.
//
// PoolID is nullable on the wire; ptrToStringValue (defined in
// allocation_resource.go) maps nil → types.StringNull().
func (m *reservationDataSourceModel) populateFromAPI(r *client.Reservation) {
	if r == nil {
		return
	}
	m.ID = types.StringValue(r.ID)
	m.Name = types.StringValue(r.Name)
	m.Status = types.StringValue(r.Status)
	m.CIDR = types.StringValue(r.CIDR)
	m.Description = types.StringValue(r.Description)
	m.PoolID = ptrToStringValue(r.PoolID)
	m.CreatedAt = types.StringValue(r.CreatedAt)
}

// diagnoseReservationLookupError maps client sentinels into framework
// diagnostics for the data source's two lookup paths.
//
// Path policy (mirrors allocation_resource.diagnoseAllocateError):
//   - ErrReservationNotFound from the id path → pathless Error mentioning the id.
//   - ErrUnauthorized + ErrInsufficientScope → pathless Error (api_token
//     isn't a data source attribute).
//   - ErrTokenOrgMismatch → AttributeError on organization_id.
//   - Anything else → pathless catch-all with the wire status preserved.
//
// `mode` is "id" or "name" for the not-found message; `lookupValue` is
// the value the user supplied; `effectiveStatus` is the name-mode status
// filter (empty for id mode).
func diagnoseReservationLookupError(diags *diag.Diagnostics, err error, mode, lookupValue, effectiveStatus string) {
	if err == nil {
		return
	}

	switch {
	case errors.Is(err, client.ErrReservationNotFound):
		// On the name path, ListReservations should never return
		// ErrReservationNotFound (it returns 200 + empty list); this
		// branch is therefore primarily the id path. Mention the id so
		// the operator can sanity-check it against the UI.
		switch mode {
		case "id":
			diags.AddError(
				"Reservation not found",
				fmt.Sprintf("No reservation with id=%q exists under the token's organization. Verify the UUID against the VNet IQ UI.", lookupValue),
			)
		default:
			diags.AddError(
				"Reservation not found",
				fmt.Sprintf("Lookup for name=%q (status=%q) reported reservation_not_found. Underlying error: %s.", lookupValue, effectiveStatus, err.Error()),
			)
		}

	case errors.Is(err, client.ErrTokenOrgMismatch):
		diags.AddAttributeError(
			path.Root("organization_id"),
			"organization_id does not match the API token's org",
			"The api_token is scoped to a different organization than the organization_id on this data source. "+
				"Either change organization_id to match the token's org, or configure the provider with a token scoped to the requested org.",
		)

	case errors.Is(err, client.ErrInsufficientScope):
		diags.AddError(
			"Insufficient scope on API token",
			"The configured API token does not have the scope required to read reservations. "+
				"vnetiq_reservation needs reservations:read scope; "+
				"verify the token's scopes on the Settings -> API Tokens page in the VNet IQ UI, then re-issue with the missing scope.",
		)

	case errors.Is(err, client.ErrUnauthorized):
		diags.AddError(
			"Authentication failed",
			"The VNet IQ API rejected the credentials. "+
				"Check that the api_token provider attribute (or VNETIQ_API_TOKEN env var) is set to a valid, non-revoked vniq_... token.",
		)

	default:
		diags.AddError("VNet IQ API error", trimDiagnostic(err.Error()))
	}
}
