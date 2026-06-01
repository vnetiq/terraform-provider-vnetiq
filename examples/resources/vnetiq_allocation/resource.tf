# Define the VNet IQ identifiers your config needs. Pass them via
# terraform.tfvars, environment variables (TF_VAR_vnetiq_*), or a
# secrets manager — never hardcode in source.

variable "vnetiq_organization_id" {
  type        = string
  description = "VNet IQ organization UUID. Find it in the VNet IQ UI: the org ID appears in the URL when you select an organization (https://app.vnetiq.com/orgs/<this-uuid>/...). The /v1 public API does not expose an org-listing endpoint in v1."
}

variable "vnetiq_reservation_id" {
  type        = string
  description = "Parent reservation UUID. Allocations carve a child CIDR from this block. Create or look up reservations in the VNet IQ UI under Settings → Reservations, or once the org ID is known, list them with `GET /v1/orgs/{org}/reservations` (requires the `reservations:read` scope)."
}

resource "vnetiq_allocation" "app_subnet" {
  organization_id = var.vnetiq_organization_id
  reservation_id  = var.vnetiq_reservation_id
  prefix_len      = 26
  label           = "app-tier"
  metadata = {
    env  = "prod"
    team = "platform"
  }
}

# Read the allocation's carved CIDR for downstream resources
# (e.g., AWS subnet, Azure subnet, GCP subnetwork).
output "app_subnet_cidr" {
  value = vnetiq_allocation.app_subnet.cidr
}
