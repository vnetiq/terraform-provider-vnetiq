# terraform-provider-vnetiq

Terraform provider for the VNet IQ public allocation API. Atomically allocates
non-overlapping child CIDRs from a parent reservation at `terraform apply`.

> **Status:** v0.1.0 published to the [Terraform Registry](https://registry.terraform.io/providers/vnetiq/vnetiq) (`source = "vnetiq/vnetiq"`). v0.2 adds the `vnetiq_reservation` data source so HCL authors look up reservations by name instead of pasting UUIDs.

## What's new in v0.2

- **`data "vnetiq_reservation"`** — look up an existing reservation by `id` or by `name`. Name lookup defaults to `status = "active"` so day-one HCL doesn't bind to closed reservations. See [Data sources](#data-sources) below.

## Usage

```hcl
terraform {
  required_providers {
    vnetiq = {
      source  = "vnetiq/vnetiq"
      version = "0.2.0"
    }
  }
}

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

`terraform init` will pull the provider from the Registry automatically.

## Data sources

### Look up a reservation by name (default — only active)

The name lookup defaults to `status = "active"` so an HCL author who doesn't
specify a status can't accidentally bind to a closed reservation. The lookup is
case-sensitive and the matched name must be unique within the active set.

```hcl
data "vnetiq_reservation" "prod" {
  organization_id = var.vnetiq_organization_id
  name            = "prod-us-east-1"
}

resource "vnetiq_allocation" "app_subnet" {
  organization_id = var.vnetiq_organization_id
  reservation_id  = data.vnetiq_reservation.prod.id
  prefix_len      = 26
}
```

### Look up a reservation by id

When you already have the UUID (e.g. from the VNet IQ UI), id lookup is the
most precise option. The `status` filter is **ignored** on this path — the
response reflects the server-side status as-is.

```hcl
data "vnetiq_reservation" "by_id" {
  organization_id = var.vnetiq_organization_id
  id              = "8f2a3b1c-aaaa-bbbb-cccc-deadbeefcafe"
}
```

### Opt in to a closed reservation by name

```hcl
data "vnetiq_reservation" "archived" {
  organization_id = var.vnetiq_organization_id
  name            = "legacy-shared-services"
  status          = "closed"
}
```

Closed reservations cannot accept new allocations. Reading one is useful for
audit / inventory configs that need the historical CIDR.

See the full reference at [`docs/data-sources/reservation.md`](./docs/data-sources/reservation.md).

## Using with AWS

End-to-end example: [`examples/aws-quickstart/`](./examples/aws-quickstart/).
Allocates a non-overlapping CIDR via `vnetiq_allocation` and feeds it
straight into an `aws_vpc`. The example's [README](./examples/aws-quickstart/README.md)
covers the **AWS VPC quota** pre-flight check (default soft limit is 5
VPCs per region — easiest pilot pitfall) and the orphan-allocation
recovery path if the AWS create fails mid-apply.

## Manual install from GitHub Releases

For air-gapped environments or when verifying signatures by hand, install from GitHub Releases instead of the Registry:

1. Download the archive for your OS/arch from the [Releases page](https://github.com/vnetiq/terraform-provider-vnetiq/releases).
2. Extract the binary to your Terraform [implied local mirror directory](https://developer.hashicorp.com/terraform/cli/config/config-file#implied-local-mirror-directories). The exact path is OS-specific (`<VERSION>` is the tag without the leading `v`, e.g. `0.2.0`):

   - **macOS / Linux:** `~/.terraform.d/plugins/registry.terraform.io/vnetiq/vnetiq/<VERSION>/<os>_<arch>/`
   - **Windows (PowerShell):** `$env:APPDATA\terraform.d\plugins\registry.terraform.io\vnetiq\vnetiq\<VERSION>\windows_amd64\`

   Terraform does NOT scan `~/.terraform.d/plugins/...` on Windows — it uses `%APPDATA%\terraform.d\plugins\...` instead. The provider **source address** in your HCL stays the same on all platforms (`source = "vnetiq/vnetiq"`, which Terraform resolves to `registry.terraform.io/vnetiq/vnetiq`); only the on-disk mirror path differs.

## Cutting a release (maintainer-only)

Before the first release:

1. Generate a GPG key for releases:

   ```
   gpg --full-generate-key       # RSA 4096, no expiry
   gpg --list-secret-keys --keyid-format=long
   gpg --armor --export-secret-key <KEY-ID> > release-key.asc
   ```

2. Add GitHub repository secrets at `Settings → Secrets and variables → Actions`:
   - `GPG_PRIVATE_KEY` — full ASCII-armored contents of `release-key.asc`
   - `PASSPHRASE` — the passphrase you set when generating the key
3. For Terraform Registry publish: export the GPG **public** key with `gpg --armor --export <KEY-ID> > release-key-public.asc` (note: `release-key-public.asc`, distinct from the private-key file `release-key.asc` in step 1 — DO NOT mix them up) and paste the full ASCII-armored block (including the `-----BEGIN PGP PUBLIC KEY BLOCK-----` / `-----END PGP PUBLIC KEY BLOCK-----` lines) into the Registry's Signing Keys form at `registry.terraform.io` → User Settings → Signing Keys → New GPG Key. The Registry uses the public key to verify the detached signature on `SHA256SUMS.sig` for every release.

To cut a release:

```
git tag v0.2.0
git push origin v0.2.0
```

The `release` GitHub Actions workflow runs unit tests as a gate, then invokes GoReleaser to cross-build, archive, sign the checksum file, and publish a **draft** GitHub Release. Edit the release notes on GitHub and publish when ready.

See [`docs/`](./docs/) for the full reference.

Design + plan: [vnet-iq/docs/public-api/provider-plan.md](https://github.com/sivakumar-stark/Vnet-IQ/blob/main/vnet-iq/docs/public-api/provider-plan.md)
