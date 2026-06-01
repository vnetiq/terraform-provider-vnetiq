resource "vnetiq_allocation" "app_subnet" {
  organization_id = "bc6071dc-4d0e-41aa-9862-ca7dd6333044"
  reservation_id  = "8f2a3b00-0000-0000-0000-000000000000"
  prefix_len      = 26
  label           = "app-tier"
  metadata = {
    env  = "prod"
    team = "platform"
  }
}

# Read the allocation's carved CIDR for downstream resources (e.g., AWS subnet).
output "app_subnet_cidr" {
  value = vnetiq_allocation.app_subnet.cidr
}
