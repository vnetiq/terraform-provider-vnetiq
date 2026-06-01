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

## Installation

Until the provider is published to the [Terraform Registry](https://registry.terraform.io/) (planned post-incorporation), install from GitHub Releases:

1. Download the archive for your OS/arch from the [Releases page](https://github.com/sivakumar-stark/terraform-provider-vnetiq/releases).
2. Extract the binary to your Terraform [implied local mirror directory](https://developer.hashicorp.com/terraform/cli/config/config-file#implied-local-mirror-directories). The exact path is OS-specific:

   - **macOS / Linux:** `~/.terraform.d/plugins/registry.terraform.io/sivakumar-stark/vnetiq/0.1.0/<os>_<arch>/`
   - **Windows (PowerShell):** `$env:APPDATA\terraform.d\plugins\registry.terraform.io\sivakumar-stark\vnetiq\0.1.0\windows_amd64\`

   Terraform does NOT scan `~/.terraform.d/plugins/...` on Windows — it uses `%APPDATA%\terraform.d\plugins\...` instead. The provider **source address** in your HCL stays the same on all platforms (`source = "sivakumar-stark/vnetiq"`, which Terraform resolves to `registry.terraform.io/sivakumar-stark/vnetiq`); only the on-disk mirror path differs.
3. Verify the SHA256SUMS file's GPG signature against the project's public key (see `docs/release-key.gpg` once published).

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
3. (Optional, for future Registry publish) Export the public key and commit as `docs/release-key.gpg`; upload to the Terraform Registry's signing key registry.

To cut a release:

```
git tag v0.1.0
git push origin v0.1.0
```

The `release` GitHub Actions workflow runs unit tests as a gate, then invokes GoReleaser to cross-build, archive, sign the checksum file, and publish a **draft** GitHub Release. Edit the release notes on GitHub and publish when ready.

See [`docs/`](./docs/) for the full reference.

Design + plan: [vnet-iq/docs/public-api/provider-plan.md](https://github.com/sivakumar-stark/Vnet-IQ/blob/main/vnet-iq/docs/public-api/provider-plan.md)
