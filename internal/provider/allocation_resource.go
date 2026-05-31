// Package provider — vnetiq_allocation resource (PR-D).
//
// First Terraform resource: atomically carves a child CIDR from a parent
// reservation via POST /v1/orgs/{org}/reservations/{rid}/allocations.
//
// Scope: Create + Read only. Delete + Update-as-replace land in PR-E;
// Import is PR-F.
//
// Idempotency strategy:
//
//	The /v1 API requires a per-attempt Idempotency-Key header that the
//	provider generates and (in production) writes to the framework's
//	private state. Terraform-framework v1.19 has NO inbound private-state
//	on CreateRequest (see resource/create.go:15-32), so there is no
//	"load existing key" path on Create — the key is generated fresh per
//	Create invocation. Client-layer retries on 429/5xx replay the same
//	header automatically (client.do captures it once before the loop and
//	reuses the same *http.Request).
//
//	Across separate Terraform applies (i.e., a failed apply that leaves
//	the resource un-committed and then re-runs), private state is lost
//	with the rest of the resource state; the next apply generates a new
//	key, and the API treats it as a fresh allocate. provider-plan.md §4
//	framed key persistence as "across plan/apply retries"; the framework's
//	private-state mechanism doesn't deliver that for Create — only Read
//	carries Private forward. Out of scope to fix here.

package provider

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/mapplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	schemavalidator "github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/sivakumar-stark/terraform-provider-vnetiq/internal/provider/client"
)

// privateKeyIdempotency is the framework-private-state key under which the
// generated Idempotency-Key is stored. Stable across PR-D/E/F so future
// CRUD ops can read it for parity checks (PR-E delete-with-force uses
// the same key, etc.).
const privateKeyIdempotency = "idempotency_key"

// allocationResource is the Resource implementation. The configured
// *client.Client is stashed at Configure() time so each Create/Read uses
// a shared client (the provider builds one in Configure and hands it to
// every resource via ProviderData).
type allocationResource struct {
	client *client.Client
}

// NewAllocationResource is the constructor passed to provider.Resources().
// Returns a fresh, unconfigured resource; Configure() fills in the
// client.
func NewAllocationResource() resource.Resource { return &allocationResource{} }

// Metadata sets the type name. Provider TypeName is "vnetiq" (per
// provider.Metadata) so this resource ends up as "vnetiq_allocation".
func (r *allocationResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_allocation"
}

// allocationResourceModel mirrors the schema for typed Plan/State decode.
// Optional+RequiresReplace fields (label, metadata) are framework types
// so we can distinguish null (user omitted) from "" / empty-map (user
// set explicitly). Computed fields are always populated by the API
// response on Create / Read.
type allocationResourceModel struct {
	// Required, RequiresReplace.
	OrganizationID types.String `tfsdk:"organization_id"`
	ReservationID  types.String `tfsdk:"reservation_id"`
	PrefixLen      types.Int64  `tfsdk:"prefix_len"`

	// Optional, RequiresReplace.
	Label    types.String `tfsdk:"label"`
	Metadata types.Map    `tfsdk:"metadata"`

	// Computed.
	ID           types.String `tfsdk:"id"`
	CIDR         types.String `tfsdk:"cidr"`
	Status       types.String `tfsdk:"status"`
	ObservedKind types.String `tfsdk:"observed_kind"`
	ObservedID   types.String `tfsdk:"observed_id"`
	FulfilledAt  types.String `tfsdk:"fulfilled_at"`
	CreatedAt    types.String `tfsdk:"created_at"`
	ReleasedAt   types.String `tfsdk:"released_at"`
}

