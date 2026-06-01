// Package provider — unit tests for the canonical-UUID validator
// (PR-D Codex P2 fix).
//
// The validator runs in two layers: a canonical-shape regex up front
// (case-insensitive 8-4-4-4-12), then a defensive google/uuid.Parse
// after. These tests pin both layers via the public ValidateString
// surface — null/unknown short-circuit, canonical lowercase + uppercase
// accept, every non-canonical form google/uuid.Parse used to accept
// rejects.

package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// runUUIDValidator runs uuidValidator on the given input and returns
// the response so each test can assert on diagnostics.
func runUUIDValidator(t *testing.T, value types.String) *validator.StringResponse {
	t.Helper()
	v := uuidValidator()
	req := validator.StringRequest{
		Path:        path.Root("organization_id"),
		ConfigValue: value,
	}
	resp := &validator.StringResponse{}
	v.ValidateString(context.Background(), req, resp)
	return resp
}

// assertNoDiag fails when the validator surfaced ANY diagnostics
// (error or warning). Used for accept cases.
func assertNoDiag(t *testing.T, resp *validator.StringResponse, label string) {
	t.Helper()
	if resp.Diagnostics.HasError() {
		t.Fatalf("%s: unexpected error diagnostics: %v", label, resp.Diagnostics.Errors())
	}
	if len(resp.Diagnostics.Warnings()) > 0 {
		t.Fatalf("%s: unexpected warning diagnostics: %v", label, resp.Diagnostics.Warnings())
	}
}

// assertInvalidUUIDDiag fails when the validator did NOT surface an
// "Invalid UUID" error. Used for reject cases. Pins the Summary to
// catch a future regression that swaps in a different validator with a
// matching error count but unrelated semantics.
func assertInvalidUUIDDiag(t *testing.T, resp *validator.StringResponse, label string) {
	t.Helper()
	errs := resp.Diagnostics.Errors()
	if len(errs) == 0 {
		t.Fatalf("%s: expected at least one error diagnostic; got none", label)
	}
	for _, d := range errs {
		if d.Summary() == "Invalid UUID" {
			return
		}
	}
	summaries := make([]string, 0, len(errs))
	for _, d := range errs {
		summaries = append(summaries, d.Summary())
	}
	t.Fatalf("%s: no diagnostic with Summary=%q; got summaries=%v", label, "Invalid UUID", strings.Join(summaries, "; "))
}

// --- accept cases ---

// TestUUIDValidator_AllowsNull — Optional + null passes through. The
// validator is permissive on missing values; resource Schema handles
// required-ness separately.
func TestUUIDValidator_AllowsNull(t *testing.T) {
	resp := runUUIDValidator(t, types.StringNull())
	assertNoDiag(t, resp, "null")
}

// TestUUIDValidator_AllowsUnknown — Computed-derived values arrive as
// Unknown during plan; the validator must not block them.
func TestUUIDValidator_AllowsUnknown(t *testing.T) {
	resp := runUUIDValidator(t, types.StringUnknown())
	assertNoDiag(t, resp, "unknown")
}

// TestUUIDValidator_AcceptsCanonicalLowercase — the typical case;
// VNet IQ UI emits lowercase canonical UUIDs.
func TestUUIDValidator_AcceptsCanonicalLowercase(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6ff28a6d-4d0e-41aa-9862-ca7dd6333044"))
	assertNoDiag(t, resp, "canonical lowercase")
}

// TestUUIDValidator_AcceptsCanonicalUppercase — RFC 4122 §3 makes the
// hex case-insensitive; users may paste from other systems that emit
// uppercase. Accept it.
func TestUUIDValidator_AcceptsCanonicalUppercase(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6FF28A6D-4D0E-41AA-9862-CA7DD6333044"))
	assertNoDiag(t, resp, "canonical uppercase")
}

// TestUUIDValidator_AcceptsCanonicalMixedCase — boundary case between
// the above two; ensures the [a-fA-F] character class doesn't latently
// require homogeneous casing.
func TestUUIDValidator_AcceptsCanonicalMixedCase(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6Ff28a6D-4d0E-41Aa-9862-Ca7dD6333044"))
	assertNoDiag(t, resp, "canonical mixed case")
}

