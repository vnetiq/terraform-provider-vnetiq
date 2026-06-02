# Provider v0.2 — Reservation Data Source

**Goal.** Reduce copy/paste friction for Terraform users by letting them look
up a parent reservation by **name** (HCL-friendly) or **id**, then bind its
`cidr` / `id` into a `vnetiq_allocation` resource. No API changes; the existing
read endpoints (`GET /v1/orgs/{org}/reservations` + `.../reservations/{rid}`)
cover everything needed.

**Locked design decisions** (founder, 2026-06-02):
- Provider repo only. No API changes for v0.2.
- `organization_id` stays required (no `/v1/me` until v0.3).
- `data "vnetiq_reservation"` supports `ExactlyOneOf{id, name}`.
- Optional `status` filter for name lookup; **defaults to `"active"`** so day-one
  HCL doesn't accidentally match closed reservations. Users opt in to closed
  with `status = "closed"`.
- Caller identity / `data "vnetiq_caller_identity"` deferred to v0.3.

## PR-J — client: Reservation type + ListReservations + GetReservation

**Scope.** Add the missing read methods to `internal/provider/client/`. Pure
HTTP plumbing — no Terraform framework code yet.

**Deliverables**

- [ ] `internal/provider/client/reservation.go` — `Reservation` wire struct, `ListReservations`, `GetReservation`. Both methods reuse the existing `do()` retry loop.
- [ ] `internal/provider/client/reservation_test.go` — table-driven coverage matching the style of `allocation_test.go`.
- [ ] No changes to `errors.go` — `ErrReservationNotFound` already exists.

**Wire shape** (matches API `internal/allocation/reservation.go`):

```go
type Reservation struct {
    ID          string `json:"id"`
    OrgID       string `json:"organization_id"`
    PoolID      *string `json:"pool_id,omitempty"`
    CIDR        string `json:"cidr"`
    Name        string `json:"name"`
    Description string `json:"description,omitempty"`
    Status      string `json:"status"` // active | closed
    CreatedAt   string `json:"created_at,omitempty"` // RFC3339
}
```

`CreatedAt` is `string` (not `time.Time`) so the client never has to parse —
the Terraform schema treats it as opaque. Same pattern as `Allocation.CreatedAt`.

**Test gates (write these first, expect red, then make green):**

- [ ] `TestGetReservation_Success_200` — happy path, asserts method + path + decoded shape.
- [ ] `TestGetReservation_NotFound_404` — surfaces `ErrReservationNotFound` (sentinel via `errors.Is`).
- [ ] `TestGetReservation_Unauthorized_401_NoBody` — bare 401 → `ErrUnauthorized` (mirrors `mapStatusErr`).
- [ ] `TestGetReservation_InsufficientScope_403` — surfaces `ErrInsufficientScope`.
- [ ] `TestGetReservation_TokenOrgMismatch_403` — surfaces `ErrTokenOrgMismatch`.
- [ ] `TestListReservations_Success_200` — returns slice in server order, asserts path is `/v1/orgs/{org}/reservations`.
- [ ] `TestListReservations_Empty_200` — empty `[]` decodes to `[]Reservation{}` (NOT nil) so the data-source filter loop is safe.
- [ ] `TestListReservations_Unauthorized_401` — surfaces `ErrUnauthorized`.
- [ ] `TestListReservations_InsufficientScope_403` — surfaces `ErrInsufficientScope`.
- [ ] `TestListReservations_Retries_5xx_ThenSuccess` — confirms reuse of `do()`'s retry loop (one transient 503 → second attempt 200).

**Merge gates:**

- `go vet ./...` exit 0.
- `go test ./... -count=1 -race` exit 0.
- PR diff is client-only — no `internal/provider/*.go` changes outside `client/`.
- Founder approval per the per-PR rule.

## PR-K — provider: `data "vnetiq_reservation"`

**Scope.** Add the data source on top of PR-J's client methods. Schema +
ExactlyOneOf wiring + name-lookup filter + error UX.

**Schema (planned)**