// Schema describes the resource attribute surface. See provider-plan.md §4.
//
// All required attributes are RequiresReplace because the /v1 surface has
// no PATCH; semantically a different prefix_len / different reservation
// is a different allocation. Label and metadata are RequiresReplace too
// for the same reason — the API stores them at allocate time and there
// is no edit path.
//
// label and metadata are NOT Computed even though the API echoes them
// back, because they're config-set; populating them from the API echo
// would risk "provider produced inconsistent result" if the server
// normalized (e.g. nil-vs-empty-map). populateFromAPI deliberately
// leaves them untouched.
func (r *allocationResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description:         "Allocates a non-overlapping child CIDR from a reservation at terraform apply.",
		MarkdownDescription: "Allocates a non-overlapping child CIDR from a reservation at `terraform apply`. See [provider-plan.md](https://github.com/sivakumar-stark/Vnet-IQ/blob/main/vnet-iq/docs/public-api/provider-plan.md) §4 for the full design.",
		Attributes: map[string]schema.Attribute{
			"organization_id": schema.StringAttribute{
				Required:    true,
				Description: "UUID of the organization that owns the parent reservation. Must match the API token's org.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []schemavalidator.String{
					uuidValidator(),
				},
			},
			"reservation_id": schema.StringAttribute{
				Required:    true,
				Description: "UUID of the parent reservation to carve from.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []schemavalidator.String{
					uuidValidator(),
				},
			},
			"prefix_len": schema.Int64Attribute{
				Required:    true,
				Description: "Prefix length of the child CIDR (8–32).",
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.RequiresReplace(),
				},
				Validators: []schemavalidator.Int64{
					int64validator.Between(8, 32),
				},
			},
			"label": schema.StringAttribute{
				Optional:    true,
				Description: "Optional human label stored with the allocation; passed through to the API.",
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"metadata": schema.MapAttribute{
				Optional:    true,
				ElementType: types.StringType,
				Description: "Optional key/value metadata; passed through to the API.",
				PlanModifiers: []planmodifier.Map{
					mapplanmodifier.RequiresReplace(),
				},
			},
			// Computed.
			"id": schema.StringAttribute{
				Computed:    true,
				Description: "Allocation UUID (server-assigned).",
			},
			"cidr": schema.StringAttribute{
				Computed:    true,
				Description: "The carved CIDR (e.g. 10.0.0.0/26).",
			},
			"status": schema.StringAttribute{
				Computed:    true,
				Description: "Server-side lifecycle status: allocated | fulfilled | released.",
			},
			"observed_kind": schema.StringAttribute{
				Computed:    true,
				Description: "Kind of cloud object observed using this CIDR (subnet | network); null until reconciled.",
			},
			"observed_id": schema.StringAttribute{
				Computed:    true,
				Description: "Cloud object UUID once observed; null until reconciled.",
			},
			"fulfilled_at": schema.StringAttribute{
				Computed:    true,
				Description: "RFC3339 timestamp the allocation flipped to fulfilled; null until reconciled.",
			},
			"created_at": schema.StringAttribute{
				Computed:    true,
				Description: "RFC3339 timestamp the allocation was created.",
			},
			"released_at": schema.StringAttribute{
				Computed:    true,
				Description: "RFC3339 timestamp the allocation was released; null while active.",
			},
		},
	}
}

// Configure receives the shared *client.Client from the provider's
// ConfigureResponse.ResourceData. The framework calls Configure once
// per resource type at apply start; if the user mis-configured the
// provider (ProviderData unset), we fail loud rather than panic later
// on a nil pointer.
func (r *allocationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return // provider not yet configured (e.g. validate phase); Create/Read will guard.
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected provider data type",
			fmt.Sprintf("vnetiq_allocation expected *client.Client, got %T. This is a provider bug.", req.ProviderData),
		)
		return
	}
	r.client = c
}

// Create allocates a fresh CIDR via POST .../allocations. Lifecycle:
//
//  1. Get the plan.
//  2. Generate a UUIDv4 Idempotency-Key (CreateRequest has no Private
//     field in framework v1.19; the load-from-prior-state path is
//     unavailable, see file-header note).
//  3. Call client.Allocate with the generated key.
//  4. On typed-sentinel error → diagnose to an attribute path; return.
//  5. On success → populate computed fields, set state, persist key to
//     resp.Private (guarded; nil in unit tests, non-nil in prod).
func (r *allocationResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The vnetiq provider was not configured before Create. This is a provider bug.",
		)
		return
	}

	var plan allocationResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Always generate fresh on Create. v1.19's CreateRequest has no
	// Private field; client-layer retries reuse the same header
	// transparently via the single *http.Request the do() loop owns.
	key := uuid.NewString()

	allocateReq := client.AllocateRequest{
		PrefixLen: int(plan.PrefixLen.ValueInt64()),
	}
	if !plan.Label.IsNull() && !plan.Label.IsUnknown() {
		l := plan.Label.ValueString()
		allocateReq.Label = &l
	}
	if !plan.Metadata.IsNull() && !plan.Metadata.IsUnknown() {
		md, mdDiags := mapElementsToStringMap(ctx, plan.Metadata)
		resp.Diagnostics.Append(mdDiags...)
		if resp.Diagnostics.HasError() {
			return
		}
		if len(md) > 0 {
			allocateReq.Metadata = md
		}
	}

	result, err := r.client.Allocate(
		ctx,
		plan.OrganizationID.ValueString(),
		plan.ReservationID.ValueString(),
		key,
		allocateReq,
	)
	if err != nil {
		diagnoseAllocateError(&resp.Diagnostics, err)
		return
	}

	plan.populateFromAPI(&result.Allocation)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Persist key for future Read/Delete parity. Guarded because
	// CreateResponse.Private is nil in hand-rolled unit tests but the
	// framework initializes it in prod (server_createresource.go:81-88).
	// SetKey on nil yields an error diagnostic ("Uninitialized
	// ProviderData"), not a no-op — guarding keeps tests clean.
	if resp.Private != nil {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, privateKeyIdempotency, []byte(strconv.Quote(key)))...)
	}
}

