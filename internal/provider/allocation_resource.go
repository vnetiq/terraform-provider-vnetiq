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
//	The /v1 API requires a per-attempt Idempotency-Key header. The
//	provider stores it as a hidden Computed string attribute
//	(`idempotency_key`) gated by the replace-aware idempotencyKeyModifier,
//	so the framework carries the value through plan → apply → refresh on
//	non-replace pathways and forces a fresh UUID when any RequiresReplace
//	input changes. State-based persistence avoids the private-state
//	mechanism (whose CreateRequest in v1.19 has no Private field; see
//	resource/create.go).
//
//	On Create, if prior state already carries a key (e.g. a failed apply
//	being re-run on a resource whose state was already committed for the
//	same instance), Create reuses it; otherwise it generates a fresh
//	UUIDv4. Either way, the key is written into the resulting state so
//	the next plan/apply/refresh keeps it. Read does NOT touch the field
//	(the API never returns the raw key — it only stores a hash).
//
//	Client-layer retries on 429/5xx replay the same header automatically
//	(client.do captures it once before the loop and reuses the same
//	*http.Request).

package provider

import (
	"context"
	"errors"
	"fmt"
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

// allocationResource is the Resource implementation. The configured
// *client.Client is stashed at Configure() time so each Create/Read uses
// a shared client (the provider builds one in Configure and hands it to
// every resource via ProviderData).
//
// allowFulfilledRelease is a provider-level toggle propagated through
// providerData (PR-E). When true, Delete sends `force=true` on
// DELETE /v1/orgs/{org}/allocations/{aid}, asking the API to release the
// reservation even though VNet IQ has observed a live cloud resource
// still using the CIDR. Defaults to false; see Delete() for the
// fail-loud guidance shown when the flag is false and the API returns
// 409 fulfilled_requires_manual.
type allocationResource struct {
	client                *client.Client
	allowFulfilledRelease bool
}

// NewAllocationResource is the constructor passed to provider.Resources().
// Returns a fresh, unconfigured resource; Configure() fills in the
// client.
func NewAllocationResource() resource.Resource { return &allocationResource{} }

// Compile-time assertion that *allocationResource satisfies the import
// interface. ImportState below refuses imports per provider-plan.md §6,
// but the interface must still be implemented so `terraform import` runs
// reach our error message instead of the framework's generic "this
// provider does not support import" diagnostic.
var _ resource.ResourceWithImportState = (*allocationResource)(nil)

// ImportState refuses imports per provider-plan.md §6.
//
// v0.1 does NOT support bringing an out-of-band allocation under
// Terraform management. The provider persists a per-resource
// Idempotency-Key in state (see idempotencyKeyModifier) that the /v1 API
// does not expose: the API stores only a hash. An allocation imported
// out-of-band would arrive with no key, and the provider has no
// deterministic way to regenerate one — so subsequent operations (a
// later destroy+create round-trip caused by a RequiresReplace input
// change) would either replay a stale key (→ 409
// idempotency_key_released) or generate a fresh one against an
// allocation already bound to a different key (→ 409 conflict).
//
// The operator path to "bring an existing allocation under Terraform" is
// to destroy it via the UI/API and re-create through Terraform with a
// fresh vnetiq_allocation resource — that way the provider owns the
// key from creation.
//
// Wire shape: the Summary mirrors the locked text in provider-plan.md
// §6; the Detail repeats the three phrases the pinned test asserts on
// (Idempotency-Key, destroy via UI/API, fresh vnetiq_allocation resource).
func (r *allocationResource) ImportState(_ context.Context, _ resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	resp.Diagnostics.AddError(
		"Import is not supported",
		"`vnetiq_allocation` import is not supported in v1. The provider tracks an Idempotency-Key per resource that the API does not expose; importing an allocation that was created out-of-band would leave the provider unable to safely re-create it on key reuse. To bring an existing allocation under Terraform management, destroy it via the UI/API and re-create through Terraform with a fresh `vnetiq_allocation` resource.",
	)
}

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

	// Hidden Computed — internal Idempotency-Key. Never set in HCL;
	// persisted across plan/apply/refresh via idempotencyKeyModifier so
	// the key written by Create survives subsequent non-replace operations
	// and gets regenerated when any RequiresReplace input changes.
	IdempotencyKey types.String `tfsdk:"idempotency_key"`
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
			// Hidden Computed: the Idempotency-Key the provider sends on
			// Create. Generated once and persisted in state so subsequent
			// plans/applies/refreshes preserve it without needing the
			// framework's private-state mechanism (whose CreateRequest
			// has no Private field in v1.19). idempotencyKeyModifier is a
			// replace-aware variant of UseStateForUnknown: it carries the
			// prior state's key forward when no RequiresReplace input
			// changed (refresh / no-op apply / retry), but leaves the
			// plan value Unknown when ANY RequiresReplace input changed
			// — so the destroy+create path PR-E adds gets a fresh UUID
			// instead of replaying the old (now-released) key and hitting
			// 409 idempotency_key_released. Not settable from HCL
			// (Required=false, Optional=false).
			"idempotency_key": schema.StringAttribute{
				Description:         "Internal: the Idempotency-Key the provider sends to the VNet IQ API on Create. Generated once and persisted in state so the key survives plan/apply/refresh. Not settable in HCL.",
				MarkdownDescription: "Internal: the Idempotency-Key the provider sends to the VNet IQ API on Create. Generated once and persisted in state so the key survives `plan`/`apply`/`refresh`. Not settable in HCL.",
				Computed:            true,
				Sensitive:           false, // opaque UUID, not a credential
				PlanModifiers: []planmodifier.String{
					idempotencyKeyModifier{},
				},
			},
		},
	}
}