| attr | type | required | computed | notes |
|---|---|---|---|---|
| `organization_id` | string (UUID) | yes | — | reuses `uuidValidator` |
| `id` | string (UUID) | optional* | — | `ExactlyOneOf{id, name}`, UUID-validated |
| `name` | string | optional* | — | `ExactlyOneOf{id, name}`; 1–255 chars |
| `status` | string | no | — | default `"active"` for name lookup; ignored when `id` is set; values: `"active"`, `"closed"` |
| `cidr` | string | — | yes | populated from API response |
| `description` | string | — | yes | |
| `pool_id` | string | — | yes | nullable |
| `created_at` | string | — | yes | RFC3339 |

*`ExactlyOneOf` enforced at framework `ConfigValidators` layer.

**Lookup logic**

```text
if id is set:
    Reservation := client.GetReservation(orgID, id)
    populate state
else (name is set):
    list := client.ListReservations(orgID)
    matches := filter list where r.Name == name AND r.Status == effectiveStatus
              (effectiveStatus = status if set, else "active")
    if len(matches) == 0:
        error: "no reservation named {name} with status={effectiveStatus}"
        hint: list candidate names (only ones in {name}'s edit-distance? — keep simple, no hint v1)
    if len(matches) > 1:
        error: "{n} reservations named {name} with status={effectiveStatus};
                set status= explicitly or look up by id"
    populate state from matches[0]
```

**Test gates**

- [x] `TestDataSource_ById_Success` — populates all computed fields from `GetReservation`.
- [x] `TestDataSource_ById_NotFound` — 404 surfaces as diagnostic (no panic).
- [x] `TestDataSource_ByName_Success_DefaultStatusActive` — list returns 1 active + 1 closed with same name → picks active.
- [x] `TestDataSource_ByName_ExplicitStatusClosed` — same fixture, status="closed" → picks closed.
- [x] `TestDataSource_ByName_ZeroMatches` — clear error mentioning name + effective status.
- [x] `TestDataSource_ByName_MultipleActiveMatches` — error names the count + suggests `id` lookup.
- [x] `TestDataSource_ConfigValidator_NeitherIdNorName` — framework validator rejects.
- [x] `TestDataSource_ConfigValidator_BothIdAndName` — framework validator rejects.
- [x] `TestDataSource_ConfigValidator_BadOrgUUID` — `uuidValidator` rejects.
- [x] `TestDataSource_ConfigValidator_BadIdUUID` — `uuidValidator` rejects.
- [x] `TestDataSource_ConfigValidator_StatusInvalidValue` — only `active`/`closed` accepted.
- [x] `TestDataSource_AuthFailure_Pathless` — 401 surfaces as pathless diagnostic.

**Merge gates**

- `go vet ./...` + `go test ./... -count=1 -race` green.
- `provider.DataSources()` returns the new factory.
- Manual smoke against prod: `terraform plan` reads a known reservation by name + by id, matches UI values.
- Founder approval.

## PR-L — examples + docs + tag v0.2.0

**Scope.** Documentation polish + Registry release.

**Deliverables**

- [ ] `examples/data-sources/vnetiq_reservation/data-source.tf` (variable-based, per Codex P3 lesson from PR-F).
- [ ] `tfplugindocs` regenerate (`go generate ./...`) → `docs/data-sources/reservation.md`.
- [ ] `README.md` add a "v0.2 — data sources" section under Usage:
  - by-id example
  - by-name + default `status="active"` example
  - by-name + explicit `status="closed"` example
- [ ] CHANGELOG-style note at the top of the README (or `CHANGELOG.md` if we add one) listing v0.2.0 deltas.
- [ ] Tag `v0.2.0` from clean main → release workflow auto-publishes signed artifacts → Registry auto-picks up the new version.

**Merge gates**

- Generated docs render correctly on the Registry preview.
- Release workflow green; GPG sig verifies; `terraform init` against the new version pulls 0.2.0 from a clean dir.
- Founder approval per release-checklist step.

## Review

(Populated after each PR merges. Per-PR Codex review remains the discipline.)
