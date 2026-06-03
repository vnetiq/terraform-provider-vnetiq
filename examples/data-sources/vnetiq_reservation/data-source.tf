# Pass identifiers via terraform.tfvars, environment variables
# (TF_VAR_vnetiq_*), or a secrets manager — never hardcode in source.

variable "vnetiq_organization_id" {
  type        = string
  description = "VNet IQ organization UUID. Find it in the VNet IQ UI: the org ID appears in the URL when you select an organization (https://app.vnetiq.com/orgs/<this-uuid>/...)."
}

# --- Lookup by name (default: only active reservations) ---
#
# Defaults to status = "active" so day-one HCL doesn't accidentally bind
# to a closed reservation. The lookup is case-sensitive and the name
# must be unique within the chosen status filter.
data "vnetiq_reservation" "prod" {
  organization_id = var.vnetiq_organization_id
  name            = "prod-us-east-1"
}

# --- Lookup by id ---
#
# When you already have the reservation UUID (e.g. from the UI URL
# https://app.vnetiq.com/orgs/<org>/reservations/<this-uuid>), id lookup
# is the most precise option. The `status` filter is IGNORED on this
# path; the response reflects whatever status the reservation has now.
data "vnetiq_reservation" "by_id" {
  organization_id = var.vnetiq_organization_id
  id              = "8f2a3b1c-aaaa-bbbb-cccc-deadbeefcafe"
}

# --- Opt in to a closed reservation by name ---
#
# Set status = "closed" to find a reservation whose lifecycle has ended
# (e.g. archived historical block). Closed reservations cannot accept
# new allocations — see the API docs for the lifecycle rules.
data "vnetiq_reservation" "archived" {
  organization_id = var.vnetiq_organization_id
  name            = "legacy-shared-services"
  status          = "closed"
}

# --- Compose with vnetiq_allocation ---
#
# Drop the data-source.id into the allocation's reservation_id so you
# never have to paste UUIDs into HCL again.
resource "vnetiq_allocation" "app_subnet" {
  organization_id = var.vnetiq_organization_id
  reservation_id  = data.vnetiq_reservation.prod.id
  prefix_len      = 26
  label           = "app-tier"
}

output "prod_reservation_cidr" {
  value       = data.vnetiq_reservation.prod.cidr
  description = "Parent CIDR resolved at apply time — useful for `cidrsubnets()` math."
}