// Configure receives the shared *providerData from the provider's
// ConfigureResponse.ResourceData. The framework calls Configure once
// per resource type at apply start; if the user mis-configured the
// provider (ProviderData unset), we fail loud rather than panic later
// on a nil pointer.
//
// PR-E note: pre-PR-E the provider exposed *client.Client directly.
// PR-E wrapped it in *providerData so Delete can read the
// allow_fulfilled_release toggle; this Configure now type-asserts the
// wrapper and extracts both fields onto the resource instance.
func (r *allocationResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return // provider not yet configured (e.g. validate phase); Create/Read will guard.
	}
	pd, ok := req.ProviderData.(*providerData)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected provider data type",
			fmt.Sprintf("vnetiq_allocation expected *providerData, got %T. This is a provider bug.", req.ProviderData),
		)
		return
	}
	r.client = pd.Client
	r.allowFulfilledRelease = pd.AllowFulfilledRelease
}

// Create allocates a fresh CIDR via POST .../allocations. Lifecycle:
//
//  1. Get the plan.
//  2. Resolve the Idempotency-Key: if plan.IdempotencyKey is non-null and
//     known (i.e. a prior state carried it in via idempotencyKeyModifier
//     because no RequiresReplace input changed), reuse it; otherwise
//     generate a fresh UUIDv4. Either way, persist the chosen key into
//     the resulting state so subsequent operations see it.
//  3. Call client.Allocate with the resolved key.
//  4. On typed-sentinel error → diagnose; return.
//  5. On success → populate computed fields, set state (now including
//     idempotency_key).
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

	// Resolve the Idempotency-Key. idempotencyKeyModifier carries the
	// value from prior state into the plan on non-replace paths; only
	// generate fresh when nothing is present (brand-new resource OR a
	// RequiresReplace input change that the modifier intentionally cleared).
	var key string
	if !plan.IdempotencyKey.IsNull() && !plan.IdempotencyKey.IsUnknown() && plan.IdempotencyKey.ValueString() != "" {
		key = plan.IdempotencyKey.ValueString()
	} else {
		key = uuid.NewString()
	}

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
	// Persist the resolved key into state so the next plan/apply/refresh
	// surfaces it again. populateFromAPI deliberately doesn't touch this
	// field (the API never returns the raw key — only stores a hash).
	plan.IdempotencyKey = types.StringValue(key)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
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

// Update is required by the resource.Resource interface but is
// unreachable in practice: every writable attribute on vnetiq_allocation
// carries RequiresReplace, so the framework converts any change into
// destroy+create. This defensive impl emits a clear diagnostic if the
// path is ever reached — a sign the schema lost a RequiresReplace and
// the test TestAllocationResource_Schema_AllWritableAttrsRequireReplace
// should already be red.
func (r *allocationResource) Update(_ context.Context, _ resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.AddError(
		"Update not supported",
		"vnetiq_allocation has no in-place updates. Every input attribute uses RequiresReplace, so the framework should never call Update for this resource. If you see this error, it indicates a provider bug — please file an issue.",
	)
}

