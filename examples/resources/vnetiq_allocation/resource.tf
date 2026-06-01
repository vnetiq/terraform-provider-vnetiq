# Define the VNet IQ identifiers your config needs. Pass them via
# terraform.tfvars, environment variables (TF_VAR_vnetiq_*), or a
# secrets manager — never hardcode in source.

variable "vnetiq_organization_id" {
  type        = string
  description = "VNet IQ organization UUID. Look up via the VNet IQ UI or `GET /v1/orgs` with a reservations:read-scoped token."
}

variable "vnetiq_reservation_id" {
  type        = string
  description = "Parent reservation UUID. Allocations carve a child CIDR from this block. Reservations are created in the VNet IQ UI under Settings → Reservations."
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
