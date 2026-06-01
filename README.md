# terraform-provider-vnetiq

Terraform provider for the VNet IQ public allocation API. Atomically allocates
non-overlapping child CIDRs from a parent reservation at `terraform apply`.

> Status: v0.x development. Not yet published to the Terraform Registry.
> Install via GitHub Releases (see Releases tab).

## Usage (preview)

```hcl
provider "vnetiq" {
  api_url   = "https://api.vnetiq.com"
  api_token = var.vnetiq_api_token
}

resource "vnetiq_allocation" "app_subnet" {
  organization_id = var.vnetiq_organization_id
  reservation_id  = var.vnetiq_reservation_id
  prefix_len      = 26
  label           = "app-tier"
}
```

See [`docs/`](./docs/) for the full reference.

Design + plan: [vnet-iq/docs/public-api/provider-plan.md](https://github.com/sivakumar-stark/Vnet-IQ/blob/main/vnet-iq/docs/public-api/provider-plan.md)