// Delete releases the allocation via DELETE
// /v1/orgs/{org}/allocations/{aid}, threading `force=…` from the
// provider-level allow_fulfilled_release toggle.
//
// Outcomes (per docs/public-api/design.md §6.4):
//
//   - 204 → success; the framework auto-clears state on Delete return
//     (no need to call resp.State.RemoveResource).
//   - 404 allocation_not_found → idempotent destroy; treat as already
//     gone and let the framework clear state.
//   - 409 fulfilled_requires_manual → branch on the force flag:
//   - force=false → fail loud with two-option remediation guidance
//     so the operator knows whether to destroy the upstream cloud
//     resource or to opt into allow_fulfilled_release=true.
//   - force=true  → the API still rejected force; surface the wire
//     message verbatim. This corner case (e.g. policy guardrail at
//     the API edge) shouldn't tell the user to set the flag they
//     already set — that would be nonsense guidance.
//   - 401 / 403 / etc. → reuse diagnoseAllocateError; same path policy
//     as Create + Read (pathless Error for auth-class; AttributeError
//     on organization_id for token_org_mismatch).
func (r *allocationResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	if r.client == nil {
		resp.Diagnostics.AddError(
			"Provider not configured",
			"The vnetiq provider was not configured before Delete. This is a provider bug.",
		)
		return
	}

	var state allocationResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	force := r.allowFulfilledRelease
	err := r.client.ReleaseAllocation(ctx, state.OrganizationID.ValueString(), state.ID.ValueString(), force)
	if err == nil {
		// 204 success — framework auto-clears state on Delete return.
		return
	}

	if errors.Is(err, client.ErrAllocationNotFound) {
		// Idempotent destroy — already gone from the API side. State
		// is auto-cleared by the framework on Delete return.
		return
	}
	if errors.Is(err, client.ErrFulfilledRequiresManual) {
		if !force {
			resp.Diagnostics.AddError(
				"Allocation is fulfilled and force-release is disabled",
				"vnetiq_allocation \""+state.ID.ValueString()+"\" has status='fulfilled', meaning VNet IQ has observed a live cloud resource (subnet or network) using this CIDR. Releasing it now would leave VNet IQ's database out of sync with the cloud.\n\n"+
					"To proceed, choose one of:\n"+
					"  1. Destroy the upstream cloud resource first (the subnet/network using "+state.CIDR.ValueString()+"), then re-run `terraform destroy`. VNet IQ's next sync will mark the allocation released automatically.\n"+
					"  2. Set `allow_fulfilled_release = true` on the `vnetiq` provider block and re-run `terraform destroy`. This forces the API to release the reservation even though a cloud resource may still be referencing the CIDR; use only if you have manually verified the upstream is gone or is about to be.",
			)
			return
		}
		// force=true but the API still rejected — surface the wire
		// message verbatim rather than the canned "set the flag"
		// guidance, which would be nonsense advice (the user already
		// set it). This branch covers e.g. a server-side policy
		// guardrail or a future API-edge refusal.
		resp.Diagnostics.AddError(
			"API rejected fulfilled allocation release despite force=true",
			"vnetiq_allocation \""+state.ID.ValueString()+"\" is fulfilled and the VNet IQ API rejected the release even with allow_fulfilled_release=true. This typically indicates a server-side policy guardrail. Underlying error: "+err.Error()+".",
		)
		return
	}

	// All other typed sentinels — auth, scope, token_org_mismatch,
	// catch-all — reuse Create/Read's mapper for consistent path
	// policy (pathless Error for api_token-class failures;
	// AttributeError on organization_id for token_org_mismatch).
	diagnoseAllocateError(&resp.Diagnostics, err)
}

// populateFromAPI copies COMPUTED fields from the API response into the
// model. Plan-set fields (organization_id, reservation_id, prefix_len,
// label, metadata) are deliberately left alone — overwriting them from
// the server echo risks "provider produced inconsistent result after
// apply" when the API normalizes (e.g. returning {} for metadata vs the
// plan's null).
//
// idempotency_key is also untouched: the /v1 API never returns the raw
// key (server only stores a hash), so client.Allocation has no
// corresponding JSON field and this function provably can't clobber the
// caller-managed state value. Callers (Create/Read) own persistence of
// the key.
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

