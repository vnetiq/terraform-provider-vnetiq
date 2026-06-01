// Package provider — small custom validators that don't ship in
// terraform-plugin-framework-validators.
//
// uuidValidator: terraform-plugin-framework-validators v0.19 has no
// uuid-shape validator (the regex set is generic), so we ship one that
// enforces the canonical 8-4-4-4-12 hex shape. Plain google/uuid.Parse
// is too permissive — it also accepts URN form (urn:uuid:...),
// brace-wrapped form ({...}), and raw 32-hex (no dashes). The provider
// embeds organization_id and reservation_id into URL path segments, so
// any non-canonical form would either fail upstream or quietly malform
// the request; we reject them at config validation instead.

package provider

import (
	"context"
	"regexp"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// canonicalUUIDPattern matches the canonical 8-4-4-4-12 hex form per
// RFC 4122 §3. The hex characters are intentionally case-insensitive
// ([0-9a-fA-F]): the RFC defines UUID hex as case-insensitive, and
// users commonly paste UUIDs in either case from the UI. The regex
// rejects every other shape google/uuid.Parse accepts:
//
//   - urn:uuid:6ff28a6d-... (colon prefix → no match)
//   - {6ff28a6d-...}        (braces → no match)
//   - 6ff28a6d4d0e41aa...   (32-hex no dashes → no match)
//   - 6ff28a6d-4d0e...short (length mismatch → no match)
//   - extra/missing dashes  (group-length mismatch → no match)
var canonicalUUIDPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// uuidStringValidator validates that a types.String matches the
// canonical UUID shape. Null/Unknown values are passed through —
// Required attributes are checked by the framework before validators
// fire, and Optional+null is by definition fine.
type uuidStringValidator struct{}

func uuidValidator() validator.String { return uuidStringValidator{} }

func (v uuidStringValidator) Description(_ context.Context) string {
	return "must be a canonical 8-4-4-4-12 UUID; URN form, brace-wrapped, and raw 32-hex strings are not accepted"
}

func (v uuidStringValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v uuidStringValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	raw := req.ConfigValue.ValueString()
	if !canonicalUUIDPattern.MatchString(raw) {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid UUID",
			"Value must be a canonical 8-4-4-4-12 UUID (e.g. 6ff28a6d-4d0e-41aa-9862-ca7dd6333044). URN form, brace-wrapped, and raw 32-hex strings are not accepted.",
		)
		return
	}
	// Defensive: confirm the hex parses cleanly via google/uuid. Should
	// always succeed after the regex matches (matching hex of the right
	// shape is by definition parseable), but guards against future
	// regex edits that might drift away from the parser's contract.
	if _, err := uuid.Parse(raw); err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid UUID",
			err.Error(),
		)
	}
}