// Read refreshes computed fields from GET .../allocations/{id}.
//
// 404 → drop from state so Terraform re-plans recreation.
// 401/403/etc → surface via diagnoseAllocateError.
func (r *allocationResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The vnetiq provider was not configured before Read. This is a provider bug.",
		)
		return
	}

	var state allocationResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	alloc, err := r.client.GetAllocation(ctx, state.OrganizationID.ValueString(), state.ID.ValueString())
	if err != nil {
		if errors.Is(err, client.ErrAllocationNotFound) {
			// Resource is gone server-side; remove from Terraform state
			// so the next plan shows it as needing creation.
			resp.State.RemoveResource(ctx)
			return
		}
		diagnoseAllocateError(&resp.Diagnostics, err)
		return
	}

	state.populateFromAPI(alloc)
	resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
}

// Update is required by the Resource interface but unreachable in PR-D:
// every writable attribute carries RequiresReplace, so the framework
// converts any change into destroy+create. We emit a clear diagnostic
// if it's ever called — a sign the schema lost a RequiresReplace.
func (r *allocationResource) Update(_ context.Context, _ resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError(
		"vnetiq_allocation does not support in-place updates",
		"All writable attributes on vnetiq_allocation are RequiresReplace; any change must trigger destroy+create. Reaching Update is a provider bug.",
	)
}

// Delete is implemented in PR-E. PR-D returns an explicit not-yet error
// so users who hit it on a dev build know what's happening rather than
// silently leaking a server-side reservation.
func (r *allocationResource) Delete(_ context.Context, _ resource.DeleteRequest, resp *resource.DeleteResponse) {
	resp.Diagnostics.AddError(
		"vnetiq_allocation delete not yet implemented",
		"Delete (release) lands in PR-E. To work around for now, release the allocation via the API/UI and remove the resource from Terraform state with `terraform state rm`.",
	)
}

// populateFromAPI copies COMPUTED fields from the API response into the
// model. Plan-set fields (organization_id, reservation_id, prefix_len,
// label, metadata) are deliberately left alone — overwriting them from
// the server echo risks "provider produced inconsistent result after
// apply" when the API normalizes (e.g. returning {} for metadata vs the
// plan's null).
func (m *allocationResourceModel) populateFromAPI(a *client.Allocation) {
	if a == nil {
		return
	}
	m.ID = types.StringValue(a.ID)
	m.CIDR = types.StringValue(a.CIDR)
	m.Status = types.StringValue(a.Status)
	m.CreatedAt = types.StringValue(a.CreatedAt)
	// Nullable timestamps / observation fields: API returns a pointer
	// (omitempty); null → types.StringNull(), value → types.StringValue.
	m.ObservedKind = ptrToStringValue(a.ObservedKind)
	m.ObservedID = ptrToStringValue(a.ObservedID)
	m.FulfilledAt = ptrToStringValue(a.FulfilledAt)
	m.ReleasedAt = ptrToStringValue(a.ReleasedAt)
}

func ptrToStringValue(p *string) types.String {
	if p == nil {
		return types.StringNull()
	}
	return types.StringValue(*p)
}

// mapElementsToStringMap converts a framework types.Map whose ElementType
// is types.StringType into a Go map[string]string. Each element is
// asserted to types.String; non-strings would mean the schema's
// ElementType drifted from the iteration shape, which is a provider bug.
func mapElementsToStringMap(_ context.Context, m types.Map) (map[string]string, diag.Diagnostics) {
	var diags diag.Diagnostics
	if m.IsNull() || m.IsUnknown() {
		return nil, diags
	}
	elems := m.Elements()
	out := make(map[string]string, len(elems))
	for k, v := range elems {
		sv, ok := v.(types.String)
		if !ok {
			diags.AddError(
				"Invalid metadata element type",
				fmt.Sprintf("metadata[%q] is %T, want types.String. This is a provider bug.", k, v),
			)
			return nil, diags
		}
		if sv.IsNull() || sv.IsUnknown() {
			continue
		}
		out[k] = sv.ValueString()
	}
	return out, diags
}