// diagnoseAllocateError maps a typed sentinel from the client into a
// framework diagnostic. Shared by Create + Read because both paths
// surface the same 401/403/etc shape; the only Create-only codes
// (no_space, reservation_*, idempotency_key_released) won't fire on
// Read so the branch falls through cleanly.
//
// Path policy:
//   - reservation_id / organization_id ARE resource attributes, so the
//     reservation_* and token_org_mismatch branches use AddAttributeError
//     to highlight the offending field in CLI output.
//   - api_token is NOT a resource attribute (it lives on the provider).
//     ErrUnauthorized / ErrInsufficientScope therefore use AddError with
//     no attribute path; the message points the user at the provider
//     block / env var. Provider Configure() keeps its own
//     path.Root("api_token") AttributeErrors — that path is genuine
//     there.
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
		// api_token is a provider attribute, not a resource attribute —
		// AddError (no path) renders cleanly in the CLI. Provider
		// Configure() retains its own path-scoped diagnostics where the
		// attribute genuinely exists.
		diags.AddError(
			"Insufficient scope on API token",
			"The configured API token does not have the scope required for this operation. "+
				"vnetiq_allocation needs allocations:create / allocations:read / allocations:release scopes; "+
				"verify the token's scopes on the Settings -> API Tokens page in the VNet IQ UI, then re-issue with the missing scope.",
		)

	case errors.Is(err, client.ErrTokenOrgMismatch):
		diags.AddAttributeError(
			path.Root("organization_id"),
			"organization_id does not match the API token's org",
			"The api_token is scoped to a different organization than the organization_id on this resource. "+
				"Either change organization_id to match the token's org, or configure the provider with a token scoped to the requested org.",
		)

	case errors.Is(err, client.ErrUnauthorized):
		// Same reasoning as ErrInsufficientScope: api_token isn't a
		// resource attribute; surface as a generic Error.
		diags.AddError(
			"Authentication failed",
			"The VNet IQ API rejected the credentials. "+
				"Check that the api_token provider attribute (or VNETIQ_API_TOKEN env var) is set to a valid, non-revoked vniq_... token.",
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

// idempotencyKeyModifier is a replace-aware variant of
// stringplanmodifier.UseStateForUnknown for the hidden idempotency_key
// attribute.
//
// The framework's stock UseStateForUnknown copies prior state's value
// into the plan whenever the planned computed value is unknown. That's
// wrong for idempotency_key once Delete lands (PR-E): if any
// RequiresReplace input changes, Terraform converts the change into
// destroy+create. UseStateForUnknown would then carry the OLD key
// (bound to the just-released allocation) into the new Create call —
// and the /v1 API rejects that with 409 idempotency_key_released
// because the released-key sentinel is set on the prior allocation.
//
// This modifier compares each of the five RequiresReplace inputs
// (organization_id, reservation_id, prefix_len, label, metadata)
// between state and plan. If they all match, it's a non-replace path
// (refresh, no-op apply, retry) and the prior key is carried forward.
// If ANY of them differs, this is a destroy+create — leave the plan
// value Unknown so Create generates a fresh UUID.
//
// Brand-new resources (req.State.Raw.IsNull()) also fall through
// without setting PlanValue, so Create gets Unknown and generates fresh.
//
// The five-input list MUST stay in sync with the schema's RequiresReplace
// attributes. TestAllocationResource_Schema_RequiresReplaceCountSane pins
// the modifier count on each one; any future RequiresReplace addition
// trips that test and forces an update here.
type idempotencyKeyModifier struct{}

func (m idempotencyKeyModifier) Description(_ context.Context) string {
	return "Carries prior state's idempotency_key forward only when no RequiresReplace input (organization_id, reservation_id, prefix_len, label, metadata) changed; otherwise leaves the plan value unknown so Create generates a fresh UUID."
}

func (m idempotencyKeyModifier) MarkdownDescription(ctx context.Context) string {
	return m.Description(ctx)
}

func (m idempotencyKeyModifier) PlanModifyString(ctx context.Context, req planmodifier.StringRequest, resp *planmodifier.StringResponse) {
	// Brand-new resource — no prior state to carry forward. Leave the
	// plan value as the framework set it (typically Unknown) so Create
	// generates a fresh UUID.
	if req.State.Raw.IsNull() {
		return
	}

	// Decode both state and plan via the typed model. Per-attribute
	// path lookups (tfsdk.State.GetAttribute) would also work but
	// require a separate call per field; the typed Get is one call
	// and the model is already used elsewhere.
	var s, p allocationResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &s)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &p)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// types.{String,Int64,Map}.Equal all compare element-wise and
	// handle null/unknown symmetrically. If ANY RequiresReplace input
	// differs between state and plan, this is destroy+create — leave
	// PlanValue as-is (the framework hands it in Unknown) so Create
	// generates a fresh key.
	if !s.OrganizationID.Equal(p.OrganizationID) ||
		!s.ReservationID.Equal(p.ReservationID) ||
		!s.PrefixLen.Equal(p.PrefixLen) ||
		!s.Label.Equal(p.Label) ||
		!s.Metadata.Equal(p.Metadata) {
		return
	}

	// Non-replace path: all RequiresReplace inputs match. Carry the
	// prior key forward so refresh / no-op apply / retry keep using
	// the same value.
	if !s.IdempotencyKey.IsNull() && !s.IdempotencyKey.IsUnknown() && s.IdempotencyKey.ValueString() != "" {
		resp.PlanValue = s.IdempotencyKey
	}
}
