// Package provider — small custom validators that don't ship in
// terraform-plugin-framework-validators.
//
// uuidValidator: terraform-plugin-framework-validators v0.19 has no
// uuid-shape validator (the regex set is generic), so we ship one that
// delegates to google/uuid's parser. Trivially small; lives in its own
// file so future custom validators co-locate here.

package provider

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// uuidStringValidator validates that a types.String matches the canonical
// UUID shape (8-4-4-4-12 hex, optionally with surrounding whitespace
// rejected) by parsing via google/uuid.Parse. Null/Unknown values are
// passed through — Required attributes are checked by the framework
// before validators fire, and Optional+null is by definition fine.
type uuidStringValidator struct{}

func uuidValidator() validator.String { return uuidStringValidator{} }

func (v uuidStringValidator) Description(_ context.Context) string {
	return "must be a canonical UUID (8-4-4-4-12 hex)"
}

func (v uuidStringValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (v uuidStringValidator) ValidateString(ctx context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	raw := req.ConfigValue.ValueString()
	if _, err := uuid.Parse(raw); err != nil {
		resp.Diagnostics.AddAttributeError(
			req.Path,
			"Invalid UUID",
			fmt.Sprintf("Expected a canonical UUID; got %q. Parser error: %s.", raw, err.Error()),
		)
	}
}