// --- reject cases (all previously accepted by plain google/uuid.Parse) ---

// TestUUIDValidator_RejectsURNForm — google/uuid.Parse accepts the URN
// form per RFC 4122 §3, but the provider embeds these in URL paths so
// the urn:uuid: prefix would break the route.
func TestUUIDValidator_RejectsURNForm(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("urn:uuid:6ff28a6d-4d0e-41aa-9862-ca7dd6333044"))
	assertInvalidUUIDDiag(t, resp, "urn-form")
}

// TestUUIDValidator_RejectsBraced — Microsoft-style brace-wrapped UUID;
// google/uuid.Parse accepts it.
func TestUUIDValidator_RejectsBraced(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("{6ff28a6d-4d0e-41aa-9862-ca7dd6333044}"))
	assertInvalidUUIDDiag(t, resp, "braced")
}

// TestUUIDValidator_RejectsRawHex — 32 hex chars, no dashes; another
// shape google/uuid.Parse silently accepts.
func TestUUIDValidator_RejectsRawHex(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6ff28a6d4d0e41aa9862ca7dd6333044"))
	assertInvalidUUIDDiag(t, resp, "raw 32-hex")
}

// TestUUIDValidator_RejectsTooShort — partial UUID. Not canonical;
// reject.
func TestUUIDValidator_RejectsTooShort(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6ff28a6d"))
	assertInvalidUUIDDiag(t, resp, "too short")
}

// TestUUIDValidator_RejectsExtraDashes — six groups instead of five.
func TestUUIDValidator_RejectsExtraDashes(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6ff28a6d-4d0e-41aa-9862-ca7dd6-333044"))
	assertInvalidUUIDDiag(t, resp, "extra dashes")
}

// TestUUIDValidator_RejectsMissingDashes — four groups instead of five.
func TestUUIDValidator_RejectsMissingDashes(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6ff28a6d4d0e-41aa-9862-ca7dd6333044"))
	assertInvalidUUIDDiag(t, resp, "missing dash")
}

// TestUUIDValidator_RejectsNonHex — same group lengths, but a 'g'
// (not a hex char) in the middle.
func TestUUIDValidator_RejectsNonHex(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("6ff28a6d-4d0e-41aa-9862-ca7dd633304g"))
	assertInvalidUUIDDiag(t, resp, "non-hex char")
}

// TestUUIDValidator_RejectsEmpty — zero-length string; the framework's
// Required-check would catch this in prod, but the validator should
// reject independently in case of misconfiguration.
func TestUUIDValidator_RejectsEmpty(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue(""))
	assertInvalidUUIDDiag(t, resp, "empty")
}

// TestUUIDValidator_DiagnosticDetailMentionsCanonical — the error
// message must point the user at the right shape; otherwise a paste
// of urn:uuid:... leaves them guessing.
func TestUUIDValidator_DiagnosticDetailMentionsCanonical(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("urn:uuid:6ff28a6d-4d0e-41aa-9862-ca7dd6333044"))
	errs := resp.Diagnostics.Errors()
	if len(errs) == 0 {
		t.Fatal("expected an error diagnostic")
	}
	detail := errs[0].Detail()
	for _, want := range []string{"canonical", "8-4-4-4-12"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("diagnostic Detail missing %q; got %q", want, detail)
		}
	}
}

// TestUUIDValidator_DiagnosticPathPreserved — the error must surface
// on the input attribute path, not a sibling. organization_id /
// reservation_id are different attributes and the user needs to know
// which one to fix.
func TestUUIDValidator_DiagnosticPathPreserved(t *testing.T) {
	resp := runUUIDValidator(t, types.StringValue("not-a-uuid"))
	errs := resp.Diagnostics.Errors()
	if len(errs) == 0 {
		t.Fatal("expected an error diagnostic")
	}
	wantPath := path.Root("organization_id")
	found := false
	for _, d := range errs {
		// AddAttributeError-produced diagnostics carry a path; assert it.
		type withPath interface {
			Path() path.Path
		}
		if wp, ok := d.(withPath); ok && wp.Path().Equal(wantPath) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("no diagnostic on path %s; got %v", wantPath, errs)
	}
}