// diagnoseAllocateError maps a typed sentinel from the client into an
// attribute-scoped framework diagnostic. Shared by Create + Read because
// both paths surface the same 401/403/etc shape; the only Create-only
// codes (no_space, reservation_*, idempotency_key_released) won't fire
// on Read so the branch falls through cleanly.
//
// Note on path.Root("api_token"): the resource schema has no api_token
// attribute (it lives on the provider), so the path won't resolve to a
// concrete config location — it's a cosmetic affordance pointing the
// user at the provider block. Acceptable per founder direction; revisit
// if tfplugindocs / acceptance harness complains in PR-F.
func diagnoseAllocateError(diags *diag.Diagnostics, err error) {
	if err == nil {
		return
	}

	switch {
	case errors.Is(err, client.ErrIdempotencyKeyReleased):
		diags.AddError(
			"Idempotency key bound to a released allocation",
			"This resource's Idempotency-Key was bound to an allocation that has since been released. "+
				"The /v1 API refuses to replay a released key as a stale CIDR. "+
				"Run `terraform taint <resource>` (or `terraform state rm` + re-apply) to regenerate the key, then re-apply.",
		)

	case errors.Is(err, client.ErrNoSpace):
		largest := ""
		var apiErr *client.APIError
		if errors.As(err, &apiErr) && apiErr.LargestAvailable != nil {
			largest = *apiErr.LargestAvailable
		}
		detail := "The reservation has no free block large enough for the requested prefix_len."
		if largest != "" {
			detail += fmt.Sprintf(" The largest currently-available prefix is %s — shrink prefix_len to that size or larger and retry.", largest)
		}
		diags.AddError("No space available in reservation", detail)

	case errors.Is(err, client.ErrReservationClosed):
		diags.AddAttributeError(
			path.Root("reservation_id"),
			"Reservation is closed",
			"The parent reservation is closed and accepts no new allocations. "+
				"Pick a different reservation_id or re-open the reservation via the API/UI.",
		)

	case errors.Is(err, client.ErrReservationNotFound):
		diags.AddAttributeError(
			path.Root("reservation_id"),
			"Reservation not found",
			fmt.Sprintf("No reservation with the given reservation_id exists under the token's organization. Underlying error: %s.", err.Error()),
		)

	case errors.Is(err, client.ErrIdempotencyKeyRequired), errors.Is(err, client.ErrIdempotencyKeyInvalid):
		// The provider generates a UUIDv4 every Create, so reaching
		// these branches means the API rejected a well-formed key.
		// Surface as a provider bug rather than a user-actionable
		// problem.
		diags.AddError(
			"Provider bug: Idempotency-Key rejected",
			fmt.Sprintf("The /v1 API rejected the provider-generated Idempotency-Key. This is a provider bug; please file an issue. Underlying error: %s.", err.Error()),
		)

	case errors.Is(err, client.ErrInsufficientScope):
		diags.AddAttributeError(
			path.Root("api_token"),
			"API token missing required scope",
			"The configured api_token does not carry the allocations:create (Create) or allocations:read (Read) scope required for this resource. "+
				"Issue a new token with the missing scope via the VNet IQ UI or the API token endpoint.",
		)

	case errors.Is(err, client.ErrTokenOrgMismatch):
		diags.AddAttributeError(
			path.Root("organization_id"),
			"organization_id does not match the API token's org",
			"The api_token is scoped to a different organization than the organization_id on this resource. "+
				"Either change organization_id to match the token's org, or configure the provider with a token scoped to the requested org.",
		)

	case errors.Is(err, client.ErrUnauthorized):
		diags.AddAttributeError(
			path.Root("api_token"),
			"API token rejected (bad, expired, or revoked)",
			"The /v1 API rejected the api_token with HTTP 401. "+
				"Re-issue the token via the VNet IQ UI or token endpoint, then update the provider block (or VNETIQ_API_TOKEN env var).",
		)

	default:
		// Unknown / generic error. Preserve the original Error() so
		// the wire status + code from APIError surfaces to the user.
		diags.AddError("VNet IQ API error", trimDiagnostic(err.Error()))
	}
}

// trimDiagnostic keeps diagnostic Details readable in the CLI without
// chopping context. Useful when wrapped errors get long; here it just
// trims surrounding whitespace.
func trimDiagnostic(s string) string { return strings.TrimSpace(s) }
